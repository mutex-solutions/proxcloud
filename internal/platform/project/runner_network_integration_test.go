//go:build integration

package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// runnerNetPVE is a cluster with one network of project p that has fixed addresses (fixed), one with DHCP (auto) and
// one of project q (foreign).
type runnerNetPVE struct {
	mu    sync.Mutex
	rules []map[string]any
	dhcp  bool // "fixed" became a DHCP network
	// guest is the address of VM 900, which nothing in the database knows, on the runners' own network.
	guest string
}

func (f *runnerNetPVE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	reply := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	subnet := func(cidr string, dhcp bool) {
		s := map[string]any{"cidr": cidr, "gateway": strings.Replace(cidr, ".0/29", ".1", 1), "snat": 1}
		if dhcp {
			s["dhcp-range"] = []map[string]string{{"start-address": "10.100.2.2", "end-address": "10.100.2.6"}}
		}
		reply([]any{s})
	}
	switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
	case p == "/cluster/firewall/rules" && r.Method == "POST":
		rule := map[string]any{"enable": 1}
		for _, k := range []string{"type", "action", "proto", "source", "dest", "dport", "comment"} {
			rule[k] = r.Form.Get(k)
		}
		f.rules = slices.Insert(f.rules, 0, rule)
		reply(nil)
	case p == "/cluster/firewall/rules":
		for i := range f.rules {
			f.rules[i]["pos"] = i
		}
		reply(append([]map[string]any{}, f.rules...)) // no rule is [], not null
	case p == "/cluster/firewall/options":
		reply(map[string]any{"enable": 1})
	case p == "/cluster/resources":
		reply([]any{map[string]any{"id": "qemu/900", "type": "qemu", "vmid": 900, "node": "pve1", "name": "left"}})
	case p == "/nodes/pve1/qemu/900/config":
		reply(map[string]any{"net0": "virtio=BC:24:11:00:00:09,bridge=" + pve.RunnerVNet, "ipconfig0": "ip=" + f.guest + "/24"})
	case p == "/cluster/status":
		reply([]any{map[string]any{"type": "node", "name": "pve1", "ip": "203.0.113.8", "online": 1}})
	case p == "/nodes/pve1/network":
		reply([]any{map[string]any{"iface": "vmbr0", "address": "203.0.113.8", "cidr": "203.0.113.8/24"}})
	case p == "/cluster/sdn/vnets":
		reply([]pve.SDNVnet{{Vnet: "fixed", Zone: "z1", Alias: pve.OwnershipAlias("p", "a")}, {Vnet: "auto", Zone: "z2", Alias: pve.OwnershipAlias("p", "b")}, {Vnet: "foreign", Zone: "z1", Alias: pve.OwnershipAlias("q", "c")}})
	case p == "/cluster/sdn/zones":
		z := pve.SDNZone{Zone: "z1", Type: "simple"}
		if f.dhcp {
			z.DHCP = "dnsmasq"
		}
		reply([]pve.SDNZone{z, {Zone: "z2", Type: "simple", DHCP: "dnsmasq"}})
	case p == "/cluster/sdn/vnets/fixed/subnets":
		subnet("10.100.1.0/29", f.dhcp)
	case p == "/cluster/sdn/vnets/auto/subnets":
		subnet("10.100.2.0/29", true)
	case p == "/cluster/sdn/vnets/foreign/subnets":
		subnet("10.100.3.0/29", false)
	default:
		w.WriteHeader(500)
		fmt.Fprintf(w, `{"errors":{"path":"no fake for %s %s"}}`, r.Method, p)
	}
}

// siteWithSettings answers the site part, whose checks need a whole qualified host.
type siteWithSettings struct{ *qualifiedRunnerSite }

func (s siteWithSettings) Settings(context.Context, runners.Pool, runners.VM) (RunnerNetworkSettings, error) {
	return s.proof.Sites[0].Network, nil
}

