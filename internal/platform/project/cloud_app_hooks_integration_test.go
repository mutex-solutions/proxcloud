//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const hookMarker = "hook-error-marker-3b8"

// fakeAppHook counts its calls and answers as the test says. It is the same on both replicas.
type fakeAppHook struct {
	mu       sync.Mutex
	calls    map[string]int
	checks   []appHookCheck
	problems []apps.Problem
	node     string
	version  string           // AfterRun changes what is in effect to this one, in place
	fail     map[string]error // by method
}

func (f *fakeAppHook) call(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[name]++
	return f.fail[name]
}

func (f *fakeAppHook) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// took returns the calls since the last time.
func (f *fakeAppHook) took() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = map[string]int{}
	return calls
}

func (f *fakeAppHook) hook(vpn bool) appHook {
	return appHook{
		Check: func(_ context.Context, c appHookCheck) (appHookChecked, error) {
			err := f.call("Check")
			f.mu.Lock()
			defer f.mu.Unlock()
			f.checks = append(f.checks, c)
			out := appHookChecked{Problems: f.problems, Node: f.node}
			if vpn {
				out.VPN = &vpnCheckData{Networks: []vpnNetwork{{ID: c.NetworkID, Name: "office", CIDRs: []string{"198.51.100.0/24"}}}, StrandedNodes: []string{}}
			}
			return out, err
		},
		Rules: func(_ context.Context, _ *appRow, _ *appInstance, role string) ([]pve.FirewallRule, error) {
			return []pve.FirewallRule{{Type: "in", Action: "ACCEPT", Proto: "udp", DPort: "41641", Source: "192.0.2.77", Enable: 1}}, f.call("Rules")
		},
		BeforeApply: func(context.Context, *cloud.CloudResource, *appRow, *appInstance) (map[string]string, error) {
			err := f.call("BeforeApply")
			if !vpn {
				return nil, err
			}
			return map[string]string{"FORM_NETWORKS": "198.51.100.0/24", "FORM_PREPARED": "false"}, err
		},
		AfterRun: func(_ context.Context, _ *cloud.CloudResource, a *appRow, in *appInstance) error {
			if f.version != "" {
				a.VPN.AppliedVersion, in.VPN.Device = f.version, f.version
				return f.call("AfterRun")
			}
			a.VPN = &vpnRow{AppliedNetworkIDs: []string{"n"}, AppliedCIDRs: []string{"198.51.100.0/24"}, AppliedVersion: a.Version}
			in.VPN = &vpnRuntime{Device: "router"}
			return f.call("AfterRun")
		},
		View: func(_ context.Context, _ *cloud.CloudResource, a *appRow, _ *appInstance) (appHookView, error) {
			v := appHookView{Todo: []dnsnames.Item{{ID: "approve", Kind: "vpn", Title: "Approve the routes", State: "todo"}}}
			if vpn {
				v.VPN = &vpnViewData{Mode: strings.TrimPrefix(a.App, "vpn-"), CanSignIn: true}
			}
			return v, f.call("View")
		},
		Forget: func(_ context.Context, projectID, appID string) error {
			if projectID != "p1" {
				return errors.New("another project")
			}
			return f.call("Forget")
		},
	}
}

func newHookFixture(t *testing.T, key string, catalog map[string]*apps.Bundle) (*appRunFixture, *fakeAppHook) {
	t.Helper()
	x := newAppRunFixture(t, false, catalog)
	f := &fakeAppHook{calls: map[string]int{}, fail: map[string]error{}}
	for _, h := range []*Handler{x.h, x.h2} {
		h.appHooks[key] = f.hook(key != "mail")
	}
	return x, f
}

func (x *appRunFixture) netRow() string {
	x.t.Helper()
	row, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", "net1")
	x.must(err)
	return row.ID
}

// call is an HTTPS request of sub. "reader" and "manager" use project tokens without api_access.
func (x *appRunFixture) call(sub, method, path string, body any) *httptest.ResponseRecorder {
	x.t.Helper()
	raw, err := json.Marshal(body)
	x.must(err)
	rc := &httpx.RequestContext{Sub: sub}
	if sub == "reader" || sub == "manager" {
		level := "read"
		if sub == "manager" {
			level = "manage"
		}
		rc = &httpx.RequestContext{Sub: "alice", ProjectToken: &httpx.ProjectToken{ProjectID: "p1", Level: level, ReadRequest: method == http.MethodGet}}
	}
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, "https://example.org/project/"+path, strings.NewReader(string(raw)))
	x.router.ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, rc)))
	if strings.Contains(w.Body.String(), hookMarker) {
		x.t.Fatalf("%s %s: the answer has the hook's error", method, path)
	}
	return w
}

