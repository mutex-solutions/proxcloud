//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (f *authzFixture) grantMembership(orgID, sub string) access.Membership {
	f.t.Helper()
	m, err := f.orgs.FindMember(f.t.Context(), orgID, sub)
	if err != nil || m == nil {
		f.t.Fatalf("membership of %s: %v", sub, err)
	}
	return access.Membership{OrganizationID: orgID, ID: m.ID}
}

func putDecisionGrant(t *testing.T, s *access.Store, g access.Grant) {
	t.Helper()
	id := access.GrantID(g.OrganizationID, g.ProjectID, g.ResourceID, g.Principal.Type, g.Principal.ID)
	if err := s.Grants.Upsert(t.Context(), id, g); err != nil {
		t.Fatal(err)
	}
}

func TestGrantDecisionAndRejoin(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	o := f.org("one", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember})
	p, other := f.newProject(o, nil), f.newProject(o, nil)
	m := f.grantMembership(o, "mia")
	s := f.orgs.Access()
	counts := "/project/" + p + "/resources/counts"
	f.want("mia", "GET", counts, "", 404)
	g := access.Grant{OrganizationID: o, ProjectID: p, Principal: access.Principal{Type: "user", ID: "mia"}, MembershipID: m.ID, Level: "read"}
	putDecisionGrant(t, s, g)
	f.want("mia", "GET", counts, "", 200)
	f.want("mia", "GET", "/project/"+p+"/members", "", 404)
	f.want("mia", "GET", "/project/"+other+"/resources/counts", "", 404)
	wantStatus(t, f.projPolicy.RequireProjectPermission(ctx, "mia", f.project(p), rbac.ProjectCloudResourceManage), 403)
	wantStatus(t, f.projPolicy.RequireOwnPermission(ctx, "mia", f.project(p), rbac.ProjectCloudResourceRead), 404)
	if _, err := f.projSvc.GetProject(ctx, "mia", p); err == nil {
		t.Fatal("bare project lookup used a grant")
	} else {
		wantStatus(t, err, 404)
	}

	// A scoped project token cannot revive, and ordinary role access needs no grant read.
	for _, table := range []*pgdoc.Store{s.Grants, s.Groups, s.Members} {
		restore := unreadable(t, f.db, table.Name())
		f.want("mia", "GET", counts, "", 503)
		f.want("owner", "GET", counts, "", 200)
		f.want("mia", "GET", "/project/"+p+"/members", "", 404)
		token := &httpx.ProjectToken{ProjectID: p, MembershipID: m.ID, Level: "full", ReadRequest: true}
		if code, body := f.doRC(&httpx.RequestContext{Sub: "mia", ProjectToken: token}, "GET", counts, ""); code != 404 {
			t.Fatalf("project token: %d %s", code, body)
		}
		_, err := s.Places(ctx, []access.Membership{m}, time.Now())
		wantStatus(t, err, 503)
		restore()
	}
	fault := faultReads(t, f.db)
	if !fault.during(s.Grants.Name(), 2, func() { f.want("mia", "GET", counts, "", 503) }) {
		t.Fatal("the permission check did not re-read grants after the visibility check")
	}
	now := time.Now().UTC()
	g.ExpiresAt = &now
	putDecisionGrant(t, s, g)
	f.want("mia", "GET", counts, "", 404)
	live, err := s.Live(ctx, access.Query{OrganizationID: o, MembershipID: m.ID, ProjectID: p}, now)
	if err != nil || len(live) != 1 || live[0].Active(now) || live[0].Group != "" || live[0].MembershipID != m.ID {
		t.Fatalf("ended grant: %+v %v", live, err)
	}
	places, err := s.Places(ctx, []access.Membership{m}, now)
	if err != nil || len(places.Projects) != 0 {
		t.Fatalf("ended places: %+v %v", places, err)
	}
	g.ProjectID, g.ExpiresAt = "", nil
	putDecisionGrant(t, s, g)
	f.want("mia", "GET", counts, "", 200)
	f.want("mia", "GET", "/project/"+other+"/resources/counts", "", 200)
	places, err = s.Places(ctx, []access.Membership{m}, now)
	if err != nil || !slices.Equal(places.OrganizationIDs, []string{o}) || len(places.Projects) != 0 {
		t.Fatalf("organization places: %+v %v", places, err)
	}
	f.want("owner", "DELETE", "/organizations/"+o+"/member/mia", "", 200)
	// Even if a previous version left the old grant behind, it belongs to the old join.
	putDecisionGrant(t, s, g)
	f.join("owner", o, "mia", `{"email":"mia@example.invalid","role":"MEMBER","projectIds":[]}`)
	f.want("mia", "GET", counts, "", 404)
}

