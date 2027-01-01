//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// grant gives sub a level at a project, or in the whole organization when projectID is empty.
func (f *authzFixture) grant(orgID, projectID, sub, level string) access.Grant {
	f.t.Helper()
	g := access.Grant{OrganizationID: orgID, ProjectID: projectID, Level: level,
		Principal: access.Principal{Type: "user", ID: sub}, MembershipID: f.grantMembership(orgID, sub).ID}
	putDecisionGrant(f.t, f.orgs.Access(), g)
	return g
}

func TestProjectListWithGrants(t *testing.T) {
	f := newAuthzFixture(t)
	ctx, s := t.Context(), f.orgs.Access()
	people := map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember}
	o, dst := f.org("one", people), f.org("two", people)
	a, b, moved := f.newProject(o, nil), f.newProject(o, nil), f.newProject(dst, nil)
	mine := f.newProject(o, map[string]string{"mia": project.RoleMember})
	list := func(what string, want ...string) {
		t.Helper()
		views, err := f.projSvc.ListForSub(ctx, "mia")
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		got := []string{}
		for _, v := range views {
			got = append(got, v.ID)
		}
		slices.Sort(got)
		want = append(want, mine)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	list("no grant")
	g := f.grant(o, a, "mia", "read")
	f.grant(o, mine, "mia", "full")
	list("a grant at a project, and one at a project she is in", a)
	restore := unreadable(t, f.db, s.Grants.Name())
	_, err := f.projSvc.ListForSub(ctx, "mia")
	wantStatus(t, err, http.StatusServiceUnavailable)
	restore()

	// The project was in the organization when the grant was given. She is a member of both organizations.
	f.grant(o, moved, "mia", "full")
	f.want("mia", "GET", "/project/"+moved, "", 404)
	list("a grant left behind by a move", a)

	server := g
	server.ProjectID, server.ResourceID, server.Level = b, "server", "operate"
	putDecisionGrant(t, s, server)
	list("a grant for one server", a)

	ended := time.Now().UTC().Add(-time.Minute)
	g.ExpiresAt = &ended
	putDecisionGrant(t, s, g)
	list("ended")

	mustInsert(t, f.db, s.Groups.Name(), access.Group{ID: "grp_team", OrganizationID: o, Name: "Team"})
	mustInsert(t, f.db, s.Members.Name(), access.GroupMember{ID: "grp_team/" + g.MembershipID, OrganizationID: o, GroupID: "grp_team", Sub: "mia", MembershipID: g.MembershipID})
	putDecisionGrant(t, s, access.Grant{OrganizationID: o, ProjectID: b, Principal: access.Principal{Type: "group", ID: "grp_team"}, Level: "manage"})
	list("through a group", b)

	everywhere := f.grant(o, "", "mia", "read")
	list("in the whole organization", a, b)

	f.want("owner", "DELETE", "/organizations/"+o+"/member/mia", "", 200)
	putDecisionGrant(t, s, everywhere) // as if the cleanup had been missed
	if views, err := f.projSvc.ListForSub(ctx, "mia"); err != nil || len(views) != 0 {
		t.Errorf("out of the organization: %v %v", views, err)
	}
}

func TestInitShowsWhatTheCallerHolds(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("one", map[string]string{"owner": rbac.RoleOwner, "member": rbac.RoleMember, "lead": "NOTHING",
		"viewer": rbac.RoleMember, "editor": rbac.RoleMember, "full": rbac.RoleMember})
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "NOTHING", Permissions: []string{rbac.OrganizationRead}}); err != nil {
		t.Fatal(err)
	}
	p := f.newProject(o, map[string]string{"member": project.RoleMember, "lead": project.RoleOwner})
	for sub, level := range map[string]string{"viewer": "read", "editor": "manage", "full": "full"} {
		f.grant(o, p, sub, level)
	}
	check := func(what string, rc *httpx.RequestContext, want []string) {
		t.Helper()
		code, body := f.doRC(rc, "GET", "/init/"+p, "")
		var init struct {
			Data struct{ CurrentUserPermissions []string }
		}
		if code != 200 || json.Unmarshal([]byte(body), &init) != nil || !slices.Equal(init.Data.CurrentUserPermissions, want) {
			t.Errorf("%s: %d %s, want %v", what, code, body, want)
		}
	}
	for sub, level := range map[string]string{"viewer": "read", "editor": "manage", "full": "full", "member": "full", "lead": "full", "owner": "full"} {
		check(sub, &httpx.RequestContext{Sub: sub}, rbac.TokenPermissions(level))
	}
	// The router lets no project token in (TestProjectTokenLifecycle). Behind it the level would still limit the list.
	check("a token of level read", &httpx.RequestContext{Sub: "member", ProjectToken: &httpx.ProjectToken{ProjectID: p,
		MembershipID: f.grantMembership(o, "member").ID, Level: "read", ReadRequest: true}}, rbac.TokenPermissions("read"))

	// The visibility and the gate of the route are the first two reads, the list is made of the later ones.
	fault := faultReads(t, f.db)
	if !fault.during(f.orgs.Access().Grants.Name(), 3, func() { f.want("viewer", "GET", "/init/"+p, "", 503) }) {
		t.Error("the permissions of a viewer were not read")
	}
}

