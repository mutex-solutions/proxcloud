//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// A deletion waits for uploads only where somebody had the right to push shortly before it, or where that is not known.
func TestTeardownWaitsOnlyWhereAPushCanArrive(t *testing.T) {
	const field = "registryPushesUntil"
	push := func(f *regFixture) {
		f.t.Helper()
		_, token := f.mint(sbxA, "pa", `{"name":"ci","push":true}`)
		if code, _, msg, _ := f.pass("ci", token, regHost, scopeOf("pa/app", "pull,push")); code != http.StatusOK {
			f.t.Fatalf("a pass to push: %d %s", code, msg)
		}
	}
	forget := func(f *regFixture) { // as after an older version, which kept no record
		f.t.Helper()
		if _, err := f.db.C("project").SetByID(f.t.Context(), "pa", nil, []string{field}); err != nil {
			f.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		before func(f *regFixture)
		waits  bool
	}{
		"never used": {func(*regFixture) {}, false},
		"only pulled": {func(f *regFixture) {
			_, token := f.mint(sbxA, "pa", `{"name":"ci"}`)
			if code, _, msg, _ := f.pass("ci", token, regHost, scopeOf("pa/app", "pull")); code != http.StatusOK {
				f.t.Fatalf("a pass to pull: %d %s", code, msg)
			}
		}, false},
		"a push a minute ago": {func(f *regFixture) {
			push(f)
			at := time.Now().Add(26 * time.Minute)
			if _, err := f.db.C("project").SetByID(f.t.Context(), "pa", pgdoc.M{field: at}, nil); err != nil {
				f.t.Fatal(err)
			}
		}, true},
		"a push long ago": {func(f *regFixture) {
			push(f)
			if _, err := f.db.C("project").SetByID(f.t.Context(), "pa", pgdoc.M{field: time.Now().Add(-time.Second)}, nil); err != nil {
				f.t.Fatal(err)
			}
		}, false},
		"an older version gave a login to push": {func(f *regFixture) { push(f); forget(f) }, true},
		"an older version took that login back": {func(f *regFixture) {
			id, _ := f.mint(sbxA, "pa", `{"name":"ci","push":true}`)
			if code, answer := f.do(sbxA, http.MethodDelete, "/project/pa/registry/tokens/"+id, ""); code != http.StatusOK {
				f.t.Fatalf("revoke: %d %s", code, answer)
			}
			forget(f)
		}, true},
		"an older version built a function": {func(f *regFixture) {
			mustInsert(f.t, f.db, "function_builds", pgdoc.M{"_id": "b1", "projectId": "pa", "functionId": "fn-1", "state": "FAILED"})
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, b := newRegFixture(t), newBigRegistry(0)
			b.empty = true
			f.h.SetRegistryHTTPForTest(&http.Client{Transport: b})
			c.before(f)
			if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"status": project.StatusDeleteInProgress, "billingStoppedAt": time.Now()}, nil); err != nil {
				t.Fatal(err)
			}
			read := func() (p project.Project) {
				t.Helper()
				if _, err := f.db.C("project").Get(t.Context(), "pa", &p); err != nil {
					t.Fatal(err)
				}
				return p
			}
			if !c.waits {
				if err := f.h.TeardownProject(t.Context(), "pa"); err != nil || read().Status != project.StatusDeleted {
					t.Fatalf("the project is %s after one pass: %v", read().Status, err)
				}
				return
			}
			for pass := range 2 { // the first takes the tokens away, and the second still knows
				if err := f.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), "a push from before") {
					t.Fatalf("pass %d did not wait: %v", pass, err)
				}
			}
			p := read()
			wait := p.DeletionWait()
			if wait == nil || wait.Reason != "REGISTRY_UPLOADS" || time.Until(wait.Until) < 20*time.Minute || time.Until(wait.Until) > 28*time.Minute {
				t.Fatalf("the project says it waits for %+v", wait)
			}
			if _, answer := f.do(sbxA, http.MethodGet, "/project", ""); !strings.Contains(answer, "up to half an hour") || strings.Contains(answer, field) {
				t.Errorf("the list of projects: %s", answer)
			}
			if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{field: time.Now()}, nil); err != nil {
				t.Fatal(err)
			}
			if err := f.h.TeardownProject(t.Context(), "pa"); err != nil || read().Status != project.StatusDeleted {
				t.Fatalf("the project is %s after the wait: %v", read().Status, err)
			}
		})
	}
}

// Each right to push is on record before it is given, a pull writes nothing, and a minute of pushes writes once.
func TestPushRightsAreOnRecord(t *testing.T) {
	f := newRegFixture(t)
	until := func() *time.Time {
		t.Helper()
		var p project.Project
		if _, err := f.db.C("project").Get(t.Context(), "pa", &p); err != nil {
			t.Fatal(err)
		}
		return p.RegistryPushesUntil
	}
	covered := func(what string) {
		t.Helper()
		if at := until(); at == nil || time.Until(*at) < registry.PassLifetime+2*registry.WritePhaseTimeout {
			t.Fatalf("%s: a push can end until %v on record", what, at)
		}
	}
	forget := func() {
		t.Helper()
		if _, err := f.db.C("project").SetByID(t.Context(), "pa", nil, []string{"registryPushesUntil"}); err != nil {
			t.Fatal(err)
		}
	}
	_, token := f.mint(sbxA, "pa", `{"name":"ci","push":true}`)
	ask := func(login, scope string) {
		t.Helper()
		if code, _, msg, _ := f.pass("ci", login, regHost, scope); code != http.StatusOK {
			t.Fatalf("%s: %d %s", scope, code, msg)
		}
	}
	ask(token, scopeOf("pa/app", "pull"))
	if until() != nil {
		t.Fatal("a pull is on record as a push")
	}
	ask(token, scopeOf("pa/app", "pull,push"))
	covered("a member's login")
	first := *until()
	ask(token, scopeOf("pa/app", "pull,push"))
	if !until().Equal(first) {
		t.Error("the second push of a minute wrote again")
	}
	forget()
	ask(f.buildLogin("pa", "fn-1", "att1"), scopeOf("pa/functions/fn-1", "pull,push"))
	covered("a build")

	forget()
	es, err := f.es.Get(t.Context(), "reg")
	if err != nil {
		t.Fatal(err)
	}
	secret, _ := es.Secret.(map[string]any)
	const key = "0123456789abcdef0123456789abcdef"
	secret["mirrorKey"] = key
	if _, err := f.db.C("externalService").SetByID(t.Context(), "reg", pgdoc.M{"secret": f.es.EncryptSecret(secret),
		"config.registry": pgdoc.M{"host": regHost, "defaultQuotaGiB": 3, "mirrors": pgdoc.M{"enabled": true, "docker.io": true, "anonymous": true}}}, nil); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "registry_mirrors", pgdoc.M{"_id": "reg/pa/docker.io", "projectId": "pa", "serviceId": "reg", "host": "docker.io", "version": "v"})
	req := httptest.NewRequest(http.MethodPost, "/internal/registry/mirror", strings.NewReader(`{"repository":"pa/mirror/docker.io/library/nginx","tag":"1"}`))
	req.SetBasicAuth("registry-mirror", key)
	req.Header.Set("X-Registry-Host", regHost)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	var job registry.MirrorJob
	if err := json.Unmarshal(w.Body.Bytes(), &job); w.Code != http.StatusOK || err != nil || job.Pass == "" {
		t.Fatalf("the mirror worker got %d %s", w.Code, w.Body)
	}
	covered("the mirror worker")
}
