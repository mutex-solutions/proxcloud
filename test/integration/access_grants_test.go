//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func grantAPI(t *testing.T) (*authzFixture, string, string) {
	t.Helper()
	f := newAuthzFixture(t)
	mustInsert(t, f.db, "platformConfiguration", pgdoc.M{"_id": "site", "access": pgdoc.M{"grants": true}})
	o := f.org("one", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "lead": rbac.RoleMember,
		"member": rbac.RoleMember, "limited": "LIMITED", "staff": "STAFF", "editor": rbac.RoleMember, "target": rbac.RoleBasic})
	for role, keys := range map[string][]string{
		"LIMITED": {rbac.ProjectManageMembers, rbac.ProjectCloudResourceRead},
		"STAFF":   {rbac.OrganizationManageMembers, "project:*"},
	} {
		if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: role, Permissions: keys}); err != nil {
			t.Fatal(err)
		}
	}
	p := f.newProject(o, map[string]string{"lead": project.RoleOwner, "member": project.RoleMember, "limited": project.RoleMember})
	return f, o, p
}

func grantBody(sub, level string) string {
	return `{"principal":{"type":"user","id":"` + sub + `"},"level":"` + level + `"}`
}

type listedGrant struct {
	ID, ProjectID, Level, MadeBy string
	Principal                    struct{ Type, ID, Name, Email string }
	Inherited, Expired           bool
	CreatedAt                    time.Time
	ExpiresAt                    *time.Time
}

func (f *authzFixture) listedGrants(sub, path string, total int) []listedGrant {
	f.t.Helper()
	code, body := f.do(sub, "GET", path, "")
	var out struct {
		Data   []listedGrant
		Paging struct{ Total int }
	}
	if code != 200 || json.Unmarshal([]byte(body), &out) != nil || out.Data == nil || out.Paging.Total != total ||
		strings.Contains(body, "membershipId") || strings.Contains(body, "organizationId") {
		f.t.Fatalf("GET %s as %s: %d %s, want total %d", path, sub, code, body, total)
	}
	return out.Data
}

func TestAccessGrantPermissions(t *testing.T) {
	f, o, p := grantAPI(t)
	orgPath, path := "/organizations/"+o+"/grants", "/project/"+p+"/grants"
	other := "/project/" + f.newProject(o, nil) + "/grants"
	f.person("outsider")
	// Neither visibility nor permissions acquired this way count for delegation.
	for _, sub := range []string{"editor", "limited", "staff"} {
		f.want("owner", "POST", path, grantBody(sub, "manage"), 200)
		f.want(sub, "GET", "/project/"+p+"/resources/counts", "", 200)
	}
	for _, tc := range []struct {
		sub                          string
		organization, project, other int
	}{
		{"owner", 200, 200, 200}, {"admin", 200, 200, 200}, {"lead", 403, 200, 404},
		{"member", 403, 403, 404}, {"limited", 403, 200, 404}, {"editor", 403, 404, 404},
		{"staff", 403, 404, 404}, {"outsider", 404, 404, 404},
	} {
		for _, level := range []string{"read", "manage", "full"} {
			want := tc.project
			if tc.sub == "limited" && level != "read" {
				want = 403
			}
			body := grantBody("target", level)
			f.want(tc.sub, "POST", orgPath, body, tc.organization)
			f.want(tc.sub, "POST", path, body, want)
			f.want(tc.sub, "POST", other, body, tc.other)
		}
	}
	id := access.GrantID(o, p, "", "user", "target")
	for _, sub := range []string{"staff", "editor", "outsider"} {
		for _, req := range []struct{ method, path string }{{"GET", path}, {"POST", path}, {"DELETE", path + "/" + id}} {
			if code := f.sameAsMissing(sub, req.method, req.path, "{}", p); code != 404 {
				t.Errorf("%s as %s: %d, want 404", req.method, sub, code)
			}
		}
	}
	f.want("member", "GET", path, "", 403)
	f.want("member", "DELETE", path+"/"+id, "", 403)
	f.want("outsider", "GET", orgPath, "", 404)
	f.want("outsider", "DELETE", orgPath+"/"+id, "", 404)
	// A limited manager can lower a Full grant, or remove it outright.
	f.want("owner", "POST", path, grantBody("target", "full"), 200)
	f.want("limited", "POST", path, grantBody("target", "read"), 200)
	f.want("owner", "POST", path, grantBody("target", "full"), 200)
	f.want("limited", "DELETE", path+"/"+id, "", 200)
}