// What everybody in a project may look at stays open to a member whose role reads no cloud resources.
func TestProjectViewNeedsNoCloudRead(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("one", map[string]string{"owner": rbac.RoleOwner, "hr": "STAFFING", "viewer": rbac.RoleMember, "plain": rbac.RoleMember})
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "STAFFING", Permissions: []string{rbac.ProjectManageMembers}}); err != nil {
		t.Fatal(err)
	}
	p := f.newProject(o, map[string]string{"hr": project.RoleMember})
	f.grant(o, p, "viewer", "read")
	for _, path := range []string{"/project/" + p, "/project/" + p + "/service", "/project/" + p + "/service/x1/location", "/project/" + p + "/public-networks"} {
		f.want("hr", "GET", path, "", 200)
		f.want("viewer", "GET", path, "", 200)
		f.want("plain", "GET", path, "", 404)
	}
	f.want("hr", "GET", "/init/"+p, "", 403)
	code, body := f.do("viewer", "GET", "/project/"+p, "")
	if code != 200 || strings.Contains(body, "@example.invalid") {
		t.Errorf("a viewer reads addresses in the project: %d %s", code, body)
	}
}

// A project that its payer holds down tells a grant holder that it is off, and a member why.
func TestProjectInitKeepsThePayersStateFromAGrant(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("one", map[string]string{"member": rbac.RoleMember, "viewer": rbac.RoleMember})
	p := f.newProject(o, map[string]string{"member": project.RoleMember})
	f.grant(o, p, "viewer", "full")
	mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"_id": "one"})
	if _, err := f.db.C("project").SetByID(t.Context(), p, pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	for sub, want := range map[string]string{"member": project.ReasonBillingProfileMissing, "viewer": project.ReasonNotEnabled} {
		if code, body := f.do(sub, "POST", "/project/"+p+"/init", "{}"); code != 409 || !strings.Contains(body, `"reason":"`+want+`"`) {
			t.Errorf("%s: %d %s, want 409 %s", sub, code, body, want)
		}
	}
}

func TestEventStreamWithAGrant(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	o := f.org("one", map[string]string{"owner": rbac.RoleOwner, "viewer": rbac.RoleMember, "leaving": rbac.RoleMember})
	p := f.newProject(o, nil)
	g := f.grant(o, p, "viewer", "read")
	f.grant(o, p, "leaving", "read")
	if in, err := f.projSvc.IsProjectMember(ctx, p, "leaving"); !in || err != nil {
		t.Fatalf("with a grant: %v %v", in, err)
	}
	users := user.NewRepo(f.db)
	u, err := users.FindBySub(ctx, "leaving")
	if err != nil || u == nil {
		t.Fatal(err)
	}
	if err := users.MarkDeleting(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"leaving", "owner"} { // being deleted; an owner of the organization who is not in the project
		if in, err := f.projSvc.IsProjectMember(ctx, p, sub); in || err != nil {
			t.Errorf("%s: %v %v", sub, in, err)
		}
	}

	pool := sse.NewPool()
	f.eventStream(pool)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	opened, ended := make(chan struct{}), make(chan struct{})
	w := closeOnFlush{httptest.NewRecorder(), sync.OnceFunc(func() { close(opened) })}
	go func() {
		defer close(ended)
		req := httptest.NewRequest("GET", "/events/"+p, nil)
		f.router.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "viewer"})))
	}()
	select {
	case <-opened:
	case <-ended:
		t.Fatalf("a viewer's stream did not open: %d %s", w.Code, w.Body)
	}
	id := access.GrantID(g.OrganizationID, g.ProjectID, "", g.Principal.Type, g.Principal.ID)
	if _, err := f.orgs.Access().Grants.DeleteByID(ctx, id); err != nil {
		t.Fatal(err)
	}
	// An answer about the membership counts for five seconds; the first event after that asks again.
	for tick := time.Tick(100 * time.Millisecond); ; {
		select {
		case <-ended:
			if ctx.Err() != nil {
				t.Fatal("the stream outlived the grant")
			}
			return
		case <-tick:
			pool.Notify(sse.SseData{Type: "cloud_resource", ProjectID: p})
		}
	}
}