// noOrder fails if a refused create left anything or asked Proxmox to change something.
func (x *appRunFixture) noOrder() {
	x.t.Helper()
	x.wantCount("no order", "cloudResource", pgdoc.M{"type": pgdoc.M{"$in": []string{cloud.TypeApp, cloud.TypeServer}}}, 0)
	for _, table := range []string{"app_instance", "pvePublicIp", "pveServerBuild", "pveQuotaReservation"} {
		x.wantCount("no order", table, pgdoc.M{}, 0)
	}
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	for _, r := range x.px.requests {
		if !strings.HasPrefix(r, "GET ") {
			x.t.Fatalf("a refused order sent %s", r)
		}
	}
}

func (x *appRunFixture) noMarker() {
	x.t.Helper()
	for _, table := range []string{"auditEvent", "cloudResource", "app_instance", "durable_job"} {
		var n int
		x.must(x.db.Pool.QueryRow(x.ctx, `SELECT count(*) FROM "`+table+`" t WHERE t::text LIKE '%'||$1||'%'`, hookMarker).Scan(&n))
		if n != 0 {
			x.t.Errorf("the hook's error stands in %s", table)
		}
	}
	if strings.Contains(x.logs(), hookMarker) {
		x.t.Error("the hook's error stands in the log")
	}
}

func (x *appRunFixture) forgotten(app *testApp) {
	x.t.Helper()
	x.wantCount("deleted", "cloudResource", pgdoc.M{"_id": app.row.ID}, 0)
	x.wantCount("deleted", "app_instance", pgdoc.M{"_id": app.id}, 0)
}

func vpnOrder(x *appRunFixture) (create, check pgdoc.M, data pgdoc.M) {
	data = pgdoc.M{"app": x.appName, "version": "1.0.0", "name": "Office", "networkId": "net1",
		"values": pgdoc.M{"setup": runSetupMarker, "networks": []string{x.netRow()}}}
	return pgdoc.M{"type": "APP", "data": data}, pgdoc.M{"serviceId": "svc", "data": data}, data
}

