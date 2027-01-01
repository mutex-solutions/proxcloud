//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const metricsTokenRequest = `{"name":"monitor","level":"metrics"}`

func metricsRouter(h *project.Handler) http.Handler {
	a := auth.New(nil)
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(h.LookupProjectToken)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	r.Route("/api/v1", h.Routes)
	return r
}

func (f *authzFixture) metricsToken(sub, path string) issuedAccountToken {
	f.t.Helper()
	status, body := f.do(sub, "POST", path, metricsTokenRequest)
	var result struct{ Data issuedAccountToken }
	if status != 200 || json.Unmarshal([]byte(body), &result) != nil || result.Data.Level != "metrics" || result.Data.Token == "" || result.Data.ID != auth.HashClientKeySecret(result.Data.Token) {
		f.t.Fatalf("issue scrape token: status %d", status)
	}
	return result.Data
}

func metricsGet(ctx context.Context, router http.Handler, tok issuedAccountToken, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, "GET", "/api/v1"+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok.Token)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func TestProjectMetricsLifecycle(t *testing.T) {
	ctx := t.Context()
	f := newAuthzFixture(t)
	store := f.db.C("access_tokens")
	f.projH.SetProjectTokens(store, 365)
	orgID := f.org("source", map[string]string{"owner": rbac.RoleOwner, "reader": rbac.RoleMember})
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: orgID, Name: "LIMITED", Permissions: []string{rbac.ProjectUpdate}}); err != nil {
		t.Fatal(err)
	}
	p, err := f.projSvc.CreateProject(ctx, "owner", "first", orgID, nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := f.projSvc.CreateProject(ctx, "owner", "second", orgID, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := "/project/" + p.ID
	tokens, path, accounts := base+"/access-tokens", base+"/metrics", base+"/service-accounts"
	checkInit := func(enabled, configured bool) {
		t.Helper()
		code, body := f.do("owner", "GET", "/init/"+p.ID, "")
		var result struct{ Data map[string]any }
		if code != 200 || json.Unmarshal([]byte(body), &result) != nil {
			t.Fatalf("init: %d", code)
		}
		if flag, present := result.Data["projectMetrics"]; present != enabled || present && flag != true {
			t.Errorf("projectMetrics = %v, present = %t, enabled = %t", flag, present, enabled)
		}
		// The public answer, without a session: the console's guide reads it.
		siteH := platformconfig.NewHandler(platformconfig.NewRepo(f.db), "REMOTE_OIDC", "")
		siteH.SetProjectMetrics(enabled)
		site := chi.NewRouter()
		siteH.Routes(site)
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/platform-configuration/default", nil)
		site.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{})))
		if w.Code != 200 || strings.Contains(w.Body.String(), `"projectMetrics":true`) != enabled || strings.Contains(w.Body.String(), "projectMetrics") != enabled {
			t.Errorf("public configuration: %d %s, enabled = %t", w.Code, w.Body, enabled)
		}
		if strings.Contains(w.Body.String(), `"redirectUrl":"/onboarding"`) == configured {
			t.Errorf("public configuration: %s, configured = %t", w.Body, configured)
		}
	}
	checkInit(false, false)
	f.want("owner", "GET", path, "", 404)
	if code, body := f.do("owner", "POST", tokens, metricsTokenRequest); code != 403 || !strings.Contains(body, "The operator has not enabled project metrics.") {
		t.Fatalf("off: create answered %d", code)
	}
	f.projH.SetProjectMetrics(true)
	checkInit(true, false) // a site without a stored configuration
	mustInsert(t, f.db, "platformConfiguration", pgdoc.M{"_id": "cfg", "defaultConfiguration": true})
	checkInit(true, true)
	f.want("owner", "POST", accounts, metricsTokenRequest, 400)
	router := metricsRouter(f.projH)
	get := func(tok issuedAccountToken, path string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := metricsGet(ctx, router, tok, path)
		if w.Code != want {
			t.Fatalf("GET %s: %d, want %d", path, w.Code, want)
		}
		return w
	}
	first := f.metricsToken("owner", tokens)
	if w := get(first, path, 200); w.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" || !strings.HasSuffix(w.Body.String(), "proxcloud_truncated 0\n") {
		t.Fatal("bad empty scrape or headers")
	}
	waitFor(t, "successful scrape recorded", func() bool {
		found, err := store.Exists(ctx, pgdoc.M{"_id": first.ID, "lastUsedAt": pgdoc.M{"$exists": true}})
		if err != nil {
			t.Fatal(err)
		}
		return found
	})
	get(first, base+"/resources/counts", 403)
	get(first, base+"/access-tokens", 403)
	get(first, "/project/"+other.ID+"/metrics", 404)
	foreignOrg := f.org("other organization", map[string]string{"outsider": rbac.RoleOwner})
	foreign, err := f.projSvc.CreateProject(ctx, "outsider", "foreign", foreignOrg, nil)
	if err != nil {
		t.Fatal(err)
	}
	foreignBase := "/project/" + foreign.ID
	foreignToken := f.metricsToken("outsider", foreignBase+"/access-tokens")
	get(foreignToken, foreignBase+"/metrics", 200)
	get(first, foreignBase+"/metrics", 404)
	get(foreignToken, path, 404)
	f.want("outsider", "GET", path, "", 404)
	for id, projectID := range map[string]string{"ours": p.ID, "theirs": other.ID, "foreign": foreign.ID} {
		mustInsert(t, f.db, "cloudResource", cloud.CloudResource{ID: id, Type: cloud.TypeServer, ProjectID: projectID, Region: "r", Data: pgdoc.M{"server": pgdoc.M{"name": "same", "status": "ACTIVE"}}})
	}
	body := get(first, path, 200).Body.String()
	if strings.Contains(body, other.ID) || strings.Contains(body, foreign.ID) || !strings.Contains(body, `resource_id="ours"`) || strings.Count(body, `name="same"`) != 1 {
		t.Fatal("scrape mixed projects")
	}
	for _, level := range []string{"read", "manage", "full"} {
		code, result := f.do("owner", "POST", tokens, `{"name":"control","level":"`+level+`"}`)
		var out struct{ Data issuedAccountToken }
		if code != 200 || json.Unmarshal([]byte(result), &out) != nil {
			t.Fatalf("issue %s: %d", level, code)
		}
		get(out.Data, path, 200)
	}
	// Independent middleware, handler and buckets; both replicas consult the same primary.
	second := project.NewHandler(f.projSvc, f.projPolicy, f.orgSvc, user.NewRepo(f.db), nil, f.billing, cloud.NewRepo(f.db), nil, nil, nil, "r")
	second.SetProjectTokens(store, 365)
	second.SetProjectMetrics(true)
	replica := metricsRouter(second)
	if w := metricsGet(ctx, replica, first, path); w.Code != 200 {
		t.Fatalf("second replica: %d", w.Code)
	}
	f.projH.SetProjectMetrics(false)
	checkInit(false, true)
	get(first, path, 404)
	if code, list := f.do("owner", "GET", tokens, ""); code != 200 || !strings.Contains(list, first.ID) || strings.Contains(list, first.Token) {
		t.Fatal("token metadata unavailable or leaked while off")
	}
	f.want("owner", "DELETE", tokens+"/"+first.ID, "", 200)
	if w := metricsGet(ctx, replica, first, path); w.Code != 401 {
		t.Fatalf("revoked on first replica, second got %d", w.Code)
	}
	f.projH.SetProjectMetrics(true)
	expired := f.metricsToken("owner", tokens)
	if _, err := store.SetByID(ctx, expired.ID, pgdoc.M{"expiresAt": time.Now().Add(-time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	get(expired, path, 401)

	reader := f.metricsToken("reader", tokens)
	get(reader, path, 200)
	if err := f.orgs.UpdateMemberRole(ctx, orgID, "reader", "LIMITED"); err != nil {
		t.Fatal(err)
	}
	get(reader, path, 403)
	f.want("reader", "POST", tokens, metricsTokenRequest, 403)
	if err := f.orgs.RemoveMember(ctx, orgID, "reader"); err != nil {
		t.Fatal(err)
	}
	get(reader, path, 401)

	code, result := f.do("owner", "POST", accounts, `{"name":"monitor","level":"read"}`)
	var account struct{ Data struct{ ID string } }
	if code != 200 || json.Unmarshal([]byte(result), &account) != nil || account.Data.ID == "" {
		t.Fatalf("read account: %d", code)
	}
	accountPath := accounts + "/" + account.Data.ID
	machine := f.metricsToken("owner", accountPath+"/access-tokens")
	get(machine, path, 200)
	get(machine, base+"/resources/counts", 403)
	f.want("owner", "PATCH", accountPath, `{"disabled":true}`, 200)
	get(machine, path, 401)

	live := f.metricsToken("owner", tokens)
	status := func(value string) {
		t.Helper()
		if changed, err := f.db.C("project").SetByID(ctx, p.ID, pgdoc.M{"status": value}, nil); err != nil || !changed {
			t.Fatalf("status %s: %v", value, err)
		}
	}
	status(project.StatusDisabled)
	get(live, path, 200)
	f.want("owner", "POST", tokens, metricsTokenRequest, 409)
	status(project.StatusScheduledForDeletion)
	get(live, path, 404)
	if err := f.projects.Delete(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	get(live, path, 401)
	if n, err := store.Count(ctx, pgdoc.M{"projectId": p.ID}); err != nil || n != 0 {
		t.Fatalf("deleted project kept %d tokens: %v", n, err)
	}
	get(foreignToken, foreignBase+"/metrics", 200)
	if err := f.projects.Delete(ctx, foreign.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.orgSvc.DeleteOrganization(ctx, foreignOrg, "outsider"); err != nil {
		t.Fatal(err)
	}
	get(foreignToken, foreignBase+"/metrics", 401)
}

type stalledScrapeWriter struct {
	http.ResponseWriter
	writing  chan<- time.Time
	resume   <-chan struct{}
	deadline time.Time
}

func (w *stalledScrapeWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func (w *stalledScrapeWriter) Write(p []byte) (int, error) {
	select {
	case w.writing <- w.deadline:
		<-w.resume
	case <-w.resume:
	}
	return w.ResponseWriter.Write(p)
}

func TestProjectMetricsLimits(t *testing.T) {
	ctx := t.Context()
	f := newAuthzFixture(t)
	f.projH.SetProjectTokens(f.db.C("access_tokens"), 365)
	f.projH.SetProjectMetrics(true)
	router := metricsRouter(f.projH)
	orgID := f.org("source", map[string]string{"owner": rbac.RoleOwner})
	p, err := f.projSvc.CreateProject(ctx, "owner", "limits", orgID, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := "/project/" + p.ID
	mint := func() issuedAccountToken { return f.metricsToken("owner", base+"/access-tokens") }
	get := func(tok issuedAccountToken) *httptest.ResponseRecorder {
		return metricsGet(ctx, router, tok, base+"/metrics")
	}
	first, second := mint(), mint()
	for range 5 {
		if w := get(first); w.Code != 200 {
			t.Fatalf("short burst: %d", w.Code)
		}
	}
	if w := get(first); w.Code != 429 || w.Header().Get("Retry-After") == "" {
		t.Fatalf("past burst: %d, %v", w.Code, w.Header())
	}
	if w := get(second); w.Code != 200 {
		t.Fatalf("second token blocked: %d", w.Code)
	}

	slowTokens := []issuedAccountToken{mint(), mint()}
	t.Run("slow readers", func(t *testing.T) {
		writing, resume := make(chan time.Time, 8), make(chan struct{})
		slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stalled := &stalledScrapeWriter{ResponseWriter: w, writing: writing, resume: resume}
			router.ServeHTTP(stalled, r)
			if !stalled.deadline.IsZero() {
				t.Error("scrape left a write deadline on the connection")
			}
		})
		var writers sync.WaitGroup
		defer writers.Wait()
		defer close(resume)
		for _, tok := range slowTokens {
			for range 4 {
				writers.Go(func() {
					if w := metricsGet(ctx, slow, tok, base+"/metrics"); w.Code != 200 {
						t.Errorf("slow scrape: %d", w.Code)
					}
				})
			}
		}
		timeout := time.After(8 * time.Second)
		for range 8 {
			select {
			case deadline := <-writing:
				if deadline.IsZero() {
					t.Error("scrape write has no deadline")
				}
			case <-timeout:
				t.Fatal("eight scrapes did not reach Write")
			}
		}
		if w := get(second); w.Code != 200 {
			t.Fatalf("slow readers blocked the ninth scrape: %d", w.Code)
		}
	})

	// A row of another type sorts first and must not use any of the scrape budget.
	mustInsert(t, f.db, "cloudResource", cloud.CloudResource{ID: "a", ProjectID: p.ID, Type: cloud.TypeVolume})
	_, err = f.db.Pool.Exec(ctx, `INSERT INTO "cloudResource" (id, doc)
		SELECT 'r' || lpad(n::text,4,'0'), jsonb_build_object('projectId',$1::text,'type','SERVER','data','{"server":{"status":"READY","name":"same"}}'::jsonb)
		FROM generate_series(2001,1,-1) AS n`, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	w := get(second)
	body := w.Body.String()
	if w.Code != 200 || strings.Count(body, "proxcloud_resource_info{") != 2000 || !strings.Contains(body, `resource_id="r2000"`) || strings.Contains(body, "r2001") || !strings.HasSuffix(body, "proxcloud_truncated 1\n") {
		t.Fatal("wrong row filter, order or truncation")
	}

	// Hold the resource table, not the auth tables. Two tokens can fill all eight slots.
	one, two, extra := mint(), mint(), mint()
	tx, err := f.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE "cloudResource" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan *httptest.ResponseRecorder, 8)
	start := time.Now()
	for range 4 {
		go func() { blocked <- get(one) }()
		go func() { blocked <- get(two) }()
	}
	waitFor(t, "eight project reads waiting on the table", func() bool {
		var n int
		if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND wait_event='relation'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 8
	})
	if w := get(extra); w.Code != 503 || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("ninth scrape: %d %v", w.Code, w.Header())
	}
	for range 8 {
		select {
		case w := <-blocked:
			if w.Code != 503 || strings.Contains(w.Body.String(), "proxcloud_") || strings.Contains(w.Body.String(), "cloudResource") || time.Since(start) < 4500*time.Millisecond {
				t.Fatalf("blocked read: %d after %s", w.Code, time.Since(start))
			}
		case <-time.After(8 * time.Second):
			t.Fatal("blocked read did not time out")
		}
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if w := get(extra); w.Code != 200 {
		t.Fatalf("slots not released: %d", w.Code)
	}
}
