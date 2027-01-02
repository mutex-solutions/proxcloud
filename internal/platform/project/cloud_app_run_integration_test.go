//go:build integration

package project

import (
	"cmp"
	"context"
	"crypto/elliptic"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	runSetupMarker = "setup-secret-marker-7c1"
	runGuestMarker = "guest-output-marker-9e4"
	runPrivateDHCP = "198.51.100.50"
)

// runGuest is the inside of one VM: the scripts run as they are (lbguesttest), systemd is a few lines of shell.
type runGuest struct {
	*lbguesttest.Agent
	boots int
}

func newRunGuest(t *testing.T) *runGuest {
	g := &runGuest{Agent: &lbguesttest.Agent{Guest: lbguesttest.New(t), Shell: "sh"}}
	stub := func(name, body string) {
		if err := os.WriteFile(g.Guest.Path("bin/"+name), []byte("#!/bin/sh\nR='"+g.Guest.Path("")+"'\n"+body+"\n"), 0o755); err != nil {
			t.Error(err)
		}
	}
	stub("systemd-run", `unit= out=
while :; do case $1 in
  --unit=*) unit=${1#--unit=} ;;
  -p) shift; case $1 in StandardOutput=append:*) out=${1#*:} ;; esac ;;
  --*) ;;
  *) break ;;
esac; shift; done
U=$R/stub/unit-$unit
[ ! -e "$U" ] || exit 1
echo "$unit" >> "$R/stub/started"
printf 'LoadState=loaded\nActiveState=activating\nResult=success\nExecMainCode=0\nExecMainStatus=0\n' > "$U"
( c=0; if [ -f "$R/run/proxcloud-app/once/setup" ]; then cat "$R/run/proxcloud-app/once/setup" >> "$out"; fi
  "$@" >> "$out" 2>&1 || c=$?
  a=active r=success; [ $c = 0 ] || a=failed r=exit-code
  printf "LoadState=loaded\nActiveState=$a\nResult=$r\nExecMainCode=1\nExecMainStatus=$c\n" > "$U.new"; mv "$U.new" "$U" ) </dev/null >/dev/null 2>&1 &`)
	stub("systemctl", `for u; do :; done
U=$R/stub/unit-$u
case $1 in
show) [ -e "$U" ] || { [ "$4" = --value ] && echo not-found || printf 'LoadState=not-found\nActiveState=inactive\nResult=success\nExecMainCode=0\nExecMainStatus=0\n'; exit 0; }
  [ "$4" = --value ] && echo loaded || cat "$U" ;;
stop | reset-failed) [ -e "$U" ] || exit 5; rm -f "$U" ;;
esac`)
	stub("sync", ":")
	stub("cloud-init", `echo "status: done"`)
	g.boot()
	return g
}

// boot is a start of the guest: a new boot id, and nothing of /run is left.
func (g *runGuest) boot() {
	g.boots++
	g.Guest.Write("/proc/sys/kernel/random/boot_id", fmt.Sprintf("0d8e1f5a-1111-4222-8333-%012d\n", g.boots))
	_ = os.RemoveAll(g.Guest.Path("/run/proxcloud-app"))
	entries, _ := os.ReadDir(g.Guest.Path("stub"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "unit-") {
			g.Guest.Remove("stub/" + e.Name())
		}
	}
}

func (g *runGuest) starts() []string {
	raw, _ := os.ReadFile(g.Guest.Path("stub/started"))
	return strings.Fields(string(raw))
}

// runVM is what buildFake does not keep of a VM: its config changes, its firewall and its guest.
type runVM struct {
	config map[string]string
	rules  []map[string]any
	sets   map[string]*runSet
	opts   map[string]string
	guest  *runGuest
}

type runSet struct {
	comment string
	entries []map[string]any
}

// runProxmox stands before buildFake. It keys what it adds by the VM's uuid, so a number used again starts empty.
type runProxmox struct {
	t    *testing.T
	base *buildFake

	mu       sync.Mutex
	vms      map[string]*runVM
	files    map[string]string // exit codes that every new guest gets: stub name to content
	requests []string
	// fail, when set, answers a request with an error before anything happens.
	fail func(*http.Request) bool
	// lose answers a clone with an error after Proxmox did it.
	lose bool
}

func (p *runProxmox) vm(id int) (*runVM, string) {
	p.base.mu.Lock()
	b := p.base.vms[id]
	uuid, status := "", ""
	if b != nil {
		uuid, status = b.uuid, b.status
	}
	p.base.mu.Unlock()
	if b == nil {
		return nil, ""
	}
	v := p.vms[uuid]
	if v == nil {
		v = &runVM{config: map[string]string{}, sets: map[string]*runSet{}, opts: map[string]string{}}
		p.vms[uuid] = v
	}
	return v, status
}

func (p *runProxmox) guest(v *runVM) *runGuest {
	if v.guest == nil {
		v.guest = newRunGuest(p.t)
		for name, content := range p.files {
			v.guest.Guest.Stub(name, content)
		}
	}
	return v.guest
}

// script sets what the scripts of every guest, also of one that is still to come, end with.
func (p *runProxmox) script(name, exit string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.files[name] = exit
	for _, v := range p.vms {
		if v.guest != nil {
			v.guest.Guest.Stub(name, exit)
		}
	}
}

func (p *runProxmox) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.requests)
}

func runAddress(ipconfig string) string {
	for _, part := range strings.Split(ipconfig, ",") {
		if v, ok := strings.CutPrefix(part, "ip="); ok {
			ip, _, _ := strings.Cut(v, "/")
			if ip != "dhcp" {
				return ip
			}
		}
	}
	return ""
}

