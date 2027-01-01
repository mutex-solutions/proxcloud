//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
)

// newE2BFixture is newSbxFixture with the E2B API on: the provider runs envd under a domain, the keys store is wired,
// /e2b is mounted, and sandboxes become Ready at once. It returns a sandbox API key of tenant A (project pa) and one of
// tenant B (project pb), minted through the client API.
func newE2BFixture(t *testing.T, gates func(context.Context, *externalservice.ExternalService) []sandbox.Gate) (*sbxFixture, string, string) {
	t.Helper()
	f := newSbxFixture(t, gates)
	f.enableE2B()
	return f, f.mintKey(sbxA, "pa"), f.mintKey(sbxB, "pb")
}

func (f *sbxFixture) enableE2B() {
	f.t.Helper()
	f.cluster.autoReady = true
	if _, err := f.db.C("externalService").SetByID(context.Background(), "sbx", pgdoc.M{
		"config": pgdoc.M{"provider": "sandbox", "region": "az1", "services": pgdoc.M{"sandbox": pgdoc.M{"az1": true}},
			"sandbox": pgdoc.M{"envd": true, "domain": "sbx.example.org",
				"templates": pgdoc.M{"base": pgdoc.M{"image": "base:1", "cpu": 1, "memoryGiB": 1}}}}}, nil); err != nil {
		f.t.Fatal(err)
	}
	f.h.SetSandboxKeys(f.db.C("sandbox_api_keys"))
	f.router.Route("/e2b", f.h.E2BRoutes)
}

