//go:build integration

package project

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestTailscaleAPIReplicas(t *testing.T) {
	x := newAppDeleteFixture(t)
	logs := logged(t)
	const vmUUID = "61a9bcae-e02c-4189-a515-1234567890ab"
	const operation = "61a9bcae-e02c-4189-a515-1234567890ac"
	const canary = "https://login.tailscale.com/a/CanaryLink1234"
	const joined = `{"state":"Running","selfValid":true,"nodeId":"nOLD","account":"owner@example.org","address":"100.64.0.7","routes":["192.0.2.0/24"],"AuthURL":"` + canary + `"}`
	const needsLogin = `{"state":"NeedsLogin","linkPending":true}`
	const get, post = http.MethodGet, http.MethodPost

	x.fake.vms[101] = &buildFakeVM{name: "vpn-router", pool: "pc-p1", uuid: vmUUID, status: "running"}
	var mu sync.Mutex
	status, statusCalls, signCalls, logouts, exit := joined, 0, 0, 0, 0
	var slowStatus chan struct{}
	var statusReadyAt time.Time
	lost := false
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/agent/") {
			x.fake.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		_ = r.ParseForm()
		var data pgdoc.M
		switch {
		case strings.HasSuffix(r.URL.Path, "/exec"):
			args := r.Form["command"]
			if len(args) < 4 {
				t.Error("unexpected agent command")
				w.WriteHeader(500)
				return
			}
			switch {
			case strings.Contains(args[2], "/router/vpn-status"):
				statusCalls++
				if slowStatus != nil {
					statusReadyAt = time.Now().Add(1500 * time.Millisecond)
					close(slowStatus)
					slowStatus = nil
				}
				data = pgdoc.M{"pid": 1}
			case strings.Contains(args[2], "/router/sign-in") && len(args) == 7:
				signCalls++
				if args[5] == "other-account" && status == joined {
					logouts++
					status = needsLogin
					if lost { // exec ran, but its PID did not get back to the API
						lost = false
						http.Error(w, canary, http.StatusBadGateway)
						return
					}
				}
				data = pgdoc.M{"pid": 2}
			default:
				t.Error("unexpected agent command")
			}
		case r.Form.Get("pid") == "1" && time.Now().Before(statusReadyAt):
			data = pgdoc.M{"exited": false}
		case r.Form.Get("pid") == "1":
			data = pgdoc.M{"exited": true, "exitcode": 0, "out-data": status, "err-data": canary}
		default:
			data = pgdoc.M{"exited": true, "exitcode": exit, "out-data": canary + "\n", "err-data": canary}
		}
		_ = json.NewEncoder(w).Encode(pgdoc.M{"data": data})
	}))
	t.Cleanup(agent.Close)
	ps, err := pve.NewService(pve.Config{APIURL: agent.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	x.must(err)
	server, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", ExternalID: "101", Type: cloud.TypeServer, Data: pgdoc.M{"pveUUID": vmUUID}})
	x.must(err)
	a := &appRow{ID: "vpn", App: tailscaleApp, Name: "Router", Installed: true, Status: "RUNNING",
		Roles: []appRole{{Name: "router", ServerRowID: server.ID, ServerID: "101", UUID: vmUUID}},
		VPN:   &vpnRow{AppliedCIDRs: []string{"192.0.2.0/24", "198.51.100.0/24"}}}
	row := &cloud.CloudResource{Type: cloud.TypeApp, ExternalID: "app-vpn", ServiceID: "svc", ProjectID: "p1"}
	x.must(setAppRow(row, a))
	row, err = x.h.cloud.Insert(x.ctx, row)
	x.must(err)
	_, err = x.h.appInstances.InsertOne(x.ctx, &appInstance{ID: a.ID, ProjectID: "p1", ServiceID: "svc", RowID: row.ID})
	x.must(err)

	routers := []http.Handler{}
	for _, h := range []*Handler{x.h, x.h2} {
		h.SetAppRuns(true)
		h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
		r := chi.NewRouter()
		h.Routes(r)
		routers = append(routers, r)
	}
	base := "/project/p1/apps/" + row.ID + "/vpn/"
	call := func(replica int, method, path, body string, rc *httpx.RequestContext) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "https://example.org"+path, strings.NewReader(body))
		routers[replica].ServeHTTP(w, r.WithContext(httpx.WithRC(x.ctx, rc)))
		return w
	}
	alice := &httpx.RequestContext{Sub: "alice"}
	reader := &httpx.RequestContext{Sub: "alice", ProjectToken: &httpx.ProjectToken{ProjectID: "p1", Level: "read", ReadRequest: true}}
	want := func(w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code || strings.Contains(w.Body.String(), canary) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("wanted %d and safe no-store response; got %d", code, w.Code)
		}
	}
	wantLink := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != 200 || !strings.Contains(w.Body.String(), canary) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("sign-in did not return the transient no-store response: status %d", w.Code)
		}
	}
	catalog, err := apps.Load(appfiles.FS)
	x.must(err)
	for _, h := range []*Handler{x.h, x.h2} {
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
	}
	// A partial adapter must not enable the runtime routes, even with a stored router.
	key := apps.VPNNetworks + "/" + tailscaleApp
	whole := x.h.appHooks[key]
	x.h.appHooks[key] = appHook{View: whole.View}
	want(call(0, get, base+"status", "", alice), 404)
	x.h.appHooks[key] = whole
	x.set("project", "p2", pgdoc.M{"memberships": []Membership{{Sub: "alice", Role: RoleOwner}}})
	open := `{"operationId":"` + operation + `","mode":"open"}`
	want(call(0, post, strings.Replace(base, "/p1/", "/p2/", 1)+"sign-in", open, alice), 404)
	want(call(0, post, "/project/p1/apps/"+server.ID+"/vpn/sign-in", open, alice), 404)
	want(call(0, post, base+"sign-in", open, reader), 403)
	want(call(0, post, base+"sign-in", strings.Replace(open, "open", "invalid", 1), alice), 400)
	// An api_access-only organization role can still use reveal, but neither VPN endpoint.
	x.set("project", "p1", pgdoc.M{"organizationId": "org1", "memberships": []Membership{{Sub: "alice", Role: RoleOwner}, {Sub: "bob", Role: RoleMember}}})
	for sub, role := range map[string]string{"alice": rbac.RoleOwner, "bob": "reveal-only"} {
		_, err := x.db.C("organization_members").InsertOne(x.ctx, pgdoc.M{"organizationId": "org1", "sub": sub, "roles": []string{role}})
		x.must(err)
	}
	_, err = x.db.C("roleDefinition").InsertOne(x.ctx, pgdoc.M{"organizationId": "org1", "name": "reveal-only", "permissions": []string{rbac.ProjectCloudResourceAPIAcc}})
	x.must(err)
	bob := &httpx.RequestContext{Sub: "bob"}
	want(call(0, get, base+"status", "", bob), 403)
	want(call(0, post, base+"sign-in", open, bob), 403)
	x.set("project", "p1", pgdoc.M{"organizationId": "", "status": StatusDisabled})
	want(call(0, get, base+"status", "", alice), 200)
	want(call(0, post, base+"sign-in", open, alice), 409)
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	a.Status = "DELETING"
	x.must(x.h.appSave(x.ctx, row, a))
	want(call(0, get, base+"status", "", alice), 200)
	want(call(0, post, base+"sign-in", open, alice), 409)
	a.Status = "RUNNING"
	x.must(x.h.appSave(x.ctx, row, a))
	x.set("app_instance", a.ID, pgdoc.M{"run.jobId": "apply-job"})
	want(call(0, get, base+"status", "", alice), 200)
	want(call(0, post, base+"sign-in", open, alice), 409)
	x.set("app_instance", a.ID, pgdoc.M{"run.jobId": ""})
	x.fake.mu.Lock()
	x.fake.vms[101].uuid = "different"
	x.fake.mu.Unlock()
	want(call(0, get, base+"status", "", alice), 200)
	want(call(0, post, base+"sign-in", open, alice), 409)
	x.fake.mu.Lock()
	x.fake.vms[101].uuid = vmUUID
	x.fake.mu.Unlock()
	mu.Lock()
	if statusCalls+signCalls != 0 {
		t.Fatal("refused request reached the guest")
	}
	mu.Unlock()
	// Expire the unavailable snapshot without sleeping. Concurrent readers share one guest read and one audit event.
	x.set("app_instance", a.ID, pgdoc.M{"vpn.statusAt": time.Now().Add(-vpnStatusTTL)})
	results := make(chan *httptest.ResponseRecorder, 2)
	go func() { results <- call(0, get, base+"status", "", reader) }()
	go func() { results <- call(1, get, base+"status", "", alice) }()
	managers := 0
	for range 2 {
		w := <-results
		want(w, 200)
		var answer httpx.Response[tailscaleStatus]
		x.must(json.Unmarshal(w.Body.Bytes(), &answer))
		if v := answer.Data; v == nil || v.State != pve.VPNJoined || v.Expiry.State != "disabled" || len(v.Routes) != 2 || v.Routes[0].State != "approved" || v.Routes[1].State != "pending" {
			t.Fatal("wrong status projection")
		} else if v.CanSignIn && v.NodeID == "nOLD" {
			managers++
		} else if v.CanSignIn || v.NodeID != "" {
			t.Fatal("wrong manager projection")
		}
	}
	mu.Lock()
	if statusCalls != 1 || managers != 1 {
		t.Fatalf("status queried %d times, manager fields sent %d times", statusCalls, managers)
	}
	mu.Unlock()
	x.wantCount("join observed once", "auditEvent", pgdoc.M{"action": "APP_VPN_JOINED"}, 1)

	want(call(0, post, base+"sign-in", open, alice), 409) // stale AuthURL in Running is not a link
	change := `{"operationId":"` + operation + `","mode":"other-account","expectedNodeId":"nOLD"}`
	want(call(0, post, base+"sign-in", strings.Replace(change, "nOLD", "nELSE", 1), alice), 409)
	mu.Lock()
	lost = true
	mu.Unlock()
	want(call(0, post, base+"sign-in", change, alice), 503)
	wantLink(call(1, post, base+"sign-in", change, alice))
	mu.Lock()
	status = joined // daemon reports Running again before a delayed repeat
	mu.Unlock()
	want(call(1, post, base+"sign-in", change, alice), 409)
	mu.Lock()
	if logouts != 1 || signCalls != 2 {
		t.Fatalf("account change repeated: %d logout(s), %d sign-in calls", logouts, signCalls)
	}
	status, exit = needsLogin, 4
	mu.Unlock()
	without := strings.Replace(strings.Replace(open, "open", "without-rule", 1), operation, vmUUID, 1)
	want(call(0, post, base+"sign-in", without, alice), 503)
	stored, err := x.h.cloud.FindByID(x.ctx, row.ID)
	x.must(err)
	a, err = appOfRow(stored)
	x.must(err)
	if a.VPN.PreparedOverride == nil || *a.VPN.PreparedOverride {
		t.Fatal("confirmed tag override was not saved")
	}
	want(call(0, post, strings.TrimSuffix(base, "vpn/")+"reveal", `{"what":"log"}`, alice), 200)
	x.wantCount("operations audited without repeat", "auditEvent", pgdoc.M{"action": "APP_VPN_SIGN_IN"}, 2)

	// A reader's live status poll must not reject an eligible sign-in on the other replica.
	statusStarted := make(chan struct{})
	mu.Lock()
	slowStatus, exit = statusStarted, 0
	mu.Unlock()
	go func() { results <- call(0, get, base+"status", "", reader) }()
	select {
	case <-statusStarted:
	case w := <-results:
		t.Fatalf("status poll didn't reach the guest: status %d", w.Code)
	}
	w := call(1, post, base+"sign-in", strings.Replace(open, operation, "61a9bcae-e02c-4189-a515-1234567890ad", 1), alice)
	want(<-results, 200)
	wantLink(w)

	mu.Lock()
	status = strings.Replace(joined, "owner@example.org", "other@example.org", 1)
	mu.Unlock()
	want(call(1, get, base+"status", "", reader), 200)
	want(call(0, get, base+"status", "", alice), 200)
	x.wantCount("changed account observed once", "auditEvent", pgdoc.M{"action": "APP_VPN_JOINED"}, 2)
	x.wantCount("a join has no reader as its actor", "auditEvent", pgdoc.M{"action": "APP_VPN_JOINED", "actor.type": audit.ActorSystem, "actor.id": "system"}, 2)
	x.wantCount("a sign-in names who asked for it", "auditEvent", pgdoc.M{"action": "APP_VPN_SIGN_IN", "actor.id": "alice"}, 3)
	for _, table := range []string{"app_instance", "cloudResource", "auditEvent"} {
		var rows []pgdoc.M
		x.must(x.db.C(table).Find(x.ctx, nil, &rows))
		raw, err := json.Marshal(rows)
		x.must(err)
		if strings.Contains(string(raw), canary) || table == "auditEvent" && strings.Contains(string(raw), "@example.org") {
			t.Fatalf("unexpected guest data in %s", table)
		}
	}
	var jobs string
	x.must(x.db.Pool.QueryRow(x.ctx, `SELECT coalesce(jsonb_agg(to_jsonb(j)), '[]')::text FROM durable_job j`).Scan(&jobs))
	if strings.Contains(jobs, canary) {
		t.Fatal("sign-in link leaked to a job")
	}
	if strings.Contains(logs(), canary) {
		t.Fatal("sign-in link leaked to logs")
	}
}