func (p *runProxmox) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p.mu.Lock()
	fail, lose := p.fail, p.lose
	p.requests = append(p.requests, r.Method+" "+r.URL.Path)
	p.mu.Unlock()
	if fail != nil && fail(r) {
		http.Error(w, `{"data":null,"message":"refused"}`, http.StatusInternalServerError)
		return
	}
	if lose && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clone") {
		p.base.ServeHTTP(httptest.NewRecorder(), r)
		http.Error(w, `{"data":null,"message":"the answer is lost"}`, http.StatusInternalServerError)
		return
	}
	m := fakeVMPath.FindStringSubmatch(r.URL.Path)
	if m == nil || m[1] == "9000" {
		p.base.ServeHTTP(w, r)
		return
	}
	id, _ := strconv.Atoi(m[1])
	p.mu.Lock()
	defer p.mu.Unlock()
	v, status := p.vm(id)
	if v == nil {
		p.base.ServeHTTP(w, r)
		return
	}
	say := func(data any) { _ = json.NewEncoder(w).Encode(pgdoc.M{"data": data}) }
	rest := m[2]
	switch {
	case rest == "/agent/network-get-interfaces":
		if status != "running" {
			http.Error(w, `{"data":null,"message":"QEMU guest agent is not running"}`, http.StatusInternalServerError)
			return
		}
		g := p.guest(v)
		addresses := []pgdoc.M{{"ip-address-type": "ipv4", "ip-address": cmp.Or(runAddress(v.config["ipconfig0"]), runPrivateDHCP)}}
		// The address of the public NIC is in the guest only after a boot that followed its attach.
		if ip := runAddress(v.config["ipconfig1"]); ip != "" && g.boots > 1 {
			addresses = append(addresses, pgdoc.M{"ip-address-type": "ipv4", "ip-address": ip})
		}
		say(pgdoc.M{"result": []pgdoc.M{{"name": "eth0", "ip-addresses": addresses}}})
	case strings.HasPrefix(rest, "/agent/"):
		if status != "running" {
			http.Error(w, `{"data":null,"message":"QEMU guest agent is not running"}`, http.StatusInternalServerError)
			return
		}
		p.guest(v).ServeHTTP(w, r)
	case rest == "/config" && r.Method == http.MethodPost:
		for _, key := range strings.Split(r.PostForm.Get("delete"), ",") {
			delete(v.config, key)
		}
		for key := range r.PostForm {
			if key != "digest" && key != "delete" {
				v.config[key] = r.PostForm.Get(key)
			}
		}
		p.base.ServeHTTP(w, r)
	case rest == "/config":
		rec := httptest.NewRecorder()
		p.base.ServeHTTP(rec, r)
		var got struct {
			Data map[string]any `json:"data"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil {
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
			return
		}
		for key, value := range v.config {
			if key != "cores" && key != "memory" {
				got.Data[key] = value
			}
		}
		say(got.Data)
	case rest == "/status/reboot":
		if v.guest != nil {
			v.guest.boot()
		}
		p.base.ServeHTTP(w, r)
	case strings.HasPrefix(rest, "/firewall/"):
		v.firewall(say, r, strings.Split(strings.TrimPrefix(rest, "/firewall/"), "/"))
	default:
		p.base.ServeHTTP(w, r)
	}
}

func (v *runVM) firewall(say func(any), r *http.Request, path []string) {
	form := func() map[string]any {
		out := map[string]any{}
		for key := range r.PostForm {
			switch key {
			case "enable", "nomatch":
				out[key], _ = strconv.Atoi(r.PostForm.Get(key))
			case "digest", "delete", "moveto":
			default:
				out[key] = r.PostForm.Get(key)
			}
		}
		return out
	}
	switch {
	case path[0] == "options":
		if r.Method == http.MethodPut {
			for key := range r.PostForm {
				v.opts[key] = r.PostForm.Get(key)
			}
		}
		say(v.opts)
		return
	case path[0] == "rules" && r.Method == http.MethodPost:
		v.rules = append([]map[string]any{form()}, v.rules...)
	case path[0] == "rules" && len(path) == 2:
		pos, _ := strconv.Atoi(path[1])
		if pos < len(v.rules) {
			if r.Method == http.MethodDelete {
				v.rules = slices.Delete(v.rules, pos, pos+1)
			} else {
				maps.Copy(v.rules[pos], form())
			}
		}
	case path[0] == "rules":
		out := []map[string]any{}
		for i, rule := range v.rules {
			row := maps.Clone(rule)
			row["pos"], row["digest"] = i, "d"
			out = append(out, row)
		}
		say(out)
		return
	case path[0] == "ipset" && len(path) == 1 && r.Method == http.MethodPost:
		v.sets[r.PostForm.Get("name")] = &runSet{comment: r.PostForm.Get("comment")}
	case path[0] == "ipset" && len(path) == 1:
		out := []pgdoc.M{}
		for name, set := range v.sets {
			out = append(out, pgdoc.M{"name": name, "comment": set.comment})
		}
		say(out)
		return
	case path[0] == "ipset" && r.Method == http.MethodDelete && len(path) == 2:
		delete(v.sets, path[1])
	case path[0] == "ipset" && v.sets[path[1]] != nil && r.Method == http.MethodPost:
		entry := form()
		entry["cidr"] = strings.TrimSuffix(strAny(entry["cidr"]), "/32") // as Proxmox stores a host
		v.sets[path[1]].entries = append(v.sets[path[1]].entries, entry)
	case path[0] == "ipset" && v.sets[path[1]] != nil && r.Method == http.MethodGet:
		say(append([]map[string]any{}, v.sets[path[1]].entries...))
		return
	}
	say(nil)
}

type appRunFixture struct {
	*appDeleteFixture
	px             *runProxmox
	catalog        map[string]*apps.Bundle
	appName        string
	router         *chi.Mux
	first, second  *AppRunner
	logs           func() string
	maxVMs         int
	turn           int
	crashEachState bool
}

// runManifest is an app with the roles given, each "name" (private) or "name:public" (public, with a certificate).
func runManifest(t *testing.T, name string, records bool, roles ...string) map[string]*apps.Bundle {
	t.Helper()
	catalog, err := apps.Load(runFiles(name, records, roles...))
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func runFiles(name string, records bool, roles ...string) fstest.MapFS {
	var y strings.Builder
	files := fstest.MapFS{}
	first, _, _ := strings.Cut(roles[0], ":")
	var public []string
	for _, r := range roles {
		if role, ok := strings.CutSuffix(r, ":public"); ok {
			public = append(public, role)
		}
	}
	fmt.Fprintf(&y, `schema: 1
name: %s
version: 1.0.0
title: Test app
summary: A test app.
stability: preview
form:
  - {key: setup, type: secret, label: Setup, required: true, for: [%s], once: true}
`, name, first)
	if apps.VPN(name) {
		y.WriteString("  - {key: networks, type: networks, label: Networks, required: true}\n  - {key: prepared, type: boolean, label: Rule, default: true}\n")
	}
	if records {
		y.WriteString("  - {key: hostname, type: hostname, label: Address, required: true}\n")
	}
	if name == "mail" {
		y.WriteString("needs: [mail]\n")
	} else if apps.VPN(name) {
		y.WriteString("needs: [vpn-networks]\n")
	}
	fmt.Fprintf(&y, "generated: [{key: password, type: password, for: [%s]}]\nroles:\n", first)
	for _, r := range roles {
		role, isPublic := strings.CutSuffix(r, ":public")
		fmt.Fprintf(&y, "  - name: %s\n    image: debian\n    size: {vcpu: 1, memoryMiB: 1024, diskGiB: 10}\n    timeoutMinutes: 15\n", role)
		if isPublic {
			y.WriteString("    public: true\n    certificate: true\n    allow:\n      - {from: any, protocol: tcp, port: 443}\n")
			if first != role {
				fmt.Fprintf(&y, "      - {from: %s, protocol: tcp, port: 5432}\n", first)
			}
		}
		// Put a distinctive marker on stderr and end as the test says.
		files[name+"/"+role+"/apply"] = &fstest.MapFile{Data: []byte("#!/bin/sh\necho " + runGuestMarker + " >&2\nexit $(cat stub/apply-exit 2>/dev/null || echo 0)\n")}
		files[name+"/"+role+"/health"] = &fstest.MapFile{Data: []byte("#!/bin/sh\nexit $(cat stub/health-exit 2>/dev/null || echo 0)\n")}
	}
	if records {
		y.WriteString("dns:\n")
		for i, role := range public { // the last one has the name of the form, each other one a name below it
			name := "${form.hostname}"
			if i < len(public)-1 {
				name = role + "." + name
			}
			fmt.Fprintf(&y, "  - {name: \"%s\", type: A, value: \"${role.%s.publicIp}\"}\n", name, role)
		}
		y.WriteString("finish:\n  links: [{label: Site, url: \"https://${form.hostname}/\"}]\n")
	}
	files[name+"/app.yaml"] = &fstest.MapFile{Data: []byte(y.String())}
	return files
}

func newAppRunFixture(t *testing.T, dhcp bool, catalog map[string]*apps.Bundle) *appRunFixture {
	t.Helper()
	x := &appRunFixture{appDeleteFixture: newAppDeleteFixture(t), catalog: catalog, logs: logged(t)}
	for name := range catalog {
		x.appName = name
	}
	zone := pve.SDNZone{Zone: "zone", Type: "simple"}
	if dhcp {
		zone.DHCP = "dnsmasq"
	} else if len(catalog[x.appName].Manifest.Roles) > 1 {
		zone.Type = "vxlan"
	}
	x.fake.reads = map[string]any{
		"/api2/json/nodes":                           []pve.Node{{Node: "pve1", Status: "online", MaxCPU: 64, MaxMem: 128 << 30}},
		"/api2/json/storage":                         []any{},
		"/api2/json/nodes/pve1/qemu/9000/config":     pgdoc.M{"template": 1, "scsi0": "local:disk,size=10G"},
		"/api2/json/nodes/pve1/firewall/options":     pgdoc.M{"nftables": 1},
		"/api2/json/cluster/firewall/options":        pgdoc.M{"enable": 1},
		"/api2/json/cluster/firewall/ipset":          []any{},
		"/api2/json/cluster/firewall/groups":         []pve.FirewallGroup{{Group: "default", Comment: pve.OwnershipAlias("p1", "default")}},
		"/api2/json/cluster/firewall/groups/default": []pgdoc.M{{"type": "in", "action": "ACCEPT"}},
		"/api2/json/cluster/sdn/vnets":               []pve.SDNVnet{{Vnet: "net1", Zone: "zone"}},
		"/api2/json/cluster/sdn/zones":               []pve.SDNZone{zone},
		"/api2/json/cluster/sdn/vnets/net1/subnets":  []pve.SDNSubnet{{CIDR: "198.51.100.0/24", Gateway: "198.51.100.1"}},
		"/api2/json/cluster/status":                  []pgdoc.M{{"type": "node", "name": "pve1", "ip": "192.0.2.10"}},
		"/api2/json/nodes/pve1/network":              []pgdoc.M{{"iface": "vmbr0", "type": "bridge", "address": "192.0.2.10", "cidr": "192.0.2.10/24", "gateway": "192.0.2.1"}},
	}
	x.px = &runProxmox{t: t, base: x.fake, vms: map[string]*runVM{}, files: map[string]string{}}
	srv := httptest.NewServer(x.px)
	t.Cleanup(srv.Close)
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	x.must(err)
	flavors := pveflavor.New(x.db)
	x.must(flavors.Save(x.ctx, &pveflavor.Flavor{Slug: "fit", VCPUs: 1, RAMMb: 1024, DiskGb: 10, Active: true}))
	x.must(x.db.C("externalService").Upsert(x.ctx, "dns", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": externalservice.ProviderHostedDNS, "siteZone": "cloud.example"}}))
	for _, h := range []*Handler{x.h, x.h2} {
		h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
		h.pveFlavors = flavors
		h.dnsLookups = x.db.C("dns_lookup")
		h.dnsNames.Holder = h.dnsNameHolder
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
		h.SetAppRuns(true)
	}
	_, err = x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", ExternalID: "net1", Type: cloud.TypeNetwork, Data: map[string]any{"network": pgdoc.M{"vnet": "net1"}}})
	x.must(err)
	x.must(x.h.appOffer.Upsert(x.ctx, x.appName, pgdoc.M{"enabled": true}))
	x.router = chi.NewRouter()
	x.h.Routes(x.router)
	x.first = &AppRunner{Jobs: x.jobs, Handler: x.h, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Minute, Log: slog.Default()}
	x.second = &AppRunner{Jobs: x.jobs, Handler: x.h2, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Minute, Log: slog.Default()}
	return x
}

// order is the customer's create through the API.
func (x *appRunFixture) order(values pgdoc.M, cloudName bool) *testApp {
	x.t.Helper()
	data := pgdoc.M{"app": x.appName, "version": x.h.appCatalog[x.appName].Manifest.Version, "name": "My Site", "networkId": "net1", "values": values}
	if slices.ContainsFunc(x.catalog[x.appName].Manifest.Roles, func(r apps.Role) bool { return r.Public }) {
		data["publicNetworkId"] = "internet"
	}
	if cloudName {
		data["cloudName"] = true
	}
	raw, err := json.Marshal(pgdoc.M{"type": "APP", "data": data})
	x.must(err)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/project/p1/cloud", strings.NewReader(string(raw)))
	x.router.ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, &httpx.RequestContext{Sub: "alice"})))
	if w.Code != http.StatusAccepted {
		x.t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	rows, err := x.h.cloud.FindByServiceProjectAndType(x.ctx, "svc", "p1", cloud.TypeApp)
	x.must(err)
	if len(rows) != 1 {
		x.t.Fatalf("%d app rows", len(rows))
	}
	a, err := appOfRow(&rows[0])
	x.must(err)
	return &testApp{id: a.ID, name: a.Name, row: &rows[0]}
}

func (x *appRunFixture) instance(app *testApp) *appInstance {
	x.t.Helper()
	in := &appInstance{}
	found, err := x.h.appInstances.Get(x.ctx, app.id, in)
	x.must(err)
	if !found {
		x.t.Fatal("the app has no instance")
	}
	return in
}

func (x *appRunFixture) exec(sql string, args ...any) {
	x.t.Helper()
	_, err := x.db.Pool.Exec(x.ctx, sql, args...)
	x.must(err)
}

// due makes every waiting job due.
func (x *appRunFixture) due() {
	x.exec(`UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`)
}

// claim is one claim of the app's job, on the replicas in turn.
func (x *appRunFixture) claim() (bool, error) {
	x.t.Helper()
	x.due()
	x.turn++
	r := x.first
	if x.turn%2 == 0 {
		r = x.second
	}
	return r.RunOnce(x.ctx)
}

// build runs one server job, if one is due.
func (x *appRunFixture) build() {
	x.t.Helper()
	x.due()
	_, err := x.runner.RunOnce(x.ctx)
	x.must(err)
}

func (x *appRunFixture) step(app *testApp) *appRow {
	x.t.Helper()
	x.build()
	if x.crashEachState {
		x.claimDying()
	} else if _, err := x.claim(); err != nil {
		x.t.Logf("claim: %v", err)
	}
	x.maxVMs = max(x.maxVMs, len(x.fake.pool("pc-p1")))
	return x.app(app)
}

// state is what of the run a checkpoint changes, without the times.
func (x *appRunFixture) state(app *testApp) string {
	var run, roles string
	err := x.db.Pool.QueryRow(x.ctx, `SELECT coalesce((i.doc->'run')::jsonb - 'since' - 'heldAt', '{}')::text, coalesce(r.doc->'data'->'app'->'roles', '[]')::text
		FROM app_instance i, "cloudResource" r WHERE i.id=$1 AND r.id=$2`, app.id, app.row.ID).Scan(&run, &roles)
	if err != nil {
		return ""
	}
	return run + roles
}

// Let each checkpoint commit, but lose the worker before it can defer the job.
// Expire that acquisition so the next step uses another replica and epoch.
func (x *appRunFixture) claimDying() {
	allow := x.refuse("durable_job", "UPDATE", `OLD.kind='app.run/v1' AND OLD.state='running' AND NEW.state='pending'`)
	_, _ = x.claim()
	allow()
	// Isolate replay at each checkpoint from the separately tested exhaustion limit.
	x.exec(`UPDATE durable_job SET lease_until=clock_timestamp(), attempts=0 WHERE kind=$1 AND state='running'`, durablejobs.AppRun)
}

// until drives the jobs until done says so. With issue a certificate that is waited for comes.
func (x *appRunFixture) until(app *testApp, what string, issue bool, done func(*appRow) bool) *appRow {
	x.t.Helper()
	var a *appRow
	for range 500 {
		if a = x.step(app); done(a) {
			return a
		}
		if issue && (a.Status == "WAITING" || x.instance(app).Run.Phase == "certificate") {
			x.issue()
		}
		if x.instance(app).Run.Phase == "apply" {
			time.Sleep(30 * time.Millisecond) // the script runs on its own
		}
	}
	x.t.Fatalf("%s never came: status %s, step %s, %q, run %+v", what, a.Status, a.Step, a.Message, x.instance(app).Run)
	return nil
}

func (x *appRunFixture) running(app *testApp) *appRow {
	x.t.Helper()
	a := x.until(app, "the end", true, func(a *appRow) bool { return a.Status == "RUNNING" || a.Status == "FAILED" })
	if a.Status != "RUNNING" {
		x.t.Fatalf("the run failed in %s: %q\n%s", x.instance(app).Run.Phase, a.Message, x.logs())
	}
	return a
}

func (x *appRunFixture) failed(app *testApp) *appRow {
	x.t.Helper()
	a := x.until(app, "the failure", true, func(a *appRow) bool { return a.Status == "RUNNING" || a.Status == "FAILED" })
	if a.Status != "FAILED" || a.Message == "" || strings.Contains(a.Message, runGuestMarker) {
		x.t.Fatalf("want a failure with a fixed sentence: %s %q", a.Status, a.Message)
	}
	return a
}

func (x *appRunFixture) phase(app *testApp, phase string) {
	x.t.Helper()
	x.until(app, "phase "+phase, true, func(*appRow) bool { return x.instance(app).Run.Phase == phase })
}

// issue gives every certificate that waits its content, as the engine does.
func (x *appRunFixture) issue() {
	x.t.Helper()
	_, _, err := x.h.certWatchPass(x.ctx)
	x.must(err)
	var certs []lbCertificate
	x.must(x.h.lbCerts.Find(x.ctx, pgdoc.M{"projectId": "p1"}, &certs))
	for i := range certs {
		c := &certs[i]
		if c.ACME == nil || !c.waits() && len(c.Lacks(c.ACME.Names)) == 0 {
			continue
		}
		content := lbcerttest.New(x.t, lbcerttest.EC(x.t, elliptic.P256()), time.Now().Add(72*time.Hour), c.ACME.Names...)
		x.must(x.h.PublishCertificate(x.ctx, &acme.Order{CertificateID: c.ID, Owner: c.ProjectID, Names: c.ACME.Names, Authority: c.ACME.Authority,
			KeyType: c.ACME.KeyType, BaseGeneration: int64(c.generation())}, content.Chain, content.Key))
	}
}

// age moves the start of the phase back, as if d had gone by.
func (x *appRunFixture) age(app *testApp, d time.Duration) {
	x.t.Helper()
	x.exec(`UPDATE app_instance SET doc=jsonb_set(doc::jsonb, '{run,since}', to_jsonb((doc->'run'->>'since')::timestamptz - $2*interval '1 second'))
		WHERE id=$1`, app.id, int(d.Seconds()))
	x.exec(`UPDATE app_instance SET doc=jsonb_set(doc::jsonb, '{run,heldAt}', to_jsonb((doc->'run'->>'heldAt')::timestamptz - $2*interval '1 second'))
		WHERE id=$1 AND doc->'run' ? 'heldAt'`, app.id, int(d.Seconds()))
	x.exec(`UPDATE app_instance SET doc=jsonb_set(doc::jsonb, '{run,busyAt}', to_jsonb((doc->'run'->>'busyAt')::timestamptz - $2*interval '1 second'))
		WHERE id=$1 AND doc->'run' ? 'busyAt'`, app.id, int(d.Seconds()))
}

func (x *appRunFixture) guests() (out []*runGuest) {
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	for _, v := range x.px.vms {
		if v.guest != nil {
			out = append(out, v.guest)
		}
	}
	return out
}

func (x *appRunFixture) starts() (n int) {
	for _, g := range x.guests() {
		n += len(g.starts())
	}
	return n
}

// open says whether a server lets anyone in on port 443.
func (x *appRunFixture) open() bool {
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	for _, v := range x.px.vms {
		for _, r := range v.rules {
			if r["type"] == "in" && r["dport"] == "443" && r["source"] == nil {
				return true
			}
		}
	}
	return false
}

// unleaked fails if the secrets of the form or the script's output stand anywhere they can be read.
func (x *appRunFixture) unleaked() {
	x.t.Helper()
	rows, err := x.db.Pool.Query(x.ctx, `SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_type='BASE TABLE'`)
	x.must(err)
	var tables []string
	for rows.Next() {
		var name string
		x.must(rows.Scan(&name))
		tables = append(tables, name)
	}
	x.must(rows.Err())
	for _, marker := range []string{runSetupMarker, runGuestMarker} {
		for _, table := range tables {
			var n int
			x.must(x.db.Pool.QueryRow(x.ctx, `SELECT count(*) FROM "`+table+`" t WHERE t::text LIKE '%'||$1||'%'`, marker).Scan(&n))
			if n != 0 {
				x.t.Errorf("%s stands in table %s", marker, table)
			}
		}
		if strings.Contains(x.logs(), marker) {
			x.t.Errorf("%s stands in the log", marker)
		}
	}
}

// onceGone fails unless the one-time secret left the instance and every guest.
func (x *appRunFixture) onceGone(app *testApp) {
	x.t.Helper()
	form, _, err := x.h.appOpen(x.instance(app))
	x.must(err)
	if _, there := form["setup"]; there {
		x.t.Error("the instance keeps the one-time secret")
	}
	for _, g := range x.guests() {
		if _, err := os.Stat(g.Guest.Path("/run/proxcloud-app/once/setup")); err == nil {
			x.t.Error("a guest keeps the one-time secret")
		}
	}
}

func (x *appRunFixture) events(app *testApp, outcome string) (n int) {
	x.t.Helper()
	x.must(x.db.Pool.QueryRow(x.ctx, `SELECT count(*) FROM "auditEvent" WHERE doc::text LIKE '%'||$1||'%' AND doc->>'outcome'=$2`, app.row.ID, outcome).Scan(&n))
	return n
}

// installed checks the end of an install: one VM and one start of apply per role, the addresses once.
func (x *appRunFixture) installed(app *testApp, a *appRow) {
	x.t.Helper()
	roles := x.catalog[x.appName].Manifest.Roles
	if !a.Installed || len(a.Roles) != len(roles) {
		x.t.Fatalf("not installed: %+v", a)
	}
	if vms := x.fake.pool("pc-p1"); len(vms) != len(roles) || x.maxVMs != len(roles) {
		x.t.Fatalf("%d VMs, at most %d, for %d roles", len(vms), x.maxVMs, len(roles))
	}
	if n := x.starts(); n != len(roles) {
		x.t.Fatalf("apply started %d times for %d roles", n, len(roles))
	}
	public := 0
	for i, r := range roles {
		role := a.Roles[i]
		if role.ServerID == "" || role.UUID == "" {
			x.t.Fatalf("the server of %s is not noted: %+v", r.Name, role)
		}
		if !r.Public {
			continue
		}
		public++
		x.wantCount("the public address", "pvePublicIp", pgdoc.M{"serverId": role.ServerID, "nic": publicNIC}, 1)
		if role.PublicIP == "" || len(role.Addresses) == 0 {
			x.t.Fatalf("the public address of %s is not noted: %+v", r.Name, role)
		}
	}
	x.wantCount("public addresses", "pvePublicIp", pgdoc.M{"nic": publicNIC}, public)
	x.wantCount("billed from the allocation", "cloudResource", pgdoc.M{"type": cloud.TypeFloatingIP}, public)
	if x.events(app, "SUCCESS") != 1 || x.events(app, "FAILURE") != 0 {
		x.t.Fatalf("audit events: %d and %d", x.events(app, "SUCCESS"), x.events(app, "FAILURE"))
	}
	var left int
	x.must(x.db.Pool.QueryRow(x.ctx, `SELECT count(*) FROM durable_job WHERE kind=$1 AND state<>'succeeded'`, durablejobs.AppRun).Scan(&left))
	if left != 0 {
		x.t.Fatalf("%d app jobs are left", left)
	}
	x.onceGone(app)
	x.unleaked()
}

var runSiteValues = pgdoc.M{"hostname": "www.example.org", "setup": runSetupMarker}

// The whole install of a public app, with and without a process that dies after each checkpoint.
func TestAppRunInstallPublic(t *testing.T) {
	for name, crash := range map[string]bool{"straight": false, "dies after each checkpoint": true} {
		t.Run(name, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			x.crashEachState = crash
			app := x.order(runSiteValues, false)
			a := x.running(app)
			x.installed(app, a)
			if !x.zone.has("www.example.org") || !x.open() {
				t.Fatalf("DNS %v, open %v", x.zone.has("www.example.org"), x.open())
			}
		})
	}
}

// A private app on DHCP needs no address the portal knows.
func TestAppRunInstallPrivateDHCP(t *testing.T) {
	x := newAppRunFixture(t, true, runManifest(t, "cache", false, "server"))
	x.crashEachState = true
	app := x.order(pgdoc.M{"setup": runSetupMarker}, false)
	a := x.running(app)
	x.installed(app, a)
	if a.Roles[0].PrivateIP != runPrivateDHCP {
		t.Fatalf("private address %q", a.Roles[0].PrivateIP)
	}
	x.wantCount("no address", "pvePublicIp", pgdoc.M{}, 0)
}

func TestAppRunInstallCloudName(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(pgdoc.M{"setup": runSetupMarker}, true)
	a := x.running(app)
	x.installed(app, a)
	if a.CloudName == "" || !x.site.has(a.CloudName) {
		t.Fatalf("the name of this cloud %q does not stand", a.CloudName)
	}
}

// Two roles run in order with rules between them, and nothing is open to anyone before every health is good.
func TestAppRunTwoRoles(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "pair", true, "store", "web:public"))
	x.px.script("health-exit", "1")
	app := x.order(runSiteValues, false)
	x.phase(app, "health")
	for range 5 {
		x.step(app)
	}
	if x.starts() != 1 || x.open() || x.zone.has("www.example.org") {
		t.Fatalf("before the first health: %d starts, open %v", x.starts(), x.open())
	}
	x.px.script("health-exit", "0")
	a := x.running(app)
	x.installed(app, a)
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	peers := 0
	for _, v := range x.px.vms {
		for _, r := range v.rules {
			for _, role := range a.Roles {
				for _, key := range []string{"source", "dest"} {
					if peer, _ := r[key].(string); role.PrivateIP != "" && strings.TrimSuffix(peer, "/32") == role.PrivateIP {
						peers++
					}
				}
			}
		}
	}
	if peers < 2 {
		t.Fatalf("%d rules between the roles", peers)
	}
}

// A record that stands at the name stays as it is and is left to do.
func TestAppRunDNSClash(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	x.zone.sets["www.example.org. A"] = []string{"198.51.100.200"}
	app := x.order(runSiteValues, false)
	a := x.running(app)
	if len(a.Todo) == 0 || !slices.Equal(x.zone.sets["www.example.org. A"], []string{"198.51.100.200"}) {
		t.Fatalf("todo %+v, zone %v", a.Todo, x.zone.sets)
	}
	// The page tells what the sweep finds, without another run.
	sweep := func(ip string) string {
		t.Helper()
		x.zone.mu.Lock()
		x.zone.sets["www.example.org. A"] = []string{ip}
		x.zone.mu.Unlock()
		x.exec(`UPDATE dns_name SET doc=doc||'{"checkedAt":null}'`)
		x.h.DNSNames().Sweep(x.ctx, dnsnames.InInternet)
		var page struct {
			Data struct {
				Todo []dnsnames.Item `json:"todo"`
			} `json:"data"`
		}
		x.must(json.Unmarshal([]byte(x.detail(app)), &page))
		if len(page.Data.Todo) != 1 || page.Data.Todo[0].ID != a.Todo[0].ID {
			t.Fatalf("the page lists %+v", page.Data.Todo)
		}
		return page.Data.Todo[0].State + " " + strings.Join(page.Data.Todo[0].Replace, " ")
	}
	if got := sweep("198.51.100.201"); !strings.HasSuffix(got, " 198.51.100.201") {
		t.Fatalf("after another value came: %s", got)
	}
	if got := sweep(a.Roles[0].PublicIP); got != dnsnames.Ready+" " {
		t.Fatalf("after the customer put the record there: %s", got)
	}
	if got := sweep("198.51.100.200"); !strings.HasSuffix(got, " 198.51.100.200") {
		t.Fatalf("after the record was changed back: %s", got)
	}
	item := a.Todo[0]
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{}, "replace": pgdoc.M{item.ID: item.Replace}}, 202)
	x.applied(app, "settings")
	if !slices.Equal(x.zone.sets["www.example.org. A"], []string{a.Roles[0].PublicIP}) || len(x.instance(app).Replace) != 0 {
		t.Fatal("the approved replacement was not applied exactly once")
	}
}

func TestAppRunScriptFails(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	x.px.script("apply-exit", "1")
	app := x.order(runSiteValues, false)
	x.until(app, "the script result checkpoint", true, func(*appRow) bool { return x.instance(app).Run.ApplyExit != nil })
	in := x.instance(app)
	form, _, err := x.h.appOpen(in)
	x.must(err)
	log, err := x.h.appKeys.Open(in.KeyID, in.Log, in.aad("log"))
	x.must(err)
	if _, found := form["setup"]; found || strings.Contains(string(log), runSetupMarker) || !strings.Contains(string(log), runGuestMarker) {
		t.Fatal("the result checkpoint did not scrub the once input and seal the redacted tail")
	}
	if _, err := os.Stat(x.guests()[0].Guest.Path("/run/proxcloud-app/once/setup")); err != nil {
		t.Fatal("guest cleanup ran before the result checkpoint")
	}
	x.failed(app)
	x.onceGone(app)
	x.unleaked()
	if x.starts() != 1 || x.open() || x.zone.has("www.example.org") || x.events(app, "FAILURE") != 1 || x.events(app, "SUCCESS") != 0 {
		t.Fatalf("after exit 1: %d starts, open %v, %d failures", x.starts(), x.open(), x.events(app, "FAILURE"))
	}
}

// Every phase ends as failed after its time.
func TestAppRunPhaseTimes(t *testing.T) {
	for _, phase := range []string{"server", "rules", "boot", "address", "name", "certificate", "apply", "health", "open", "dns"} {
		t.Run(phase, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			cloudName := phase == "name"
			values := runSiteValues
			if cloudName {
				values = pgdoc.M{"setup": runSetupMarker}
			}
			app := x.order(values, cloudName)
			if phase != "server" {
				x.until(app, "phase "+phase, phase != "certificate", func(*appRow) bool { return x.instance(app).Run.Phase == phase })
			}
			x.age(app, 30*24*time.Hour)
			x.due()
			for i := 0; i < 5 && x.app(app).Status != "FAILED"; i++ {
				// The server job does not run: what is waited for does not come.
				if _, err := x.claim(); err != nil {
					t.Logf("claim: %v", err)
				}
			}
			a := x.app(app)
			if a.Status != "FAILED" {
				t.Fatalf("after its time: %s %q", a.Status, a.Message)
			}
		})
	}
}

// A provider that does not answer in a phase is no failure.
func TestAppRunProviderAway(t *testing.T) {
	for _, phase := range []string{"rules", "boot", "address", "apply", "health", "open"} {
		t.Run(phase, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			app := x.order(runSiteValues, false)
			x.phase(app, phase)
			x.px.mu.Lock()
			x.px.fail = func(*http.Request) bool { return true }
			x.px.mu.Unlock()
			for range 4 {
				_, _ = x.claim()
				if a := x.app(app); a.Status == "FAILED" {
					t.Fatalf("a provider that does not answer failed the run: %q", a.Message)
				}
			}
			x.px.mu.Lock()
			x.px.fail = nil
			x.px.mu.Unlock()
			x.installed(app, x.running(app))
		})
	}
}

func TestAppRunFirewallOff(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.phase(app, "rules")
	const options = "/api2/json/cluster/firewall/options"
	x.fake.set(func(f *buildFake) { f.reads[options] = pgdoc.M{"enable": 0} })
	for range 8 {
		x.step(app)
	}
	if x.starts() != 0 {
		t.Fatal("apply started with the firewall off")
	}
	x.fake.set(func(f *buildFake) { f.reads[options] = pgdoc.M{"enable": 1} })
	x.set("externalService", "svc", pgdoc.M{"config.network.blockedCidrs": []string{runSetupMarker}})
	x.step(app)
	if !strings.Contains(x.logs(), "app_invalid_blocked_networks") || strings.Contains(x.logs(), runSetupMarker) {
		t.Fatal("expected a safe reason for the invalid network")
	}
	x.set("externalService", "svc", pgdoc.M{"config.network.blockedCidrs": []string{"2001:db8::1"}})
	x.installed(app, x.running(app))
}

// A suspended project, or one whose deletion is scheduled and taken back, costs nothing and no time.
func TestAppRunHeld(t *testing.T) {
	for _, tc := range []struct{ phase, status string }{
		{"server", StatusDisabled}, {"rules", StatusDisabled}, {"boot", StatusDisabled}, {"address", StatusDisabled},
		{"certificate", StatusDisabled}, {"apply", StatusDisabled}, {"health", StatusDisabled}, {"open", StatusDisabled},
		{"dns", StatusDisabled}, {"apply", StatusScheduledForDeletion},
	} {
		t.Run(tc.phase+" "+tc.status, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			app := x.order(runSiteValues, false)
			if tc.phase != "server" {
				x.until(app, "phase "+tc.phase, tc.phase != "certificate", func(*appRow) bool { return x.instance(app).Run.Phase == tc.phase })
			}
			x.set("project", "p1", pgdoc.M{"status": tc.status})
			if tc.phase == "server" {
				x.build() // the server job is refused before its first clone
			}
			time.Sleep(200 * time.Millisecond) // a script that runs ends by itself
			before, starts := x.px.count(), x.starts()
			for range 3 {
				_, err := x.claim()
				x.must(err)
			}
			x.age(app, 30*24*time.Hour)
			_, err := x.claim()
			x.must(err)
			if a := x.app(app); a.Status == "FAILED" || x.px.count() != before || x.starts() != starts {
				t.Fatalf("while held: %s, %d requests, %d starts", a.Status, x.px.count()-before, x.starts()-starts)
			}
			x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
			a := x.running(app)
			if len(x.fake.pool("pc-p1")) != 1 || x.maxVMs != 1 || !a.Installed {
				t.Fatalf("after the hold: %d VMs", len(x.fake.pool("pc-p1")))
			}
			x.wantCount("public addresses", "pvePublicIp", pgdoc.M{"nic": publicNIC}, 1)
		})
	}
}

func TestAppRunWaitsForBackup(t *testing.T) {
	x := newAppRunFixture(t, true, runManifest(t, "cache", false, "server"))
	app := x.order(pgdoc.M{"setup": runSetupMarker}, false)
	x.until(app, "the first script start", false, func(*appRow) bool { return x.starts() == 1 })
	r := x.app(app).Roles[0]
	id, err := strconv.Atoi(r.ServerID)
	x.must(err)
	x.fake.set(func(f *buildFake) { f.vms[id].lock = "backup" })
	x.age(app, 16*time.Minute)
	x.step(app)
	if x.instance(app).Run.ApplyExit != nil {
		t.Fatal("recorded a timeout instead of waiting to read the guest result")
	}
	x.fake.set(func(f *buildFake) { f.vms[id].lock = "" })
	x.phase(app, "health")
	_, release, err := x.h.admitRebuildWait(x.ctx, 0, "p1", "svc", r.ServerID)
	x.must(err)
	x.age(app, 11*time.Minute) // the first blocked health check is already past its deadline
	x.step(app)
	x.age(app, 16*time.Minute)
	x.step(app)
	release()
	x.running(app)
	if x.starts() != 1 {
		t.Fatal("the successful script ran again after the backup")
	}
}

// A firewall step writes the rules of every role, so it waits for the server of each, not only of the first.
func TestAppRunRulesWaitForEveryServer(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "pair", true, "store", "web:public"))
	app := x.order(runSiteValues, false)
	x.phase(app, "open")
	r := x.app(app).Roles[1]
	id, err := strconv.Atoi(r.ServerID)
	x.must(err)
	x.fake.set(func(f *buildFake) { f.vms[id].lock = "backup" })
	x.age(app, 11*time.Minute)
	x.step(app)
	if run := x.instance(app).Run; run.Phase != "open" || run.BusyAt.IsZero() {
		t.Fatalf("the run did not wait for the second server: %+v", run)
	}
	x.fake.set(func(f *buildFake) { f.vms[id].lock = "" })
	x.set("cloudResource", r.ServerRowID, pgdoc.M{"pausedBySuspension": true})
	x.step(app)
	if x.instance(app).Run.HeldAt.IsZero() {
		t.Fatal("the run did not wait for the second server to resume")
	}
	x.set("cloudResource", r.ServerRowID, pgdoc.M{"pausedBySuspension": false})
	x.running(app)
}

func TestAppRunBusyWaitIsBounded(t *testing.T) {
	x := newAppRunFixture(t, true, runManifest(t, "cache", false, "server"))
	app := x.order(pgdoc.M{"setup": runSetupMarker}, false)
	x.phase(app, "health")
	id, err := strconv.Atoi(x.app(app).Roles[0].ServerID)
	x.must(err)
	x.fake.set(func(f *buildFake) { f.vms[id].lock = "backup" })
	x.step(app)
	x.age(app, 3*time.Hour)
	x.failed(app)
}

func TestAppRunWaitsForServerResume(t *testing.T) {
	x := newAppRunFixture(t, true, runManifest(t, "cache", false, "server"))
	app := x.order(pgdoc.M{"setup": runSetupMarker}, false)
	x.until(app, "the first script start", false, func(*appRow) bool { return x.starts() == 1 })
	r := x.app(app).Roles[0]
	id, err := strconv.Atoi(r.ServerID)
	x.must(err)
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	x.fake.set(func(f *buildFake) { f.vms[id].status = "paused" })
	x.set("cloudResource", r.ServerRowID, pgdoc.M{"pausedBySuspension": true})
	x.step(app)
	// The project is enabled again but the first resume was refused.
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	x.step(app)
	x.age(app, 16*time.Minute)
	x.step(app)
	if run := x.instance(app).Run; run.HeldAt.IsZero() || run.ApplyExit != nil {
		t.Fatal("the run resumed before its server")
	}
	x.fake.set(func(f *buildFake) { f.vms[id].status = "running" })
	x.set("cloudResource", r.ServerRowID, pgdoc.M{"pausedBySuspension": false})
	x.running(app)
	if x.starts() != 1 {
		t.Fatal("the script ran twice")
	}
}

func TestAppRunResumesAtClosedLocation(t *testing.T) {
	for _, tc := range []struct {
		status string
		code   int
	}{{"DISABLED", 503}, {"PUBLIC", 403}} {
		t.Run(tc.status, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			app := x.order(runSiteValues, false)
			original := x.app(app).Roles[0].ServerRowID
			x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
			x.build() // project_refused before the clone
			_, err := x.claim()
			x.must(err)
			x.set("externalService", "svc", pgdoc.M{"status": tc.status, "config.notOffered": []string{"compute"}})
			x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
			a := x.failed(app)
			retry := x.change(app, "RETRY", nil, tc.code)
			if a.Roles[0].ServerRowID != original || !strings.Contains(retry, a.Message) {
				t.Fatalf("resumed install: %s %q, server %s", a.Status, a.Message, a.Roles[0].ServerRowID)
			}
			x.wantCount("failed server", "cloudResource", pgdoc.M{"_id": original, "data.createFailure": "project_refused"}, 1)
		})
	}
}

func TestAppRunScriptTimesOutWhileHeld(t *testing.T) {
	x := newAppRunFixture(t, true, runManifest(t, "cache", false, "server"))
	app := x.order(pgdoc.M{"setup": runSetupMarker}, false)
	x.until(app, "the first script start", false, func(*appRow) bool { return x.starts() == 1 })
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	_, err := x.claim()
	x.must(err)
	g := x.guests()[0]
	path := "stub/unit-" + g.starts()[0]
	// Let the fake unit exit before replacing its result with a systemd timeout.
	for end := time.Now().Add(2 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		raw, err := os.ReadFile(g.Guest.Path(path))
		x.must(err)
		if strings.Contains(string(raw), "ActiveState=active") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the fake script did not finish")
		}
	}
	g.Guest.Write(path, "LoadState=loaded\nActiveState=failed\nResult=timeout\nExecMainCode=2\nExecMainStatus=15\n")
	x.age(app, 30*24*time.Hour)
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	x.running(app)
	x.onceGone(app)
	if names := g.starts(); len(names) != 2 || names[0] == names[1] || x.events(app, "SUCCESS") != 1 {
		t.Fatalf("expected a second attempt and one successful run, got %v", names)
	}
}

// A project on its way out ends the job, and nothing more is done.
func TestAppRunProjectDeleting(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.phase(app, "apply")
	x.set("project", "p1", pgdoc.M{"status": StatusDeleteInProgress})
	before := x.px.count()
	_, err := x.claim()
	x.must(err)
	did, err := x.claim()
	x.must(err)
	if did || x.px.count() != before {
		t.Fatalf("the job goes on: %v, %d requests", did, x.px.count()-before)
	}
}

// A claim reads nothing before it holds the app's lock, and no step follows a delete.
func TestAppRunDelete(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.phase(app, "apply")

	_, release, held, err := x.h.appLock(x.ctx, app.id, 0)
	x.must(err)
	if !held {
		t.Fatal("the lock is busy")
	}
	before, state := x.px.count(), x.state(app)
	did, err := x.claim()
	x.must(err)
	if !did || x.px.count() != before || x.state(app) != state {
		t.Fatalf("a step without the lock: %v, %d requests", did, x.px.count()-before)
	}
	release()

	// A delete while a claim is at work waits for it.
	arrived, free := make(chan struct{}), make(chan struct{})
	var once, unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(free) }) }
	defer unblock()
	x.px.mu.Lock()
	x.px.fail = func(r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/agent/") {
			once.Do(func() { close(arrived); <-free })
		}
		return false
	}
	x.px.mu.Unlock()
	x.due()
	claimed := make(chan error, 1)
	go func() {
		_, err := x.first.RunOnce(context.WithoutCancel(x.ctx))
		claimed <- err
	}()
	select {
	case <-arrived:
	case err := <-claimed:
		t.Fatalf("the claim reached no guest: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the claim did not reach the guest")
	}
	deleted := make(chan *httptest.ResponseRecorder, 1)
	go func() { deleted <- x.del(x.h2, "p1", app, &httpx.RequestContext{Sub: "alice"}) }()
	select {
	case w := <-deleted:
		t.Fatalf("the delete did not wait: %d %s", w.Code, w.Body)
	case <-time.After(500 * time.Millisecond):
	}
	unblock()
	x.must(<-claimed)
	if w := <-deleted; w.Code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	x.px.mu.Lock()
	x.px.fail = nil
	x.px.mu.Unlock()
	before = x.px.count()
	_, err = x.claim()
	x.must(err)
	if x.px.count() != before || len(x.fake.pool("pc-p1")) != 0 {
		t.Fatalf("a step after the delete: %d requests", x.px.count()-before)
	}
	x.wantCount("the app", "cloudResource", pgdoc.M{"_id": app.row.ID}, 0)
	x.wantCount("its addresses", "pvePublicIp", pgdoc.M{}, 0)
}

// The number of the app's server holds another VM: nothing is done to it.
func TestAppRunOtherVM(t *testing.T) {
	for _, phase := range []string{"address", "apply"} {
		t.Run(phase, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			app := x.order(runSiteValues, false)
			x.phase(app, phase)
			id, err := strconv.Atoi(x.app(app).Roles[0].ServerID)
			x.must(err)
			x.fake.set(func(f *buildFake) { f.vms[id].uuid = "00000000-0000-4000-a000-000000000001" })
			x.set("cloudResource", x.app(app).Roles[0].ServerRowID, pgdoc.M{"pausedBySuspension": true})
			starts := x.starts()
			addresses := x.count("pvePublicIp", pgdoc.M{"nic": publicNIC})
			before := x.px.count()
			for range 6 {
				_, _ = x.claim()
			}
			x.px.mu.Lock()
			for _, r := range x.px.requests[before:] {
				if !strings.HasPrefix(r, "GET ") && strings.Contains(r, "/qemu/"+strconv.Itoa(id)+"/") {
					t.Errorf("sent to another VM: %s", r)
				}
			}
			x.px.mu.Unlock()
			if x.starts() != starts || x.count("pvePublicIp", pgdoc.M{"nic": publicNIC}) != addresses || x.app(app).Status != "FAILED" {
				t.Fatalf("another VM got the app: %+v", x.app(app))
			}
		})
	}
}

func TestAppRunRecoveredAddress(t *testing.T) {
	for name, older := range map[string]bool{"taken by the create": false, "taken by the attach of an older app": true} {
		t.Run(name, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			app := x.order(runSiteValues, false)
			recovered := 1
			if older { // its public address is not on record
				recovered = 2
				a := x.app(app)
				a.Roles[0].Addresses = nil
				x.must(x.h.appSave(x.ctx, app.row, a))
				x.exec(`DELETE FROM "pvePublicIp"`)
				x.exec(`DELETE FROM "cloudResource" WHERE doc->>'type'='FLOATING_IP'`)
			}
			x.phase(app, "address")
			a := x.app(app)
			r := a.Roles[0]
			server, err := x.h.cloud.FindByID(x.ctx, r.ServerRowID)
			x.must(err)
			ps, err := x.h.pveFor(x.es)
			x.must(err)
			x.must(x.h.appClaimAddress(x.ctx, x.es, a, r.Name))
			ip, err := x.h.appAttachPublic(x.ctx, ps, x.es, &Project{ID: "p1"}, server, r, "internet")
			x.must(err)
			// The restored database predates the public attach, and its private allocation has no server row ID.
			if older {
				_, err = x.db.C("pvePublicIp").DeleteByID(x.ctx, ip.ID)
			} else {
				_, err = x.db.C("pvePublicIp").SetByID(x.ctx, ip.ID, pgdoc.M{"serverId": appAddressOwner(a.ID, r.Name)}, []string{"rowId"})
			}
			x.must(err)
			_, err = x.db.C("pvePublicIp").SetByID(x.ctx, r.Addresses[len(r.Addresses)-1].ID, nil, []string{"rowId"})
			x.must(err)
			x.age(app, time.Hour)
			x.failed(app)
			id, err := strconv.Atoi(r.ServerID)
			x.must(err)
			shown, err := ps.CurrentGuestAddresses(x.ctx, "pve1", id)
			x.must(err)
			for _, a := range shown {
				if a.UUID != r.UUID {
					t.Fatal("the app's VM changed")
				}
				_, _, err := x.h.publicIPs.Claim(x.ctx, PublicIP{ProjectID: "p1", ServiceID: "svc", ServerID: r.ServerID, RowID: server.ID,
					NetworkID: a.Network, NIC: a.NIC, IP: a.IP, Prefix: a.Prefix}, func(ctx context.Context) (bool, error) { return ps.HasGuestAddress(ctx, a) })
				x.must(err)
			}
			x.wantCount("recovered addresses", "pvePublicIp", pgdoc.M{"rowId": server.ID}, recovered)
			x.change(app, "RETRY", nil, 202)
			if got := x.running(app).Roles[0].PublicIP; got != ip.IP {
				t.Fatalf("recovered address %q, want %q", got, ip.IP)
			}
			x.wantCount("no second public allocation", "pvePublicIp", pgdoc.M{"nic": publicNIC}, 1)
		})
	}
}

func TestAppRunLeavesUnownedAddress(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.phase(app, "address")
	server := x.app(app).Roles[0].ServerID
	const id = "svc/internet/203.0.113.99"
	at := time.Now().Add(-time.Hour)
	x.must(x.db.C("pvePublicIp").Upsert(x.ctx, id, PublicIP{ID: id, ServiceID: "svc", NetworkID: "internet", IP: "203.0.113.99", ProjectID: "p1", ServerID: server, NIC: publicNIC, CreatedAt: &at}))
	before := x.px.count()
	if a := x.failed(app); a.Message != appOperatorSays || a.Roles[0].PublicIP != "" {
		t.Fatalf("a legacy allocation was taken over: %s", a.Message)
	}
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	for _, r := range x.px.requests[before:] {
		if !strings.HasPrefix(r, "GET ") {
			t.Errorf("sent a provider write: %s", r)
		}
	}
	x.wantCount("the unowned address stays", "pvePublicIp", pgdoc.M{"_id": id}, 1)
}

// A create that certainly left nothing is ordered again by a new run, not by the one that saw it fail.
func TestAppRunServerFailed(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	x.fake.set(func(f *buildFake) { f.lose = func(int) string { return "clone failed: no space" } })
	app := x.order(runSiteValues, false)
	x.failed(app)
	if len(x.fake.pool("pc-p1")) != 0 || x.events(app, "FAILURE") != 1 {
		t.Fatal("the failed create left a VM or no event")
	}
	x.fake.set(func(f *buildFake) { f.lose = nil })
	x.change(app, "RETRY", nil, 202)
	held := x.held("p1")
	a := x.running(app)
	if len(x.fake.pool("pc-p1")) != 1 || x.maxVMs != 1 || !a.Installed {
		t.Fatalf("%d VMs", len(x.fake.pool("pc-p1")))
	}
	x.same(held) // the second server got the address that the create took
}

// A stopped job's replacement clone can get the same VMID. It must not inherit two private addresses.
func TestAppRunResumesAfterDestroy(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	server, err := x.h.cloud.FindByID(x.ctx, x.app(app).Roles[0].ServerRowID)
	x.must(err)
	name := pve.NewBuildName()
	now := time.Now().UTC()
	x.set("pveServerBuild", server.ExternalID, pgdoc.M{"buildName": name, "vmid": 500, "uuidBuild": name,
		"uuid": "00000000-0000-4000-8000-000000000500", "started": now})
	_, err = x.db.C("pvePublicIp").InsertOne(x.ctx, PublicIP{ID: "svc/net1/198.51.100.10", ProjectID: "p1", ServiceID: "svc", NetworkID: "net1",
		NIC: privateNIC, IP: "198.51.100.10", CreatedAt: &now, ServerID: "500", RowID: server.ID})
	x.must(err)
	x.running(app)
	x.wantCount("one private address", "pvePublicIp", pgdoc.M{"rowId": server.ID, "nic": privateNIC}, 1)
}

func TestAppRunRetryWaitsAfterCloneRefusal(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.px.mu.Lock()
	x.px.fail = func(r *http.Request) bool {
		return r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/clone")
	}
	x.px.mu.Unlock()
	old := x.failed(app).Roles[0].ServerRowID
	x.px.mu.Lock()
	x.px.fail = nil
	x.px.mu.Unlock()
	x.change(app, "RETRY", nil, 202)
	if a := x.step(app); a.Status != "INSTALLING" || a.Roles[0].ServerRowID != old {
		t.Fatalf("retry during grace: %s %q, server %s", a.Status, a.Message, a.Roles[0].ServerRowID)
	}
	x.set("cloudResource", old, pgdoc.M{"data.createBuild.started": time.Now().UTC().Add(-pve.BuildingGrace() - time.Minute)})
	if a := x.step(app); a.Roles[0].ServerRowID == old {
		t.Fatalf("no replacement after grace: %s %q", a.Status, a.Message)
	}
	x.running(app)
}

// The answer to a clone was lost: while the first VM may exist there is no second one.
func TestAppRunCloneAnswerLost(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.px.mu.Lock()
	x.px.lose = true
	x.px.mu.Unlock()
	x.build()
	x.px.mu.Lock()
	x.px.lose = false
	x.px.mu.Unlock()
	ended := func(a *appRow) bool { return a.Status == "RUNNING" || a.Status == "FAILED" }
	a := x.until(app, "an end", true, ended)
	if a.Status == "FAILED" {
		x.change(app, "RETRY", nil, 202)
		for range 20 {
			x.step(app)
		}
	}
	if x.maxVMs > 1 || len(x.fake.pool("pc-p1")) > 1 {
		t.Fatalf("a second VM: at most %d", x.maxVMs)
	}
}

// A job that died without ending its run leaves the app failed, not installing for ever.
func TestAppRunDeadJob(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.exec(`UPDATE durable_job SET state='dead', finished_at=clock_timestamp(), last_error='lease_expired' WHERE kind=$1`, durablejobs.AppRun)
	did, err := x.first.CleanupDead(x.ctx)
	x.must(err)
	if a := x.app(app); !did || a.Status != "FAILED" || a.Message == "" {
		t.Fatalf("%v %s %q", did, a.Status, a.Message)
	}
	did, err = x.second.CleanupDead(x.ctx)
	x.must(err)
	if did {
		t.Fatal("cleaned up twice")
	}
}
