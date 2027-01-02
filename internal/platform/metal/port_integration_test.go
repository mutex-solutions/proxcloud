package metal_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// fakePVE is one cluster of one node with one template (901). Its other VMs are port VMs: 210, and 211 and 212.
type fakePVE struct {
	mu sync.Mutex
	fakeVM
	more                           [2]fakeVM
	cluster                        []pve.FirewallRule
	group                          string // owner comment of the default group
	version                        string // of pve-manager
	down, noStorage                bool
	bootedAt                       time.Time
	starts, opens, deletes, clones int
}

type fakeVM struct {
	cfg, opts    map[string]any // nil cfg = no such VM
	status, name string
	rules        []pve.FirewallRule
	sets         map[string][]map[string]any
	ruled        bool // the guest got its rules since it started
}

func (f *fakePVE) vm(id int) *fakeVM {
	switch id {
	case 210:
		return &f.fakeVM
	case 211, 212:
		return &f.more[id-211]
	}
	return &fakeVM{}
}

// restart is a power cut of the node: every port VM is stopped at once, and none starts by itself.
func (f *fakePVE) restart() {
	f.do(func() {
		f.bootedAt = time.Now().Add(-time.Minute) // the node is back and already reports positive uptime
		for id := 210; id <= 212; id++ {
			f.vm(id).status, f.vm(id).ruled = "stopped", false
		}
	})
}

var fakeTemplate = map[string]any{"tags": "pc-public;pc-img-debian-13", "template": 1, "scsihw": "virtio-scsi-single", "scsi0": "disks:base-901-disk-0,size=5G", "boot": "order=scsi0"}