func TestGrantGroupsAndPlaces(t *testing.T) {
	f := newAuthzFixture(t)
	ctx, now := t.Context(), time.Now().UTC()
	people := map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember}
	o, dst := f.org("one", people), f.org("two", people)
	p := f.newProject(o, nil)
	m := f.grantMembership(o, "mia")
	ms := []access.Membership{m, f.grantMembership(dst, "mia")}
	s := f.orgs.Access()
	group := access.Group{ID: "grp_team", OrganizationID: o, Name: "Team"}
	mustInsert(t, f.db, s.Groups.Name(), group)
	member := access.GroupMember{ID: group.ID + "/" + m.ID, OrganizationID: o, GroupID: group.ID, Sub: "mia", MembershipID: m.ID}
	g := access.Grant{OrganizationID: o, ProjectID: p, Principal: access.Principal{Type: "group", ID: group.ID}, Level: "manage"}
	putDecisionGrant(t, s, g)
	g.ResourceID, g.Level = "server", "operate"
	putDecisionGrant(t, s, g)
	q := access.Query{OrganizationID: o, MembershipID: m.ID, ProjectID: p}
	check := func(want int) {
		t.Helper()
		live, err := s.Live(ctx, q, now)
		if err != nil || len(live) != want {
			t.Fatalf("live: %+v %v, want %d", live, err, want)
		}
		if want == 1 && (live[0].MembershipID != m.ID || live[0].Group != group.Name || live[0].Level != "manage" || live[0].ResourceID != "") {
			t.Fatalf("group grant: %+v", live)
		}
		places, err := s.Places(ctx, ms, now)
		if err != nil || len(places.Projects) != want || len(places.Servers) != want || len(places.OrganizationIDs) != 0 {
			t.Fatalf("places: %+v %v", places, err)
		}
	}
	check(0)
	mustInsert(t, f.db, s.Members.Name(), member)
	check(1)
	for days, want := range map[int]int{6: 1, 7: 0, 8: 0} {
		signIn := now.Add(-time.Duration(days) * 24 * time.Hour)
		member.SignedInAt = &signIn
		if err := s.Members.Upsert(ctx, member.ID, member); err != nil {
			t.Fatal(err)
		}
		check(want)
		if ok, err := f.projPolicy.HasProjectPermission(ctx, "mia", f.project(p), rbac.ProjectCloudResourceManage); err != nil || ok != (want == 1) {
			t.Fatalf("%d days since sign-in: %v %v", days, ok, err)
		}
	}
	if _, err := s.Members.SetByID(ctx, member.ID, nil, []string{"signedInAt"}); err != nil {
		t.Fatal(err)
	}
	q.ResourceID = "server"
	live, err := s.Live(ctx, q, now)
	if err != nil || len(live) != 1 || live[0].ResourceID != "server" || live[0].Level != "operate" {
		t.Fatalf("server: %+v %v", live, err)
	}
	if _, err := f.db.C("project").SetByID(ctx, p, pgdoc.M{"organizationId": dst}, nil); err != nil {
		t.Fatal(err)
	}
	places, err := s.Places(ctx, ms, now)
	if err != nil || !slices.Equal(places.Projects, []access.ProjectPlace{{OrganizationID: o, ProjectID: p}}) ||
		len(places.Servers) != 1 || places.Servers[0].OrganizationID != o || places.Servers[0].ResourceID != "server" {
		t.Fatalf("original places: %+v %v", places, err)
	}
	f.want("mia", "GET", "/project/"+p+"/resources/counts", "", 404)
	if err := s.DropResources(ctx, "unrelated", "server"); err != nil {
		t.Fatal(err)
	}
	grants, err := s.GrantsOfGroup(ctx, o, group.ID)
	if err != nil || len(grants) != 1 || grants[0].ProjectID != p || grants[0].ResourceID != "" {
		t.Fatalf("group after dropping server: %+v %v", grants, err)
	}
}

