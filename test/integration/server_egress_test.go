//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// egVM is one VM of egPVE: its config, its firewall options and its own rule list.
type egVM struct {
	pool  string // "" = the project's pool pc-p1
	name  string // "" = vm<vmid>
	tags  string
	cfg   map[string]string
	opts  map[string]string
	rules []pve.FirewallRule
}

// egPVE fakes what a server's outbound filter touches in Proxmox: the project's VMs with their config, firewall
// options and rules, the SDN zones (one without DHCP, one with), the node's DNS, and the cluster's groups for a
// group's outbound rule. It records every write, and a call can be made to fail.
type egPVE struct {
	mu     sync.Mutex
	vms    map[int]*egVM
	groups map[string][]pve.FirewallRule
	writes []string
	fail   func(method, path string) bool
	unread map[int]bool // the VM's status cannot be read
}

func (f *egPVE) vm(id int) egVM {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := *f.vms[id]
	v.opts = cloneOpts(v.opts)
	v.rules = slices.Clone(v.rules)
	return v
}

func cloneOpts(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (f *egPVE) set(id int, edit func(*egVM)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(f.vms[id])
}

func (f *egPVE) setFail(fail func(method, path string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
}

func (f *egPVE) written() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

func (v egVM) nameOf(id int) string {
	if v.name != "" {
		return v.name
	}
	return "vm" + strconv.Itoa(id)
}

func (v *egVM) fwCopy() *egVM {
	return &egVM{opts: cloneOpts(v.opts), rules: slices.Clone(v.rules)}
}

// dnsOpen is what a VM's rules let out on port 53.
func (v egVM) dnsOpen() []string {
	var out []string
	for _, r := range v.rules {
		if r.Type == "out" && r.Action == "ACCEPT" && r.DPort == "53" {
			out = append(out, r.Proto+" "+r.Dest)
		}
	}
	slices.Sort(out)
	return out
}

func (f *egPVE) service(t *testing.T) *pve.Service {
	t.Helper()
	write := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = r.ParseForm()
		p := strings.TrimPrefix(r.URL.Path, "/api2/json")
		seg := strings.Split(strings.Trim(p, "/"), "/")
		get := r.Method == http.MethodGet
		if f.fail != nil && f.fail(r.Method, p) {
			http.Error(w, `{"errors":{"fake":"made to fail"}}`, http.StatusInternalServerError)
			return
		}
		if !get {
			f.writes = append(f.writes, r.Method+" "+p)
		}
		listed := func(rs []pve.FirewallRule) []pve.FirewallRule {
			out := slices.Clone(rs)
			for i := range out {
				out[i].Pos, out[i].Digest = i, strconv.Itoa(len(rs))
			}
			return out
		}
		rule := func() pve.FirewallRule {
			return pve.FirewallRule{Type: r.Form.Get("type"), Action: r.Form.Get("action"), Proto: r.Form.Get("proto"),
				Source: r.Form.Get("source"), Dest: r.Form.Get("dest"), DPort: r.Form.Get("dport"), Comment: r.Form.Get("comment"), Enable: 1}
		}
		switch {
		case p == "/cluster/resources" && get:
			out := []any{}
			for id, vm := range f.vms {
				pool := vm.pool
				if pool == "" {
					pool = "pc-p1"
				}
				out = append(out, map[string]any{"type": "qemu", "vmid": id, "node": "pve1", "name": vm.nameOf(id), "pool": pool, "status": "running", "tags": vm.tags})
			}
			write(w, out)
		case p == "/cluster/sdn/vnets":
			write(w, []any{map[string]any{"vnet": "vstatic", "zone": "evpn1"}, map[string]any{"vnet": "vdhcp", "zone": "simple1"}})
		case p == "/cluster/sdn/zones":
			write(w, []any{map[string]any{"zone": "evpn1", "type": "evpn"}, map[string]any{"zone": "simple1", "type": "simple", "dhcp": "dnsmasq"}})
		case len(seg) == 5 && seg[4] == "subnets":
			gw := map[string]string{"vstatic": "10.0.0.1", "vdhcp": "10.121.2.1"}[seg[3]]
			write(w, []any{map[string]any{"cidr": "10.0.0.0/24", "gateway": gw}})
		case p == "/nodes/pve1/dns":
			write(w, map[string]any{"dns1": "1.1.1.1"})
		case strings.HasPrefix(p, "/nodes/pve1/tasks/"):
			write(w, map[string]any{"status": "stopped", "exitstatus": "OK"})
		case p == "/cluster/firewall/groups" && get:
			out := []any{}
			for g := range f.groups {
				out = append(out, map[string]any{"group": g, "comment": "st:p1:" + g})
			}
			write(w, out)
		case len(seg) == 4 && strings.HasPrefix(p, "/cluster/firewall/groups/") && get:
			write(w, listed(f.groups[seg[3]]))
		case len(seg) == 4 && strings.HasPrefix(p, "/cluster/firewall/groups/"):
			f.groups[seg[3]] = append([]pve.FirewallRule{rule()}, f.groups[seg[3]]...)
			write(w, nil)
		case p == "/cluster/firewall/ipset" && get:
			write(w, []any{})
		case len(seg) >= 5 && seg[0] == "nodes" && seg[2] == "qemu":
			id, _ := strconv.Atoi(seg[3])
			vm := f.vms[id]
			rest := strings.Join(seg[4:], "/")
			switch {
			case vm == nil:
				http.Error(w, `{"errors":{"vm":"does not exist"}}`, http.StatusInternalServerError)
			case rest == "status/current" && f.unread[id]:
				http.Error(w, `{"errors":{"node":"no route to host"}}`, 595)
			case rest == "status/current":
				write(w, map[string]any{"status": "running", "qmpstatus": "running", "name": vm.nameOf(id), "tags": vm.tags})
			case rest == "config" && get:
				write(w, vm.cfg)
			case rest == "config":
				for k := range r.Form {
					vm.cfg[k] = r.Form.Get(k)
				}
				write(w, "UPID:pve1:1:1:1:qmconfig:"+seg[3]+":x:")
			case rest == "firewall/options" && get:
				write(w, vm.opts)
			case rest == "firewall/options":
				for k := range r.Form {
					vm.opts[k] = r.Form.Get(k)
				}
				write(w, nil)
			case rest == "firewall/rules" && get:
				write(w, listed(vm.rules))
			case rest == "firewall/rules":
				vm.rules = append([]pve.FirewallRule{rule()}, vm.rules...)
				write(w, nil)
			case strings.HasPrefix(rest, "firewall/rules/"):
				pos, _ := strconv.Atoi(seg[len(seg)-1])
				if d := r.Form.Get("digest"); d != "" && d != strconv.Itoa(len(vm.rules)) {
					http.Error(w, `{"errors":{"digest":"detected modified configuration"}}`, http.StatusInternalServerError)
					return
				}
				vm.rules = slices.Delete(vm.rules, pos, pos+1)
				write(w, nil)
			default:
				t.Errorf("unexpected PVE call %s %s", r.Method, p)
				http.Error(w, "unexpected", http.StatusTeapot)
			}
		default:
			t.Errorf("unexpected PVE call %s %s", r.Method, p)
			http.Error(w, "unexpected", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "pve", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// egRig: project p1 on provider pve with server 101 on a network without DHCP (vstatic), 102 on a DHCP one (vdhcp),
// 103 that nobody filters, a worker of cluster c1 (104) and a load balancer's appliance (105). 101 and 102 use the
// group gaaa (the rig's group row).
type egRig struct {
	*sgRig
	pve  *egPVE
	ps   *pve.Service
	db   *pgdoc.DB
	rows map[int]string // vmid -> the server's row id
}

func newEgRig(t *testing.T) *egRig {
	t.Helper()
	vm := func(bridge, tags string, groups ...string) *egVM {
		v := &egVM{tags: tags, cfg: map[string]string{"net0": "virtio=BC:24:11:00:00:01,bridge=" + bridge + ",firewall=1"},
			opts: map[string]string{"enable": "1", "policy_in": "DROP", "policy_out": "ACCEPT"}}
		for _, g := range groups {
			v.rules = append(v.rules, pve.FirewallRule{Type: "group", Action: g, Enable: 1})
		}
		return v
	}
	fake := &egPVE{
		vms: map[int]*egVM{
			101: vm("vstatic", "proxcloud", "gaaa"), 102: vm("vdhcp", "proxcloud", "gaaa"), 103: vm("vstatic", "proxcloud"),
			104: vm("vstatic", "proxcloud;"+pve.WorkerTagPrefix+"c1"), 105: vm("vstatic", "proxcloud;"+pve.LBTag("lb1")),
		},
		groups: map[string][]pve.FirewallRule{"gaaa": {}},
		unread: map[int]bool{},
	}
	for id, v := range fake.vms {
		v.cfg["smbios1"] = fmt.Sprintf("uuid=00000000-0000-4000-8000-%012d", id)
	}
	ps := fake.service(t)
	g, db := newSGRigOn(t, ps)
	rig := &egRig{sgRig: g, pve: fake, ps: ps, db: db, rows: map[int]string{}}
	repo := cloud.NewRepo(db)
	for id := range fake.vms {
		row, err := repo.Insert(context.Background(), &cloud.CloudResource{ExternalID: strconv.Itoa(id), ServiceID: "pve", ProjectID: "p1",
			Region: "r1", Type: cloud.TypeServer, Data: map[string]any{"server": map[string]any{"id": strconv.Itoa(id), "name": "vm" + strconv.Itoa(id)}}})
		if err != nil {
			t.Fatal(err)
		}
		rig.rows[id] = row.ID
	}
	return rig
}

func (g *egRig) egress(vmid int, policy string) (int, string) {
	g.t.Helper()
	own := g.rowID
	g.rowID = g.rows[vmid]
	defer func() { g.rowID = own }()
	return g.act("SET_EGRESS_POLICY", `{"egressPolicy":"`+policy+`"}`)
}

// listed answers the server rows as the console lists them: vmid -> {egressPolicy, egressEnforced}.
func (g *egRig) listed() map[string][2]any {
	g.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/project/p1/resource?type=SERVER", nil)
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"}))
	w := httptest.NewRecorder()
	g.router.ServeHTTP(w, req)
	var env struct {
		Data []struct {
			ExternalID string `json:"externalId"`
			Data       struct {
				Server map[string]any `json:"server"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); w.Code != http.StatusOK || err != nil {
		g.t.Fatalf("list servers: %d %s %v", w.Code, w.Body.String(), err)
	}
	out := map[string][2]any{}
	for _, r := range env.Data {
		out[r.ExternalID] = [2]any{r.Data.Server["egressPolicy"], r.Data.Server["egressEnforced"]}
	}
	return out
}

func (g *egRig) record(vmid int) (map[string]any, bool) {
	g.t.Helper()
	var doc map[string]any
	found, err := g.db.C("server_egress_policies").Get(context.Background(), "pve/"+strconv.Itoa(vmid), &doc)
	if err != nil {
		g.t.Fatal(err)
	}
	return doc, found
}

func (g *egRig) sync() {
	g.t.Helper()
	if err := project.ReconcileServerEgress(context.Background(), g.db, audit.NewService(audit.NewRepo(g.db), slog.Default()), g.ps, "pve", "p1", time.Now().UTC()); err != nil {
		g.t.Fatalf("sync pass: %v", err)
	}
}

func auditRows(t *testing.T, db *pgdoc.DB, f audit.Filter, want int) []audit.AuditEvent {
	t.Helper()
	svc := audit.NewService(audit.NewRepo(db), slog.Default())
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n, err := svc.Count(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		if int(n) >= want || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // a row too many has its time to land
	evs, err := svc.QueryAll(ctx, f, 100)
	if err != nil || len(evs) != want {
		t.Fatalf("%d audit rows %+v, want %d: %v", len(evs), f, want, err)
	}
	return evs
}

// SET_EGRESS_POLICY end to end on real PostgreSQL (rules A13, A14, A18, both zone kinds): deny stores the record,
// then the DNS rules to the resolver the server was given, then DROP; the list shows it; allow undoes it in the other
// order; a flip is an audit row.
func TestServerEgressPolicy(t *testing.T) {
	g := newEgRig(t)
	if got := g.listed(); got["101"] != [2]any{"allow", nil} || got["103"] != [2]any{"allow", nil} {
		t.Fatalf("before any flip the servers list %v, want allow and no egressEnforced", got)
	}
	for vmid, resolver := range map[int]string{101: "1.1.1.1", 102: "10.121.2.1"} {
		code, body := g.egress(vmid, "deny")
		if code != http.StatusOK || !strings.Contains(body, `"egressPolicy":"deny"`) || !strings.Contains(body, `"egressEnforced":true`) {
			t.Fatalf("deny %d: %d %s", vmid, code, body)
		}
		vm := g.pve.vm(vmid)
		if vm.opts["policy_out"] != "DROP" || !slices.Equal(vm.dnsOpen(), []string{"tcp " + resolver, "udp " + resolver}) {
			t.Fatalf("deny %d in Proxmox: options %v, port 53 open to %v, want %s alone", vmid, vm.opts, vm.dnsOpen(), resolver)
		}
		rec, found := g.record(vmid)
		if !found || rec["by"] != "owner-sub" || rec["vmUuid"] != fmt.Sprintf("00000000-0000-4000-8000-%012d", vmid) || rec["enforced"] != true {
			t.Fatalf("the record of %d: %v %v", vmid, found, rec)
		}
	}
	if got := g.listed(); got["101"] != [2]any{"deny", true} || got["102"] != [2]any{"deny", true} || got["103"] != [2]any{"allow", nil} {
		t.Fatalf("after deny the servers list %v", got)
	}
	auditRows(t, g.db, audit.Filter{Action: "SERVER_EGRESS_POLICY"}, 2)

	// allow: a failed policy write changes nothing; then ACCEPT, the record and the rules go.
	g.pve.setFail(func(method, path string) bool {
		return method == http.MethodPut && strings.HasSuffix(path, "/101/firewall/options")
	})
	if code, _ := g.egress(101, "allow"); code < 500 {
		t.Fatalf("allow with a failed policy write: %d", code)
	}
	if _, found := g.record(101); !found || g.pve.vm(101).opts["policy_out"] != "DROP" || len(g.pve.vm(101).dnsOpen()) != 2 {
		t.Fatalf("a failed allow changed something: record %v, vm %+v", found, g.pve.vm(101))
	}
	g.pve.setFail(nil)
	if code, body := g.egress(101, "allow"); code != http.StatusOK || !strings.Contains(body, `"egressPolicy":"allow"`) {
		t.Fatalf("allow: %d %s", code, body)
	}
	if _, found := g.record(101); found || g.pve.vm(101).opts["policy_out"] != "ACCEPT" || len(g.pve.vm(101).dnsOpen()) != 0 {
		t.Fatalf("after allow: record %v, vm %+v", found, g.pve.vm(101))
	}

	// deny with a failed rule write: an error, the record stays, the server stays open; the next sync finishes DROP.
	g.pve.setFail(func(method, path string) bool {
		return method == http.MethodPost && strings.HasSuffix(path, "/101/firewall/rules")
	})
	if code, _ := g.egress(101, "deny"); code < 500 {
		t.Fatalf("deny with a failed rule write: %d", code)
	}
	if rec, found := g.record(101); !found || rec["enforced"] != false || g.pve.vm(101).opts["policy_out"] != "ACCEPT" {
		t.Fatalf("a failed deny: record %v %v, vm %+v", found, rec, g.pve.vm(101))
	}
	g.pve.setFail(nil)
	g.sync()
	if vm := g.pve.vm(101); vm.opts["policy_out"] != "DROP" || len(vm.dnsOpen()) != 2 {
		t.Fatalf("the sync after a failed deny: %+v", vm)
	}

	// Refusals, each before any write: a bad value, a worker, an appliance, a site whose firewall is not enforcing.
	before := len(g.pve.written())
	for vmid, data := range map[int]string{103: "block", 104: "deny", 105: "deny"} {
		code, body := g.egress(vmid, data)
		if want := map[string]int{"block": 400, "deny": 409}[data]; code != want {
			t.Errorf("vm %d %s: %d %s, want %d", vmid, data, code, body, want)
		}
	}
	es := externalservice.NewService(externalservice.NewRepo(g.db), textcrypt.New("test-key"))
	if err := es.SetPVEFirewallEnforced(context.Background(), "pve", externalservice.PVEFirewallEnforced{OK: false, Reason: "off", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if code, body := g.egress(103, "deny"); code != http.StatusConflict || !strings.Contains(body, "not enforcing") {
		t.Fatalf("deny on a site that does not enforce: %d %s", code, body)
	}
	if code, _ := g.egress(102, "allow"); code != http.StatusOK {
		t.Fatalf("allow on a site that does not enforce: %d (opening is never refused)", code)
	}
	if w := g.pve.written()[before:]; slices.ContainsFunc(w, func(s string) bool { return !strings.Contains(s, "/102/") }) {
		t.Fatalf("a refused change wrote %v", w)
	}
	if _, found := g.record(103); found {
		t.Fatal("a refused deny left a record")
	}
}

// The sync's pass (rule A9, the server part, and A12): a filtered server that does not read so (a restore of a backup
// taken before the flip, a hand edit) gets egressEnforced false, one audit row, and DROP back in the same pass; a
// changed resolver rewrites the DNS rule with an audit row; a server without a record, an unread one, and a vmid
// that changed hands are not written.
func TestServerEgressSyncRepairs(t *testing.T) {
	g := newEgRig(t)
	for _, id := range []int{101, 102} {
		if code, body := g.egress(id, "deny"); code != http.StatusOK {
			t.Fatalf("deny %d: %d %s", id, code, body)
		}
	}
	before := len(g.pve.written())
	g.sync()
	if w := g.pve.written()[before:]; len(w) != 0 {
		t.Fatalf("a pass over filtered servers that read as such wrote %v", w)
	}

	// 101 restored from a backup taken before the flip: ACCEPT, no platform rules. 103 (no record) was opened by hand too.
	g.pve.set(101, func(v *egVM) { v.opts["policy_out"], v.rules = "ACCEPT", v.rules[2:] })
	g.pve.set(103, func(v *egVM) { v.opts["enable"] = "0" })
	before = len(g.pve.written())
	g.sync()
	if vm := g.pve.vm(101); vm.opts["policy_out"] != "DROP" || len(vm.dnsOpen()) != 2 {
		t.Fatalf("101 after the pass: %+v, want DROP and its DNS rules back", vm)
	}
	if got := g.listed(); got["101"] != [2]any{"deny", false} || got["102"] != [2]any{"deny", true} {
		t.Fatalf("after the repair pass the servers list %v, want 101 not enforced (as read)", got)
	}
	if w := g.pve.written()[before:]; slices.ContainsFunc(w, func(s string) bool { return !strings.Contains(s, "/101/") }) {
		t.Fatalf("the pass wrote %v: only 101 has something to repair", w)
	}
	evs := auditRows(t, g.db, audit.Filter{Action: "SERVER_EGRESS_NOT_ENFORCED"}, 1)
	if evs[0].ResourceID != "101" || evs[0].ProjectID != "p1" {
		t.Fatalf("audit row %+v", evs[0])
	}
	g.sync()
	if got := g.listed(); got["101"] != [2]any{"deny", true} {
		t.Fatalf("the next pass reads 101 as %v", got["101"])
	}
	auditRows(t, g.db, audit.Filter{Action: "SERVER_EGRESS_NOT_ENFORCED"}, 1)

	// Opened again, and the repair fails for two passes: one more audit row, not one per pass.
	g.pve.set(101, func(v *egVM) { v.opts["policy_out"] = "ACCEPT" })
	g.pve.setFail(func(method, path string) bool {
		return method == http.MethodPut && strings.HasSuffix(path, "/101/firewall/options")
	})
	for range 2 {
		if err := project.ReconcileServerEgress(context.Background(), g.db, audit.NewService(audit.NewRepo(g.db), slog.Default()), g.ps, "pve", "p1", time.Now().UTC()); err == nil {
			t.Fatal("a failed repair answered no error")
		}
	}
	g.pve.setFail(nil)
	auditRows(t, g.db, audit.Filter{Action: "SERVER_EGRESS_NOT_ENFORCED"}, 2)
	g.sync()
	if vm := g.pve.vm(101); vm.opts["policy_out"] != "DROP" {
		t.Fatalf("after the failures the next pass leaves %v", vm.opts)
	}
	if g.pve.vm(103).opts["enable"] != "0" {
		t.Fatal("a server without a record was written")
	}

	// The resolver changed (the VM's cloud-init nameserver): the rule follows, with an audit row; port 53 stays closed
	// to every other address.
	g.pve.set(101, func(v *egVM) { v.cfg["nameserver"] = "9.9.9.9" })
	g.sync()
	if vm := g.pve.vm(101); !slices.Equal(vm.dnsOpen(), []string{"tcp 9.9.9.9", "udp 9.9.9.9"}) {
		t.Fatalf("after a resolver change port 53 is open to %v", vm.dnsOpen())
	}
	auditRows(t, g.db, audit.Filter{Action: "SERVER_EGRESS_DNS_RULE_REWRITTEN"}, 1)

	// Unread: nothing changes. A vmid that changed hands: the record goes, the new VM is not written.
	g.pve.set(101, func(v *egVM) { v.opts["policy_out"] = "ACCEPT" })
	g.pve.mu.Lock()
	g.pve.unread[101] = true
	g.pve.mu.Unlock()
	before = len(g.pve.written())
	g.sync()
	if w := g.pve.written()[before:]; len(w) != 0 {
		t.Fatalf("a pass with 101 unread wrote %v", w)
	}
	g.pve.mu.Lock()
	g.pve.unread[101] = false
	g.pve.mu.Unlock()
	g.pve.set(101, func(v *egVM) { v.cfg["smbios1"] = "uuid=11111111-0000-4000-8000-000000000101" })
	g.sync()
	if _, found := g.record(101); found || g.pve.vm(101).opts["policy_out"] != "ACCEPT" {
		t.Fatal("a vmid that changed hands kept its record or was written")
	}
	// 102's vmid now sits in another project's pool: the record goes and that VM is not written.
	g.pve.set(102, func(v *egVM) { v.pool, v.opts["policy_out"] = "pc-p2", "ACCEPT" })
	g.sync()
	if _, found := g.record(102); found || g.pve.vm(102).opts["policy_out"] != "ACCEPT" {
		t.Fatal("a vmid in another project's pool kept its record or was written")
	}
}

// A sync pass that runs while a server created with egressPolicy deny is still being built (the create writes the
// record before the build gets its name) leaves the record and writes nothing to the VM: the server answers deny once
// its create has answered. Only "still being built" is spared: in the same pass a vmid in another project's pool
// loses its record.
func TestServerEgressSyncKeepsTheRecordOfAServerBeingBuilt(t *testing.T) {
	g := newEgRig(t)
	for _, id := range []int{101, 102} {
		if code, body := g.egress(id, "deny"); code != http.StatusOK {
			t.Fatalf("deny %d: %d %s", id, code, body)
		}
	}
	g.pve.set(101, func(v *egVM) { v.name = "pc-build-1700000000-0123456789ab" })
	g.pve.set(102, func(v *egVM) { v.pool = "pc-p2" })
	before := len(g.pve.written())
	g.sync()
	if _, found := g.record(101); !found {
		t.Fatal("a pass over a server that is still being built dropped its record")
	}
	if _, found := g.record(102); found {
		t.Fatal("a vmid in another project's pool kept its record")
	}
	if w := g.pve.written()[before:]; len(w) != 0 {
		t.Fatalf("the pass wrote %v: a build and another project's VM are not written", w)
	}
	g.pve.set(101, func(v *egVM) { v.name = "" }) // the create's last write: the build gets its name
	if got := g.listed(); got["101"] != [2]any{"deny", true} {
		t.Fatalf("the server lists %v after its create, want deny and enforced", got["101"])
	}
	g.sync()
	if rec, found := g.record(101); !found || rec["enforced"] != true {
		t.Fatalf("the pass after the create: record %v %v, want kept and enforced", found, rec)
	}
}

// The answer of a group's outbound rule says on how many of the group's servers it is enforced. A server set to deny
// that the last read did not find filtered is not counted: the sentence is what holds, not what was asked.
func TestSecurityGroupEgressRuleSaysWhereItIsEnforced(t *testing.T) {
	g := newEgRig(t)
	if code, body := g.egress(101, "deny"); code != http.StatusOK {
		t.Fatalf("deny: %d %s", code, body)
	}
	addRule := func(port int) string {
		code, body := g.act("ADD_RULE", fmt.Sprintf(`{"direction":"egress","protocol":"tcp","portRangeMin":%d,"remoteIpPrefix":"203.0.113.0/24"}`, port))
		if code != http.StatusOK {
			t.Fatalf("an outbound rule: %d %s", code, body)
		}
		return body
	}
	if body := addRule(443); !strings.Contains(body, "Enforced on 1 of 2 servers that use this group") || !strings.Contains(body, "DNS stays open") {
		t.Fatalf("an outbound rule: %s", body)
	}
	// Reopened by hand: the sync reads it not filtered (and writes it back); until a read finds it filtered again the
	// rule is not counted as enforced there.
	g.pve.set(101, func(v *egVM) { v.opts["policy_out"] = "ACCEPT" })
	g.sync()
	if body := addRule(444); !strings.Contains(body, "Enforced on 0 of 2 servers that use this group") {
		t.Fatalf("a server whose last read was not filtered was counted: %s", body)
	}
	g.sync()
	if body := addRule(445); !strings.Contains(body, "Enforced on 1 of 2 servers that use this group") {
		t.Fatalf("a server read filtered again was not counted: %s", body)
	}
}

// A create checks egressPolicy before anything else: a value that is neither allow nor deny is a 400, and deny on a
// site whose firewall is not enforcing a 409 (rule A14); allow goes on to the next check of a create.
func TestServerCreateEgressPolicyRefusals(t *testing.T) {
	g := newEgRig(t)
	create := func(data string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/project/p1/cloud", strings.NewReader(`{"type":"SERVER","data":`+data+`}`))
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner-sub"}))
		w := httptest.NewRecorder()
		g.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if code, body := create(`{"name":"web","egressPolicy":"block"}`); code != http.StatusBadRequest || !strings.Contains(body, "egressPolicy must be allow or deny") {
		t.Fatalf("a bad value: %d %s", code, body)
	}
	es := externalservice.NewService(externalservice.NewRepo(g.db), textcrypt.New("test-key"))
	if err := es.SetPVEFirewallEnforced(context.Background(), "pve", externalservice.PVEFirewallEnforced{OK: false, Reason: "off", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if code, body := create(`{"name":"web","egressPolicy":"deny"}`); code != http.StatusConflict || !strings.Contains(body, "not enforcing") {
		t.Fatalf("deny on a site that does not enforce: %d %s", code, body)
	}
	if code, body := create(`{"name":"web"}`); code != http.StatusServiceUnavailable || !strings.Contains(body, "flavor catalog") {
		t.Fatalf("allow goes on to the next check: %d %s", code, body)
	}
	if len(g.pve.written()) != 0 {
		t.Fatalf("a refused create wrote %v", g.pve.written())
	}
}

// A restore brings back the firewall file of the archive, with the outbound policy of its time. The server starts with the
// policy it was asked to have, whichever of the two is the tighter one, also when the sync starts it because nobody saw
// the restore end.
func TestRestoreKeepsTheOutboundPolicy(t *testing.T) {
	file := func(policy, resolver string) *egVM {
		v := &egVM{opts: map[string]string{"enable": "1", "policy_out": policy}}
		if resolver != "" {
			for _, proto := range []string{"udp", "tcp"} {
				v.rules = append(v.rules, pve.FirewallRule{Type: "out", Action: "ACCEPT", Proto: proto, Dest: resolver, DPort: "53", Comment: pve.EgressRuleComment, Enable: 1})
			}
		}
		return v
	}
	for _, tc := range []struct {
		name          string
		now, archived *egVM
		deny, lost    bool
		stop          bool // the customer stops it before the sync settles the restore, and starts it after
	}{
		{name: "allow, archive filtered", now: file("ACCEPT", ""), archived: file("DROP", "8.8.8.8")},
		{name: "allow, archive filtered, nobody saw the end", now: file("ACCEPT", ""), archived: file("DROP", "8.8.8.8"), lost: true},
		{name: "deny, archive open", now: file("DROP", "9.9.9.9"), archived: file("ACCEPT", ""), deny: true},
		{name: "deny, archive open, nobody saw the end", now: file("DROP", "9.9.9.9"), archived: file("ACCEPT", ""), deny: true, lost: true},
		{name: "allow, archive filtered, nobody saw the end, then a stop", now: file("ACCEPT", ""), archived: file("DROP", "8.8.8.8"), lost: true, stop: true},
		{name: "deny, archive open, nobody saw the end, then a stop", now: file("DROP", "9.9.9.9"), archived: file("ACCEPT", ""), deny: true, lost: true, stop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm, labels := disksOf("scsi0", rootDisk, "root")
			vm["nameserver"] = "9.9.9.9"
			s := newRestoreSite(t, vm, labels)
			db := s.repo.DB()
			jobs := durablejobs.New(db)
			if err := jobs.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := s.f.h.SetServerJobs(t.Context(), jobs, db); err != nil {
				t.Fatal(err)
			}
			s.f.h.SetSDNLock(lock.New(db))
			s.f.on, s.f.fw, s.f.backupFW, s.f.restoreLost = map[int]bool{101: true}, tc.now, tc.archived, tc.lost
			if tc.deny {
				mustInsert(t, db, "server_egress_policies", pgdoc.M{"_id": "svc/101", "serviceId": "svc", "projectId": "p1", "serverId": "101", "enforced": true})
			}
			if tc.lost {
				s.restore(http.StatusConflict, "does not know how the restore")
				path := "/cloud/" + s.ids["101"] + "/action"
				if tc.stop {
					if code, body := s.post(path, `{"action":"STOP"}`); code != http.StatusOK {
						t.Fatalf("stop: %d %s", code, body)
					}
				}
				s.f.mu.Lock()
				s.f.fw, s.f.restoreLost = tc.archived.fwCopy(), false // the task wrote the file after the portal's own try
				s.f.mu.Unlock()
				s.sync()
				if tc.stop {
					s.f.mu.Lock()
					on := s.f.on[101]
					s.f.mu.Unlock()
					if on {
						t.Fatal("the sync started a server that was stopped")
					}
					if code, body := s.post(path, `{"action":"START"}`); code != http.StatusOK {
						t.Fatalf("start after the sync: %d %s", code, body)
					}
				}
			} else {
				s.restore(http.StatusOK, "")
			}
			s.f.mu.Lock()
			defer s.f.mu.Unlock()
			if s.f.startFW == nil {
				t.Fatal("the server was not started")
			}
			policy, dns := "ACCEPT", []string(nil)
			if tc.deny {
				policy, dns = "DROP", []string{"tcp 9.9.9.9", "udp 9.9.9.9"}
			}
			if got := s.f.startFW; got.opts["policy_out"] != policy || !slices.Equal(got.dnsOpen(), dns) {
				t.Fatalf("the server started with %v and port 53 open to %v, want %s and %v", got.opts, got.dnsOpen(), policy, dns)
			}
		})
	}
}
