//go:build integration

package project

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (x *appRunFixture) action(h *Handler, project string, app *testApp, action string, data pgdoc.M, rc *httpx.RequestContext) *httptest.ResponseRecorder {
	if rc == nil {
		rc = &httpx.RequestContext{Sub: "alice"}
	}
	body, _ := json.Marshal(pgdoc.M{"action": action, "data": data})
	r := httptest.NewRequest(http.MethodPost, "/project/"+project+"/cloud/"+app.row.ID+"/action", bytes.NewReader(body))
	w := httptest.NewRecorder()
	router := chi.NewRouter()
	h.Routes(router)
	router.ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, rc)))
	return w
}

func (x *appRunFixture) change(app *testApp, action string, data pgdoc.M, status int) string {
	x.t.Helper()
	w := x.action(x.h, "p1", app, action, data, nil)
	if strings.Contains(w.Body.String(), runSetupMarker) {
		x.t.Fatal("secret in action response")
	}
	if w.Code != status || status == 202 && !strings.Contains(w.Body.String(), app.row.ID) {
		x.t.Fatalf("%s: want %d, got %d %s", action, status, w.Code, w.Body)
	}
	return w.Body.String()
}

func (x *appRunFixture) detail(app *testApp) string {
	x.t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/project/p1/apps/"+app.row.ID, nil)
	x.router.ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, &httpx.RequestContext{Sub: "alice"})))
	if w.Code != 200 || strings.Contains(w.Body.String(), runSetupMarker) {
		x.t.Fatalf("app detail: %d or leaked secret", w.Code)
	}
	return w.Body.String()
}

func (x *appRunFixture) applied(app *testApp, reason string) *appRow {
	x.t.Helper()
	a := x.running(app)
	for _, g := range x.guests() {
		env, err := os.ReadFile(g.Guest.Path("/etc/proxcloud-app/env"))
		x.must(err)
		if !strings.Contains(string(env), "APP_REASON='"+reason+"'") || !strings.Contains(string(env), "APP_ID='"+app.id+"'") || !strings.Contains(string(env), "APP_VERSION='"+a.Version+"'") || strings.Contains(string(env), runSetupMarker) {
			x.t.Fatalf("wrong id, reason, version or leaked secret: want %s %s", reason, a.Version)
		}
	}
	return a
}

func TestAppActionRetry(t *testing.T) {
	x := newAppRunFixture(t, true, runManifest(t, "cache", false, "server"))
	x.px.script("apply-exit", "1")
	app := x.order(pgdoc.M{"setup": runSetupMarker}, false)
	x.change(app, "RETRY", nil, 409)
	x.failed(app)
	if !strings.Contains(x.detail(app), `"onceNeeded":["setup"]`) || !strings.Contains(x.change(app, "RETRY", nil, 400), `"field":"setup"`) {
		t.Fatal("missing one-time prompt")
	}
	x.change(app, "RETRY", pgdoc.M{"values": pgdoc.M{"setup": runSetupMarker + "'"}}, 400)
	x.px.script("apply-exit", "0")
	x.change(app, "RETRY", pgdoc.M{"values": pgdoc.M{"setup": runSetupMarker}}, 202)
	x.applied(app, "install")
	if !strings.Contains(x.detail(app), `"onceNeeded":[]`) {
		t.Fatal("an installed app still asks for its one-time secret")
	}
	x.change(app, "RETRY", nil, 202)
	x.applied(app, "repair")
	x.onceGone(app)
	x.unleaked()
}