func TestAccessGrantScopesAndGroups(t *testing.T) {
	f, o, p := grantAPI(t)
	second := f.org("two", map[string]string{"owner": rbac.RoleOwner, "outsider": rbac.RoleMember})
	orgPath, path := "/organizations/"+o+"/grants", "/project/"+p+"/grants"
	other := "/project/" + f.newProject(o, nil) + "/grants"
	store := f.orgs.Access()
	mustInsert(t, f.db, store.Groups.Name(), access.Group{ID: "grp_team", OrganizationID: o, Name: "Team"})
	mustInsert(t, f.db, store.Groups.Name(), access.Group{ID: "grp_other", OrganizationID: second, Name: "Other"})
	for _, sub := range []string{"lead", "editor"} {
		m := f.grantMembership(o, sub)
		mustInsert(t, f.db, store.Members.Name(), access.GroupMember{ID: "grp_team/" + m.ID, GroupID: "grp_team", OrganizationID: o, Sub: sub, MembershipID: m.ID})
	}
	const group = `{"principal":{"type":"group","id":"grp_team"},"level":"manage"}`
	for _, at := range []string{orgPath, path} {
		f.want("owner", "POST", at, grantBody("owner", "read"), 403)
		code, missing := f.do("owner", "POST", at, grantBody("outsider", "read"))
		if got, body := f.do("owner", "POST", at, strings.Replace(group, "grp_team", "grp_other", 1)); code != 404 || got != code || body != missing {
			t.Fatalf("foreign principals: %d %s / %d %s", code, missing, got, body)
		}
	}
	f.want("lead", "POST", path, group, 403)
	f.want("owner", "POST", path, group, 200)
	f.want("editor", "GET", "/project/"+p+"/resources/counts", "", 200)
	f.want("owner", "POST", orgPath, grantBody("target", "read"), 200)
	f.want("owner", "POST", other, grantBody("target", "read"), 200)
	f.listedGrants("owner", orgPath, 1)
	f.listedGrants("staff", orgPath+"?all=true", 1)
	if rows := f.listedGrants("owner", orgPath+"?all=true&offset=1&limit=1", 3); len(rows) != 1 || rows[0].Inherited {
		t.Fatalf("all projects page: %+v", rows)
	}
	rows := f.listedGrants("lead", path+"?all=true", 1)
	if len(rows) != 1 || rows[0].Principal.Name != "Team" || rows[0].Principal.Email != "" || rows[0].Inherited {
		t.Fatalf("project owner: %+v", rows)
	}
	groupID := rows[0].ID
	orgGrant := access.GrantID(o, "", "", "user", "target")
	rows = f.listedGrants("owner", path, 2)
	if len(rows) != 2 || rows[0].ID != orgGrant || !rows[0].Inherited || rows[0].ProjectID != "" || rows[1].ID != groupID || rows[1].Inherited {
		t.Fatalf("project grants: %+v", rows)
	}
	f.want("owner", "DELETE", path+"/"+orgGrant, "", 404)
	f.want("owner", "DELETE", orgPath+"/"+groupID, "", 404)
	f.want("owner", "DELETE", other+"/"+groupID, "", 404)
	f.want("owner", "DELETE", "/organizations/"+second+"/grants/"+orgGrant, "", 404)
	f.want("target", "GET", "/project/"+p+"/resources/counts", "", 200)
	f.want("staff", "DELETE", orgPath+"/"+orgGrant, "", 200)
	f.want("target", "GET", "/project/"+p+"/resources/counts", "", 404)
	f.want("lead", "DELETE", path+"/"+groupID, "", 200)
	f.want("editor", "GET", "/project/"+p+"/resources/counts", "", 404)
}