func TestGrantDoesNotOpenInvitations(t *testing.T) {
	f, o, _, p, _ := hiddenProject(t)
	m := f.grantMembership(o, "staffing")
	putDecisionGrant(t, f.orgs.Access(), access.Grant{OrganizationID: o, ProjectID: p, MembershipID: m.ID,
		Principal: access.Principal{Type: "user", ID: "staffing"}, Level: "full"})
	f.want("staffing", "GET", "/project/"+p+"/resources/counts", "", 200)
	invite := mustInsertID(t, f.db, "projectInvite", pgdoc.M{"projectId": p, "email": "guest@example.invalid", "invitedBy": "olga", "expiresAt": time.Now().Add(time.Hour)})
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/project-invites/invite", `{"email":"staffing@example.invalid","projectId":"` + p + `"}`},
		{"GET", "/project-invites/project/" + p, ""},
		{"DELETE", "/project-invites/project/" + p + "/" + invite, ""},
	} {
		if code := f.sameAsMissing("staffing", tc.method, tc.path, tc.body, p); code != http.StatusNotFound {
			t.Errorf("%s %s: %d", tc.method, tc.path, code)
		}
	}
}

func TestGrantDoesNotDelegate(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	o := f.org("org", map[string]string{"owner": rbac.RoleOwner, "viewer": "VIEW", "manager": "MANAGER", "all": "ALL", "member": rbac.RoleMember})
	for role, keys := range map[string][]string{
		"VIEW":    {rbac.ProjectManageMembers, rbac.ProjectCloudResourceRead},
		"MANAGER": {rbac.ProjectManageMembers, rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage},
		"ALL":     {"*"},
	} {
		if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: o, Name: role, Permissions: keys}); err != nil {
			t.Fatal(err)
		}
	}
	p := f.project(f.newProject(o, map[string]string{"viewer": project.RoleMember, "manager": project.RoleMember, "member": project.RoleMember}))
	putDecisionGrant(t, f.orgs.Access(), access.Grant{OrganizationID: o, ProjectID: p.ID, Level: "manage",
		Principal: access.Principal{Type: "user", ID: "viewer"}, MembershipID: f.grantMembership(o, "viewer").ID})
	if err := f.projPolicy.RequireProjectPermission(ctx, "viewer", p, rbac.ProjectCloudResourceManage); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, f.projPolicy.RequireOwnPermission(ctx, "viewer", p, rbac.ProjectCloudResourceManage), 403)
	if ok, err := f.projPolicy.HasOwnPermission(ctx, "viewer", p, rbac.ProjectCloudResourceManage); err != nil || ok {
		t.Fatalf("grant counted as own: %v %v", ok, err)
	}
	for _, level := range []string{"manage", "operate"} {
		wantStatus(t, f.projPolicy.MayGive(ctx, "viewer", p, level), 403)
		if err := f.projPolicy.MayGive(ctx, "manager", p, level); err != nil {
			t.Fatal(err)
		}
	}
	wantStatus(t, f.projPolicy.MayGive(ctx, "manager", p, "full"), 403)
	wantStatus(t, f.projPolicy.MayGive(ctx, "member", p, "read"), 403)
	wantStatus(t, f.orgPolicy.MayGive(ctx, "all", o, "read"), 403)
	wantStatus(t, f.orgPolicy.MayGive(ctx, "member", o, "read"), 403)
	wantStatus(t, f.orgPolicy.MayGive(ctx, "owner", o, "operate"), 403)
	if err := f.orgPolicy.MayGive(ctx, "owner", o, "full"); err != nil {
		t.Fatal(err)
	}
}