// Without the whole of its hook a VPN is no app of this release: nobody sees, switches on or orders it.
func TestAppHookIncomplete(t *testing.T) {
	x, f := newHookFixture(t, "vpn-networks/vpn-tailscale", runManifest(t, "vpn-tailscale", false, "router"))
	create, check, _ := vpnOrder(x)
	whole := f.hook(true)
	hooks := map[string]map[string]appHook{"no hook": {}, "the hook of the other way": {"vpn-networks/vpn-headscale": whole}, "not by its name": {"vpn-networks": whole}}
	for _, name := range []string{"Check", "Rules", "BeforeApply", "AfterRun", "View"} {
		k := whole
		field := reflect.ValueOf(&k).Elem().FieldByName(name)
		field.SetZero()
		hooks["no "+name] = map[string]appHook{"vpn-networks/vpn-tailscale": k}
	}
	for name, set := range hooks {
		x.h.appHooks = set
		before := x.px.count()
		if w := x.call("alice", "GET", "p1/apps", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"apps":[]`) {
			t.Errorf("%s: list %d %s", name, w.Code, w.Body)
		}
		if w := x.call("alice", "POST", "p1/apps/check", check); w.Code != 404 {
			t.Errorf("%s: check %d %s", name, w.Code, w.Body)
		}
		if w := x.call("alice", "POST", "p1/cloud", create); w.Code != 404 {
			t.Errorf("%s: create %d %s", name, w.Code, w.Body)
		}
		if x.px.count() != before {
			t.Errorf("%s: a customer's request reached Proxmox", name)
		}
		if views, err := x.h.AppCatalogue(x.ctx); err != nil || len(views) != 0 {
			t.Errorf("%s: %d apps for the operator, %v", name, len(views), err)
		}
		if err := x.h.SetAppOffer(x.ctx, x.appName, true, "op"); !errors.Is(err, errNoApp) {
			t.Errorf("%s: switched on: %v", name, err)
		}
	}
	if len(f.took()) != 0 {
		t.Fatal("an app that is none called its hook")
	}
	x.noOrder()
	x.h.appHooks = map[string]appHook{"vpn-networks/vpn-tailscale": whole}
	if w := x.call("alice", "GET", "p1/apps", nil); !strings.Contains(w.Body.String(), `"group":"vpn"`) {
		t.Fatalf("with its hook: %s", w.Body)
	}
	if views, err := x.h.AppCatalogue(x.ctx); err != nil || len(views) != 1 {
		t.Fatalf("%d apps for the operator, %v", len(views), err)
	}
	x.must(x.h.SetAppOffer(x.ctx, x.appName, true, "op"))
}

func TestAppHookCheck(t *testing.T) {
	x, f := newHookFixture(t, "vpn-networks/vpn-tailscale", runManifest(t, "vpn-tailscale", false, "router"))
	create, check, data := vpnOrder(x)
	net := x.netRow()

	// Somebody of no project of theirs gets no answer that Proxmox or the hook had a part in.
	for _, path := range []string{"p2/apps/check", "p2/cloud"} {
		body := check
		if strings.HasSuffix(path, "cloud") {
			body = create
		}
		if w := x.call("alice", "POST", path, body); w.Code != 403 && w.Code != 404 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	if x.px.count() != 0 || len(f.took()) != 0 {
		t.Fatal("another project's order reached Proxmox or the hook")
	}

	// The form asks before a network is chosen, and learns which there are.
	values := data["values"].(pgdoc.M)
	delete(values, "networks")
	w := x.call("alice", "POST", "p1/apps/check", check)
	var got struct{ Data appOrder }
	x.must(json.Unmarshal(w.Body.Bytes(), &got))
	if w.Code != 200 || got.Data.VPN == nil || len(got.Data.VPN.Networks) != 1 || got.Data.VPN.Networks[0].ID != net ||
		!slices.ContainsFunc(got.Data.Problems, func(p apps.Problem) bool { return p.Field == "networks" }) {
		t.Fatalf("no network chosen: %d %s", w.Code, w.Body)
	}
	if c := f.checks[0]; c.Project.ID != "p1" || c.Service.ID != "svc" || c.Manifest.Name != x.appName || c.NetworkID != net || c.Bridge != "net1" || f.took()["Check"] != 1 {
		t.Fatalf("the hook was asked with %+v", c)
	}
	values["networks"] = []string{net}

	// What the hook finds stops a create, and its error is never told.
	refused := func(what string, status int, says string) {
		t.Helper()
		if w := x.call("alice", "POST", "p1/cloud", create); w.Code != status || !strings.Contains(w.Body.String(), says) {
			t.Fatalf("%s: %d %s", what, w.Code, w.Body)
		}
		x.noOrder()
	}
	f.set(func() { f.problems = []apps.Problem{{Field: "networks", Message: "Network office cannot be reached."}} })
	refused("a problem", 400, "Network office cannot be reached.")
	f.set(func() { f.problems, f.fail["Check"] = nil, errors.New(hookMarker) })
	refused("an error", 503, "could not be checked right now")
	if w := x.call("alice", "POST", "p1/apps/check", check); w.Code != 503 {
		t.Fatalf("check: %d %s", w.Code, w.Body)
	}
	f.set(func() {
		f.fail["Check"] = httpx.NewError(409, 409, "Two networks overlap.").WithCause(errors.New(hookMarker))
	})
	refused("a refusal with its cause", 409, "Two networks overlap.")
	f.set(func() { f.fail = map[string]error{} })

	// No SSH key gets into a VPN, and its server goes where the hook says or nowhere.
	data["keyName"] = "personal"
	refused("an SSH key", 400, "takes no SSH key")
	delete(data, "keyName")
	f.set(func() { f.node = "absent" })
	refused("a node that is not there", 409, "")
	x.noMarker()
}

// The whole life of a VPN with a hook: each phase is called once, and its data is stored with the run.
func TestAppHookVPN(t *testing.T) {
	x, f := newHookFixture(t, "vpn-networks/vpn-tailscale", runManifest(t, "vpn-tailscale", false, "router"))
	net := x.netRow()
	app := x.order(pgdoc.M{"setup": runSetupMarker, "networks": []string{net}}, false)
	x.phase(app, "dns")
	if got := f.took(); !maps.Equal(got, map[string]int{"Check": 2, "Rules": 2, "BeforeApply": 1}) {
		t.Fatalf("before the end: %v", got)
	}
	// What a failed AfterRun put in memory is not stored.
	f.set(func() { f.fail["AfterRun"] = errors.New(hookMarker) })
	a := x.step(app)
	if in := x.instance(app); f.took()["AfterRun"] != 1 || a.VPN != nil || in.VPN != nil || in.Run.Phase != "dns" || a.Status == "RUNNING" {
		t.Fatalf("after a failed AfterRun: %+v, %s", a, in.Run.Phase)
	}
	f.set(func() { f.fail = map[string]error{} })
	a = x.running(app)
	in := x.instance(app)
	if got := f.took(); !maps.Equal(got, map[string]int{"AfterRun": 1}) {
		t.Fatalf("at the end: %v", got)
	}
	if a.VPN == nil || !slices.Equal(a.VPN.AppliedCIDRs, []string{"198.51.100.0/24"}) || a.VPN.AppliedVersion != "1.0.0" || in.VPN == nil || in.VPN.Device != "router" {
		t.Fatalf("the last checkpoint does not have what the hook applied: %+v %+v", a.VPN, in.VPN)
	}
	// Another run whose AfterRun finds another VM fails for good, and what the good one left in effect stands.
	f.set(func() { f.version, f.fail["AfterRun"] = "9.9.9", pve.ErrOtherVM })
	x.change(app, "RETRY", nil, 202)
	if a = x.failed(app); !strings.HasPrefix(a.Message, appOperatorSays) || a.VPN == nil || a.VPN.AppliedVersion != "1.0.0" || f.took()["AfterRun"] != 1 {
		t.Fatalf("after an AfterRun with another VM: %q %+v", a.Message, a.VPN)
	}
	if in = x.instance(app); in.VPN == nil || in.VPN.Device != "router" {
		t.Fatalf("the runtime after an AfterRun with another VM: %+v", in.VPN)
	}
	f.set(func() { f.version, f.fail = "", map[string]error{} })
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"networks": []string{net}}}, 202)
	x.running(app)
	f.took()
	x.onceGone(app)
	x.unleaked()
	env, err := os.ReadFile(x.guests()[0].Guest.Path("/etc/proxcloud-app/env"))
	x.must(err)
	if s := string(env); !strings.Contains(s, "FORM_NETWORKS='198.51.100.0/24'\n") || !strings.Contains(s, "FORM_PREPARED='false'\n") || strings.Contains(s, net) {
		t.Fatalf("the environment of the scripts:\n%s", s)
	}
	x.px.mu.Lock()
	ruled := false
	for _, v := range x.px.vms {
		ruled = ruled || slices.ContainsFunc(v.rules, func(r map[string]any) bool { return r["dport"] == "41641" && r["source"] == "192.0.2.77" })
	}
	x.px.mu.Unlock()
	if !ruled {
		t.Fatal("the rule of the hook does not stand")
	}

	// The detail has what the hook adds, and the sign-in only for those who could start one.
	view := func(what, sub string, signIn bool) {
		t.Helper()
		w := x.call(sub, "GET", "p1/apps/"+app.row.ID, nil)
		var got struct {
			Data struct {
				Todo []dnsnames.Item `json:"todo"`
				VPN  *vpnViewData    `json:"vpn"`
			} `json:"data"`
		}
		x.must(json.Unmarshal(w.Body.Bytes(), &got))
		if w.Code != 200 || got.Data.VPN == nil || got.Data.VPN.Mode != "tailscale" || got.Data.VPN.CanSignIn != signIn ||
			!slices.ContainsFunc(got.Data.Todo, func(i dnsnames.Item) bool { return i.ID == "approve" }) ||
			strings.Contains(w.Body.String(), `"device"`) {
			t.Fatalf("%s: %d %s", what, w.Code, w.Body)
		}
	}
	view("at rest", "alice", true)
	if f.took()["View"] != 1 {
		t.Fatal("View was not called once")
	}
	view("read only", "reader", false)
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	view("suspended", "alice", false)
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	x.exec(`UPDATE app_instance SET doc=jsonb_set(doc::jsonb, '{run,jobId}', '"busy"') WHERE id=$1`, app.id)
	view("busy", "alice", false)
	x.exec(`UPDATE app_instance SET doc=jsonb_set(doc::jsonb, '{run,jobId}', '""') WHERE id=$1`, app.id)
	f.set(func() { f.fail["View"] = errors.New(hookMarker) })
	if w := x.call("alice", "GET", "p1/apps/"+app.row.ID, nil); w.Code != 200 || strings.Contains(w.Body.String(), `"vpn":{"mode"`) || !strings.Contains(w.Body.String(), `"links":[]`) || !strings.Contains(w.Body.String(), "cannot be read right now") {
		t.Fatalf("a hook that cannot read: %d %s", w.Code, w.Body)
	}

	// The sealed log comes out through the reveal, to somebody who may, and is audited.
	if w := x.call("alice", "GET", "p1/apps/"+app.row.ID, nil); strings.Contains(w.Body.String(), runGuestMarker) {
		t.Fatal("the detail has the log")
	}
	w := x.call("alice", "POST", "p1/apps/"+app.row.ID+"/reveal", pgdoc.M{"what": "log"})
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), runGuestMarker) {
		t.Fatalf("reveal: %d %s", w.Code, w.Body)
	}
	for _, sub := range []string{"reader", "mallory"} {
		if w := x.call(sub, "POST", "p1/apps/"+app.row.ID+"/reveal", pgdoc.M{"what": "log"}); w.Code != 403 && w.Code != 404 {
			t.Fatalf("reveal to %s: %d %s", sub, w.Code, w.Body)
		}
	}
	f.took()

	// A newer VPN without the whole of its hook is no update.
	f.set(func() { f.fail = map[string]error{} })
	files := runFiles("vpn-tailscale", false, "router")
	manifest := files["vpn-tailscale/app.yaml"]
	manifest.Data = []byte(strings.Replace(string(manifest.Data), "1.0.0", "1.1.0", 1))
	x.h.appCatalog, err = apps.Load(files)
	x.must(err)
	if !strings.Contains(x.detail(app), `"update":"1.1.0"`) {
		t.Fatal("the newer version is not offered")
	}
	hooks := x.h.appHooks
	x.h.appHooks = nil
	if !strings.Contains(x.detail(app), `"update":""`) {
		t.Fatal("a version without its hook is offered")
	}
	x.change(app, "UPDATE", pgdoc.M{"version": "1.1.0"}, 409)
	x.h.appHooks = hooks
	f.took()

	// The instance stays for as long as the hook has records of the app.
	f.set(func() { f.fail["Forget"] = errors.New(hookMarker) })
	for range 2 {
		x.wantDel(app, 503, "records of this app could not be removed")
		x.wantCount("records are left", "app_instance", pgdoc.M{"_id": app.id}, 1)
	}
	f.set(func() { f.fail = map[string]error{} })
	f.took()
	if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code >= 300 || f.took()["Forget"] != 1 {
		t.Fatalf("the last delete: %d %s", w.Code, w.Body)
	}
	x.forgotten(app)
	x.noMarker()
}

// A VPN whose create left no server asks again what its networks are before it gets another one. That one gets the public
// address that the create took.
func TestAppHookReplacement(t *testing.T) {
	x, f := newHookFixture(t, "vpn-networks/vpn-headscale", runManifest(t, "vpn-headscale", true, "router:public"))
	x.fake.set(func(f *buildFake) { f.lose = func(int) string { return "clone failed: no space" } })
	app := x.order(pgdoc.M{"setup": runSetupMarker, "hostname": "www.example.org", "networks": []string{x.netRow()}}, false)
	held := x.held("p1")
	x.failed(app)
	x.fake.set(func(f *buildFake) { f.lose = nil })
	f.took()
	x.change(app, "RETRY", nil, 202)
	f.took()
	f.set(func() { f.problems = []apps.Problem{{Field: "networks", Message: hookMarker}} })
	if a := x.failed(app); !strings.Contains(a.Message, "The networks of this VPN have changed") || len(x.fake.pool("pc-p1")) != 0 || f.took()["Check"] != 1 {
		t.Fatalf("with other networks: %q, %d VMs", a.Message, len(x.fake.pool("pc-p1")))
	}
	f.set(func() { f.problems = nil })
	x.change(app, "RETRY", nil, 202)
	if a := x.running(app); !a.Installed || len(x.fake.pool("pc-p1")) != 1 || f.took()["Check"] != 3 {
		t.Fatalf("%d VMs", len(x.fake.pool("pc-p1")))
	}
	x.same(held)
	x.noMarker()
}

// The mail app has the same hooks. A new certificate alone calls none of them.
func TestAppHookMail(t *testing.T) {
	x, f := newHookFixture(t, "mail", runManifest(t, "mail", true, "web:public"))
	app := x.order(runSiteValues, false)
	a := x.running(app)
	x.installed(app, a)
	if got := f.took(); !maps.Equal(got, map[string]int{"Check": 1, "Rules": 2, "BeforeApply": 1, "AfterRun": 1}) {
		t.Fatalf("install: %v", got)
	}
	if a.VPN == nil {
		t.Fatal("what AfterRun changed is not stored")
	}
	w := x.call("alice", "GET", "p1/apps/"+app.row.ID, nil)
	if w.Code != 200 || strings.Contains(w.Body.String(), `"vpn":{"mode"`) || !strings.Contains(w.Body.String(), "Approve the routes") || !strings.Contains(w.Body.String(), "https://www.example.org/") || f.took()["View"] != 1 {
		t.Fatalf("detail: %d %s", w.Code, w.Body)
	}

	// After a failed change the last working links show, but not when the state cannot be read.
	x.px.script("apply-exit", "1")
	x.change(app, "RETRY", nil, 202)
	x.failed(app)
	if !strings.Contains(x.detail(app), "https://www.example.org/") {
		t.Fatal("a failed change lost the working link")
	}
	f.set(func() { f.fail["View"] = errors.New(hookMarker) })
	if !strings.Contains(x.detail(app), `"links":[]`) {
		t.Fatal("links of an app whose state cannot be read")
	}
	f.set(func() { f.fail = map[string]error{} })
	x.px.script("apply-exit", "0")
	x.change(app, "RETRY", nil, 202)
	x.running(app)
	f.took()

	guest := x.guests()[0]
	guest.Guest.Remove("/etc/proxcloud-app/tls-applied")
	owner, before := "app/"+app.id+"/web", len(guest.starts())
	material, err := x.h.CertificateMaterial(x.ctx, "p1", owner)
	x.must(err)
	place := CertificatePlace{ProjectID: "p1", Owner: owner, CertificateID: material.CertificateID}
	got, why, err := x.h.appDeliverCertificate(x.ctx, place, material.CertificateVersion)
	if err != nil || why != "" || got != material.CertificateVersion || len(guest.starts()) != before+1 {
		t.Fatalf("delivery: %+v %q %v, %d starts", got, why, err, len(guest.starts())-before)
	}
	if calls := f.took(); len(calls) != 0 {
		t.Fatalf("a certificate alone called %v", calls)
	}
	if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code >= 300 || !maps.Equal(f.took(), map[string]int{"Forget": 1}) {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	x.forgotten(app)
}

// An app without a capability has no hook, and every replica makes the passes of a minute once.
func TestAppHookNone(t *testing.T) {
	x, f := newHookFixture(t, "mail", runManifest(t, "cache", false, "server"))
	app := x.order(pgdoc.M{"setup": runSetupMarker}, false)
	a := x.running(app)
	x.installed(app, a)
	w := x.call("alice", http.MethodGet, "p1/apps/"+app.row.ID, nil)
	if w.Code != 200 || a.VPN != nil || len(f.took()) != 0 {
		t.Fatalf("an ordinary app called a hook: %d %s", w.Code, w.Body)
	}
	var got struct {
		Data struct{ Todo json.RawMessage }
	}
	x.must(json.Unmarshal(w.Body.Bytes(), &got))
	if string(got.Data.Todo) != "[]" {
		t.Fatalf("no tasks are %s, not an empty list", got.Data.Todo)
	}
	passes := 0
	x.h.appPasses = append(x.h.appPasses, func(context.Context) { passes++ })
	if again, err := x.first.maintain(x.ctx); err != nil || again || passes != 1 {
		t.Fatalf("%d passes, again %v, %v", passes, again, err)
	}
	// The hook of another app has no part in its delete.
	f.set(func() { f.fail["Forget"] = errors.New(hookMarker) })
	if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code >= 300 || len(f.took()) != 0 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	x.forgotten(app)
}