func actionCatalog(t *testing.T, version string, roles ...string) map[string]*apps.Bundle {
	t.Helper()
	files := runFiles("cache", false, roles...)
	m := files["cache/app.yaml"]
	y := strings.Replace(string(m.Data), "1.0.0", version, 1)
	y = strings.Replace(y, "form:", `form:
  - {key: location, type: text, label: Location, fixed: true, default: home}
  - {key: locked, type: secret, label: Locked, fixed: true, for: [server]}
  - {key: title, type: text, label: Title}
  - {key: account, type: secret, label: Account, for: [server], required: true}`, 1)
	y = strings.Replace(y, "generated: [", "generated: [{key: token, type: token, for: [server]}, {key: bootstrap, type: password, for: [server], fixed: true}, ", 1)
	if version == "1.1.0" {
		y = strings.Replace(y, "form:", "form:\n  - {key: owner, type: email, label: Owner, required: true, fixed: true}", 1)
		y = strings.Replace(y, "generated: [", "generated: [{key: extra, type: password, for: [server]}, ", 1)
	}
	m.Data = []byte(y)
	catalog, err := apps.Load(files)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestAppActionSettingsAndUpdate(t *testing.T) {
	x := newAppRunFixture(t, true, actionCatalog(t, "1.0.0", "server"))
	app := x.order(pgdoc.M{"setup": runSetupMarker, "account": runSetupMarker + "-old"}, false)
	x.running(app)
	x.set("app_offer", "cache", pgdoc.M{"enabled": false})
	_, initial, err := x.h.appOpen(x.instance(app))
	x.must(err)
	for _, key := range []string{"location", "locked", "unknown", "password"} {
		x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{key: "other"}}, 400)
	}
	x.change(app, "RETRY", pgdoc.M{"values": pgdoc.M{"account": runSetupMarker}}, 400)
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{}, "regenerate": []string{"account"}}, 400)
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{}, "regenerate": []string{"token", "bootstrap"}}, 400)
	_, kept, err := x.h.appOpen(x.instance(app))
	x.must(err)
	if initial["bootstrap"] == "" || !maps.Equal(kept, initial) || x.app(app).Status != "RUNNING" {
		t.Fatal("a refused rotation changed the stored logins")
	}
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"title": "new title"}, "regenerate": []string{"token"}}, 202)
	x.applied(app, "settings")
	form, generated, err := x.h.appOpen(x.instance(app))
	x.must(err)
	if form["account"] != runSetupMarker+"-old" || generated["password"] != initial["password"] || generated["bootstrap"] != initial["bootstrap"] || generated["token"] == initial["token"] || generated["token"] == "" {
		t.Fatal("settings lost a secret or rotated the wrong key")
	}
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"account": runSetupMarker + "-new"}}, 202)
	x.applied(app, "settings")
	var audited bool
	x.must(x.db.Pool.QueryRow(x.ctx, `SELECT EXISTS (SELECT FROM "auditEvent" WHERE doc->'resourceMetadata'->>'verb'='SET_VALUES' AND doc->'resourceMetadata'->'fields' ? 'account')`).Scan(&audited))
	if !audited {
		t.Fatal("no audit of the changed field")
	}
	for _, v := range []string{"0.9.0", "1.0.0"} {
		x.h.appCatalog = actionCatalog(t, v, "server")
		x.change(app, "UPDATE", pgdoc.M{"version": v}, 409)
	}
	x.h.appCatalog = actionCatalog(t, "1.1.0", "server", "other")
	if !strings.Contains(x.change(app, "UPDATE", pgdoc.M{"version": "1.1.0"}, 409), "install it anew") {
		t.Fatal("role change not refused")
	}
	x.h.appCatalog = actionCatalog(t, "1.1.0", "server")
	x.change(app, "UPDATE", pgdoc.M{"version": "1.2.0"}, 409)
	if !strings.Contains(x.change(app, "UPDATE", pgdoc.M{"version": "1.1.0"}, 409), `"field":"owner"`) || x.app(app).Version != "1.0.0" {
		t.Fatal("update did not wait for the new field")
	}
	x.px.script("apply-exit", "1")
	x.change(app, "UPDATE", pgdoc.M{"version": "1.1.0", "values": pgdoc.M{"owner": "user@example.org"}}, 202)
	a := x.failed(app)
	in := x.instance(app)
	form, updated, err := x.h.appOpen(in)
	x.must(err)
	if !strings.Contains(a.Message, "may still run with its old settings") || !a.Installed || a.Version != "1.1.0" || a.Values["title"] != "new title" || in.Bundle != x.h.appCatalog["cache"].Digest || form["account"] != runSetupMarker+"-new" || updated["token"] != generated["token"] || updated["extra"] == "" {
		t.Fatal("failed update did not retain the new settings")
	}
	// The version is on record, so neither a retry nor other settings may end the update before its script succeeded.
	x.change(app, "RETRY", nil, 202)
	x.failed(app)
	x.px.script("apply-exit", "0")
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"title": "new title"}}, 202)
	x.applied(app, "update")
	x.change(app, "RETRY", nil, 202)
	x.applied(app, "repair")
	x.h.appCatalog = actionCatalog(t, "1.2.0", "server")
	x.change(app, "UPDATE", pgdoc.M{"version": "1.2.0"}, 202)
	if a := x.applied(app, "update"); a.Version != "1.2.0" || a.Values["owner"] != nil {
		t.Fatal("update did not switch to the new manifest")
	}
	x.unleaked()
}