func TestAccessGrantLifetime(t *testing.T) {
	f, o, p := grantAPI(t)
	path, counts := "/project/"+p+"/grants", "/project/"+p+"/resources/counts"
	read := grantBody("target", "read")
	with := func(field string) string { return strings.TrimSuffix(read, "}") + "," + field + "}" }
	for _, body := range []string{"{}", read + "{}", grantBody("target", "operate"), grantBody("target", "admin"), grantBody("", "read"),
		strings.Replace(read, "user", "account", 1), with(`"resourceId":""`), with(`"resourceId":null`), with(`"projectId":"two"`), with(`"expiresAt":null`),
		with(`"expiresAt":"not a date"`), with(`"expiresAt":"2000-01-01T00:00:00Z"`), with(`"expires":"2035-01-01T00:00:00Z"`)} {
		f.want("owner", "POST", path, body, 400)
	}
	for _, level := range []string{"metrics", "operate"} { // of a token, and of one server
		for _, at := range []string{path, "/organizations/" + o + "/grants"} {
			f.want("owner", "POST", at, grantBody("target", level), 400)
		}
	}
	f.want("target", "GET", counts, "", 404)
	end := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	body := with(`"expiresAt":"` + end.Format(time.RFC3339) + `"`)
	code, result := f.doRC(&httpx.RequestContext{Sub: "owner", PAT: true}, "POST", path, body)
	var out struct{ Data listedGrant }
	if code != 200 || json.Unmarshal([]byte(result), &out) != nil || strings.Contains(result, "membershipId") {
		t.Fatalf("save: %d %s", code, result)
	}
	g := out.Data
	if g.ID != access.GrantID(o, p, "", "user", "target") || g.ProjectID != p || g.MadeBy != "owner" || g.CreatedAt.IsZero() ||
		g.Principal.Name != "target@example.invalid" || g.Principal.Email != g.Principal.Name || g.ExpiresAt == nil || !g.ExpiresAt.Equal(end) || g.Expired {
		t.Fatalf("saved grant: %+v", g)
	}
	f.want("target", "GET", counts, "", 200)
	if _, err := f.orgs.Access().Grants.SetByID(t.Context(), g.ID, pgdoc.M{"expiresAt": end.Add(-2 * time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("target", "GET", counts, "", 404)
	if _, _, err := user.NewRepo(f.db).UpdateName(t.Context(), "target", "New", "Name"); err != nil {
		t.Fatal(err)
	}
	if rows := f.listedGrants("owner", path, 1); !rows[0].Expired || rows[0].Principal.Name != "New Name" {
		t.Fatalf("expired: %+v", rows)
	}
	f.want("owner", "DELETE", path+"/"+g.ID, "", 200)
	f.want("owner", "DELETE", path+"/"+g.ID, "", 404)
	f.want("owner", "POST", path, body, 200)
	f.want("admin", "POST", path, grantBody("target", "full"), 200)
	if rows := f.listedGrants("owner", path, 1); rows[0].ID != g.ID || rows[0].ExpiresAt != nil || rows[0].Level != "full" || rows[0].MadeBy != "admin" {
		t.Fatalf("replacement: %+v", rows)
	}
	f.want("target", "GET", counts, "", 200)
	f.want("owner", "DELETE", path+"/"+g.ID, "", 200)
	f.want("target", "GET", counts, "", 404)
	f.want("owner", "POST", path, read, 200)
	f.want("owner", "DELETE", "/organizations/"+o+"/member/target", "", 200)
	f.join("owner", o, "target", `{"email":"target@example.invalid","role":"MEMBER","projectIds":[]}`)
	f.want("target", "GET", counts, "", 404)
	f.listedGrants("owner", path, 0)
}

func TestAccessGrantSwitchAndStatus(t *testing.T) {
	f, o, p := grantAPI(t)
	path, orgPath := "/project/"+p+"/grants", "/organizations/"+o+"/grants"
	body := grantBody("target", "read")
	for _, status := range []string{project.StatusDisabled, project.StatusScheduledForDeletion} {
		f.want("owner", "POST", path, body, 200)
		if _, err := f.db.C("project").SetByID(t.Context(), p, pgdoc.M{"status": status}, nil); err != nil {
			t.Fatal(err)
		}
		f.want("owner", "POST", path, body, 409)
		rows := f.listedGrants("owner", path, 1)
		f.want("owner", "DELETE", path+"/"+rows[0].ID, "", 200)
		if _, err := f.db.C("project").SetByID(t.Context(), p, pgdoc.M{"status": project.StatusEnabled}, nil); err != nil {
			t.Fatal(err)
		}
	}
	f.want("owner", "POST", path, body, 200)
	f.want("owner", "POST", orgPath, body, 200)
	restore := unreadable(t, f.db, "platformConfiguration")
	f.want("owner", "POST", path, body, 503)
	restore()
	if _, err := f.db.C("platformConfiguration").SetByID(t.Context(), "site", nil, []string{"access"}); err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{orgPath, path} {
		f.want("owner", "POST", at, body, 403)
		f.want("target", "GET", "/project/"+p+"/resources/counts", "", 200)
		rows := f.listedGrants("owner", at, 1)
		f.want("owner", "DELETE", at+"/"+rows[0].ID, "", 200)
	}
	f.want("target", "GET", "/project/"+p+"/resources/counts", "", 404)
}

func TestAccessGrantAudit(t *testing.T) {
	f, o, p := grantAPI(t)
	path := "/project/" + p + "/grants"
	read := grantBody("target", "read")
	id := access.GrantID(o, p, "", "user", "target")
	if err := f.db.C("auditEvent").Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	restore := unreadable(t, f.db, "auditEvent")
	f.want("owner", "POST", path, read, 500)
	restore()
	f.listedGrants("owner", path, 0)
	f.want("owner", "POST", path, read, 200)
	restore = unreadable(t, f.db, "auditEvent")
	f.want("owner", "DELETE", path+"/"+id, "", 500)
	restore()
	f.want("owner", "POST", path, grantBody("target", "full"), 200)
	f.want("owner", "DELETE", path+"/"+id, "", 200)
	for action, level := range map[string]string{audit.ActionCreate: "read", audit.ActionUpdate: "full", audit.ActionDelete: "full"} {
		ev := orgEvents(t, f.db, o, action, "ACCESS_GRANT", 1)[0]
		if ev.ResourceID != id || ev.ProjectID != p || ev.Actor.ID != "owner" || ev.EventContext != audit.ContextProject {
			t.Fatalf("audit: %+v", ev)
		}
		wantMeta(t, ev, map[string]any{"principalType": "user", "principalId": "target", "organizationId": o, "projectId": p, "level": level})
	}
}

func TestAccessGrantRechecksProjectOwner(t *testing.T) {
	f, _, p := grantAPI(t)
	path := "/project/" + p + "/grants"
	done := make(chan int, 1)
	err := f.db.WithTx(t.Context(), func(ctx context.Context) error {
		// Other transactions still see the old owner until this one commits.
		if _, err := f.db.C("project").SetByID(ctx, p, nil, []string{"memberships"}); err != nil {
			return err
		}
		go func() {
			code, _ := f.do("lead", "POST", path, grantBody("target", "read"))
			done <- code
		}()
		waitBlocked(t, f.db, "transactionid")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 404 {
		t.Fatalf("former project owner: %d, want 404", code)
	}
	f.listedGrants("owner", path, 0)
}

func TestAccessGrantConcurrentLimit(t *testing.T) {
	f, o, p := grantAPI(t)
	path := "/project/" + p + "/grants"
	for i := range 199 {
		putDecisionGrant(t, f.orgs.Access(), access.Grant{OrganizationID: o, Principal: access.Principal{Type: "user", ID: fmt.Sprint(i)}, Level: "read"})
	}
	results := make(chan string, 2)
	for _, actor := range []string{"owner", "admin"} {
		go func() {
			code, body := f.do(actor, "POST", path, grantBody("target", "read"))
			var out struct{ Data listedGrant }
			if code != 200 || json.Unmarshal([]byte(body), &out) != nil {
				t.Errorf("concurrent POST: %d %s", code, body)
			}
			results <- out.Data.ID
		}()
	}
	if a, b := <-results, <-results; a == "" || a != b {
		t.Fatalf("ids %q and %q", a, b)
	}
	f.listedGrants("lead", path, 1) // The project owner sees no inherited grants.
	f.want("owner", "POST", path, grantBody("target", "manage"), 200)
	f.want("owner", "POST", path, grantBody("member", "read"), 409)
	f.want("owner", "POST", "/organizations/"+o+"/grants", grantBody("target", "read"), 409)
}

func TestAccessGrantCredentials(t *testing.T) {
	f, o, p := grantAPI(t)
	base := "/project/" + p
	f.projH.SetProjectTokens(f.db.C("access_tokens"), 30)
	f.projH.SetSandboxKeys(f.db.C("sandbox_api_keys"))
	f.router.Route("/e2b", f.projH.E2BRoutes)
	sandbox := sbxFixture{t: t, router: f.router}
	key := sandbox.mintKey("member", p)
	const full = `{"name":"deploy","level":"full"}`
	code, body := f.do("owner", "POST", base+"/service-accounts", full)
	var account struct{ Data struct{ ID string } }
	if code != 200 || json.Unmarshal([]byte(body), &account) != nil || account.Data.ID == "" {
		t.Fatalf("service account: %d %s", code, body)
	}
	mint := func(sub, path string) string {
		t.Helper()
		code, body := f.do(sub, "POST", path+"/access-tokens", full)
		var out struct{ Data issuedAccountToken }
		if code != 200 || json.Unmarshal([]byte(body), &out) != nil || out.Data.Token == "" {
			t.Fatalf("mint: %d", code)
		}
		return out.Data.Token
	}
	member := mint("member", base)
	service := mint("owner", base+"/service-accounts/"+account.Data.ID)
	a := auth.New(nil)
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	a.SetProjectTokenLookup(f.projH.LookupProjectToken)
	r := chi.NewRouter()
	r.Use(a.Enforce)
	r.Mount("/api/v1", f.router)
	call := func(token, method, path, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: %d, want %d", method, path, w.Code, want)
		}
	}
	counts := base + "/resources/counts"
	for _, token := range []string{mint("owner", base), service} {
		call(token, "GET", counts, "", 200)
		call(token, "GET", "/shared-servers", "", 403)
		call(token, "GET", "/shared-servers/one", "", 403)
		call(token, "POST", "/shared-servers/one/action", `{"action":"START"}`, 403)
		for _, level := range []string{"read", "manage", "full"} {
			call(token, "POST", base+"/grants", grantBody("target", level), 404)
			call(token, "POST", "/organizations/"+o+"/grants", grantBody("target", level), 403)
		}
	}
	call(member, "GET", counts, "", 200)
	// Simulate a previous version leaving both credentials behind at removal.
	if _, err := f.db.C("project").SetByID(t.Context(), p, nil, []string{"memberships"}); err != nil {
		t.Fatal(err)
	}
	f.want("owner", "POST", base+"/grants", grantBody("member", "full"), 200)
	f.want("member", "GET", counts, "", 200)
	call(member, "GET", counts, "", 404)
	if code, _ := sandbox.e2b(key, "GET", "/v2/sandboxes", ""); code != 403 {
		t.Fatalf("sandbox key status: %d, want 403", code)
	}
}