func TestGrantCleanupConcurrentWithProjectDeletion(t *testing.T) {
	for _, tc := range []struct{ waiting, table string }{
		{"member removal", "project"}, {"user deletion", "project"},
		{"member removal", "access_tokens"}, {"user deletion", "access_tokens"}, {"project deletion", "access_tokens"},
	} {
		t.Run(tc.waiting+" waits on "+tc.table, func(t *testing.T) {
			f := newUserDeleteFixture(t)
			orgs, projects := org.NewRepo(f.db), project.NewRepo(f.db)
			m, err := orgs.FindMember(t.Context(), f.orgID, "gone-sub")
			if err != nil || m == nil {
				t.Fatal(err)
			}
			p := project.Project{Name: "one", OrganizationID: f.orgID}
			if tc.table == "project" {
				p.Memberships = []project.Membership{{Sub: m.Sub, Role: project.RoleMember}}
			}
			id := mustInsertID(t, f.db, "project", p)
			g := access.Grant{OrganizationID: f.orgID, ProjectID: id, Principal: access.Principal{Type: "user", ID: m.Sub}, MembershipID: m.ID, Level: "read"}
			putDecisionGrant(t, orgs.Access(), g)
			row := id
			if tc.table == "access_tokens" { // A token and a grant can outlive a project membership.
				row = mustInsertID(t, f.db, tc.table, pgdoc.M{"projectId": id, "principal": g.Principal})
			}

			first := func(ctx context.Context) error { return projects.Delete(ctx, id) }
			waiting := func(ctx context.Context) error { return orgs.RemoveMember(ctx, f.orgID, m.Sub) }
			switch tc.waiting {
			case "project deletion":
				first, waiting = waiting, first
			case "user deletion":
				waiting = func(context.Context) error {
					if code, body := f.call("DELETE", "/users/"+f.userID, ""); code != http.StatusOK {
						return fmt.Errorf("delete user: %d %s", code, body)
					}
					return nil
				}
			}
			// Pause the first transaction on the shared row. If the waiter has already
			// taken the grant, neither transaction can finish without a deadlock.
			done := make(chan error, 1)
			err = f.db.WithTx(t.Context(), func(ctx context.Context) error {
				if ok, err := f.db.C(tc.table).GetForUpdate(ctx, row, &pgdoc.M{}); err != nil || !ok {
					t.Fatalf("lock %s: %v", tc.table, err)
				}
				go func() { done <- waiting(t.Context()) }()
				waitBlocked(t, f.db, "transactionid")
				return first(ctx)
			})
			if err != nil {
				t.Fatalf("first transaction: %v", err)
			}
			if err := <-done; err != nil {
				t.Fatalf("%s: %v", tc.waiting, err)
			}
		})
	}
}