func TestAppActionNames(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	host := func(name string) pgdoc.M { return pgdoc.M{"values": pgdoc.M{"hostname": name}} }
	waiting := func(a *appRow) bool { return a.Status == "WAITING" }
	x.until(app, "initial certificate", false, waiting)
	create := x.instance(app).Run.JobID
	x.set("project", "p1", pgdoc.M{"memberships": []Membership{{Sub: "alice", Role: RoleOwner}, {Sub: "bob", Role: RoleOwner}}})
	if w := x.action(x.h, "p1", app, "SET_VALUES", host("typo.example.org"), &httpx.RequestContext{Sub: "bob"}); w.Code != 202 {
		t.Fatalf("first correction: %d", w.Code)
	}
	x.until(app, "first correction", false, waiting)
	correction := x.instance(app).Run.JobID
	x.change(app, "SET_VALUES", host("first.example.org"), 202)
	x.applied(app, "install") // nothing was installed before
	x.wantCount("replaced install", "auditEvent", pgdoc.M{
		"action": "CLOUD_RESOURCE_CREATE", "actor.id": "alice", "resourceMetadata.cacheId": app.row.ID,
		"resourceMetadata.jobId": create, "resourceMetadata.replaced": true,
	}, 1)
	x.wantCount("replaced correction", "auditEvent", pgdoc.M{
		"action": "CLOUD_RESOURCE_ACTION", "actor.id": "bob", "resourceMetadata.cacheId": app.row.ID,
		"resourceMetadata.jobId": correction, "resourceMetadata.replaced": true,
		"resourceMetadata.verb": "SET_VALUES", "resourceMetadata.fields.0": "hostname",
	}, 1)
	x.change(app, "SET_VALUES", host("second.example.org"), 202)
	x.until(app, "next certificate", false, waiting)
	x.px.script("apply-exit", "1")
	x.failed(app)
	if !x.zone.has("first.example.org") || x.zone.has("second.example.org") || !strings.Contains(x.detail(app), "https://first.example.org/") {
		t.Fatal("a failed change lost the working name or link")
	}
	x.px.script("apply-exit", "0")
	starts := x.starts()
	x.h.DeliverCertificates(x.ctx)
	certs := certFixture{t: t, h: x.h}
	place, ok := certs.bound("app/" + app.id + "/web")
	if !ok || !strings.Contains(place.Error, "Retry") || x.starts() != starts || len(x.instance(app).Renew) != 0 {
		t.Fatal("certificate delivery did not defer the failed host name change")
	}
	x.change(app, "RETRY", nil, 202)
	x.applied(app, "repair")
	if len(x.zone.sets) != 1 || !x.zone.has("second.example.org") || !strings.Contains(x.detail(app), "https://second.example.org/") {
		t.Fatal("DNS did not switch to the healthy host")
	}
	cloud := pgdoc.M{"cloudName": true, "values": pgdoc.M{}}
	x.change(app, "SET_VALUES", cloud, 202)
	first := x.applied(app, "settings").CloudName
	x.change(app, "SET_VALUES", cloud, 202)
	x.until(app, "cloud certificate", false, waiting)
	if !x.site.has(first) {
		t.Fatal("old cloud name released before health")
	}
	second := x.applied(app, "settings").CloudName
	if first == second || !x.site.has(second) || len(x.site.sets) != 1 || len(x.zone.sets) != 0 {
		t.Fatal("cloud name did not change")
	}
	x.change(app, "SET_VALUES", host("own.example.org"), 400)
	x.change(app, "SET_VALUES", pgdoc.M{"cloudName": false, "values": pgdoc.M{}}, 400)
	own := host("own.example.org")
	own["cloudName"] = false
	x.change(app, "SET_VALUES", own, 202)
	if x.applied(app, "settings").CloudName != "" || len(x.site.sets) != 0 || !x.zone.has("own.example.org") {
		t.Fatal("cloud name was not released")
	}
	x.unleaked()
}