func (f *sbxFixture) mintKey(sub, proj string) string {
	f.t.Helper()
	code, body := f.do(sub, http.MethodPost, "/project/"+proj+"/sandbox-api-keys", `{"name":"ci"}`)
	var env struct {
		Data struct {
			ID, Key string
		} `json:"data"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &env) != nil || !strings.HasPrefix(env.Data.Key, "e2b_") {
		f.t.Fatalf("mint key: %d %s", code, body)
	}
	return env.Data.Key
}

// e2b calls the E2B API with key (no user session: the key is the only credential).
func (f *sbxFixture) e2b(key, method, path, body string) (int, string) {
	req := httptest.NewRequest(method, "/e2b"+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// e2bCreate starts a base sandbox and returns its id.
func (f *sbxFixture) e2bCreate(key string) string {
	f.t.Helper()
	code, body := f.e2b(key, http.MethodPost, "/sandboxes", `{"templateID":"base","timeout":300}`)
	var sb struct{ SandboxID, EnvdAccessToken, Domain string }
	if code != http.StatusCreated || json.Unmarshal([]byte(body), &sb) != nil || sb.SandboxID == "" {
		f.t.Fatalf("e2b create: %d %s", code, body)
	}
	if sb.EnvdAccessToken == "" || sb.Domain != "sbx.example.org" {
		f.t.Fatalf("create answer lacks envd's token or the domain: %s", body)
	}
	return sb.SandboxID
}

// The E2B routes are a second door to the same sandboxes: what adds usage (create, a timeout, an extension through
// refreshes or connect) passes the suspension gate, the provider's DISABLED state, the release gates and the quota,
// exactly like the native routes; reads and the kill stay open.
func TestE2BUsageGatesFailClosed(t *testing.T) {
	for _, c := range []struct {
		name  string
		gates func(context.Context, *externalservice.ExternalService) []sandbox.Gate
	}{
		{"no checker", nil},
		{"a gate fails", func(context.Context, *externalservice.ExternalService) []sandbox.Gate {
			return []sandbox.Gate{{Name: sandbox.GateFence, OK: false, Detail: "a worker is not fenced"}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, keyA, _ := newE2BFixture(t, c.gates)
			if code, body := f.e2b(keyA, http.MethodPost, "/sandboxes", `{"templateID":"base"}`); code != http.StatusServiceUnavailable || f.cluster.count() != 0 {
				t.Fatalf("create: %d %s, %d on the cluster", code, body, f.cluster.count())
			}
		})
	}

	extend := []struct{ name, method, path, body string }{
		{"timeout", http.MethodPost, "/timeout", `{"timeout":3600}`},
		{"refreshes", http.MethodPost, "/refreshes", `{"duration":3600}`},
		{"connect", http.MethodPost, "/connect", `{"timeout":3600}`},
		{"v2 connect", http.MethodPost, "/v2/connect", `{"timeout":3600}`},
	}
	path := func(id, p string) string {
		if strings.HasPrefix(p, "/v2/") {
			return "/v2/sandboxes/" + id + strings.TrimPrefix(p, "/v2")
		}
		return "/sandboxes/" + id + p
	}

	t.Run("provider disabled", func(t *testing.T) {
		f, keyA, _ := newE2BFixture(t, gatesHold)
		id := f.e2bCreate(keyA)
		f.setProvider(externalservice.StatusDisabled)
		if code, body := f.e2b(keyA, http.MethodPost, "/v2/sandboxes", `{"templateID":"base"}`); code != http.StatusServiceUnavailable {
			t.Errorf("create on a DISABLED provider: %d %s", code, body)
		}
		for _, c := range extend {
			if code, body := f.e2b(keyA, c.method, path(id, c.path), c.body); code != http.StatusServiceUnavailable {
				t.Errorf("%s on a DISABLED provider: %d %s", c.name, code, body)
			}
		}
		if f.cluster.count() != 1 {
			t.Fatalf("a create got through: %d sandboxes", f.cluster.count())
		}
		for _, p := range []string{"/sandboxes/" + id, "/sandboxes/" + id + "/logs", "/v2/sandboxes"} {
			if code, body := f.e2b(keyA, http.MethodGet, p, ""); code != http.StatusOK {
				t.Errorf("GET %s: %d %s", p, code, body)
			}
		}
		// A connect that asks for no more time adds no usage.
		if code, body := f.e2b(keyA, http.MethodPost, "/sandboxes/"+id+"/connect", `{"timeout":10}`); code != http.StatusOK {
			t.Errorf("connect within the current end: %d %s", code, body)
		}
		if code, body := f.e2b(keyA, http.MethodDelete, "/sandboxes/"+id, ""); code != http.StatusNoContent || f.cluster.count() != 0 {
			t.Errorf("kill: %d %s", code, body)
		}
	})

	t.Run("profile suspended, project disabled", func(t *testing.T) {
		f, keyA, _ := newE2BFixture(t, gatesHold)
		id := f.e2bCreate(keyA)
		if _, err := f.db.C("billingProfile").SetByID(context.Background(), "bpa", pgdoc.M{"status": billing.StatusSuspended}, nil); err != nil {
			t.Fatal(err)
		}
		if code, body := f.e2b(keyA, http.MethodPost, "/sandboxes", `{"templateID":"base"}`); code != http.StatusForbidden {
			t.Errorf("create on a suspended profile: %d %s", code, body)
		}
		if code, body := f.e2b(keyA, http.MethodPost, "/sandboxes/"+id+"/timeout", `{"timeout":3600}`); code != http.StatusForbidden {
			t.Errorf("timeout on a suspended profile: %d %s", code, body)
		}
		if _, err := f.db.C("project").SetByID(context.Background(), "pa", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
			t.Fatal(err)
		}
		if code, body := f.e2b(keyA, http.MethodPost, "/sandboxes", `{"templateID":"base"}`); code != http.StatusConflict {
			t.Errorf("create on a DISABLED project: %d %s", code, body)
		}
		for _, c := range extend {
			if code, body := f.e2b(keyA, c.method, path(id, c.path), c.body); code != http.StatusConflict {
				t.Errorf("%s on a DISABLED project: %d %s", c.name, code, body)
			}
		}
		// A new mutation, not on the native allow-list of a DISABLED project, so refused like native.
		if code, body := f.e2b(keyA, http.MethodPut, "/sandboxes/"+id+"/network", `{"allowOut":["1.1.1.1/32"]}`); code != http.StatusConflict {
			t.Errorf("PUT network on a DISABLED project: %d %s", code, body)
		}
		if f.cluster.count() != 1 {
			t.Fatalf("a create got through: %d sandboxes", f.cluster.count())
		}
		if code, body := f.e2b(keyA, http.MethodDelete, "/sandboxes/"+id, ""); code != http.StatusNoContent {
			t.Errorf("kill on a DISABLED project: %d %s", code, body)
		}
	})

	t.Run("quota", func(t *testing.T) {
		f, keyA, _ := newE2BFixture(t, gatesHold)
		if _, err := f.db.C("project").SetByID(context.Background(), "pa", pgdoc.M{"quota": pgdoc.M{"sandboxes": 1}}, nil); err != nil {
			t.Fatal(err)
		}
		f.e2bCreate(keyA)
		if code, body := f.e2b(keyA, http.MethodPost, "/sandboxes", `{"templateID":"base"}`); code != http.StatusTooManyRequests || f.cluster.count() != 1 {
			t.Errorf("over quota: %d %s, %d on the cluster", code, body, f.cluster.count())
		}
		if code, body := f.e2b(keyA, http.MethodPost, "/sandboxes", `{"templateID":"base","cpuCount":99}`); code != http.StatusBadRequest {
			t.Errorf("over the per-sandbox limit: %d %s", code, body)
		}
	})
}

func TestE2BKeyChecksTheMembersSignInRule(t *testing.T) {
	f, keyA, keyB := newE2BFixture(t, gatesHold)
	e := newSSOEnvOn(t, f.db)
	f.h.SetTokenGuard(e.svc.GuardToken)
	if _, err := f.db.C("users").SetFields(t.Context(), pgdoc.M{"sub": sbxA}, pgdoc.M{"email": "a@acme.test"}, nil); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "oa", "sub": "boss", "roles": []string{"OWNER"}})
	e.verified(t, "oa", "acme.test")
	for _, c := range []struct {
		what       string
		breakGlass string
		code       int
	}{{"covered by required SSO", "boss", 403}, {"break-glass owner", sbxA, 200}} {
		e.configure(t, "oa", func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{c.breakGlass} })
		if code, body := f.e2b(keyA, http.MethodGet, "/sandboxes", ""); code != c.code || code == 403 && !strings.Contains(body, sso.RefusedRequired) {
			t.Errorf("%s: %d %s, want %d", c.what, code, body, c.code)
		}
		if code, body := f.e2b(keyB, http.MethodGet, "/sandboxes", ""); code != 200 {
			t.Errorf("another organization: %d %s", code, body)
		}
	}
	f.h.SetTokenGuard(func(context.Context, string) string { return sso.RefusedUnavailable })
	if code, _ := f.e2b(keyB, http.MethodGet, "/sandboxes", ""); code != 503 {
		t.Errorf("unavailable rules: %d, want 503", code)
	}
}

// Two calls move the end of one sandbox at once, and the one that changed the cluster first writes its row last: the row, and
// with it the bill, still has the end that the sandbox has.
func TestSandboxRowKeepsTheEndOfTheCluster(t *testing.T) {
	f, key, _ := newE2BFixture(t, gatesHold)
	id := f.e2bCreate(key)
	row, err := f.rows.FindByServiceIDAndExternalID(t.Context(), "sbx", id)
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	post := func(path, body string) func() {
		return func() {
			if code, answer := f.e2b(key, http.MethodPost, "/sandboxes/"+id+path, body); code != http.StatusNoContent {
				t.Errorf("%s %s: %d %s", path, body, code, answer)
			}
		}
	}
	native := func(body string) func() {
		return func() {
			if code, answer := f.do(sbxA, http.MethodPost, "/project/pa/cloud/"+row.ID+"/action", body); code != http.StatusOK {
				t.Errorf("%s: %d %s", body, code, answer)
			}
		}
	}
	var calls sync.WaitGroup
	// meanwhile runs call beside a stalled one, which goes on when it has ended or had a second to end.
	meanwhile := func(call func()) {
		done := make(chan struct{})
		calls.Go(func() { defer close(done); call() })
		select {
		case <-done:
		case <-time.After(time.Second):
		}
	}
	after := func(call string, do func()) {
		f.cluster.mu.Lock()
		f.cluster.after = map[string]func(){call: do}
		f.cluster.mu.Unlock()
	}
	check := func(name string, seconds int) {
		t.Helper()
		calls.Wait()
		f.cluster.mu.Lock()
		f.cluster.after, f.cluster.lostReads = nil, 0
		want := f.cluster.crs[sandbox.NamespaceFor("pa")+"/"+id]["spec"].(map[string]any)["shutdownTime"]
		f.cluster.mu.Unlock()
		end, err := time.Parse(time.RFC3339, fmt.Sprint(want))
		if off := time.Until(end) - time.Duration(seconds)*time.Second; err != nil || off > time.Minute || off < -time.Minute {
			t.Errorf("%s: the sandbox ends at %v, want %d s from now", name, want, seconds)
		}
		if got := f.row(row.ID).Data["shutdownTime"]; got != want {
			t.Errorf("%s: the row ends at %v, the sandbox at %v", name, got, want)
		}
	}
	for _, c := range []struct {
		name, stalls  string // where the first call waits for the second
		first, second func()
		seconds       int // the end, from now
	}{
		{"keepalives", "patch", post("/refreshes", `{"duration":900}`), post("/refreshes", `{"duration":1800}`), 1800},
		{"a timeout that shortens", "patch", post("/refreshes", `{"duration":2400}`), post("/timeout", `{"timeout":600}`), 600},
		{"native", "patch", native(`{"action":"SET_TIMEOUT","data":{"timeoutSeconds":1200}}`), native(`{"action":"SET_TIMEOUT","data":{"timeoutSeconds":3000}}`), 3000},
		{"a read", "get", native(`{"action":"REFRESH"}`), post("/refreshes", `{"duration":3300}`), 3300},
	} {
		after(c.stalls, func() { meanwhile(c.second) })
		c.first()
		check(c.name, c.seconds)
	}
	// The longer keepalive begins first and changes the cluster last, and the read after its change gets no answer. The
	// shorter one may fail by that.
	before := f.row(row.ID).Data["shutdownTime"]
	after("get", func() {
		after("get", func() {
			meanwhile(func() { f.e2b(key, http.MethodPost, "/sandboxes/"+id+"/refreshes", `{"duration":3420}`) })
			lose := func() {
				f.cluster.mu.Lock()
				f.cluster.lostReads = 1
				f.cluster.mu.Unlock()
			}
			if f.row(row.ID).Data["shutdownTime"] == before {
				after("patch", lose)
			} else { // the shorter one has ended, so the first patch is a conflict, and the one after it holds
				after("patch", func() { after("patch", lose) })
			}
		})
	})
	post("/refreshes", `{"duration":3540}`)()
	check("the longer keepalive ends last", 3540)
	// A refresh on a replica whose clock is ahead wrote the row: the next call still gets its end into it.
	ahead := time.Now().UTC().Add(time.Hour)
	if _, err := f.db.C("cloudResource").SetByID(t.Context(), row.ID, pgdoc.M{"updatedAt": ahead}, nil); err != nil {
		t.Fatal(err)
	}
	post("/timeout", `{"timeout":300}`)()
	check("a row from a clock that is ahead", 300)
}

// The end of a sandbox that still starts cannot be moved: 409 on both APIs, not an internal error.
func TestTimeoutOfAStartingSandboxIsAConflict(t *testing.T) {
	f, key, _ := newE2BFixture(t, gatesHold)
	id := f.e2bCreate(key)
	row, err := f.rows.FindByServiceIDAndExternalID(t.Context(), "sbx", id)
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	f.cluster.mu.Lock()
	cr := f.cluster.crs[sandbox.NamespaceFor("pa")+"/"+id]
	delete(cr, "status")
	cr["metadata"].(map[string]any)["annotations"].(map[string]any)[sandbox.AnnotationStartupPending] = "true"
	f.cluster.mu.Unlock()
	code, body := f.do(sbxA, http.MethodPost, "/project/pa/cloud/"+row.ID+"/action", `{"action":"SET_TIMEOUT","data":{"timeoutSeconds":600}}`)
	if code != http.StatusConflict || !strings.Contains(body, sandbox.ErrNotRunning.Error()) {
		t.Errorf("native: %d %s", code, body)
	}
	for path, in := range map[string]string{"/timeout": `{"timeout":600}`, "/refreshes": `{"duration":3000}`, "/connect": `{"timeout":3000}`} {
		if code, body := f.e2b(key, http.MethodPost, "/sandboxes/"+id+path, in); code != http.StatusConflict || !strings.Contains(body, sandbox.ErrNotRunning.Error()) {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
}

// A key reaches its own project only, is stored as a hash, stops at once when revoked, and stops when its creator
// loses the project. The create records the start on the row, so a sandbox only the E2B API ever touched is billed.
func TestE2BKeys(t *testing.T) {
	f, keyA, keyB := newE2BFixture(t, gatesHold)
	id := f.e2bCreate(keyA)

	rows, err := f.rows.FindByServiceProjectAndType(context.Background(), "sbx", "pa", "SANDBOX")
	if err != nil || len(rows) != 1 || rows[0].Data["runningSince"] == nil {
		t.Fatalf("row after an E2B create: %v %+v", err, rows)
	}

	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/sandboxes/" + id},
		{http.MethodGet, "/sandboxes/" + id + "/logs"},
		{http.MethodPost, "/sandboxes/" + id + "/timeout"},
		{http.MethodPost, "/sandboxes/" + id + "/connect"},
		{http.MethodDelete, "/sandboxes/" + id},
	} {
		if code, body := f.e2b(keyB, c.method, c.path, `{"timeout":60}`); code != http.StatusNotFound || strings.Contains(body, "envdAccessToken") {
			t.Errorf("tenant B %s %s: %d %s", c.method, c.path, code, body)
		}
	}
	if code, body := f.e2b(keyB, http.MethodGet, "/sandboxes", ""); code != http.StatusOK || strings.Contains(body, id) {
		t.Errorf("tenant B's list: %d %s", code, body)
	}
	if code, body := f.e2b(keyA, http.MethodGet, "/sandboxes", ""); code != http.StatusOK || !strings.Contains(body, id) {
		t.Errorf("tenant A's list: %d %s", code, body)
	}

	// Only the hash is stored; the list shows a hint, never the key.
	var docs []pgdoc.M
	if err := f.db.C("sandbox_api_keys").Find(context.Background(), pgdoc.M{}, &docs); err != nil || len(docs) != 2 {
		t.Fatalf("stored keys: %v %d", err, len(docs))
	}
	raw, _ := json.Marshal(docs)
	if strings.Contains(string(raw), keyA) || strings.Contains(string(raw), keyB) {
		t.Fatal("a key is stored in clear")
	}
	code, body := f.do(sbxA, http.MethodGet, "/project/pa/sandbox-api-keys", "")
	if code != http.StatusOK || strings.Contains(body, keyA) || strings.Contains(body, keyB) {
		t.Fatalf("key list: %d %s", code, body)
	}
	if code, body := f.do(sbxB, http.MethodGet, "/project/pa/sandbox-api-keys", ""); code < 400 {
		t.Errorf("tenant B lists A's keys: %d %s", code, body)
	}
	var list struct {
		Data []struct{ ID string } `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &list)

	// Tenant B cannot revoke A's key through its own project.
	if code, _ := f.do(sbxB, http.MethodDelete, "/project/pb/sandbox-api-keys/"+list.Data[0].ID, ""); code != http.StatusOK {
		t.Fatalf("revoke through another project: %d", code)
	}
	if code, body := f.e2b(keyA, http.MethodGet, "/sandboxes", ""); code != http.StatusOK {
		t.Fatalf("A's key after B's revoke attempt: %d %s", code, body)
	}

	// Removing A from the project stops A's key (403), restoring it brings it back.
	if _, err := f.db.C("project").SetByID(context.Background(), "pa", pgdoc.M{"memberships": []pgdoc.M{}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("organization_members").DeleteMany(context.Background(), pgdoc.M{"organizationId": "oa"}); err != nil {
		t.Fatal(err)
	}
	if code, body := f.e2b(keyA, http.MethodGet, "/sandboxes", ""); code != http.StatusForbidden {
		t.Errorf("key of a removed member: %d %s", code, body)
	}
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "oa", "sub": sbxA, "roles": []string{"OWNER"}})

	// Revoked: 401 at once.
	if code, _ := f.do(sbxA, http.MethodDelete, "/project/pa/sandbox-api-keys/"+list.Data[0].ID, ""); code != http.StatusOK {
		t.Fatalf("revoke: %d", code)
	}
	if code, body := f.e2b(keyA, http.MethodGet, "/sandboxes", ""); code != http.StatusUnauthorized {
		t.Errorf("revoked key: %d %s", code, body)
	}
	if code, body := f.e2b(keyB, http.MethodGet, "/sandboxes", ""); code != http.StatusOK {
		t.Errorf("B's key after A's revoke: %d %s", code, body)
	}
}

// A deleted project leaves no key rows behind; other projects keep theirs.
func TestE2BKeysGoWithTheProject(t *testing.T) {
	f, _, keyB := newE2BFixture(t, gatesHold)
	if err := f.h.TeardownProject(context.Background(), "pa"); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if n, err := f.db.C("sandbox_api_keys").Count(context.Background(), pgdoc.M{"projectId": "pa"}); err != nil || n != 0 {
		t.Errorf("pa's keys after teardown: %d %v", n, err)
	}
	if code, body := f.e2b(keyB, http.MethodGet, "/sandboxes", ""); code != http.StatusOK {
		t.Errorf("B's key after A's teardown: %d %s", code, body)
	}
}
