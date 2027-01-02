package metrics

// pve.go — the Proxmox traffic source. PVE keeps per-tap byte counters only in the running QEMU's
// view (status/current `nics`): no history, and they restart from 0 whenever the tap is recreated
// (VM stop/start, migration). So this fetcher turns a sample into month-to-date totals itself, in
// the nicCounter collection, and the job samples every minute to keep what a reset can lose small.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	metricIn  = "network.incoming.bytes"
	metricOut = "network.outgoing.bytes"
)

var errNewerCounter = errors.New("pve metrics: NIC counter has already advanced to a later month")

// NICCounter is one public NIC's traffic state (collection nicCounter, id = <row id>/<public IP
// row's externalId>): last raw counters plus the current month's accumulated bytes. Keying on the
// SERVER row id keeps a reused vmid's traffic apart; keying on the IP row keeps a re-plugged NIC,
// whose tap restarts from 0, apart from the previous one.
type NICCounter struct {
	ID         string `json:"id,omitempty"`
	ResourceID string `json:"resourceId,omitempty"`
	NIC        string `json:"nic,omitempty"`
	Month      string `json:"month,omitempty"`
	PrevIn     int64  `json:"prevIn"`
	PrevOut    int64  `json:"prevOut"`
	InBytes    int64  `json:"inBytes"`
	OutBytes   int64  `json:"outBytes"`
}

// counterDelta is the bytes since the last sample. A counter that went backwards was recreated, so
// everything it shows is new (what ran between the last sample and the reset is lost).
func counterDelta(prev, cur int64) int64 {
	if cur >= prev {
		return cur - prev
	}
	return cur
}

// apply folds one raw sample in. The first sample of a NIC counts in full: a public NIC is plugged
// by the portal, so its tap started at 0 with the allocation this counter is keyed on. A new month
// restarts the totals, keeping the raw counters so nothing from the old month carries over.
func (c *NICCounter) apply(month string, in, out int64) {
	if c.Month != month {
		c.Month, c.InBytes, c.OutBytes = month, 0, 0
	}
	c.InBytes += counterDelta(c.PrevIn, in)
	c.OutBytes += counterDelta(c.PrevOut, out)
	c.PrevIn, c.PrevOut = in, out
}

// PVEFetcher is the MeasureFetcher of a Proxmox provider. One lives for one job pass: it reads the
// VM list once. Only the public NICs are measured (plan decision 12: SDN egress is not billed).
type PVEFetcher struct {
	svc      *pve.Service
	cloud    *cloud.Repo
	counters *pgdoc.Store
	now      func() time.Time
	vms      map[string]pve.ClusterResource
}

func NewPVEFetcher(svc *pve.Service, cloudRepo *cloud.Repo, db *pgdoc.DB, now func() time.Time) *PVEFetcher {
	return &PVEFetcher{svc: svc, cloud: cloudRepo, counters: db.C("nicCounter"), now: now}
}

// SearchInstanceInterfaces samples the VM's public NICs and returns every counter of the row, the
// NICs since detached included, so their month-to-date stays in the aggregate.
func (f *PVEFetcher) SearchInstanceInterfaces(ctx context.Context, vmid string) ([]Resource, error) {
	row, err := f.cloud.FindByServiceIDAndExternalID(ctx, f.svc.ServiceID, vmid)
	if err != nil || row == nil || row.Type != cloud.TypeServer {
		return nil, err
	}
	if err := f.sample(ctx, row); err != nil {
		return nil, err
	}
	var all []NICCounter
	if err := f.counters.Find(ctx, pgdoc.M{"resourceId": row.ID}, &all); err != nil {
		return nil, err
	}
	public := true
	out := make([]Resource, 0, len(all))
	for _, c := range all {
		out = append(out, Resource{
			ID: c.ID, Name: c.NIC, Public: &public,
			Metrics: map[string]string{metricIn: c.ID + "#in", metricOut: c.ID + "#out"},
		})
	}
	return out, nil
}

