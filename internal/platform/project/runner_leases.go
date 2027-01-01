package project

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/netip"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// RunnerNetworkQualification supplies only site-reviewed, current values (not
// HTTP or environment input). It must attest that no project or other allocator
// owns this isolated zone/subnet and all site-local destinations are denied.
// Resolve must refuse unqualified image/storage/network, or any missing S-gate.
type RunnerNetworkQualification interface {
	Settings(context.Context, runners.Pool, runners.VM) (RunnerNetworkSettings, error)
	// ProjectNetwork is the network of a pool that names one, read live and qualified for its address mode.
	ProjectNetwork(context.Context, runners.Pool, runners.VM) (pve.RunnerNetwork, error)
	// ShownAddresses is what the VMs of the provider have on a network by Proxmox's word (PublicIPRepo.shown).
	ShownAddresses(ctx context.Context, serviceID, networkID string) ([]pve.GuestAddress, error)
}
type RunnerNetworkSettings struct{ CIDR, Gateway, Resolver, Deny string }
type runnerLeases struct {
	db   *pgdoc.DB
	site RunnerNetworkQualification
}
type runnerLeaseRow struct {
	Project, Pool, Service, Node string
	VMID                         int
	Attachment                   pve.RunnerAttachment
}

func NewRunnerSiteLeases(db *pgdoc.DB, site RunnerNetworkQualification) RunnerSiteLeases {
	if db == nil || site == nil {
		return nil
	}
	return &runnerLeases{db, site}
}

func runnerLeaseOwner(p runners.Pool, v runners.VM) runnerLeaseRow {
	return runnerLeaseRow{Project: p.ProjectID, Pool: p.ID, Service: p.ServiceID, Node: v.Placement.Node, VMID: v.VMID, Attachment: pve.RunnerAttachment{Slot: v.ID, Cluster: v.Cluster, UUID: v.UUID}}
}
func (r runnerLeaseRow) owns(p runners.Pool, v runners.VM) bool {
	return r.Project == p.ProjectID && r.Pool == p.ID && r.Service == p.ServiceID && r.Node == v.Placement.Node && r.VMID == v.VMID && r.Attachment.Valid(v.ID, v.Cluster, v.UUID)
}
func runnerAddress(settings RunnerNetworkSettings, used map[string]bool) (string, error) {
	s, e := netip.ParsePrefix(settings.CIDR)
	gw, e2 := netip.ParseAddr(settings.Gateway)
	if e != nil || e2 != nil || !s.Addr().Is4() || !s.Addr().IsPrivate() || s.Masked() != s || s.Bits() < 16 || s.Bits() > 30 || !s.Contains(gw) {
		return "", runners.ErrBlocked
	}
	for ip := s.Addr().Next(); ip.IsValid() && s.Contains(ip.Next()); ip = ip.Next() {
		if ip != gw && !used[ip.String()] {
			return ip.String(), nil
		}
	}
	return "", runners.ErrBlocked
}

// runnerAddressOwner owns a project address: the slot, never a VMID, which another VM may get within minutes.
func runnerAddressOwner(slot string) string { return "runner:" + slot }

func runnerAddressPool(n pve.RunnerNetwork) externalservice.PVEPublicNetwork {
	return externalservice.PVEPublicNetwork{ID: n.VNet, CIDR: n.CIDR, Gateway: n.Gateway, Ranges: []string{n.First + "-" + n.Last}}
}

// projectAddress is the slot's address on a project network without DHCP. It comes from the table that servers and
// clusters use, so no two of them get the same. A slot asks alone, under its VM lock, and gets one address.
func (l *runnerLeases) projectAddress(ctx context.Context, p runners.Pool, v runners.VM, n pve.RunnerNetwork, allocate bool) (string, error) {
	ips, owner := NewPublicIPRepo(l.db), runnerAddressOwner(v.ID)
	ips.shown = l.site.ShownAddresses
	rows, err := ips.ForServer(ctx, p.ServiceID, owner)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 && allocate {
		a, err := ips.Allocate(ctx, p.ServiceID, p.ProjectID, owner, RunnerNIC, runnerAddressPool(n))
		if err != nil {
			return "", err
		}
		rows = []PublicIP{*a}
	}
	if len(rows) != 1 || rows[0].ProjectID != p.ProjectID || rows[0].NetworkID != n.VNet || rows[0].NIC != RunnerNIC || !pve.SubnetHolds(n.CIDR, rows[0].IP) {
		return "", runners.ErrBlocked
	}
	return rows[0].IP, nil
}

// network is the attachment the slot gets now, without its identity. IP is empty where the lease table or the
// network's DHCP server assigns it.
func (l *runnerLeases) network(ctx context.Context, p runners.Pool, v runners.VM) (pve.RunnerAttachment, error) {
	settings, err := l.site.Settings(ctx, p, v)
	if err != nil {
		return pve.RunnerAttachment{}, err
	}
	a := pve.RunnerAttachment{CIDR: settings.CIDR, Gateway: settings.Gateway, Resolver: settings.Resolver, Deny: settings.Deny}
	if p.NetworkID == "" {
		return a, nil
	}
	n, err := l.site.ProjectNetwork(ctx, p, v)
	if err != nil {
		return a, err
	}
	a.Project, a.VNet, a.DHCP, a.CIDR, a.Gateway = p.ProjectID, n.VNet, n.DHCP, n.CIDR, n.Gateway
	a.Subnets, a.Open = strings.Join(n.Subnets, ","), strings.Join(n.Open, ",")
	if n.DHCP {
		a.Resolver = n.Gateway
		return a, nil
	}
	a.IP, err = l.projectAddress(ctx, p, v, n, v.Runtime == runners.LeaseIntent && v.Attachment.Lease == "")
	return a, err
}