func (f *fakePVE) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	if f.down {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	r.ParseForm()
	rule := func() pve.FirewallRule {
		on, _ := strconv.Atoi(r.Form.Get("enable"))
		return pve.FirewallRule{Type: r.Form.Get("type"), Action: r.Form.Get("action"), Proto: r.Form.Get("proto"), Source: r.Form.Get("source"), Dest: r.Form.Get("dest"), DPort: r.Form.Get("dport"), Enable: on, Comment: r.Form.Get("comment")}
	}
	listed := func(in []pve.FirewallRule) []pve.FirewallRule {
		out := append([]pve.FirewallRule{}, in...) // no rule is an empty list, never null, as with Proxmox
		for i := range out {
			out[i].Pos = i
		}
		return out
	}
	path := strings.TrimPrefix(r.URL.Path, "/api2/json")
	id, vm := 210, "/nodes/node/qemu/210/"
	if rest, ok := strings.CutPrefix(path, "/nodes/node/qemu/21"); ok && rest != "" {
		id = 210 + int(rest[0]-'0')
		vm = fmt.Sprintf("/nodes/node/qemu/%d/", id)
	}
	v := f.vm(id)
	if strings.HasPrefix(path+"/", vm) && v.cfg == nil {
		w.WriteHeader(http.StatusInternalServerError) // as Proxmox: the configuration file does not exist
		return
	}
	switch key := r.Method + " " + strings.Replace(path+"/", vm, "VM ", 1); strings.TrimSuffix(key, "/") {
	case "GET /nodes":
		reply([]map[string]any{{"node": "node", "status": "online"}})
	case "GET /cluster/status":
		reply([]map[string]any{{"type": "node", "name": "node", "ip": "192.0.2.11"}})
	case "GET /nodes/node/status":
		reply(map[string]any{"uptime": time.Now().Unix() - f.bootedAt.Unix()})
	case "GET /nodes/node/time":
		reply(map[string]any{"time": time.Now().Unix()})
	case "GET /nodes/node/network":
		reply([]map[string]any{{"iface": "vmbr0", "address": "192.0.2.11", "cidr": "192.0.2.11/24", "gateway": "192.0.2.1"}, {"iface": "vmbr9"}})
	case "GET /nodes/node/certificates/info":
		reply([]map[string]any{{"filename": "pve-root-ca.pem", "fingerprint": strings.Repeat("a", 64)}})
	case "GET /nodes/node/apt/versions":
		reply([]map[string]any{{"Package": "pve-manager", "CurrentState": "Installed", "OldVersion": "9.3.1" + f.version}})
	case "GET /nodes/node/firewall/options":
		reply(map[string]any{"nftables": 1})
	case "GET /nodes/node/storage/disks/content":
		reply([]any{})
	case "GET /cluster/sdn/vnets":
		reply([]map[string]any{{"vnet": "v1", "zone": pve.ZoneIDFor("p"), "alias": pve.OwnershipAlias("p", "private")}})
	case "GET /cluster/sdn/zones":
		reply([]map[string]any{{"zone": pve.ZoneIDFor("p"), "type": "evpn", "mtu": 1450}})
	case "GET /cluster/sdn/vnets/v1/subnets":
		reply([]map[string]any{{"cidr": "10.2.3.0/24", "gateway": "10.2.3.1"}})
	case "GET /cluster/firewall/options":
		reply(map[string]any{"enable": 1})
	case "GET /cluster/firewall/rules":
		reply(listed(f.cluster))
	case "POST /cluster/firewall/rules":
		f.cluster = append([]pve.FirewallRule{rule()}, f.cluster...)
		reply(nil)
	case "GET /cluster/firewall/groups":
		reply([]map[string]any{{"group": "g1234567", "comment": f.group}})
	case "GET /cluster/firewall/groups/g1234567", "GET /cluster/firewall/ipset", "GET /cluster/ha/resources", "GET /nodes/node/qemu/901/firewall/rules":
		reply([]any{})
	case "GET /cluster/resources":
		rows := []map[string]any{{"type": "qemu", "vmid": 901, "node": "node", "name": "template", "pool": pve.TemplatePool, "status": "stopped", "template": 1, "tags": fakeTemplate["tags"]}}
		if r.Form.Get("type") == "node" {
			rows = []map[string]any{{"type": "node", "node": "node", "status": "online"}}
		} else {
			for id := 210; id <= 212; id++ {
				if v := f.vm(id); v.cfg != nil {
					rows = append(rows, map[string]any{"type": "qemu", "vmid": id, "node": "node", "name": v.name, "pool": pve.MetalPortPool, "status": v.status, "tags": v.cfg["tags"]})
				}
			}
		}
		reply(rows)
	case "GET /cluster/nextid":
		for id = 210; f.vm(id).cfg != nil; id++ {
		}
		reply(strconv.Itoa(id))
	case "POST /pools":
		reply(nil)
	case "GET /pools/" + pve.MetalPortPool:
		members := []map[string]any{}
		for id := 210; id <= 212; id++ {
			if f.vm(id).cfg != nil {
				members = append(members, map[string]any{"node": "node", "vmid": id, "type": "qemu"})
			}
		}
		reply(map[string]any{"poolid": pve.MetalPortPool, "members": members})
	case "GET /nodes/node/qemu/901/config":
		reply(fakeTemplate)
	case "POST /nodes/node/qemu/901/clone":
		f.clones++
		id, _ = strconv.Atoi(r.Form.Get("newid"))
		v = f.vm(id)
		*v = fakeVM{name: r.Form.Get("name"), status: "stopped", opts: map[string]any{}, sets: map[string][]map[string]any{}}
		v.cfg = map[string]any{"name": v.name, "digest": "digest", "scsihw": "virtio-scsi-single", "boot": "order=scsi0", "scsi0": fmt.Sprintf("disks:vm-%d-disk-0,size=5G", id),
			"ide2": fmt.Sprintf("disks:vm-%d-cloudinit,media=cdrom", id), "smbios1": fmt.Sprintf("uuid=21259988-4acf-4321-84c3-d364c4ef8%03d", id)}
		reply("UPID:node:1:1:1:qmclone:901:x:")
	case "GET VM status/current":
		reply(map[string]any{"status": v.status, "tags": v.cfg["tags"]})
	case "GET VM config":
		reply(v.cfg)
	case "POST VM config":
		if n := r.Form.Get("net0"); n != "" && !strings.Contains(n, "link_down=1") {
			f.opens++
		}
		for k := range r.Form {
			if k != "digest" {
				v.cfg[k] = r.Form.Get(k)
			}
		}
		reply("UPID:node:1:1:1:qmconfig:210:x:")
	case "POST VM status/start":
		if f.noStorage {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		f.starts++
		v.status = "running"
		reply("UPID:node:1:1:1:qmstart:210:x:")
	case "POST VM status/stop":
		v.status, v.ruled = "stopped", false
		reply("UPID:node:1:1:1:qmstop:210:x:")
	case "POST VM agent/ping":
		reply(nil)
	case "POST VM agent/file-write":
		v.ruled = true
		reply(nil)
	case "POST VM agent/exec":
		reply(map[string]any{"pid": 1})
	case "GET VM agent/exec-status":
		reply(map[string]any{"exited": 1, "exitcode": map[bool]int{false: 4}[v.ruled], "out-data": "1 1"})
	case "GET VM snapshot":
		reply([]map[string]any{{"name": "current"}})
	case "GET VM firewall/options":
		reply(v.opts)
	case "PUT VM firewall/options":
		for k := range r.Form {
			v.opts[k] = r.Form.Get(k)
		}
		reply(nil)
	case "GET VM firewall/rules":
		reply(listed(v.rules))
	case "POST VM firewall/rules":
		v.rules = append([]pve.FirewallRule{rule()}, v.rules...)
		reply(nil)
	case "GET VM firewall/ipset":
		out := []map[string]any{}
		for name := range v.sets {
			out = append(out, map[string]any{"name": name})
		}
		reply(out)
	case "POST VM firewall/ipset":
		v.sets[r.Form.Get("name")] = []map[string]any{}
		reply(nil)
	case "GET VM firewall/ipset/ipfilter-net0":
		reply(v.sets["ipfilter-net0"])
	case "POST VM firewall/ipset/ipfilter-net0":
		v.sets["ipfilter-net0"] = append(v.sets["ipfilter-net0"], map[string]any{"cidr": strings.TrimSuffix(r.Form.Get("cidr"), "/32")})
		reply(nil)
	case "DELETE VM firewall/ipset/ipfilter-net0":
		delete(v.sets, "ipfilter-net0")
		reply(nil)
	case "DELETE VM ":
		v.cfg = nil
		f.deletes++
		reply("UPID:node:1:1:1:qmdestroy:210:x:")
	default:
		if strings.HasPrefix(key, "GET /nodes/node/tasks/") {
			reply(map[string]any{"status": "stopped", "exitstatus": "OK"})
			return
		}
		if pos, ok := strings.CutPrefix(key, "DELETE VM firewall/rules/"); ok {
			i, _ := strconv.Atoi(strings.TrimSuffix(pos, "/"))
			v.rules = slices.Delete(v.rules, i, i+1)
			reply(nil)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"errors":{"path":"no fake for %s"}}`, key)
	}
}

func TestFakePVENodeUptime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := fakePVE{bootedAt: time.Now().Add(-time.Hour)}
		check := func(want int64) {
			t.Helper()
			w := httptest.NewRecorder()
			f.serve(w, httptest.NewRequest(http.MethodGet, "/api2/json/nodes/node/status", nil))
			var reply struct{ Data struct{ Uptime int64 } }
			if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.Data.Uptime != want {
				t.Fatalf("uptime: got %s, want %d (%v)", w.Body.String(), want, err)
			}
		}
		check(3600)
		time.Sleep(11 * time.Second) // longer than the production boot-time tolerance
		check(3611)
		f.restart()
		check(60)
		time.Sleep(11 * time.Second)
		check(71)
	})
}

// do changes the cluster by hand, as an operator in Proxmox does.
func (f *fakePVE) do(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakePVE) closed() bool { return f.closedVM(210) }

func (f *fakePVE) closedVM(id int) (closed bool) {
	f.do(func() {
		v := f.vm(id)
		closed = v.cfg == nil || strings.Contains(fmt.Sprint(v.cfg["net0"]), "link_down=1") && strings.Contains(fmt.Sprint(v.cfg["net1"]), "link_down=1")
	})
	return closed
}

type portFixture struct {
	t   *testing.T
	ctx context.Context
	db  *pgdoc.DB
	s   *metal.Store
	h   *project.Handler
	pve *fakePVE
	m   metal.Machine
	l   metal.Lease
	ref int
}

// newPortFixture has a lease with an address, on a qualified node, whose offline handover is verified.
func newPortFixture(t *testing.T) *portFixture {
	t.Helper()
	ctx, db, s, _, _ := metalFixture(t)
	f := &portFixture{t: t, ctx: ctx, db: db, s: s, pve: &fakePVE{
		group: pve.OwnershipAlias("p", pve.DefaultSecurityGroupName), bootedAt: time.Now().Add(-time.Hour),
	}}
	srv := httptest.NewServer(http.HandlerFunc(f.pve.serve))
	t.Cleanup(srv.Close)
	for col, row := range map[string]pgdoc.M{
		"project": {"_id": "p", "status": project.StatusEnabled, "services": []any{pgdoc.M{"serviceId": "pve-1"}}},
		"externalService": {"_id": "pve-1", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "proxmox", "apiUrl": srv.URL,
			"tokenId": "fake", "region": "site", "network": pgdoc.M{"isolation": pve.IsolationEVPN, "cidrPool": "10.2.0.0/16"}}, "secret": pgdoc.M{"tokenSecret": "fixture"}},
		"cloudResource": {"_id": "r1", "projectId": "p", "serviceId": "pve-1", "externalId": "v1", "region": "site", "type": cloud.TypeNetwork},
	} {
		if err := db.C(col).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C(col).InsertOne(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	esSvc := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New(""))
	users, orgs, bills := user.NewRepo(db), org.NewRepo(db), billing.NewRepo(db)
	f.h = project.NewHandler(project.NewService(project.NewRepo(db), orgs, bills, users, nil), project.NewPolicy(org.NewPolicy(orgs)), org.NewService(orgs, bills, nil), users,
		audit.NewService(audit.NewRepo(db), slog.New(slog.DiscardHandler)), bills, cloud.NewRepo(db), esSvc, pricing.NewRepo(db), nil, "site")
	f.h.SetPublicIPs(project.NewPublicIPRepo(db))
	f.h.SetMetalNetwork(s)
	f.h.SetSDNLock(lock.New(db))
	f.h.SetIdempotency(db.C("cloudIdempotency"), "a-fixture-key")
	provider := func(es *externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
	}
	f.h.SetProxmox(provider)
	f.h.SetMetalSite(metal.Wiring{Site: "site", ServiceID: "pve-1", Bridge: "vmbr9", MTU: 1430, PortTemplate: "debian-13", PortStorage: "disks"})
	es, err := esSvc.Get(ctx, "pve-1")
	if err != nil {
		t.Fatal(err)
	}
	ps, err := provider(es)
	if err != nil {
		t.Fatal(err)
	}
	if err := ps.ReconcileIsolation(ctx, "p", "10.2.0.0/16", nil, nil, es.PVESandboxEndpoints()...); err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.QualifyMetalNode(ctx, metal.QualificationRequest{Node: "node", EvidenceRef: "OPS-0"}, "operator"); err != nil {
		t.Fatal(err)
	}
	f.m = metalEnroll(t, ctx, s, 1)
	if f.l, _, err = s.Reserve(ctx, metal.Reservation{ProjectID: "p", MachineID: f.m.ID, RequestID: "req", ApprovalRef: "OK"}, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.h.BindMetalNetwork(ctx, f.l.ID, metal.NetworkRequest{ProjectID: "p", Generation: f.l.Generation, Revision: 1, ServiceID: "pve-1", VNet: "v1", CIDR: "10.2.3.0/24", IP: "10.2.3.50"}, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := f.advance(metal.VerifyHandover); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *portFixture) request(action string) metal.PortRequest {
	f.ref++
	return metal.PortRequest{ProjectID: "p", Generation: f.l.Generation, Revision: f.lease().Revision, Action: action, EvidenceRef: fmt.Sprintf("OPS-%d", f.ref)}
}

func (f *portFixture) change(action string) error {
	_, applied, err := f.h.ChangeMetalPort(f.ctx, f.l.ID, f.request(action), "operator")
	if err == nil && !applied {
		return errors.New("not applied")
	}
	return err
}

func (f *portFixture) advance(action metal.Action) error {
	in := metal.Transition{ProjectID: "p", Generation: f.l.Generation, Revision: f.lease().Revision, Action: action, EvidenceRef: fmt.Sprintf("%s-%s-%d", action, f.l.ID, f.lease().Revision)}
	if action == metal.VerifyHandover || action == metal.Retire {
		in.Observation = &metal.Observation{Identity: f.m.Identity, PoweredOff: true, ForwardingClosed: true, PreviousPathGone: true}
	}
	if action == metal.Retire {
		in.Observation.SanitizationRefs = map[string]string{f.m.Identity.DiskSerials[0]: "SAN-1", f.m.Identity.DiskSerials[1]: "SAN-2"}
	}
	_, _, err := f.h.MetalStep(f.ctx, f.l.ID, func() (metal.Receipt, bool, error) { return f.s.Advance(f.ctx, f.l.ID, in, "operator") })
	return err
}

func (f *portFixture) lease() metal.Lease {
	f.t.Helper()
	l, err := f.s.Lease(f.ctx, f.l.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	return l
}

func (f *portFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

// pass runs one pass and checks what it left behind, in the ledger and in Proxmox.
func (f *portFixture) pass(wanted, seen string, verified bool, state metal.State) metal.Port {
	f.t.Helper()
	if err := f.h.ReconcileMetalPort(f.ctx, f.l.ID); err != nil {
		f.t.Fatal(err)
	}
	p, err := f.s.Port(f.ctx, f.l.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	if p.Wanted != wanted || p.Seen != seen || p.Verified != verified || f.lease().State != state {
		f.t.Fatalf("want %s/%s verified=%v %s, got %+v %s", wanted, seen, verified, state, p, f.lease().State)
	}
	if verified && f.pve.closedVM(p.VMID) != (seen != metal.PortCustomer) {
		f.t.Fatalf("the ledger says %s, Proxmox has %v", seen, f.pve.cfg)
	}
	return p
}

func (f *portFixture) attach() {
	f.t.Helper()
	if err := f.change("attach"); err != nil {
		f.t.Fatal(err)
	}
	f.pass("customer", "customer", true, metal.HandoverVerified)
}

func (f *portFixture) project(status string) {
	f.t.Helper()
	if _, err := f.db.C("project").SetByID(f.ctx, "p", pgdoc.M{"status": status}, nil); err != nil {
		f.t.Fatal(err)
	}
}

func (f *portFixture) addresses() (n int) {
	f.t.Helper()
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT count(*) FROM "pvePublicIp"`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func TestMetalPortAttachOnceAndLifecycle(t *testing.T) {
	f := newPortFixture(t)
	in := f.request("attach")
	var wg sync.WaitGroup
	var mu sync.Mutex
	applied := 0
	for range 100 {
		wg.Go(func() {
			_, ok, err := f.h.ChangeMetalPort(f.ctx, f.l.ID, in, "operator")
			if err == nil {
				err = f.h.ReconcileMetalPort(f.ctx, f.l.ID)
			}
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				applied++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	p := f.pass("customer", "customer", true, metal.HandoverVerified)
	if applied != 1 || f.pve.opens != 1 || f.pve.starts != 1 || p.VMID != 210 || p.Node != "node" || p.LastTask == "" {
		t.Fatalf("applied %d, opened %d, started %d: %+v", applied, f.pve.opens, f.pve.starts, p)
	}

	// No answer from Proxmox proves nothing: alarm, but hold everything and send no change.
	f.pve.do(func() { f.pve.down = true })
	if p := f.pass("customer", "customer", false, metal.HandoverVerified); p.CheckError == "" {
		t.Fatal("no alarm")
	}
	f.pve.do(func() { f.pve.down = false })
	if f.pve.closed() {
		t.Fatal("changed without an answer")
	}
	f.pass("customer", "customer", true, metal.HandoverVerified)

	// A disabled project closes the port. It opens again after new checks, and the machine is not lost.
	f.project(project.StatusDisabled)
	if p := f.pass("customer", "closed", true, metal.HandoverVerified); p.Fault == "" {
		t.Fatal("no reason for the closed port")
	}
	f.project(project.StatusEnabled)
	if p := f.pass("customer", "customer", true, metal.HandoverVerified); p.Fault != "" || f.pve.opens != 2 {
		t.Fatalf("resumed: %+v", p)
	}

	if err := f.change("detach"); err != nil {
		t.Fatal(err)
	}
	if p, err := f.s.Port(f.ctx, f.l.ID); err != nil || p.Verified {
		t.Fatalf("a wish counted as a proof: %+v %v", p, err)
	}
	f.pass("closed", "closed", true, metal.HandoverVerified)
	f.attach()

	// The return wants the port closed in its own commit. Until that is read back, nothing is retired or deleted.
	if err := f.advance(metal.BeginReturn); err != nil {
		t.Fatal(err)
	}
	if err := f.advance(metal.Retire); !errors.Is(err, metal.ErrConflict) || f.pve.deletes != 0 || f.addresses() != 1 {
		t.Fatalf("retired with an open port: %v", err)
	}
	f.pve.do(func() { f.pve.down = true })
	f.pass("closed", "customer", false, metal.Returning)
	if err := f.advance(metal.Retire); !errors.Is(err, metal.ErrConflict) || f.addresses() != 1 {
		t.Fatalf("retired without a readback: %v", err)
	}
	f.pve.do(func() { f.pve.down = false })
	f.pass("closed", "closed", true, metal.Returning)
	if err := f.advance(metal.Retire); err != nil {
		t.Fatal(err)
	}
	if f.pve.deletes != 1 || f.pve.cfg != nil || f.addresses() != 0 || f.lease().State != metal.Retired {
		t.Fatalf("retired: deletes %d, addresses %d, %s", f.pve.deletes, f.addresses(), f.lease().State)
	}
	if ids, err := f.s.PortLeases(f.ctx); err != nil || len(ids) != 0 {
		t.Fatalf("port left: %v %v", ids, err)
	}
	if err := f.h.ReconcileMetalPort(f.ctx, f.l.ID); err != nil {
		t.Fatal(err)
	}
}

func TestMetalPortDriftClosesAndQuarantines(t *testing.T) {
	for name, drift := range map[string]func(*fakePVE){
		"net0":  func(p *fakePVE) { p.cfg["net0"] = strings.Replace(p.cfg["net0"].(string), "bridge=v1", "bridge=v2", 1) },
		"group": func(p *fakePVE) { p.group = pve.OwnershipAlias("other", pve.DefaultSecurityGroupName) },
		"gone":  func(p *fakePVE) { p.cfg = nil },
		"stop":  func(p *fakePVE) { p.status = "stopped" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPortFixture(t)
			f.attach()
			f.pve.do(func() { drift(f.pve) })
			p := f.pass("closed", "closed", true, metal.Quarantined)
			rr, err := f.s.Receipts(f.ctx, f.l.ID, 0, 10)
			if err != nil || p.Fault == "" || rr[len(rr)-1].Action != metal.PortFault || rr[len(rr)-1].Revision != f.lease().Revision {
				t.Fatalf("%+v, receipts %+v %v", p, rr, err)
			}
			if again := f.pass("closed", "closed", true, metal.Quarantined); again.Fault != p.Fault || again.Revision != p.Revision {
				t.Fatalf("a second pass changed the record: %+v", again)
			}
			if err := f.change("attach"); !errors.Is(err, metal.ErrConflict) || f.pve.opens != 1 {
				t.Fatalf("attached a quarantined machine: %v", err)
			}
			for _, step := range []metal.Action{metal.BeginReturn, metal.Retire} { // the way out needs no repair in Proxmox
				if err := f.advance(step); err != nil {
					t.Fatalf("%s: %v", step, err)
				}
			}
			if f.pve.cfg != nil || f.addresses() != 0 {
				t.Fatal("the retirement left the port VM or its address")
			}
		})
	}
	// A closed port that somebody opens by hand is drift too.
	f := newPortFixture(t)
	f.attach()
	if err := f.change("detach"); err != nil {
		t.Fatal(err)
	}
	f.pass("closed", "closed", true, metal.HandoverVerified)
	f.pve.do(func() {
		f.pve.cfg["net0"] = strings.Replace(f.pve.cfg["net0"].(string), ",link_down=1", "", 1)
	})
	f.pass("closed", "closed", true, metal.Quarantined)
}

// An attach that a check refuses never opens, says why, and works once the cause is gone.
func TestMetalPortRefusedAttach(t *testing.T) {
	f := newPortFixture(t)
	f.exec(`DELETE FROM metal_qualifications`)
	if err := f.change("attach"); !errors.Is(err, metal.ErrConflict) || !strings.Contains(err.Error(), "not qualified") {
		t.Fatalf("attached on a node that is not qualified: %v", err)
	}
	if _, err := f.h.QualifyMetalNode(f.ctx, metal.QualificationRequest{Node: "node", EvidenceRef: "OPS-Q"}, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := f.change("attach"); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE metal_qualifications SET record=record||'{"ended":"fixture"}'`) // between the request and the pass
	if p := f.pass("customer", "closed", false, metal.HandoverVerified); !strings.Contains(p.CheckError, "fixture") || f.pve.cfg != nil {
		t.Fatalf("no reason, or a VM: %+v", p)
	}
	if _, err := f.h.QualifyMetalNode(f.ctx, metal.QualificationRequest{Node: "node", EvidenceRef: "OPS-R"}, "operator"); err != nil {
		t.Fatal(err)
	}
	f.pass("customer", "closed", false, metal.HandoverVerified) // not again on every pass
	f.attach()
}

func TestMetalPortOfDeliveredMachine(t *testing.T) {
	f := newPortFixture(t)
	f.attach()
	deliver := func(phase string) {
		l := f.lease()
		f.exec(`INSERT INTO metal_receipts (lease_id,revision,state,action,evidence_ref,delivery,recorded_at,recorded_by) VALUES ($1,$2,$3,'delivery_step',$4,$5,now(),'operator')`,
			l.ID, l.Revision+1, l.State, "delivery-"+phase, metal.DeliveryEvidence{Site: "site", Phase: metal.DeliveryPhase(phase), Outcome: "verified"})
		f.exec(`UPDATE metal_leases SET revision=revision+1 WHERE id=$1`, l.ID)
		f.exec(`INSERT INTO metal_deliveries (lease_id,site,node_uuid,instance_uuid,phase) VALUES ($1,'site','n','i',$2) ON CONFLICT (lease_id) DO UPDATE SET phase=$2`, l.ID, phase)
	}
	deliver("awaiting_boot_proof")
	f.attach() // the operator opens it for the boot proof
	deliver("delivered")
	f.pass("customer", "customer", true, metal.HandoverVerified)

	// A planned worker must stay cancellable after the machine was isolated.
	l := f.lease()
	plan := metal.WorkerIntentRequest{WorkerCheck: metal.WorkerCheck{ProjectID: "p", ClusterRowID: "row", Generation: l.Generation, Revision: l.Revision}, ApplicationUID: "app", RequestID: "plan"}
	f.exec(`INSERT INTO metal_worker_intents(id,lease_id,generation,project_id,service_id,cluster_id,app_uid,receipt) VALUES('plan',$1,$2,'p','k8s','c','app',$3)`,
		l.ID, l.Generation, metal.WorkerIntent{WorkerIntentRequest: plan, LeaseID: l.ID, MachineID: f.m.ID})
	f.exec(`INSERT INTO metal_receipts(lease_id,revision,state,action,evidence_ref,recorded_at,recorded_by) VALUES($1,$2,$3,'worker_intent','worker_intent/plan',now(),'operator')`, l.ID, l.Revision+1, l.State)
	f.exec(`UPDATE metal_leases SET revision=revision+1 WHERE id=$1`, l.ID)
	if err := f.change("attach"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("attached a delivered machine: %v", err)
	}
	if err := f.change("detach"); err != nil {
		t.Fatal(err)
	}
	f.pass("closed", "closed", true, metal.HandoverVerified)
	if _, ok, err := f.s.CancelWorkerIntent(f.ctx, l.ID, metal.CancelWorkerIntent{WorkerIntentRequest: plan, NeverJoinedRef: "N-1", NoAccessRef: "N-2"}, "operator"); err != nil || !ok {
		t.Fatalf("cancel after a detach: %v %v", ok, err)
	}

	f.pve.do(func() { f.pve.cfg["net0"] = strings.Replace(f.pve.cfg["net0"].(string), ",link_down=1", "", 1) })
	f.pass("closed", "closed", true, metal.Quarantined)
	var phase string
	if err := f.db.Pool.QueryRow(f.ctx, `SELECT phase FROM metal_deliveries`).Scan(&phase); err != nil || phase != "quarantined" {
		t.Fatalf("delivery phase %q %v", phase, err)
	}
	rr, err := f.s.Receipts(f.ctx, l.ID, f.lease().Revision, 1)
	if err != nil || rr[0].Action != metal.PortFault || rr[0].Delivery == nil || rr[0].Delivery.Phase != metal.DeliveryHeld {
		t.Fatalf("receipt %+v %v", rr, err)
	}
}

// The port of a rental passes the checks of an attach, only while the rental waits for its first boot, and asks for the
// power last.
func TestMetalRentalPort(t *testing.T) {
	f := newPortFixture(t)
	f.exec(`UPDATE metal_leases SET assignment_mode='rental',rental_order='{}' WHERE id=$1`, f.l.ID)
	b, err := f.s.Network(f.ctx, f.l.ID)
	if err != nil {
		t.Fatal(err)
	}
	power := errors.New("asked for the power")
	port := func() metal.CustomerPort {
		t.Helper()
		p, err := f.h.MetalRentalPort(f.ctx, b, func(context.Context) error { return power })
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	refused := func(want string) {
		t.Helper()
		if err := port().EnsurePort(f.ctx); err == nil || !strings.Contains(err.Error(), want) || f.pve.cfg != nil {
			t.Fatalf("rental port: %v, want %q", err, want)
		}
	}
	refused("not waiting for its first boot")
	f.exec(`INSERT INTO metal_deliveries (lease_id,site,node_uuid,instance_uuid,phase) VALUES ($1,'site','n','i','awaiting_boot_proof')`, f.l.ID)
	refused("asked for the power")
	f.project(project.StatusDisabled)
	refused("not waiting for its first boot")
	f.project(project.StatusEnabled)
	var rules []pve.FirewallRule
	f.pve.do(func() { rules, f.pve.cluster = f.pve.cluster, nil })
	refused("isolation rules")
	f.pve.do(func() { f.pve.cluster = rules })
	f.exec(`UPDATE metal_qualifications SET record=record||'{"ended":"fixture"}'`)
	refused("fixture")
	if _, err := f.h.QualifyMetalNode(f.ctx, metal.QualificationRequest{Node: "node", EvidenceRef: "OPS-Q"}, "operator"); err != nil {
		t.Fatal(err)
	}
	power = nil
	p := port()
	if err := errors.Join(p.SetStage(f.ctx, pve.PortClosed), p.EnsurePort(f.ctx), p.SetStage(f.ctx, pve.PortCustomer)); err != nil || f.pve.closed() {
		t.Fatalf("not open: %v %v", err, f.pve.cfg)
	}
	if ids, err := f.s.PortLeases(f.ctx); err != nil || len(ids) != 0 {
		t.Fatalf("the port controller works on a rental: %v %v", ids, err)
	}
	p = port() // as recorded
	if err := errors.Join(p.SetStage(f.ctx, pve.PortClosed), p.Delete(f.ctx)); err != nil || f.pve.cfg != nil {
		t.Fatalf("not deleted: %v", err)
	}
}

// The port of a lease and the port of a maintenance use the same wire of a machine, so only one of the two may exist.
func TestMetalWireHasOneOwner(t *testing.T) {
	f := newPortFixture(t)
	if err := durablejobs.New(f.db).Ensure(f.ctx); err != nil {
		t.Fatal(err)
	}
	b := newBench(t, f.ctx, f.db, f.s, 2)
	configure := func(m metal.Machine) error {
		_, err := f.s.ConfigureEngine(f.ctx, "site", m.ID, metal.EngineSettings{Class: "standard", BMCAddress: "https://bmc.example", BMCUsername: "operator", BMCPassword: bmcPassword, RootDisk: m.Identity.DiskSerials[0]}, b.es)
		return err
	}
	noMaintenance := func(when string, m metal.Machine) {
		t.Helper()
		_, _, prepare := b.runner.Begin(f.ctx, m.ID, "", "operator")
		_, _, release := b.runner.Begin(f.ctx, m.ID, "OPS-W", "operator")
		for _, err := range []error{configure(m), prepare, release} {
			if !errors.Is(err, metal.ErrConflict) {
				t.Fatalf("%s: maintenance of a leased machine: %v", when, err)
			}
		}
	}
	f.attach()
	noMaintenance("attached", f.m)
	f.exec(`UPDATE metal_machines SET stock_state='quarantined',class='standard' WHERE id=$1`, f.m.ID)
	noMaintenance("attached, whatever the stock state says", f.m)
	f.exec(`UPDATE metal_machines SET stock_state='leased',class='' WHERE id=$1`, f.m.ID)
	if err := f.advance(metal.BeginReturn); err != nil {
		t.Fatal(err)
	}
	noMaintenance("returning", f.m)
	f.pass("closed", "closed", true, metal.Returning)
	if err := f.advance(metal.Retire); err != nil {
		t.Fatal(err)
	}
	noMaintenance("retired", f.m)

	metalProject(t, f.ctx, f.db, "rental")
	if err := f.s.SetProjectLimit(f.ctx, "rental", 1); err != nil {
		t.Fatal(err)
	}
	rent := func() (metal.Lease, error) {
		l, _, err := f.s.ReserveClass(f.ctx, "rental", metal.RentalSelection{Site: "site", Class: "standard"}, "order", "operator")
		return l, err
	}
	noLease := func(when string) {
		t.Helper()
		_, _, reserve := f.s.Reserve(f.ctx, metal.Reservation{ProjectID: "rental", MachineID: b.m.ID, RequestID: "req", ApprovalRef: "OK"}, "operator")
		_, order := rent()
		if !errors.Is(reserve, metal.ErrConflict) || !errors.Is(order, metal.ErrConflict) {
			t.Fatalf("%s: lease of a machine in maintenance: %v, %v", when, reserve, order)
		}
	}
	b.engine.fail["clean"] = "clean failed"
	b.begin("")
	for range 50 {
		if b.stage == pve.PortService {
			break
		}
		if _, err := b.runner.RunOnce(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if b.stage != pve.PortService {
		t.Fatal("the maintenance port did not open")
	}
	noLease("open to the service network")
	if m, _ := b.drain(); m.StockState != metal.StockQuarantined {
		t.Fatalf("%+v", m)
	}
	noLease("quarantined")
	b.engine.fail = map[string]string{}
	b.begin("OPS-1")
	noLease("released")
	b.stock(b.drain())
	l, err := rent()
	if err != nil {
		t.Fatal(err)
	}
	if err := configure(b.m); err != nil { // its login may change, see TestRentedMachineGetsANewLogin
		t.Fatalf("rented: %v", err)
	}
	for _, evidence := range []string{"", "OPS-W"} {
		if _, _, err := b.runner.Begin(f.ctx, b.m.ID, evidence, "operator"); !errors.Is(err, metal.ErrConflict) {
			t.Fatalf("rented: maintenance with evidence %q: %v", evidence, err)
		}
	}
	in := metal.PortRequest{ProjectID: "rental", Generation: l.Generation, Revision: l.Revision, Action: "attach", EvidenceRef: "OPS-RENT"}
	if _, _, err := f.s.ChangePort(f.ctx, l.ID, in, "operator"); !errors.Is(err, metal.ErrConflict) {
		t.Fatalf("attached a rental: %v", err)
	}

	// The engine settings decide which of the two an enrolled machine can become. Both decide under its row lock.
	for n := 3; n < 11; n++ {
		m, p := metalEnroll(t, f.ctx, f.s, n), fmt.Sprintf("race-%d", n)
		metalProject(t, f.ctx, f.db, p)
		var wg sync.WaitGroup
		var settings, reserve error
		wg.Go(func() { settings = configure(m) })
		wg.Go(func() {
			_, _, reserve = f.s.Reserve(f.ctx, metal.Reservation{ProjectID: p, MachineID: m.ID, RequestID: "req", ApprovalRef: "OK"}, "operator")
		})
		wg.Wait()
		if (settings == nil) == (reserve == nil) || !errors.Is(errors.Join(settings, reserve), metal.ErrConflict) {
			t.Fatalf("both or none won: %v, %v", settings, reserve)
		}
	}
}