func TestGrantCleanup(t *testing.T) {
	for _, tc := range []struct {
		operation               string
		grants, groups, members int64
	}{
		{"member removal", 1, 1, 0}, {"user deletion", 1, 1, 0},
		{"project deletion", 2, 1, 1}, {"customer move", 2, 1, 1}, {"operator move", 2, 1, 1},
		{"organization deletion", 0, 0, 0},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			f := newUserDeleteFixture(t)
			ctx := t.Context()
			orgs, projects := org.NewRepo(f.db), project.NewRepo(f.db)
			s := orgs.Access()
			m, err := orgs.FindMember(ctx, f.orgID, "gone-sub")
			if err != nil || m == nil {
				t.Fatal(err)
			}
			mustInsert(t, f.db, s.Groups.Name(), access.Group{ID: "grp_one", OrganizationID: f.orgID, Name: "one"})
			mustInsert(t, f.db, s.Members.Name(), access.GroupMember{ID: "grp_one/" + m.ID, GroupID: "grp_one", OrganizationID: f.orgID, MembershipID: m.ID, Sub: m.Sub})
			signins := f.db.C("access_signins")
			mustInsert(t, f.db, signins.Name(), pgdoc.M{"_id": f.orgID + "/" + m.ID, "organizationId": f.orgID, "sub": m.Sub})
			putDecisionGrant(t, s, access.Grant{OrganizationID: f.orgID, Principal: access.Principal{Type: "group", ID: "grp_one"}, Level: "read"})
			g := access.Grant{OrganizationID: f.orgID, Principal: access.Principal{Type: "user", ID: m.Sub}, MembershipID: m.ID, Level: "read"}
			putDecisionGrant(t, s, g)
			if tc.operation != "organization deletion" {
				p, err := projects.Insert(ctx, &project.Project{Name: "one", OrganizationID: f.orgID, Status: project.StatusEnabled})
				if err != nil {
					t.Fatal(err)
				}
				g.ProjectID = p.ID
				putDecisionGrant(t, s, g)
				g.ResourceID = "server"
				putDecisionGrant(t, s, g)
			}
			switch tc.operation {
			case "member removal":
				restore := unreadable(t, f.db, s.Members.Name())
				if err := orgs.RemoveMember(ctx, f.orgID, m.Sub); err == nil {
					t.Fatal("member removed without group cleanup")
				}
				restore()
				if n, err := s.Grants.Count(ctx, nil); err != nil || n != 4 {
					t.Fatalf("partial cleanup: %d %v", n, err)
				}
				err = orgs.RemoveMember(ctx, f.orgID, m.Sub)
			case "user deletion":
				if code, body := f.call("DELETE", "/users/"+f.userID, ""); code != 200 {
					t.Fatalf("delete: %d %s", code, body)
				}
			case "organization deletion":
				_, err = orgs.DeleteOrganization(ctx, f.orgID)
			case "project deletion":
				err = projects.Delete(ctx, g.ProjectID)
			case "customer move", "operator move":
				dst := f.id(f.post("/organizations", `{"name":"two","owner_sub":"owner-sub"}`, 200))
				if tc.operation == "customer move" {
					p, e := projects.FindByID(ctx, g.ProjectID)
					if e != nil || p == nil {
						t.Fatal(e)
					}
					_, err = project.NewService(projects, orgs, nil, nil, nil).MoveToOrganization(ctx, p, dst, "owner-sub", p.Status)
				} else {
					h := admin.NewHandler(admin.NewRepo(f.db), nil, nil, nil, nil, nil, nil, nil, nil, nil, "", "iss", "cid")
					ops := &authzFixture{t: t, router: chi.NewRouter()}
					h.Routes(ops.router)
					code, body := ops.doRC(&httpx.RequestContext{Sub: "operator", Issuer: "iss", Azp: "cid"}, "PUT", "/admin/project/"+g.ProjectID, `{"name":"one","organizationId":"`+dst+`"}`)
					if code != 200 {
						t.Fatalf("operator move: %d %s", code, body)
					}
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			for table, want := range map[*pgdoc.Store]int64{s.Grants: tc.grants, s.Groups: tc.groups, s.Members: tc.members, signins: tc.members} {
				if got, err := table.Count(ctx, nil); err != nil || got != want {
					t.Errorf("%s: %d left, want %d: %v", table.Name(), got, want, err)
				}
			}
		})
	}
}