func TestRunnerProjectNetwork(t *testing.T) {
	ctx, now := t.Context(), time.Now().UTC()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p": 9, "q": 9})
	if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.network": pgdoc.M{"cidrPool": "10.100.0.0/16"}}, nil); err != nil {
		t.Fatal(err)
	}
	f := &runnerNetPVE{}
	ts := httptest.NewServer(f)
	defer ts.Close()
	h := serverJobHandler(ctx, t, db, jobs, ts.URL)
	h.SetSDNLock(lock.New(db))
	ps, _ := h.pveFor(nil)
	ps.ApplyGuardOff = true
	if err := ps.WriteProviderIsolation(ctx, "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	rows := map[string]*cloud.CloudResource{}
	for vnet, owner := range map[string]string{"fixed": "p", "auto": "p", "foreign": "q", "elsewhere": "p"} {
		service := "svc"
		if vnet == "elsewhere" {
			service = "other-provider"
		}
		row, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: service, ProjectID: owner, Type: cloud.TypeNetwork, ExternalID: vnet, Data: map[string]any{"network": map[string]any{"vnet": vnet}}})
		if err != nil {
			t.Fatal(err)
		}
		rows[vnet] = row
	}
	doc, _ := runnerEvidenceFixture(now)
	site := &doc.Sites[0]
	site.Service, site.AllowedOrganizations = "svc", []string{"acme"}
	gate := &qualifiedRunnerSite{h: h, proof: doc}
	h.runnerGate = gate
	qualify := func(modes ...string) {
		site.Nodes[0].NetworkGates = nil
		for _, m := range modes {
			site.Nodes[0].NetworkGates = append(site.Nodes[0].NetworkGates, runnerGateProof{ID: networkGate(m), Result: "pass", ReviewRef: "synthetic/fixture-1", MeasuredAt: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour)})
		}
	}
	status := func(err error) int {
		var he *httpx.HTTPError
		if errors.As(err, &he) {
			return he.Status
		}
		return 0
	}
	config := func(network string) runners.Config {
		c := runners.DefaultConfig()
		c.Name, c.Organization, c.ServiceID, c.FlavorID, c.Max, c.NetworkID = "build-"+network, "acme", "svc", "m", 4, network
		return c
	}

	// The choice is one of the project's own networks on this provider, by either ID, and nothing else.
	for ref, want := range map[string]string{"fixed": "fixed", rows["auto"].ID: "auto", "foreign": "", rows["foreign"].ID: "", "elsewhere": "", rows["elsewhere"].ID: "", "vmbr0": "", pve.RunnerVNet: ""} {
		got, err := h.runnerNetworkOf(ctx, "p", "svc", ref)
		if got != want || (want == "") != (status(err) == 400) {
			t.Errorf("%s: %q %v", ref, got, err)
		}
	}
	// The API refuses it before anything is reserved, and takes the isolated network without a word about it.
	h.SetPVEFlavors(pveflavor.New(db))
	if err := h.pveFlavors.Save(ctx, &pveflavor.Flavor{Slug: "m", VCPUs: 1, RAMMb: 1024, DiskGb: 10, Active: true}); err != nil {
		t.Fatal(err)
	}
	proj := &Project{ID: "p", Status: StatusEnabled, Services: []any{map[string]any{"serviceId": "svc"}}}
	for network, want := range map[string]int{"": 0, "fixed": 0, "foreign": 400, "elsewhere": 400, "vmbr0": 400} {
		body, _ := json.Marshal(config(network))
		_, err := h.runnerRequest(httptest.NewRecorder(), httptest.NewRequest("POST", "/", bytes.NewReader(body)), nil, proj, "preview")
		if status(err) != want || want == 0 && err != nil {
			t.Errorf("preview on %q: %v", network, err)
		}
	}
	// Each address mode needs its own S4; the isolated network's says nothing about them.
	for _, tc := range []struct {
		network string
		modes   []string
		want    string
	}{
		{"fixed", nil, ""}, {"auto", nil, ""}, {"fixed", []string{runners.NetworkDHCP}, ""}, {"auto", []string{runners.NetworkStatic}, ""},
		{"fixed", []string{runners.NetworkStatic}, runners.NetworkStatic}, {"auto", []string{runners.NetworkDHCP}, runners.NetworkDHCP}, {"foreign", []string{runners.NetworkStatic}, ""},
	} {
		qualify(tc.modes...)
		mode, err := h.chooseRunnerNetwork(ctx, "p", config(tc.network), runners.Pool{})
		if mode != tc.want || (tc.want == "") != (status(err) == 409) {
			t.Errorf("%s with %v: %q %v", tc.network, tc.modes, mode, err)
		}
	}
	saved := f.rules
	f.rules = nil
	if _, err := h.chooseRunnerNetwork(ctx, "p", config("fixed"), runners.Pool{}); status(err) != 409 {
		t.Errorf("network without isolation rules: %v", err)
	}
	f.rules = saved
	qualify(runners.NetworkStatic, runners.NetworkDHCP)
	// An edit or resume keeps the network only as it was chosen; another network may have another mode.
	for network, want := range map[string]int{"fixed": 0, "auto": 409, "other": 0} {
		old := runners.Pool{Config: config(network), NetworkMode: runners.NetworkStatic}
		c := old.Config
		if network == "other" {
			c = config("auto")
		}
		if _, err := h.chooseRunnerNetwork(ctx, "p", c, old); status(err) != want || want == 0 && err != nil {
			t.Errorf("edit on %q: %v", network, err)
		}
	}

	// A pool that is paused and never had a VM holds its network and its subnets until it is gone.
	store := runners.NewStore(db)
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	pool := func(id, network, mode string) runners.Pool {
		c := config(network)
		b := runners.Binding{ProjectID: "p", Organization: "acme", Group: c.Group, InstallationID: 1, GroupID: 2, AdminVerified: true, PrivateOnly: true, CheckedAt: time.Now().UTC()}
		p, err := runners.NewPool(id, "p", c, runners.Size{VCPUs: 1, RAMMiB: 1024, DiskGiB: 10}, b, 5, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		p.NetworkMode = mode
		if err := store.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fixed, auto := pool("pool-fixed", "fixed", runners.NetworkStatic), pool("pool-auto", "auto", runners.NetworkDHCP)
	isolated := pool("pool-default", "", "")
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	if h.pveDeleteNetwork(ctx, w, es, &Project{ID: "p"}, rows["fixed"]) || w.Code != 409 || !strings.Contains(w.Body.String(), "runner pool pool-fixed") {
		t.Fatal("deleted a held network", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.pveSubnetAction(t.Context(), w, httptest.NewRequest("POST", "/", nil), nil, &Project{ID: "p"}, es, rows["fixed"], "REMOVE_SUBNET", map[string]any{"cidr": "10.100.1.0/29"})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "runner pool pool-fixed") {
		t.Fatal("removed a held subnet", w.Code, w.Body.String())
	}
	if err := h.checkRunnerNetwork(ctx, "svc", "foreign"); err != nil {
		t.Fatal("unused network held", err)
	}

	// Slots and servers draw from one table. /29 without its gateway leaves five addresses.
	leases := NewRunnerSiteLeases(db, siteWithSettings{gate})
	slot := func(p runners.Pool, id string, vmid int) runners.VM {
		return runners.VM{ID: id, PoolID: p.ID, State: runners.Starting, Runtime: runners.LeaseIntent, VMID: vmid, UUID: "uuid-" + id, Cluster: "cluster", Placement: runners.Placement{ServiceID: "svc", Node: "pve1"}}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := map[string]string{}
	take := func(who, ip string, err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil || ip == "" || taken[ip] != "" {
			t.Errorf("%s got %q (held by %q): %v", who, ip, taken[ip], err)
		}
		taken[ip] = who
	}
	shared := externalservice.PVEPublicNetwork{ID: "fixed", CIDR: "10.100.1.0/29", Gateway: "10.100.1.1", Ranges: []string{"10.100.1.2-10.100.1.6"}}
	for i := range 2 {
		wg.Go(func() {
			id := strconv.Itoa(200 + i)
			a, err := h.publicIPs.Allocate(ctx, "svc", "p", id, privateNIC, shared)
			if err == nil {
				take(id, a.IP, nil)
			} else {
				take(id, "", err)
			}
		})
		wg.Go(func() {
			v := slot(fixed, fmt.Sprintf("slot%d", i), 300)
			a, err := leases.Resolve(ctx, fixed, v)
			take(v.ID, a.IP, err)
			if a.VNet != "fixed" || a.DHCP || !a.Valid(v.ID, v.Cluster, v.UUID) || a.Open != "10.100.1.0/29,10.100.2.0/29" {
				t.Errorf("attachment %+v", a)
			}
		})
	}
	wg.Wait()

	// A restart (a new allocator, nothing recorded on the slot yet) gives the same lease. So does a recorded one.
	leases = NewRunnerSiteLeases(db, siteWithSettings{gate})
	first := slot(fixed, "slot0", 300)
	a, err := leases.Resolve(ctx, fixed, first)
	if err != nil || taken[a.IP] != "slot0" {
		t.Fatal(a, err)
	}
	first.Attachment, first.Runtime = a, runners.BootIntent
	if again, err := leases.Resolve(ctx, fixed, first); err != nil || again != a {
		t.Fatal(again, err)
	}
	// Neither another clone in the slot nor a server's or project's release touches it: slot1 has the same VMID.
	other := first
	other.UUID = "another-clone"
	if _, err := leases.Resolve(ctx, fixed, other); err == nil {
		t.Fatal("a lease went to another clone")
	}
	if err := errors.Join(h.publicIPs.ReleaseServer(ctx, "svc", "300"), h.publicIPs.ReleaseServer(ctx, "svc", runnerAddressOwner("slot0")), h.publicIPs.ReleaseProject(ctx, "svc", "p")); err != nil {
		t.Fatal(err)
	}
	held := func() (owners []string) {
		rows, err := h.publicIPs.ForProject(ctx, "svc", "p")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			owners = append(owners, r.ServerID+"/"+r.NIC)
		}
		slices.Sort(owners)
		return owners
	}
	if got := held(); !slices.Equal(got, []string{"runner:slot0/runner", "runner:slot1/runner"}) {
		t.Fatal(got)
	}
	if n, err := h.publicIPs.CountForProject(ctx, "svc", "p"); err != nil || n != 0 {
		t.Fatal("a runner address counts as a floating address", n, err)
	}
	if m, err := MemberAddrs(h.publicIPs, "svc")(ctx, "p"); err != nil || len(m.VM) != 0 || len(m.Workers) != 0 {
		t.Fatal("a runner address counts as a server's", m, err)
	}
	if err := leases.Release(ctx, fixed, first); err == nil {
		t.Fatal("released before the clean-up")
	}
	first.State = runners.Removing
	if err := leases.Release(ctx, fixed, first); err != nil {
		t.Fatal(err)
	}
	if got := held(); !slices.Equal(got, []string{"runner:slot1/runner"}) {
		t.Fatal(got)
	}
	// A stop between the two writes leaves an address without a lease: the release still finds it.
	if _, err := db.C("runner_address").DeleteByID(ctx, "slot1"); err != nil {
		t.Fatal(err)
	}
	second := slot(fixed, "slot1", 300)
	second.State = runners.Removing
	if err := leases.Release(ctx, fixed, second); err != nil || len(held()) != 0 {
		t.Fatal(held(), err)
	}

	// With DHCP the lease names the network and no address, for two slots at once.
	for _, id := range []string{"dhcp0", "dhcp1"} {
		a, err := leases.Resolve(ctx, auto, slot(auto, id, 400))
		if err != nil || !a.DHCP || a.IP != "" || a.VNet != "auto" || a.Resolver != "10.100.2.1" || len(held()) != 0 {
			t.Fatal(a, held(), err)
		}
	}
	// A default pool keeps the site's own network.
	if a, err := leases.Resolve(ctx, runners.Pool{ID: "pool-default", ProjectID: "p", Config: config("")}, slot(runners.Pool{ID: "pool-default"}, "plain", 500)); err != nil || a.VNet != "" || a.Open != "" || a.CIDR != site.Network.CIDR || a.IP == "" {
		t.Fatal(a, err)
	} else {
		// It skips an address that a VM has and no lease names, as after a restore of an older database.
		free, _ := netip.ParseAddr(a.IP)
		f.guest = free.Next().String()
		b, err := leases.Resolve(ctx, runners.Pool{ID: "pool-default", ProjectID: "p", Config: config("")}, slot(runners.Pool{ID: "pool-default"}, "plain2", 501))
		if err != nil || b.IP != free.Next().Next().String() {
			t.Fatal(b, f.guest, err)
		}
	}

	// Work ends, and only that, while the network is not what the pool chose or its mode is not qualified.
	limited := func(p runners.Pool) runners.Admission {
		a := runners.Admission{Effective: 4, SiteLimit: 4, VMQualified: true, OpenUntil: now.Add(2 * time.Hour)}
		h.limitRunnerNetwork(ctx, "p", p.ID, p.Config, &a, false)
		return a
	}
	if a := limited(fixed); a.Effective != 4 || !a.OpenUntil.Equal(now.Add(time.Hour)) {
		t.Fatal(a)
	}
	f.dhcp = true
	if a := limited(fixed); a.Effective != 0 || !a.OpenUntil.IsZero() || !a.VMQualified {
		t.Fatal(a)
	}
	if _, err := leases.Resolve(ctx, fixed, slot(fixed, "late", 600)); err == nil {
		t.Fatal("lease on a network that changed its address mode")
	}
	f.dhcp = false
	qualify(runners.NetworkStatic)
	if a := limited(auto); a.Effective != 0 {
		t.Fatal(a)
	}
	if a := limited(fixed); a.Effective != 4 {
		t.Fatal("one mode closed the other", a)
	}

	// Two isolated leases and the address shown by the guest leave two of the five usable hosts.
	site.Cluster, site.Network.CIDR = "cluster", "10.50.1.0/29"
	h.publicIPs.shown = h.shownAddresses
	if a := limited(isolated); a.Shortage != runners.ShortAddress || a.Effective != 2 {
		t.Fatal("isolated address limit", a)
	}

	// Four server addresses leave one slot, even before its clone has a lease.
	for i := range 4 {
		if _, err := h.publicIPs.Allocate(ctx, "svc", "p", strconv.Itoa(700+i), privateNIC, shared); err != nil {
			t.Fatal(err)
		}
	}
	fixed.State, fixed.ScaleSetID, fixed.Assigned = runners.Active, 1, 1 // one assigned plus one idle
	room := limited(fixed)
	if room.Shortage != runners.ShortAddress || fixed.Want(room.Effective) != 1 {
		t.Fatal(room)
	}
	var cloning runners.Admission
	h.limitRunnerNetwork(ctx, "p", fixed.ID, fixed.Config, &cloning, false)
	if cloning.Shortage != runners.ShortAddress || cloning.Effective != 0 {
		t.Fatal("address pressure while at the clone limit", cloning)
	}
	v := slot(fixed, "last", 800)
	if _, err := fixed.Reserve(v.ID, 0, room.Effective, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := fixed.Reserve("waiting", 1, room.Effective, time.Now()); !errors.Is(err, runners.ErrBlocked) {
		t.Fatal("reserved a second slot without an address", err)
	}
	v.Attachment, err = leases.Resolve(ctx, fixed, v)
	if err != nil || v.Attachment.IP == "" {
		t.Fatal(err)
	}
	if err := db.C("runner_vm").Upsert(ctx, v.ID, v); err != nil {
		t.Fatal(err)
	}
	if a := limited(fixed); a.Shortage != runners.ShortAddress || a.Effective != 1 {
		t.Fatal("the last address belongs to this pool", a)
	}
	if err := h.publicIPs.ReleaseServer(ctx, "svc", "700"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixed.Reserve("waiting", 1, limited(fixed).Effective, time.Now()); err != nil {
		t.Fatal("second slot after release", err)
	}
	v.State = runners.Removing
	if err := leases.Release(ctx, fixed, v); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("runner_vm").DeleteByID(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "p", "pool-fixed"); err != nil {
		t.Fatal(err)
	}
	if err := h.checkRunnerNetwork(ctx, "svc", "fixed"); err != nil {
		t.Fatal("still held after the last pool", err)
	}
}