// sameRunnerNetwork compares a lease with the live network. The project's list of subnets may have changed since: the
// lease keeps its own, and the cluster's isolation rules follow the live one.
func sameRunnerNetwork(lease, live pve.RunnerAttachment) bool {
	return lease.CIDR == live.CIDR && lease.Gateway == live.Gateway && lease.Resolver == live.Resolver && lease.Deny == live.Deny &&
		lease.Project == live.Project && lease.VNet == live.VNet && lease.DHCP == live.DHCP && (live.IP == "" || lease.IP == live.IP)
}

func (l *runnerLeases) Resolve(ctx context.Context, p runners.Pool, v runners.VM) (pve.RunnerAttachment, error) {
	var a pve.RunnerAttachment
	if v.PoolID != p.ID || p.ProjectID == "" || p.ID == "" || v.ID == "" || v.VMID < 100 || v.UUID == "" || v.Cluster == "" || v.Placement.ServiceID != p.ServiceID {
		return a, runners.ErrBlocked
	}
	live, e := l.network(ctx, p, v)
	if e != nil {
		return a, runners.Refused("site network", e)
	}
	store := l.db.C("runner_address")
	if e = store.Ensure(ctx); e != nil {
		return a, e
	}
	var shown []pve.GuestAddress
	if live.VNet == "" && v.Runtime == runners.LeaseIntent && v.Attachment.Lease == "" { // a new lease on the runner network
		if shown, e = l.site.ShownAddresses(ctx, p.ServiceID, pve.RunnerVNet); e != nil {
			return a, runners.Refused("the addresses in use on the runner network could not be read", e)
		}
	}
	e = l.db.WithTx(ctx, func(tc context.Context) error {
		if e := l.db.LockXact(tc, "runner-address:"+v.Cluster); e != nil {
			return e
		}
		var r runnerLeaseRow
		ok, e := store.GetForUpdate(tc, v.ID, &r)
		if e != nil {
			return e
		}
		if ok {
			a = r.Attachment
			if !r.owns(p, v) || !sameRunnerNetwork(a, live) || (v.Attachment.Lease != "" && v.Attachment != a) {
				return runners.Refused("the stored lease differs from this VM or the site network", nil)
			}
			return nil
		}
		if v.Runtime != runners.LeaseIntent || v.Attachment.Lease != "" {
			return runners.Refused("the stored lease is missing", nil)
		} // never reallocate a missing existing lease
		var rows []runnerLeaseRow
		if e = store.Find(tc, pgdoc.M{"Attachment.Cluster": v.Cluster}, &rows); e != nil {
			return e
		}
		used := map[string]bool{}
		macs := map[string]bool{}
		for _, r := range rows {
			at := r.Attachment
			if !at.Valid(at.Slot, v.Cluster, at.UUID) || at.VNet == "" && used[at.IP] || macs[at.MAC] {
				return runners.Refused("another stored lease is invalid or used twice", nil)
			}
			macs[at.MAC] = true
			if at.VNet == "" {
				used[at.IP] = true
			}
		}
		for _, g := range shown {
			if g.VMID != v.VMID {
				used[g.IP] = true
			}
		}
		if live.VNet == "" {
			if live.IP, e = runnerAddress(RunnerNetworkSettings{CIDR: live.CIDR, Gateway: live.Gateway}, used); e != nil {
				return runners.Refused("no free address in the runner network", nil)
			}
		}
		r = runnerLeaseOwner(p, v)
		a = live
		a.Slot, a.Cluster, a.UUID = r.Attachment.Slot, r.Attachment.Cluster, r.Attachment.UUID
		a.Lease = pgdoc.NewID()
		h := sha256.Sum256([]byte(v.Cluster + "/" + a.Lease))
		a.MAC = fmt.Sprintf("02:%02x:%02x:%02x:%02x:%02x", h[0], h[1], h[2], h[3], h[4])
		if !a.Valid(v.ID, v.Cluster, v.UUID) || macs[a.MAC] {
			return runners.Refused("the new lease is not valid", nil)
		}
		r.Attachment = a
		return store.Upsert(tc, v.ID, r)
	})
	if e != nil {
		return pve.RunnerAttachment{}, e
	}
	return a, nil
}

func (l *runnerLeases) Release(ctx context.Context, p runners.Pool, v runners.VM) error {
	if v.State != runners.Removing || v.Runtime == "" || v.ID == "" || v.Cluster == "" || v.UUID == "" || v.PoolID != p.ID {
		return runners.ErrBlocked
	}
	s := l.db.C("runner_address")
	if e := s.Ensure(ctx); e != nil {
		return e
	}
	ips := l.db.C("pvePublicIp")
	if e := ips.Ensure(ctx); e != nil {
		return e
	}
	return l.db.WithTx(ctx, func(tc context.Context) error {
		if e := l.db.LockXact(tc, "runner-address:"+v.Cluster); e != nil {
			return e
		}
		var r runnerLeaseRow
		ok, e := s.GetForUpdate(tc, v.ID, &r)
		if e != nil {
			return e
		}
		// Also without a lease row: a stop between the two writes of Resolve leaves an address that no lease names.
		if _, e = ips.DeleteMany(tc, pgdoc.M{"serviceId": p.ServiceID, "projectId": p.ProjectID, "serverId": runnerAddressOwner(v.ID), "nic": RunnerNIC}); e != nil || !ok {
			return e
		}
		if !r.owns(p, v) || v.Attachment.Lease != "" && r.Attachment != v.Attachment || v.Attachment.Lease == "" && v.Runtime != runners.LeaseIntent {
			return runners.ErrConflict
		}
		_, e = s.DeleteByID(tc, v.ID)
		return e
	})
}