// sample folds the running VM's counters in (a stopped VM has none: nothing moved). An appliance of a load balancer
// pair carries the balancer's VIPs on its net1, all on one tap: it gets one counter for the balancer however many
// VIPs it serves, so the tap is counted once (the two appliances' counters add up to the balancer's traffic).
func (f *PVEFetcher) sample(ctx context.Context, row *cloud.CloudResource) error {
	fips, err := f.cloud.FindByServiceProjectAndType(ctx, f.svc.ServiceID, row.ProjectID, cloud.TypeFloatingIP)
	if err != nil {
		return err
	}
	month := f.now().UTC().Format("2006-01")
	taps := trafficTaps(row, fips)
	if len(taps) == 0 {
		return nil
	}
	vm, err := f.vm(ctx, row.ExternalID)
	if err != nil || vm == nil || vm.Status != "running" {
		return err
	}
	st, err := f.svc.C.GetVMStatus(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	for _, t := range taps {
		if len(t.addresses) > 1 {
			// Legacy rows and a recent detach can leave two candidates. Never guess a counter key:
			// switching keys on the next sample would count the same bytes again.
			live, err := f.svc.CurrentGuestAddresses(ctx, vm.Node, vm.VMID)
			if err != nil {
				return err
			}
			uuid, _ := row.Data["pveUUID"].(string)
			t.key = t.liveKey(live, uuid)
			if t.key == "" {
				continue
			}
		}
		tap, sample, ok := tapSample(row.ExternalID, t.nic, st.NICs)
		if !ok {
			continue
		}
		id := row.ID + "/" + t.key
		c := NICCounter{ID: id, ResourceID: row.ID, NIC: tap}
		if _, err := f.counters.Get(ctx, id, &c); err != nil {
			return err
		}
		if c.Month > month {
			return errNewerCounter
		}
		c.apply(month, sample.NetIn, sample.NetOut)
		if err := f.counters.Upsert(ctx, id, &c); err != nil {
			return err
		}
	}
	return nil
}

// trafficTap is one counter a VM's traffic goes to: key names it under the VM's row, nic is the NIC it reads.
type trafficTap struct {
	key, nic  string
	addresses []*cloud.CloudResource
}

func (t trafficTap) liveKey(live []pve.GuestAddress, uuid string) string {
	var match *cloud.CloudResource
	for _, row := range t.addresses {
		ip, _ := row.Data["floatingIp"].(map[string]any)
		if !slices.ContainsFunc(live, func(a pve.GuestAddress) bool {
			return (uuid == "" || a.UUID == uuid) && a.NIC == t.nic && a.IP == ip["floating_ip_address"] && a.Network == ip["floating_network_id"]
		}) {
			continue
		}
		// The same IP may have been released and attached again between samples.
		if match == nil || row.CreatedAt != nil && (match.CreatedAt == nil || row.CreatedAt.After(*match.CreatedAt)) {
			match = row
		}
	}
	if match == nil {
		return ""
	}
	return match.ExternalID
}

// trafficTaps groups addresses by tap. A pair's VIPs always share its net1 counter.
func trafficTaps(row *cloud.CloudResource, fips []cloud.CloudResource) []trafficTap {
	srv, _ := row.Data["server"].(map[string]any)
	lbID, _ := srv["loadBalancerId"].(string)
	var out []trafficTap
	for i := range fips {
		fip, _ := fips[i].Data["floatingIp"].(map[string]any)
		nic, _ := fip["nic"].(string)
		server, _ := fip["server_id"].(string)
		owner, _ := fip["server_row_id"].(string)
		pair := lbID != "" && server == "lb:"+lbID
		if pair {
			nic = "net1"
		} else if server != row.ExternalID || nic == "" || owner != "" && owner != row.ID {
			continue
		}
		j := slices.IndexFunc(out, func(t trafficTap) bool { return t.nic == nic })
		if j < 0 {
			j = len(out)
			out = append(out, trafficTap{nic: nic, key: fips[i].ExternalID})
		}
		if pair {
			out[j].key, out[j].addresses = server, nil
		} else if out[j].key != "lb:"+lbID {
			out[j].addresses = append(out[j].addresses, &fips[i])
		}
	}
	return out
}

// tapSample maps a config NIC ("net1") to its tap ("tap<vmid>i1") and that tap's counters.
func tapSample(vmid, nic string, nics map[string]pve.NICCounters) (string, pve.NICCounters, bool) {
	idx, ok := strings.CutPrefix(nic, "net")
	if !ok {
		return "", pve.NICCounters{}, false
	}
	tap := "tap" + vmid + "i" + idx
	s, ok := nics[tap]
	return tap, s, ok
}

func (f *PVEFetcher) vm(ctx context.Context, vmid string) (*pve.ClusterResource, error) {
	if f.vms == nil {
		page, err := f.svc.C.ClusterResources(ctx, "vm")
		if err != nil {
			return nil, err
		}
		f.vms = make(map[string]pve.ClusterResource, len(page))
		for _, r := range page {
			f.vms[strconv.Itoa(r.VMID)] = r
		}
	}
	if r, ok := f.vms[vmid]; ok {
		return &r, nil
	}
	return nil, nil
}

// MeasuresMBForCurrentMonth counts older (e.g. detached) NICs as zero. A newer
// counter means the sample crossed the month boundary: keep the closing total.
func (f *PVEFetcher) MeasuresMBForCurrentMonth(ctx context.Context, metricID string, start time.Time) (decimal.Decimal, error) {
	id, dir, ok := strings.Cut(metricID, "#")
	if !ok {
		return decimal.Zero, fmt.Errorf("pve metrics: bad metric id %q", metricID)
	}
	var c NICCounter
	found, err := f.counters.Get(ctx, id, &c)
	month := start.UTC().Format("2006-01")
	if err != nil || !found || c.Month < month {
		return decimal.Zero, err
	}
	if c.Month > month {
		return decimal.Zero, errNewerCounter
	}
	bytes := c.InBytes
	if dir == "out" {
		bytes = c.OutBytes
	}
	return divDecimal64(decimal.NewFromInt(bytes), decimal.NewFromInt(bytesPerMB))
}
