//go:build integration

package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// publicOn switches the provider's public block on for the projects named, as an operator's save would.
func (e *fnEnv) publicOn(projects ...string) {
	e.t.Helper()
	list := make([]any, len(projects))
	for i, p := range projects {
		list[i] = p
	}
	e.set(map[string]any{"public": map[string]any{"enabled": true, "allowedProjects": list}})
}

// fnMark is what a function's Deployment carries of the public mark: the label on it and on its pod template, and
// the two annotations ("" for what is absent).
type fnMark struct{ label, pod, rate, auth string }

func (e *fnEnv) mark(id string) fnMark {
	e.t.Helper()
	dep := e.cluster.get("fn-p", id)
	if dep == nil {
		e.t.Fatalf("function %s has no Deployment", id)
	}
	s := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	return fnMark{
		label: s(mapAt(dep, "metadata", "labels"), function.LabelExposure),
		pod:   s(mapAt(dep, "spec", "template", "metadata", "labels"), function.LabelExposure),
		rate:  s(mapAt(dep, "metadata", "annotations"), function.AnnotationRateLimit),
		auth:  s(mapAt(dep, "metadata", "annotations"), function.AnnotationAuth),
	}
}

// mint mints the function's caller token and returns it with its hash, as the public proxy compares them.
func (e *fnEnv) mint(id string) (token, sum string) {
	e.t.Helper()
	code, body := e.raw("owner-p", "POST", "/project/p/functions/"+id+"/token", "")
	var env struct {
		Data struct {
			Token string `json:"token"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &env); code != 200 || err != nil || len(env.Data.Token) < 43 {
		e.t.Fatalf("mint: %d %s", code, body)
	}
	s := sha256.Sum256([]byte(env.Data.Token))
	return env.Data.Token, hex.EncodeToString(s[:])
}

// A function made public: the mark on its Deployment (label, rate limit, the token's hash) by one patch and the label
// on its pod template by its own rollout, with no deployment recorded; the token minted by the server, shown once and
// found nowhere else (B5); the public proxy's token takes the wake and the report of a public function only, and
// neither of a private one (B12); made private again, every part of the mark goes.
func TestFunctionPublicEndpoint(t *testing.T) {
	scan := newFnLeakScan(t, "no token minted yet")
	e := scan.e
	base := "/project/p/functions"
	e.publicOn("p")
	id := e.ready(`{"name":"api","image":"nginx:1"}`)
	if m := e.mark(id); m != (fnMark{}) {
		t.Fatalf("a private function carries a mark: %+v", m)
	}
	// B12: the public proxy's token reaches no private function, on either route; the private proxy's reaches it.
	if code, body := e.proxyRaw(fnPublicWakeToken, id+"/wake", ""); code != 403 || !strings.Contains(body, errNotPublic) {
		t.Errorf("wake of a private function with the public token: %d %s", code, body)
	}
	report := `{"ids":["` + id + `"],"replica":"public-1","load":{"` + id + `":{"peak":3,"requests":5}}}`
	before := e.fn(id).LastActiveAt
	if code := e.proxy(fnPublicWakeToken, "activity", report); code != 403 {
		t.Errorf("a public report that names a private function: %d, want 403", code)
	}
	if got := e.fn(id).LastActiveAt; !got.Equal(*before) {
		t.Errorf("a refused report stamped the function: %v, was %v", got, before)
	}
	if code := e.proxy(fnWakeToken, id+"/wake", ""); code != 200 {
		t.Errorf("wake of a private function with the private token: %d", code)
	}

	// The flip: one patch writes the whole mark; the pod template rolls once; no deployment is recorded.
	deps, rolled := len(e.deployments(id)), e.cluster.rolled["fn-p/"+id]
	code, data := scan.call("owner-p", "PATCH", base+"/"+id, `{"exposure":"public"}`)
	if code != 200 || data["exposure"] != function.ExposurePublic || data["auth"] != function.AuthToken {
		t.Fatalf("make it public: %d %v", code, data)
	}
	if m := e.mark(id); m != (fnMark{label: "public", pod: "public", rate: "20/40"}) {
		t.Fatalf("the mark of a public function without a token: %+v", m)
	}
	if len(e.deployments(id)) != deps || e.cluster.rolled["fn-p/"+id] != rolled+1 || e.fn(id).DeployingID != "" {
		t.Errorf("the flip: %d deployments (was %d), %d rollouts of the template (was %d)", len(e.deployments(id)), deps, e.cluster.rolled["fn-p/"+id], rolled)
	}

	// The token: minted by the server, the record and the mark hold its hash, and from here on nothing else may
	// hold the token.
	token, sum := e.mint(id)
	scan.mark = token
	if fn := e.fn(id); fn.TokenSHA256 != sum || fn.TokenSetAt == nil {
		t.Fatalf("the record after the mint: %q %v", fn.TokenSHA256, fn.TokenSetAt)
	}
	if m := e.mark(id); m.auth != sum {
		t.Fatalf("the mark carries %q, want the token's hash", m.auth)
	}
	if code, data := scan.call("owner-p", "PATCH", base+"/"+id, `{"publicRateLimit":{"rps":5,"burst":10}}`); code != 200 || e.mark(id).rate != "5/10" {
		t.Errorf("a lower limit: %d %v, mark %+v", code, data, e.mark(id))
	}
	if code, _ := scan.call("owner-p", "PATCH", base+"/"+id, `{"publicRateLimit":{"rps":50,"burst":10}}`); code != 400 {
		t.Errorf("a limit above the location's: %d, want 400", code)
	}
	// A second change of the limit is recorded and marked too, not only answered.
	if code, data := scan.call("owner-p", "PATCH", base+"/"+id, `{"publicRateLimit":{"rps":1,"burst":2}}`); code != 200 || e.mark(id).rate != "1/2" {
		t.Errorf("a second limit: %d %v, mark %+v", code, data, e.mark(id))
	}
	if l := e.fn(id).PublicRateLimit; l == nil || *l != (sandbox.RateLimit{RPS: 1, Burst: 2}) {
		t.Errorf("the record after a second limit: %+v", l)
	}
	if code, data := scan.call("owner-p", "GET", base+"/"+id, ""); code != 200 || data["tokenSetAt"] == nil || !reflect.DeepEqual(data["publicRateLimit"], map[string]any{"rps": 1.0, "burst": 2.0}) {
		t.Errorf("get: %d %v", code, data)
	}
	for _, c := range [][3]string{{"GET", base, ""}, {"GET", base + "/" + id + "/deployments", ""}, {"PATCH", base + "/" + id, `{"env":{"A":"1"}}`}} {
		if code, _ := scan.call("owner-p", c[0], c[1], c[2]); code != 200 {
			t.Errorf("%s %s: %d", c[0], c[1], code)
		}
	}
	if !e.settle(id, false) {
		t.Fatal("the rollout of the new env")
	}
	if m := e.mark(id); m != (fnMark{label: "public", pod: "public", rate: "1/2", auth: sum}) {
		t.Errorf("the mark after a deployment: %+v", m)
	}
	// B12: with the function public, the public proxy's token wakes it and reports it.
	if code, body := e.proxyRaw(fnPublicWakeToken, id+"/wake", ""); code != 200 {
		t.Errorf("wake of a public function with the public token: %d %s", code, body)
	}
	before = e.fn(id).LastActiveAt
	if code := e.proxy(fnPublicWakeToken, "activity", report); code != 204 || !e.fn(id).LastActiveAt.After(*before) {
		t.Errorf("a public report of a public function: %d", code)
	}
	// A new token replaces the old at once.
	if again, sum2 := e.mint(id); again == token || e.mark(id).auth != sum2 || e.fn(id).TokenSHA256 != sum2 {
		t.Errorf("a second mint: the mark carries %q, the record %q", e.mark(id).auth, e.fn(id).TokenSHA256)
	}
	events := scan.audited(6)
	scan.leaks("after the mint")
	verbs := map[string]bool{}
	for _, ev := range events {
		if meta, _ := ev["resourceMetadata"].(map[string]any); meta != nil {
			verbs[strFrom(meta["verb"])] = true
		}
	}
	if !verbs["SET_EXPOSURE"] || !verbs["SET_TOKEN"] {
		t.Errorf("audit verbs %v, want SET_EXPOSURE and SET_TOKEN", verbs)
	}

	// Auth none: "none" on the mark. Private again: no part of the mark is left, and the template rolls once more.
	if code, _ := scan.call("owner-p", "PATCH", base+"/"+id, `{"auth":"none"}`); code != 200 || e.mark(id).auth != function.AuthNone {
		t.Errorf("auth none: %d, mark %+v", code, e.mark(id))
	}
	rolled = e.cluster.rolled["fn-p/"+id]
	if code, data := scan.call("owner-p", "PATCH", base+"/"+id, `{"exposure":"private"}`); code != 200 || data["exposure"] != function.ExposurePrivate {
		t.Fatalf("make it private: %d %v", code, data)
	}
	if m := e.mark(id); m != (fnMark{}) || e.cluster.rolled["fn-p/"+id] != rolled+1 {
		t.Fatalf("after private: mark %+v, rollouts %d (was %d)", m, e.cluster.rolled["fn-p/"+id], rolled)
	}
	if code := e.proxy(fnPublicWakeToken, id+"/wake", ""); code != 403 {
		t.Errorf("wake with the public token after private: %d, want 403", code)
	}
	scan.leaks("at the end")
}

func strFrom(v any) string { s, _ := v.(string); return s }

// B12: the public proxy's reports are records of their own. One that takes a private proxy replica's name leaves that
// replica's record and load as they are (the function it scaled stays at two), more made-up names than fnProxyMax push
// out none of the private proxy's records, and the operator's gate counts the private proxy's alone.
func TestFunctionPublicReportsKeptApart(t *testing.T) {
	e := newFnEnv(t)
	e.publicOn("p")
	id := e.create(`{"name":"api","image":"nginx:1","maxInstances":4,"concurrency":10}`)
	e.settle(id, false)
	if code := e.report(e.router, "r1", map[string]int{id: 15}); code != 204 {
		t.Fatalf("report: %d", code)
	}
	e.at(id, 2, "15 requests in flight")
	e.scaledAgo(id, 2*functionScaleDownWindow)
	for i := range fnProxyMax + 1 {
		replica := fmt.Sprintf("made-up-%d", i)
		if i == 0 {
			replica = "r1"
		}
		if code := e.proxy(fnPublicWakeToken, "activity", `{"ids":[],"every":5,"replica":"`+replica+`","load":{}}`); code != 204 {
			t.Fatalf("public report of %s: %d", replica, code)
		}
	}
	e.at(id, 2, "after the public reports")
	var r1 fnProxy
	if found, err := e.h.fnProxies().Get(e.ctx, "svc/r1", &r1); err != nil || !found || r1.Public || r1.Load[id].Peak != 15 {
		t.Fatalf("the private replica's record: found=%v err=%v %+v", found, err, r1)
	}
	var public []fnProxy
	if err := e.h.fnProxies().Find(e.ctx, pgdoc.M{"serviceId": "svc", "public": true}, &public); err != nil || len(public) != fnProxyMax {
		t.Fatalf("the public proxy's records: %d %v, want %d", len(public), err, fnProxyMax)
	}
	if n, err := e.h.FunctionProxiesReporting(e.ctx, "svc"); err != nil || n != 1 {
		t.Fatalf("proxies reporting: %d %v, want the private one", n, err)
	}
}

// The mark is written only while the project is allowed, and is stripped by what takes that away (B7): the public
// block off, the project off its list and the provider DISABLED at the provider's save; a suspend at the suspend; a
// project that cannot be billed by the deploy sync of the minute, which also writes the mark back once all holds.
func TestFunctionPublicMarkStripped(t *testing.T) {
	e := newFnEnv(t)
	base := "/project/p/functions"
	e.publicOn("p")
	id := e.ready(`{"name":"api","image":"nginx:1","exposure":"public"}`)
	_, sum := e.mint(id)
	marked := fnMark{label: "public", pod: "public", rate: "20/40", auth: sum}
	if m := e.mark(id); m != marked {
		t.Fatalf("created public: %+v", m)
	}
	save := func() {
		t.Helper()
		if err := e.h.SyncFunctionMarks(e.ctx, "svc"); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name    string
		off, on func()
	}{
		{"the public block off", func() {
			e.set(map[string]any{"public": map[string]any{"enabled": false, "allowedProjects": []any{"p"}}})
			save()
		}, func() { e.publicOn("p") }},
		{"the project off the list", func() { e.publicOn("other"); save() }, func() { e.publicOn("p") }},
		{"the provider DISABLED", func() { e.provider(externalservice.StatusDisabled, e.block); save() }, func() { e.provider(externalservice.StatusPublic, e.block) }},
		{"suspended", func() {
			if code, _ := e.raw("owner-p", "POST", base+"/"+id+"/action", `{"action":"suspend"}`); code != 200 {
				t.Fatal("suspend")
			}
		}, func() {
			if code, _ := e.raw("owner-p", "POST", base+"/"+id+"/action", `{"action":"resume"}`); code != 200 {
				t.Fatal("resume")
			}
		}},
		{"the project cannot be billed", func() { e.project(pgdoc.M{"status": StatusDisabled}); e.sync() }, func() { e.project(pgdoc.M{"status": StatusEnabled}) }},
	} {
		c.off()
		if m := e.mark(id); m != (fnMark{}) {
			t.Errorf("%s: the mark is left: %+v", c.name, m)
		}
		if e.fn(id).Exposure != function.ExposurePublic {
			t.Errorf("%s: the member's choice was changed", c.name)
		}
		c.on()
		e.sync()
		if m := e.mark(id); m != marked {
			t.Errorf("%s, then back: the deploy sync wrote %+v", c.name, m)
		}
	}
	// A save that strips nothing writes nothing, and a project that cannot be read at the moment strips nothing.
	calls := e.cluster.calls["MergePatchCR"]
	e.unreadable("project", save)
	if m := e.mark(id); m != marked {
		t.Errorf("the project could not be read: %+v", m)
	}
	save()
	e.sync()
	if got := e.cluster.calls["MergePatchCR"]; got != calls {
		t.Errorf("a sync with every mark in place patched %d times", got-calls)
	}
}

// Absent, malformed or unknown exposure is private (B2): a request that names an unknown one is refused and leaves
// the function private, a record that holds one is never marked; and where the location offers no public endpoint to
// the project, asking for one is today's 400, with the block off as before.
func TestFunctionPublicOnlyWhenAsked(t *testing.T) {
	e := newFnEnv(t)
	base := "/project/p/functions"
	// The block off: today's refusal.
	for _, body := range []string{`{"name":"a","image":"nginx:1","exposure":"public"}`, `{"name":"a","image":"nginx:1","publicRateLimit":{"rps":1,"burst":1}}`} {
		if code, out := e.raw("owner-p", "POST", base, body); code != 400 || !strings.Contains(out, "not offered") {
			t.Errorf("block off: %s: %d %s", body, code, out)
		}
	}
	// On for another project only: the same.
	e.publicOn("other")
	if code, out := e.raw("owner-p", "POST", base, `{"name":"a","image":"nginx:1","exposure":"public"}`); code != 400 || !strings.Contains(out, "not offered") {
		t.Errorf("another project's block: %d %s", code, out)
	}
	if len(e.records()) != 0 {
		t.Fatal("a refused create made a function")
	}
	e.publicOn("p")
	for _, body := range []string{`{"name":"a","image":"nginx:1","exposure":"PUBLIC"}`, `{"name":"a","image":"nginx:1","exposure":"internet"}`, `{"name":"a","image":"nginx:1","auth":"basic"}`} {
		if code, _ := e.raw("owner-p", "POST", base, body); code != 400 {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	id := e.ready(`{"name":"a","image":"nginx:1"}`)
	if code, data := e.call("owner-p", "GET", base+"/"+id, ""); code != 200 || data["exposure"] != function.ExposurePrivate {
		t.Errorf("exposure absent: %d %v", code, data)
	}
	if code, _ := e.raw("owner-p", "PATCH", base+"/"+id, `{"exposure":"Public"}`); code != 400 {
		t.Errorf("an unknown exposure in an update: %d, want 400", code)
	}
	e.mint(id)
	for _, stored := range []any{nil, "", "PUBLIC", "internet"} {
		set, unset := pgdoc.M{}, []string(nil)
		if stored == nil {
			unset = []string{"exposure"}
		} else {
			set["exposure"] = stored
		}
		if len(set) == 0 {
			set["updatedAt"] = time.Now().UTC()
		}
		if _, err := e.h.fns.SetByID(e.ctx, id, set, unset); err != nil {
			t.Fatal(err)
		}
		e.sync()
		if err := e.h.SyncFunctionMarks(e.ctx, "svc"); err != nil {
			t.Fatal(err)
		}
		if m := e.mark(id); m != (fnMark{}) {
			t.Errorf("a record with exposure %v is marked: %+v", stored, m)
		}
		if code := e.proxy(fnPublicWakeToken, id+"/wake", ""); code != 403 {
			t.Errorf("exposure %v: the public token wakes it (%d)", stored, code)
		}
	}
}

// A host label is issued once (B19): a deleted function's label stays in function_hosts as a tombstone, the label and
// its date and nothing else, and a create whose random draw gives that label draws again, under the same domain and
// under another one (the public host is the label under the public zone). Host records of an earlier release are
// turned into tombstones at start.
func TestFunctionHostLabelIssuedOnce(t *testing.T) {
	e := newFnEnv(t)
	base := "/project/p/functions"
	old := newFunctionHost
	t.Cleanup(func() { newFunctionHost = old })
	id := e.ready(`{"name":"api","image":"nginx:1"}`)
	released := function.HostLabel(e.fn(id).Host)
	if code, _ := e.raw("owner-p", "DELETE", base+"/"+id, ""); code != 202 {
		t.Fatal("delete")
	}
	var tomb map[string]any
	if found, err := e.h.fnHosts.Get(e.ctx, released, &tomb); err != nil || !found {
		t.Fatalf("no tombstone for %s: %v", released, err)
	}
	for k := range tomb {
		if k != "id" && k != "_id" && k != "createdAt" {
			t.Errorf("the tombstone holds %s", k)
		}
	}
	// An earlier release's record: the whole host, with its function and project.
	if _, err := e.h.fnHosts.InsertOne(e.ctx, pgdoc.M{"_id": "web-abcdef.fn.example", "functionId": "fn-00000000000000aa", "projectId": "p", "createdAt": time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := e.h.EnsureFunctionIndexes(e.ctx); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err := e.h.fnHosts.Find(e.ctx, pgdoc.M{}, &rows); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r["id"] == "web-abcdef.fn.example" || r["functionId"] != nil || r["projectId"] != nil {
			t.Errorf("a host record of an earlier release is left as it was: %v", r)
		}
	}
	// The location's domain changed since; the draw gives the released labels first.
	e.provider(externalservice.StatusPublic, fnBlock())
	if _, err := e.db.C("externalService").SetByID(e.ctx, "svc", pgdoc.M{"config.sandbox.domain": "fn2.example"}, nil); err != nil {
		t.Fatal(err)
	}
	for name, label := range map[string]string{"api": released, "web": "web-abcdef"} {
		draws := []string{label + ".fn2.example", label + ".fn.example", name + "-0f0f0f.fn2.example"}
		n := 0
		newFunctionHost = func(string, string) string { n++; return draws[min(n, len(draws))-1] }
		id := e.create(`{"name":"` + name + `","image":"nginx:1"}`)
		if host := e.fn(id).Host; host != name+"-0f0f0f.fn2.example" || n != 3 {
			t.Errorf("%s: the create took %s after %d draws, want a third draw", name, host, n)
		}
	}
}