// Personal sandbox keys and registry logins count only rights held without a grant, when they are made and when they are used.
func TestGrantDoesNotCarryPersonalCredentials(t *testing.T) {
	f := newRegFixture(t)
	f.enableE2B()
	s := access.NewStore(f.db)
	const d, e, keys, logins = "sub-d", "sub-e", "/project/pa/sandbox-api-keys", "/project/pa/registry/tokens"
	for sub, id := range map[string]string{d: "md", e: "me"} {
		mustInsert(t, f.db, "users", pgdoc.M{"sub": sub, "email": sub + "@example.org"})
		mustInsert(t, f.db, "organization_members", pgdoc.M{"_id": id, "organizationId": "oa", "sub": sub, "roles": []string{"MEMBER"}})
	}
	mustInsert(t, f.db, "roleDefinition", pgdoc.M{"organizationId": "oa", "name": "VIEWER", "permissions": []string{rbac.ProjectCloudResourceRead}})
	set := func(table, id string, v pgdoc.M) {
		t.Helper()
		if ok, err := f.db.C(table).SetByID(t.Context(), id, v, nil); err != nil || !ok {
			t.Fatalf("%s %s: %v %v", table, id, ok, err)
		}
	}
	set("project", "pa", pgdoc.M{"memberships": []pgdoc.M{{"sub": sbxA, "role": project.RoleOwner}, {"sub": d, "role": "MEMBER"}}})
	key := f.mintKey(d, "pa")
	login, token := f.mint(d, "pa", `{"name":"d"}`)
	routes := func(what, sub string, want int) {
		t.Helper()
		for _, c := range [][3]string{{"GET", keys}, {"POST", keys, `{"name":"x"}`}, {"DELETE", keys + "/x"},
			{"GET", logins}, {"POST", logins, `{"name":"x"}`}, {"DELETE", logins + "/" + login}} {
			if code, body := f.do(sub, c[0], c[1], c[2]); code != want {
				t.Errorf("%s: %s %s %d %s, want %d", what, c[0], c[1], code, body, want)
			}
		}
	}
	use := func(what string, want int) {
		t.Helper()
		if code, body := f.e2b(key, "GET", "/sandboxes", ""); code != want {
			t.Errorf("%s: sandbox key %d %s, want %d", what, code, body, want)
		}
		if code, _, msg, _ := f.pass("x", token, regHost, scopeOf("pa/app", "pull")); code != want {
			t.Errorf("%s: registry login %d %s, want %d", what, code, msg, want)
		}
	}
	use("a member", 200)

	for sub, membership := range map[string]string{d: "md", e: "me"} {
		for projectID, level := range map[string]string{"pa": "manage", "": "full"} {
			putDecisionGrant(t, s, access.Grant{OrganizationID: "oa", ProjectID: projectID, Level: level, MembershipID: membership,
				Principal: access.Principal{Type: "user", ID: sub}})
		}
	}
	set("organization_members", "md", pgdoc.M{"roles": []string{"VIEWER"}})
	// The grants do work: the same two may change the project.
	for _, sub := range []string{d, e} {
		if code, body := f.do(sub, "DELETE", "/project/pa/cloud/none", ""); code == 403 || strings.Contains(body, `"pa"`) {
			t.Fatalf("the grants of %s do not count: %d %s", sub, code, body)
		}
	}
	routes("only a grant", e, 404)
	routes("a role that reads, and grants", d, 403)
	use("a role that reads, and grants", 403)
	set("organization_members", "md", pgdoc.M{"roles": []string{"MEMBER"}})
	use("the role is back", 200)
}
