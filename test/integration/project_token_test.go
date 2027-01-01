//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/affiliate"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestProjectTokenLifecycle(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	store := f.db.C("access_tokens")
	f.projH.SetProjectTokens(store, 365)
	orgID := f.org("shop", map[string]string{"owner": rbac.RoleOwner, "editor": rbac.RoleMember, "reader": "LOOK", "guest": "BARE"})
	f.person("stranger")
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: orgID, Name: "LOOK", Permissions: []string{rbac.ProjectCloudResourceRead}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: orgID, Name: "BARE", Permissions: []string{rbac.ProjectUpdate}}); err != nil {
		t.Fatal(err)
	}
	makeProject := func(name string) string {
		p, err := f.projSvc.CreateProject(ctx, "owner", name, orgID, nil)
		if err != nil {
			t.Fatal(err)
		}
		return "/project/" + p.ID
	}
	base, other := makeProject("first"), makeProject("second")
	projectID := strings.TrimPrefix(base, "/project/")
	tokens, counts := base+"/access-tokens", base+"/resources/counts"
	type issued struct {
		Token, ID, Name, Hint, ProjectID, Level string
		CreatedAt, ExpiresAt                    time.Time
	}
	mint := func(sub, level string, days int) issued {
		t.Helper()
		status, body := f.do(sub, "POST", tokens, `{"name":" report ","level":"`+level+`"}`)
		var result struct{ Data issued }
		if status != 200 || json.Unmarshal([]byte(body), &result) != nil {
			t.Fatalf("issue token: %d %s", status, body)
		}
		tok := result.Data
		if !regexp.MustCompile(`^pct_[0-9a-f]{40}$`).MatchString(tok.Token) || tok.ID != auth.HashClientKeySecret(tok.Token) || tok.Name != "report" || tok.Level != level || tok.ProjectID != projectID || tok.Hint == "" || tok.ExpiresAt.Sub(tok.CreatedAt) != time.Duration(days)*24*time.Hour {
			t.Fatal("incorrect token, digest or lifetime")
		}
		return tok
	}
	const create = `{"name":"deploy","level":"full"}`
	for _, body := range []string{
		`{}`, `{"name":"bad"}`, `{"name":"bad","level":"all"}`, `{"name":"bad","level":"read","expires":"bad"}`,
		`{"name":"bad","level":"read","expiresAt":"2000-01-01T00:00:00Z"}`,
		`{"name":"bad","level":"read","expiresAt":"3000-01-01T00:00:00Z"}`,
		`{"name":"bad","level":"read","expiresAt":null}`, `{"name":" ","level":"full"}`,
		`{"name":"` + strings.Repeat("a", 101) + `","level":"read"}`, create + `{}`,
	} {
		f.want("owner", "POST", tokens, body, 400)
	}
	f.want("stranger", "POST", tokens, create, 404)
	f.want("reader", "POST", tokens, create, 403)
	if status, _ := f.doRC(&httpx.RequestContext{Sub: "owner", PAT: true}, "POST", tokens, create); status != 403 {
		t.Fatal("personal token issued another token")
	}
	read := mint("reader", "read", 90)
	full := mint("editor", "full", 90)
	f.projH.SetProjectTokens(store, 10)
	manage := mint("owner", "manage", 10)
	end := time.Now().UTC().Add(time.Hour).Truncate(time.Second).Format(time.RFC3339)
	if code, body := f.do("owner", "POST", tokens, `{"name":"short","level":"read","expiresAt":"`+end+`"}`); code != 200 || !strings.Contains(body, end) {
		t.Fatalf("custom expiry: %d %s", code, body)
	}
	overLimit := time.Now().UTC().AddDate(0, 0, 11).Format(time.RFC3339)
	f.want("owner", "POST", tokens, `{"name":"long","level":"read","expiresAt":"`+overLimit+`"}`, 400)
	f.projH.SetProjectTokens(store, 0)
	f.want("owner", "POST", tokens, create, 403)
	var doc pgdoc.M
	if found, err := store.Get(ctx, full.ID, &doc); err != nil || !found {
		t.Fatalf("token not stored under its digest: %v", err)
	}
	if raw, _ := json.Marshal(doc); strings.Contains(string(raw), full.Token) {
		t.Fatal("stored cleartext")
	}
	if n, err := f.db.C("client_api_keys").Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("wrote into legacy tokens: %d %v", n, err)
	}
	if code, body := f.do("editor", "GET", tokens, ""); code != 200 || !strings.Contains(body, full.ID) || strings.Contains(body, `"token"`) || strings.Contains(body, full.Token) || strings.Contains(body, read.ID) {
		t.Fatal("list must return only my metadata")
	}
	f.want("owner", "DELETE", tokens+"/"+full.ID, "", 404)
	f.want("editor", "DELETE", other+"/access-tokens/"+full.ID, "", 404)

	a := auth.New(nil)
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(f.projH.LookupProjectToken)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	affiliate.NewHandler(affiliate.NewRepo(f.db), f.projSvc, f.orgSvc, f.billing, user.NewRepo(f.db)).Routes(f.router)
	stream := sse.NewHandler(sse.NewPool())
	stream.SetMembership(func(ctx context.Context, sub, id string) (bool, error) {
		return f.projSvc.IsProjectMember(ctx, id, sub)
	})
	stream.Routes(f.router)
	r.Mount("/api/v1", f.router)
	call := func(tok issued, method, path, body string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok.Token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s %s: %d %s, want %d", tok.Level, method, path, w.Code, w.Body, want)
		}
		return w.Body.String()
	}
	call(read, "GET", counts, "", 200)
	// The lowest level lists the public networks of its own project. A person signed in still needs to see the project
	// and nothing more: a member whose role cannot read cloud resources lists them too.
	call(read, "GET", base+"/public-networks", "", 200)
	call(read, "GET", other+"/public-networks", "", 404)
	f.want("guest", "GET", counts, "", 403)
	f.want("guest", "GET", base+"/public-networks", "", 200)
	f.want("stranger", "GET", base+"/public-networks", "", 404)
	call(read, "POST", base+"/resource?type=SERVER", "{}", 200)
	call(read, "POST", base+"/cloud", `{"type":"SERVER"}`, 403)
	call(full, "POST", tokens, create, 404)
	call(full, "POST", base+"/sandbox-api-keys", "{}", 404)
	call(full, "GET", base+"/billing", "", 404)
	call(full, "GET", counts, "", 200)
	call(manage, "GET", base+"/s3-credentials", "", 403)
	call(manage, "POST", base+"/resource?type=KEYPAIR", "{}", 403)
	call(full, "POST", base+"/cloud", `{"type":"KEYPAIR"}`, 403)
	call(full, "POST", base+"/cloud", `{"type":"SERVER","data":{"keyName":"personal"}}`, 403)
	t.Run("instance metadata for an unattached provider", func(t *testing.T) {
		mustInsert(t, f.db, "instanceMetadataOption", pgdoc.M{"key": "global", "enabled": true})
		mustInsert(t, f.db, "instanceMetadataOption", pgdoc.M{"key": "restricted", "enabled": true, "serviceIds": []string{"unattached"}, "regions": []string{"r2"}})
		path := base + "/instance-metadata-options"
		for _, bearer := range []string{"", read.Token, full.Token} {
			req := httptest.NewRequest("GET", "/api/v1"+path, nil)
			req.Header.Set("X-Service-Id", "unattached")
			req.Header.Set("X-Region-Id", "r2")
			w := httptest.NewRecorder()
			if bearer == "" {
				req.URL.Path = path
				f.router.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "reader"})))
				if w.Code != 400 || strings.Contains(w.Body.String(), `"restricted"`) {
					t.Fatalf("session, a provider that is not the project's: %d %s", w.Code, w.Body)
				}
				if code, body := f.do("reader", "GET", path, ""); code != 200 || !strings.Contains(body, `"global"`) || strings.Contains(body, `"restricted"`) {
					t.Fatalf("session: %d %s", code, body)
				}
				continue
			}
			req.Header.Set("Authorization", "Bearer "+bearer)
			r.ServeHTTP(w, req)
			if w.Code != 404 || strings.Contains(w.Body.String(), `"restricted"`) {
				t.Errorf("project token: %d %s", w.Code, w.Body)
			}
		}
	})
	otherID := strings.TrimPrefix(other, "/project/")
	for _, route := range []struct{ method, path string }{
		{"GET", other + "/resources/counts"}, {"GET", "/init/" + otherID}, {"GET", "/search/" + otherID},
		{"POST", "/pricing/" + otherID + "/service/test"}, {"POST", "/pricing/" + otherID + "/service/test/types"},
		{"GET", "/project-invites" + other}, {"DELETE", "/project-invites" + other + "/test"},
		{"GET", "/affiliate" + other + "/config"}, {"GET", "/affiliate" + other + "/log"},
		{"GET", "/events/" + otherID},
	} {
		code, stranger := f.do("stranger", route.method, route.path, "")
		if code != 404 && code != 403 {
			t.Fatalf("nonmember on %s: %d %s", route.path, code, stranger)
		}
		for _, tok := range []issued{read, full} {
			if got := call(tok, route.method, route.path, "", code); got != stranger {
				t.Errorf("%s on %s: %q, nonmember got %q", tok.Level, route.path, got, stranger)
			}
		}
	}
	// The console's start data, with the release in it, is closed to a token in its own project too.
	for _, tok := range []issued{read, manage, full} {
		call(tok, "GET", "/init/"+projectID, "", 404)
	}
	// A forgotten handler that only asks for visibility must not open, even behind another entry point.
	rc := &httpx.RequestContext{Sub: "owner", ProjectToken: &httpx.ProjectToken{ProjectID: projectID, Level: "full"}}
	m, err := f.orgs.FindMember(ctx, orgID, "owner")
	if err != nil {
		t.Fatal(err)
	}
	rc.ProjectToken.MembershipID = m.ID
	if code, _ := f.doRC(rc, "GET", base+"/billing", ""); code != 404 {
		t.Fatalf("unkeyed GetProject: %d", code)
	}
	if !holds(t, f.orgPolicy, "owner", orgID, rbac.OrganizationRead) {
		t.Fatal("ordinary owner cannot read")
	}
	if ok, err := f.orgPolicy.HasPermission(httpx.WithRC(ctx, rc), "owner", orgID, rbac.OrganizationRead); ok || err != nil {
		t.Fatal("token retained organization role")
	}
	// These actions create a new portal pass, not a normal resource update.
	if _, err := f.db.C("project").SetByID(ctx, projectID, pgdoc.M{"services": []pgdoc.M{{"serviceId": "local"}}}, nil); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "item", "projectId": projectID, "serviceId": "local", "type": "SERVER"})
	for _, action := range []string{"DOWNLOAD", "REMOTECONTROL", "SERIAL_CONSOLE"} {
		call(full, "POST", base+"/cloud/item/action", `{"action":"`+action+`"}`, 403)
		for _, name := range []string{action, strings.ToLower(action)} {
			call(full, "POST", base+"/cloud/item/action", `{"action":"INVOKEACTION","data":{"action":"`+name+`"}}`, 403)
		}
	}
	var user pgdoc.M
	if found, err := f.db.C("users").FindOne(ctx, pgdoc.M{"sub": "editor"}, &user); err != nil || !found {
		t.Fatal("editor not found")
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "personal", "userId": user["id"], "serviceId": "local", "type": "KEYPAIR"})
	call(full, "DELETE", base+"/cloud/personal", "", 404)
	// Losing a permission, membership, then rejoining with the old role.
	if err := f.orgs.UpdateMemberRole(ctx, orgID, "editor", "LOOK"); err != nil {
		t.Fatal(err)
	}
	call(full, "GET", counts, "", 200)
	call(full, "POST", base+"/cloud", "{}", 403)
	if err := f.orgs.RemoveMember(ctx, orgID, "editor"); err != nil {
		t.Fatal(err)
	}
	call(full, "GET", counts, "", 401)
	if _, err := f.orgs.AddMember(ctx, orgID, "editor", rbac.RoleAdmin); err != nil {
		t.Fatal(err)
	}
	f.want("editor", "GET", counts, "", 200)
	call(full, "GET", counts, "", 401)
	// Unknown principal kinds and rows without a subject never fall back to their maker.
	for _, principal := range []pgdoc.M{{"type": "unknown", "id": "owner"}, {"type": "user"}} {
		if _, err := store.SetByID(ctx, manage.ID, pgdoc.M{"principal": principal}, nil); err != nil {
			t.Fatal(err)
		}
		call(manage, "GET", counts, "", 401)
	}
	if _, err := store.SetByID(ctx, manage.ID, pgdoc.M{"principal": pgdoc.M{"type": "user", "id": "owner"}}, nil); err != nil {
		t.Fatal(err)
	}
	call(manage, "GET", counts, "", 200)
	restore := unreadable(t, f.db, "users")
	call(read, "GET", counts, "", 503)
	restore()
	restore = unreadable(t, f.db, "access_tokens")
	call(read, "GET", counts, "", 503)
	restore()
	restore = unreadable(t, f.db, "auditEvent")
	f.want("reader", "DELETE", tokens+"/"+read.ID, "", 500)
	restore()
	call(read, "GET", counts, "", 200)
	f.want("reader", "DELETE", tokens+"/"+read.ID, "", 200)
	call(read, "GET", counts, "", 401)
	if n, err := f.db.C("auditEvent").Count(ctx, pgdoc.M{"resourceType": "ACCESS_TOKEN", "resourceId": read.ID}); err != nil || n != 2 {
		t.Fatalf("want one issue and one revoke event: %d %v", n, err)
	}
	if _, err := store.SetByID(ctx, manage.ID, pgdoc.M{"expiresAt": time.Now().Add(-time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	call(manage, "GET", counts, "", 401)
	if _, err := f.db.C("users").DeleteOne(ctx, pgdoc.M{"sub": "editor"}); err != nil {
		t.Fatal(err)
	}
	call(full, "GET", counts, "", 401)
	if err := f.projects.Delete(ctx, projectID); err != nil {
		t.Fatal(err)
	}
	if n, err := store.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("deleted project retained %d tokens: %v", n, err)
	}
}

// Use a real write with an in-memory provider: a passing control proves the denied calls have a valid body and target.
func TestProjectTokenResourceWrite(t *testing.T) {
	f := newSbxFixture(t, gatesHold)
	f.cluster.autoReady = true
	f.h.SetProjectTokens(f.db.C("access_tokens"), 365)
	a := auth.New(nil)
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(f.h.LookupProjectToken)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	r.Route("/api/v1", f.h.Routes)
	for _, tc := range []struct {
		level, target string
		status        int
		rows          int64
	}{{"read", "pa", 403, 0}, {"full", "pb", 404, 0}, {"manage", "pa", 200, 1}} {
		code, body := f.do(sbxA, "POST", "/project/pa/access-tokens", `{"name":"test","level":"`+tc.level+`"}`)
		var resp struct{ Data struct{ Token string } }
		if code != 200 || json.Unmarshal([]byte(body), &resp) != nil {
			t.Fatalf("issue %s: %d", tc.level, code)
		}
		req := httptest.NewRequest("POST", "/api/v1/project/"+tc.target+"/cloud", strings.NewReader(`{"type":"SANDBOX","data":{"template":"python","timeoutSeconds":600}}`))
		req.Header.Set("Authorization", "Bearer "+resp.Data.Token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		n, err := f.db.C("cloudResource").Count(t.Context(), pgdoc.M{})
		if w.Code != tc.status || n != tc.rows || int64(f.cluster.count()) != tc.rows || err != nil {
			t.Fatalf("%s on %s: %d, rows %d: %v %s", tc.level, tc.target, w.Code, n, err, w.Body)
		}
	}
}