func TestAppActionRenewAfterFailedUpdate(t *testing.T) {
	files := runFiles("site", true, "web:public")
	manifest := files["site/app.yaml"]
	manifest.Data = bytes.Replace(manifest.Data, []byte("once: true"), []byte("once: false"), 1)
	catalog, err := apps.Load(files)
	if err != nil {
		t.Fatal(err)
	}
	x := newAppRunFixture(t, false, catalog)
	app := x.order(runSiteValues, false)
	x.running(app)
	manifest.Data = bytes.Replace(manifest.Data, []byte("1.0.0"), []byte("1.1.0"), 1)
	x.h.appCatalog, err = apps.Load(files)
	x.must(err)
	x.px.script("apply-exit", "1")
	x.change(app, "UPDATE", pgdoc.M{"version": "1.1.0", "values": pgdoc.M{"setup": runSetupMarker + "-new"}}, 202)
	x.failed(app)

	// The same name still needs renewals, but only with the last working inputs.
	x.px.script("apply-exit", "0")
	certs := certFixture{t: t, h: x.h}
	place, _ := certs.bound("app/" + app.id + "/web")
	cert := certs.issue(place.CertificateID, lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "www.example.org"))
	x.h.DeliverCertificates(x.ctx)
	place, _ = certs.bound(place.Owner)
	guest := x.guests()[0].Guest
	env, err := os.ReadFile(guest.Path("/etc/proxcloud-app/env"))
	x.must(err)
	secret, err := os.ReadFile(guest.Path("/etc/proxcloud-app/secrets/setup"))
	x.must(err)
	if place.Applied != cert.version() || !strings.Contains(string(env), "APP_REASON='certificate'") || !strings.Contains(string(env), "APP_VERSION='1.0.0'") || string(secret) != runSetupMarker {
		t.Fatal("renewal did not use the installed version and secret")
	}
	in := x.instance(app)
	form, _, err := x.h.appOpen(in)
	x.must(err)
	if x.app(app).Status != "FAILED" || in.Bundle != x.h.appCatalog["site"].Digest || form["setup"] != runSetupMarker+"-new" {
		t.Fatal("renewal lost the requested update")
	}
	x.unleaked()
}

func TestAppActionAccessAndRace(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
	app := x.order(runSiteValues, false)
	x.running(app)
	for _, level := range []string{"read", "manage"} {
		rc := &httpx.RequestContext{Sub: "alice", ProjectToken: &httpx.ProjectToken{ProjectID: "p1", Level: level}}
		if w := x.action(x.h, "p1", app, "RETRY", nil, rc); w.Code != 403 {
			t.Fatalf("%s: %d", level, w.Code)
		}
	}
	x.set("project", "p2", pgdoc.M{"memberships": []Membership{{Sub: "alice", Role: RoleOwner}}})
	if w := x.action(x.h, "p2", app, "RETRY", nil, nil); w.Code != 404 {
		t.Fatalf("cross-project: %d", w.Code)
	}
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	x.change(app, "RETRY", nil, 409)
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	codes := make(chan int, 2)
	for _, h := range []*Handler{x.h, x.h2} {
		go func() { codes <- x.action(h, "p1", app, "RETRY", nil, nil).Code }()
	}
	got := []int{<-codes, <-codes}
	slices.Sort(got)
	if !slices.Equal(got, []int{202, 409}) {
		t.Fatal(got)
	}
	x.running(app)
}

func TestAppActionDelete(t *testing.T) {
	for _, first := range []string{"action", "delete"} {
		t.Run(first, func(t *testing.T) {
			x := newAppRunFixture(t, false, runManifest(t, "site", true, "web:public"))
			app := x.order(runSiteValues, false)
			x.running(app)
			// Hold the first request in its DNS call under the app lock.
			started, proceed := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(proceed) })
			defer resume()
			wait := sync.OnceFunc(func() { close(started); <-proceed })
			places := x.h.dnsNames.Places
			x.h.dnsNames.Places = func(ctx context.Context, id string) ([]dnsnames.Place, error) {
				wait()
				return places(ctx, id)
			}
			change := func(h *Handler) int {
				return x.action(h, "p1", app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{}}, nil).Code
			}
			del := func(h *Handler) int { return x.del(h, "p1", app, &httpx.RequestContext{Sub: "alice"}).Code }
			one, two := change, del
			if first == "delete" {
				one, two = del, change
			}
			result := make(chan int, 1)
			go func() { result <- one(x.h) }()
			select {
			case <-started:
			case code := <-result:
				t.Fatalf("no DNS call: %d", code)
			case <-time.After(10 * time.Second):
				t.Fatal("DNS call never came")
			}
			other := make(chan int, 1)
			go func() { other <- two(x.h2) }()
			if first == "delete" {
				if code := <-other; code != 409 {
					t.Fatalf("action during delete: %d", code)
				}
			} else {
				select {
				case code := <-other:
					t.Fatalf("delete did not wait: %d", code)
				case <-time.After(300 * time.Millisecond):
				}
			}
			resume()
			if <-result != 202 || first == "action" && <-other != 202 {
				t.Fatal("first request or subsequent deletion did not succeed")
			}
			_, err := x.claim()
			x.must(err)
			x.wantCount("instance", "app_instance", pgdoc.M{}, 0)
			x.wantCount("app", "cloudResource", pgdoc.M{"_id": app.row.ID}, 0)
		})
	}
}
