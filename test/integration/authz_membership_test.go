//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/projectinvite"
	"github.com/mutex-solutions/proxcloud/internal/platform/promotion"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// authzFixture is the real organization, role and project handlers on one Postgres, wired as
// cmd/api wires them (the project service propagates a new organization member).
type authzFixture struct {
	t          *testing.T
	db         *pgdoc.DB
	orgs       *org.Repo
	orgSvc     *org.Service
	orgPolicy  *org.Policy
	projects   *project.Repo
	projSvc    *project.Service
	projPolicy *project.Policy
	billing    *billing.Repo
	projH      *project.Handler
	invites    *projectinvite.Handler
	inviteRepo *projectinvite.Repo
	router     chi.Router
	session    httpx.RequestContext // how do signs its callers in
}

func newAuthzFixture(t *testing.T) *authzFixture {
	t.Helper()
	ctx := context.Background()
	db := freshPG(t)
	f := &authzFixture{t: t, db: db, orgs: org.NewRepo(db), projects: project.NewRepo(db), billing: billing.NewRepo(db)}
	users := user.NewRepo(db)
	for _, ensure := range []func(context.Context) error{f.orgs.EnsureIndexes, f.projects.EnsureIndexes, users.EnsureIndexes} {
		if err := ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	as := audit.NewService(audit.NewRepo(db), slog.New(slog.NewTextHandler(io.Discard, nil)))
	f.orgPolicy = org.NewPolicy(f.orgs)
	f.orgSvc = org.NewService(f.orgs, f.billing, nil)
	f.projSvc = project.NewService(f.projects, f.orgs, f.billing, users, platformconfig.NewRepo(db))
	f.orgs.SetAccessSwitches(f.projSvc.AccessSwitches)
	f.projPolicy = project.NewPolicy(f.orgPolicy)
	orgH := org.NewHandler(f.orgSvc, f.orgPolicy, f.orgs, users, as)
	orgH.SetProjectMemberAdder(f.projSvc)
	roleH := org.NewRoleHandler(org.NewRoleService(f.orgs), f.orgSvc, f.orgPolicy, users, as)
	f.projH = project.NewHandler(f.projSvc, f.projPolicy, f.orgSvc, users, as, f.billing, cloud.NewRepo(db),
		externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")), pricing.NewRepo(db), project.NewInstanceMetadataReader(db), "r1")
	inviteRepo := projectinvite.NewRepo(db)
	if err := inviteRepo.EnsureIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	f.inviteRepo = inviteRepo
	f.orgs.SetProjectInviteCleanup(inviteRepo.DeleteOfPerson)
	f.invites = projectinvite.NewHandler(inviteRepo, users, f.projSvc, f.orgs, as, nil, "https://console.example.invalid")
	f.router = chi.NewRouter()
	orgH.Routes(f.router)
	roleH.Routes(f.router)
	org.NewAuditHandler(f.orgSvc, f.orgPolicy, users, as).Routes(f.router)
	f.projH.Routes(f.router)
	f.invites.Routes(f.router)
	return f
}

// person makes an account with an IdP-verified address <sub>@example.invalid.
func (f *authzFixture) person(subs ...string) {
	f.t.Helper()
	now := time.Now().UTC()
	for _, sub := range subs {
		mustInsert(f.t, f.db, "users", user.User{Sub: sub, Email: sub + "@example.invalid", EmailConfirmedAt: &now})
	}
}

// org makes an organization with the given members (sub -> role); every member gets an account.
func (f *authzFixture) org(name string, members map[string]string) string {
	f.t.Helper()
	ctx := context.Background()
	o, err := f.orgs.Insert(ctx, &org.Organization{Name: name, CustomInfo: map[string]any{}})
	if err != nil {
		f.t.Fatal(err)
	}
	for sub, role := range members {
		if u, _ := user.NewRepo(f.db).FindBySub(ctx, sub); u == nil {
			f.person(sub)
		}
		if _, err := f.orgs.AddMember(ctx, o.ID, sub, role); err != nil {
			f.t.Fatal(err)
		}
	}
	return o.ID
}

func (f *authzFixture) do(sub, method, path, body string) (int, string) {
	f.t.Helper()
	rc := f.session
	rc.Sub = sub
	return f.doRC(&rc, method, path, body)
}

// closeOnFlush ends an event stream as soon as it is open.
type closeOnFlush struct {
	*httptest.ResponseRecorder
	end context.CancelFunc
}

func (w closeOnFlush) Flush() { w.ResponseRecorder.Flush(); w.end() }

// doRC is do with the whole request context: how the caller signed in.
func (f *authzFixture) doRC(rc *httpx.RequestContext, method, path, body string) (int, string) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), rc))
	w := httptest.NewRecorder()
	if strings.HasPrefix(path, "/events/") {
		ctx, end := context.WithCancel(req.Context())
		defer end()
		f.router.ServeHTTP(closeOnFlush{w, end}, req.WithContext(ctx))
	} else {
		f.router.ServeHTTP(w, req)
	}
	return w.Code, w.Body.String()
}

func (f *authzFixture) want(sub, method, path, body string, status int) {
	f.t.Helper()
	if code, got := f.do(sub, method, path, body); code != status {
		f.t.Fatalf("%s %s %s as %s: got %d %s, want %d", method, path, body, sub, code, got, status)
	}
}

func (f *authzFixture) project(id string) *project.Project {
	f.t.Helper()
	p, err := f.projects.FindByID(context.Background(), id)
	if err != nil || p == nil {
		f.t.Fatalf("project %s: %v %v", id, p, err)
	}
	return p
}

func (f *authzFixture) role(orgID, sub string) string {
	f.t.Helper()
	m, err := f.orgs.FindMember(context.Background(), orgID, sub)
	if err != nil {
		f.t.Fatal(err)
	}
	if m == nil {
		return ""
	}
	return m.Role()
}

func projectRole(p *project.Project, sub string) string {
	for _, m := range p.Memberships {
		if m.Sub == sub {
			return m.Role
		}
	}
	return ""
}

// H1. An organization ADMIN is a project OWNER of every project made while they were one, and a project OWNER holds
// admin-level permissions on the project. Removing or demoting them in the organization must take that away, and a
// membership row that is left behind anyway must open nothing.
func TestRemovedOrDemotedMemberLosesTheProjects(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "eve": rbac.RoleAdmin, "dan": rbac.RoleAdmin, "mia": rbac.RoleMember})
	p, err := f.projSvc.CreateProject(ctx, "owner", "prod", o, nil)
	if err != nil {
		t.Fatal(err)
	}
	if projectRole(p, "eve") != project.RoleOwner || projectRole(p, "dan") != project.RoleOwner || projectRole(p, "mia") != project.RoleMember {
		t.Fatalf("fixture: project roles are not derived from the organization roles: %+v", p.Memberships)
	}
	if err := f.projPolicy.RequireProjectPermission(ctx, "eve", p, rbac.ProjectDelete); err != nil {
		t.Fatalf("fixture: eve cannot delete before the removal: %v", err)
	}
	rename := `{"name":"mine now"}`

	t.Run("removed from the organization", func(t *testing.T) {
		f.want("owner", http.MethodDelete, "/organizations/"+o+"/member/eve", "", 200)
		stored := f.project(p.ID)
		if stored.IsMember("eve") {
			t.Fatalf("the project membership outlived the organization membership: %+v", stored.Memberships)
		}
		if got, _ := f.projSvc.GetProject(ctx, "eve", p.ID); got != nil {
			t.Fatal("a removed member still opens the project")
		}
		f.want("eve", http.MethodPost, "/project/"+p.ID+"/rename", rename, 404)
		f.want("eve", http.MethodDelete, "/project/"+p.ID, "", 404)
		if views, err := f.projSvc.ListForSub(ctx, "eve"); err != nil || len(views) != 0 {
			t.Fatalf("a removed member still lists projects: %v %v", views, err)
		}
		// The others are as they were.
		if projectRole(stored, "owner") != project.RoleOwner || projectRole(stored, "dan") != project.RoleOwner || projectRole(stored, "mia") != project.RoleMember {
			t.Fatalf("the removal touched other members: %+v", stored.Memberships)
		}
		// Removing someone who is not a member any more is not an error.
		f.want("owner", http.MethodDelete, "/organizations/"+o+"/member/eve", "", 200)
	})

	t.Run("demoted in the organization", func(t *testing.T) {
		f.want("owner", http.MethodPut, "/organizations/"+o+"/member/dan/role", `{"role":"MEMBER"}`, 200)
		stored := f.project(p.ID)
		if projectRole(stored, "dan") != project.RoleMember {
			t.Fatalf("a demoted admin is still project OWNER: %+v", stored.Memberships)
		}
		f.want("dan", http.MethodPost, "/project/"+p.ID+"/rename", rename, 403)
		f.want("dan", http.MethodDelete, "/project/"+p.ID, "", 403)
		// What a member holds stays: the project is still theirs to work in.
		if err := f.projPolicy.RequireProjectPermission(ctx, "dan", stored, rbac.ProjectCloudResourceManage); err != nil {
			t.Fatalf("a demoted admin lost the member's permissions too: %v", err)
		}
		f.want("dan", http.MethodGet, "/project/"+p.ID, "", 200)
		// A promotion resets nothing.
		f.want("owner", http.MethodPut, "/project/"+p.ID+"/members/mia/role", `{"role":"OWNER"}`, 200)
		f.want("owner", http.MethodPut, "/organizations/"+o+"/member/mia/role", `{"role":"ADMIN"}`, 200)
		if got := projectRole(f.project(p.ID), "mia"); got != project.RoleOwner {
			t.Fatalf("a promotion reset an explicit project OWNER: %s", got)
		}
	})

	t.Run("a membership row left behind opens nothing", func(t *testing.T) {
		// What a removal before this fix left: ghost is not in the organization and still a project OWNER.
		f.person("ghost")
		stale, err := f.projects.Insert(ctx, &project.Project{Name: "stale", Status: project.StatusEnabled, OrganizationID: o,
			Memberships: []project.Membership{{Sub: "owner", Role: project.RoleOwner}, {Sub: "ghost", Role: project.RoleOwner}},
			Services:    []any{}, CustomInfo: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := f.projSvc.GetProject(ctx, "ghost", stale.ID); got != nil {
			t.Fatal("a project OWNER outside the organization opens the project")
		}
		for _, perm := range []string{rbac.ProjectUpdate, rbac.ProjectDelete, rbac.ProjectManageMembers, rbac.ProjectCloudResourceRead, rbac.ProjectCloudResourceManage} {
			if err := f.projPolicy.RequireProjectPermission(ctx, "ghost", stale, perm); err == nil {
				t.Fatalf("a project OWNER outside the organization holds %s", perm)
			}
		}
		f.want("ghost", http.MethodDelete, "/project/"+stale.ID, "", 404)
		if in, err := f.projSvc.IsProjectMember(ctx, stale.ID, "ghost"); in || err != nil {
			t.Fatal("a project OWNER outside the organization may follow the project's event stream")
		}
		if views, _ := f.projSvc.ListForSub(ctx, "ghost"); len(views) != 0 {
			t.Fatalf("listed: %v", views)
		}
		// The organization can take its project back: an owner who left is removable, one who is in is not.
		f.want("owner", http.MethodDelete, "/project/"+stale.ID+"/members?sub=owner", "", 400)
		f.want("owner", http.MethodDelete, "/project/"+stale.ID+"/members?sub=ghost", "", 200)
		if f.project(stale.ID).IsMember("ghost") {
			t.Fatal("the owner who left is still on the project")
		}
	})

	t.Run("coming back starts from no project", func(t *testing.T) {
		f.person("back")
		old, err := f.projects.Insert(ctx, &project.Project{Name: "old", Status: project.StatusEnabled, OrganizationID: o,
			Memberships: []project.Membership{{Sub: "owner", Role: project.RoleOwner}, {Sub: "back", Role: project.RoleOwner}},
			Services:    []any{}, CustomInfo: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		f.join("owner", o, "back", `{"email":"back@example.invalid","role":"MEMBER","projectIds":[]}`)
		if f.project(old.ID).IsMember("back") {
			t.Fatal("a member who was added again got an old project OWNER membership back")
		}
		// Asked for, the projects are given, as a member.
		f.want("owner", http.MethodDelete, "/organizations/"+o+"/member/back", "", 200)
		f.join("owner", o, "back", fmt.Sprintf(`{"email":"back@example.invalid","role":"MEMBER","projectIds":[%q]}`, old.ID))
		if got := projectRole(f.project(old.ID), "back"); got != project.RoleMember {
			t.Fatalf("project role after being added again: %q", got)
		}
		f.want("back", http.MethodGet, "/project/"+old.ID, "", 200)
	})
}

func TestLegacyRoleCanRevokeButNotGrantAdmin(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("roles", map[string]string{"owner": rbac.RoleOwner, "legacy": "LEGACY", "admin": rbac.RoleAdmin,
		"demote": rbac.RoleAdmin, "limited": "LIMITED", "manager": "IAM", "all": "OLD_ALL", "root": "ROOT", "vault": "VAULTED"})
	for name, patterns := range map[string][]string{
		"LEGACY":  {"organization:read", "organization:update", "organization:manage_members", "organization:manage_roles", "project:*", "billing_profile:*"},
		"LIMITED": {"organization:manage_members", "organization:manage_roles"},
		"IAM":     {"iam:manage"},
		"OLD_ALL": {"organization:*", "project:*", "billing_profile:*"},
		"ROOT":    {"*"},
		"VAULTED": {"*", "vault:admin"},
	} {
		if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: name, Permissions: patterns}); err != nil {
			t.Fatal(err)
		}
	}
	base := "/organizations/" + o
	member := base + "/member"
	const invite = `{"email":"invited@example.invalid","role":"ADMIN"}`
	f.want("owner", "POST", member, invite, 202)
	id := f.orgInvites("owner", o)["invited@example.invalid"].ID
	f.want("limited", "DELETE", member+"/admin", "", 403)
	f.want("legacy", "DELETE", member+"/owner", "", 403)
	f.want("legacy", "DELETE", member+"/manager", "", 403)
	f.want("legacy", "DELETE", base+"/invites/"+id, "", 200)
	f.want("legacy", "DELETE", member+"/admin", "", 200)
	f.want("legacy", "PUT", member+"/demote/role", `{"role":"MEMBER"}`, 200)
	f.want("legacy", "PUT", member+"/demote/role", `{"role":"ADMIN"}`, 403)
	f.want("legacy", "POST", member, invite, 403)
	f.want("legacy", "POST", base+"/roles", `{"name":"NEW","permissions":["iam:manage"]}`, 403)
	f.want("legacy", "DELETE", member+"/root", "", 403)
	f.want("all", "DELETE", member+"/root", "", 200)
	f.want("all", "DELETE", member+"/vault", "", 403) // an explicit Vault grant did not come with an upgrade
	f.want("all", "PUT", member+"/demote/role", `{"role":"ROOT"}`, 403)
	root, err := f.orgs.FindRoleByOrgAndName(t.Context(), o, "ROOT")
	if err != nil || root == nil {
		t.Fatalf("ROOT: %v", err)
	}
	path := base + "/roles/" + root.ID
	f.want("legacy", "PUT", path, `{"description":"changed"}`, 403)
	f.want("all", "PUT", path, `{"description":"changed"}`, 200)
	f.want("legacy", "PUT", path, `{"description":"changed","permissions":["*"]}`, 403)
	f.want("all", "PUT", path, `{"description":"changed","permissions":["*"]}`, 200) // as the console sends it
	f.want("all", "PUT", path, `{"permissions":["iam:manage"]}`, 403)
	if got, err := f.orgs.FindRoleByID(t.Context(), root.ID); err != nil || got == nil || got.Description != "changed" || len(got.Permissions) != 1 || got.Permissions[0] != "*" {
		t.Fatalf("description edit changed more than the description: %+v %v", got, err)
	}
	f.want("owner", "POST", base+"/roles", `{"name":"GLOBAL","permissions":["*"]}`, 200)
	global, err := f.orgs.FindRoleByOrgAndName(t.Context(), o, "GLOBAL")
	if err != nil || global == nil {
		t.Fatalf("GLOBAL: %v", err)
	}
	f.want("all", "PUT", base+"/roles/"+global.ID, `{"permissions":["organization:read"]}`, 200)
	f.want("all", "PUT", base+"/roles/"+global.ID, `{"permissions":["*"]}`, 403)
	f.want("all", "DELETE", base+"/roles/"+root.ID, "", 200)
}

// The request passes the route check, then waits behind another change to the caller or the role.
func TestRoleWritesUseCurrentPermissions(t *testing.T) {
	for _, tc := range []struct{ name, method, body, manager, target string }{
		{"create after losing grant", "POST", `{"name":"NEW","permissions":["project:create"]}`, rbac.OrganizationManageRoles, rbac.OrganizationRead},
		{"edit after losing grant", "PUT", `{"permissions":["project:create"]}`, rbac.OrganizationManageRoles, rbac.OrganizationRead},
		{"lost role management", "POST", `{"name":"NEW","permissions":["organization:read"]}`, rbac.OrganizationRead, rbac.OrganizationRead},
		{"role now exceeds caller", "PUT", `{"description":"changed"}`, rbac.OrganizationManageRoles, rbac.ProjectCreate},
		{"delete after losing grant", "DELETE", "", rbac.OrganizationManageRoles, rbac.ProjectCreate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAuthzFixture(t)
			o := f.org("roles", map[string]string{"owner": rbac.RoleOwner, "manager": "MANAGER"})
			manager, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "MANAGER", Permissions: []string{rbac.OrganizationManageRoles, rbac.OrganizationRead, rbac.ProjectCreate}})
			if err != nil {
				t.Fatal(err)
			}
			target, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "TARGET", Permissions: []string{rbac.OrganizationRead}})
			if err != nil {
				t.Fatal(err)
			}
			path := "/organizations/" + o + "/roles"
			if tc.method != "POST" {
				path += "/" + target.ID
			}
			done := make(chan int, 1)
			err = f.orgs.InOrganization(t.Context(), o, func(ctx context.Context) error {
				go func() {
					code, _ := f.do("manager", tc.method, path, tc.body)
					done <- code
				}()
				lockWaits(t, f.db, "role write", 1)
				manager.Permissions = []string{rbac.OrganizationRead, tc.manager}
				if err := f.orgs.SaveRole(ctx, manager); err != nil {
					return err
				}
				target.Permissions = []string{tc.target}
				return f.orgs.SaveRole(ctx, target)
			})
			if err != nil {
				t.Fatal(err)
			}
			if code := <-done; code != http.StatusForbidden {
				t.Fatalf("role write: got %d, want 403", code)
			}
		})
	}
}

// Let the description edit read the old wildcard, then commit the narrower permissions before its write.
func TestRoleDescriptionDoesNotRestorePermissions(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("roles", map[string]string{"owner": rbac.RoleOwner})
	role, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "ROOT", Permissions: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	if err := f.db.WithTx(t.Context(), func(ctx context.Context) error {
		role.Permissions = []string{rbac.OrganizationRead}
		if err := f.orgs.SaveRole(ctx, role); err != nil {
			return err
		}
		go func() {
			code, _ := f.do("owner", "PUT", "/organizations/"+o+"/roles/"+role.ID, `{"description":"changed"}`)
			done <- code
		}()
		waitBlocked(t, f.db, "transactionid")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("description edit: %d", code)
	}
	if got, err := f.orgs.FindRoleByID(t.Context(), role.ID); err != nil || got == nil || got.Description != "changed" || len(got.Permissions) != 1 || got.Permissions[0] != rbac.OrganizationRead {
		t.Fatalf("description edit overwrote a concurrent change: %+v %v", got, err)
	}
}

// M1. organization:manage_roles and organization:manage_members, which an ADMIN holds, must not be enough to become
// OWNER, to remove or demote the owner, or to hand out permissions the caller does not hold.
func TestOnlyAnOwnerGrantsOrTakesTheOwnerRole(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "mia": rbac.RoleMember, "ned": rbac.RoleMember})
	f.person("newbie", "second")
	member := "/organizations/" + o + "/member"

	t.Run("an admin cannot reach OWNER", func(t *testing.T) {
		f.want("admin", http.MethodPut, member+"/admin/role", `{"role":"OWNER"}`, 403)
		f.want("admin", http.MethodPut, member+"/mia/role", `{"role":"OWNER"}`, 403)
		f.want("admin", http.MethodPost, member, `{"email":"newbie@example.invalid","role":"OWNER","projectIds":[]}`, 403)
		f.want("admin", http.MethodDelete, member+"/owner", "", 403)
		f.want("admin", http.MethodPut, member+"/owner/role", `{"role":"MEMBER"}`, 403)
		f.want("admin", http.MethodPut, member+"/owner/role", `{"role":"ADMIN"}`, 403)
		for sub, want := range map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "mia": rbac.RoleMember, "newbie": ""} {
			if got := f.role(o, sub); got != want {
				t.Fatalf("%s is %q after the refused attempts, want %q", sub, got, want)
			}
		}
	})

	t.Run("the last owner stays", func(t *testing.T) {
		f.want("owner", http.MethodDelete, member+"/owner", "", 400)
		f.want("owner", http.MethodPut, member+"/owner/role", `{"role":"ADMIN"}`, 400)
		if got := f.role(o, "owner"); got != rbac.RoleOwner {
			t.Fatalf("owner is %q", got)
		}
		// The rule is the repository's, so no other path can break it either.
		if err := f.orgs.RemoveMember(ctx, o, "owner"); err != org.ErrLastOwner {
			t.Fatalf("repo remove of the last owner: %v", err)
		}
		if err := f.orgs.UpdateMemberRole(ctx, o, "owner", rbac.RoleMember); err != org.ErrLastOwner {
			t.Fatalf("repo demotion of the last owner: %v", err)
		}
	})

	t.Run("what an admin could do before still works", func(t *testing.T) {
		f.want("admin", http.MethodPut, member+"/mia/role", `{"role":"ADMIN"}`, 200)
		f.want("admin", http.MethodPut, member+"/mia/role", `{"role":"MEMBER"}`, 200)
		f.join("admin", o, "newbie", `{"email":"newbie@example.invalid","role":"ADMIN","projectIds":[]}`)
		f.want("admin", http.MethodDelete, member+"/newbie", "", 200)
		f.want("admin", http.MethodDelete, member+"/ned", "", 200)
		f.want("admin", http.MethodPut, member+"/nobody/role", `{"role":"MEMBER"}`, 404)
	})

	t.Run("an owner hands the role on", func(t *testing.T) {
		f.join("owner", o, "second", `{"email":"second@example.invalid","role":"OWNER","projectIds":[]}`)
		f.want("second", http.MethodPut, member+"/owner/role", `{"role":"ADMIN"}`, 200) // two owners: one may step down
		f.want("owner", http.MethodDelete, member+"/second", "", 403)                   // and is then an admin like any other
		f.want("second", http.MethodDelete, member+"/second", "", 400)                  // the last owner again
		if f.role(o, "owner") != rbac.RoleAdmin || f.role(o, "second") != rbac.RoleOwner {
			t.Fatalf("owner=%s second=%s", f.role(o, "owner"), f.role(o, "second"))
		}
	})

	t.Run("custom roles carry nothing the caller lacks", func(t *testing.T) {
		o2 := f.org("roles", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "mia": rbac.RoleMember, "rex": rbac.RoleMember})
		roles := "/organizations/" + o2 + "/roles"
		member := "/organizations/" + o2 + "/member"
		// An ADMIN does not hold organization:delete, so cannot mint a role that does.
		f.want("admin", http.MethodPost, roles, `{"name":"ROOT","permissions":["*"]}`, 403)
		f.want("admin", http.MethodPost, roles, `{"name":"DELETER","permissions":["organization:delete"]}`, 403)
		f.want("admin", http.MethodPost, roles, `{"name":"ORGWIDE","permissions":["organization:*"]}`, 403)
		f.want("admin", http.MethodPost, roles, `{"name":"VIEWER","permissions":["organization:read"]}`, 200)
		viewer, err := f.orgs.FindRoleByOrgAndName(ctx, o2, "VIEWER")
		if err != nil || viewer == nil {
			t.Fatalf("VIEWER: %v %v", viewer, err)
		}
		// Nor grow one afterwards, which every holder would get at once.
		f.want("admin", http.MethodPut, roles+"/"+viewer.ID, `{"permissions":["*"]}`, 403)
		f.want("admin", http.MethodPut, roles+"/"+viewer.ID, `{"permissions":["organization:read","project:create"]}`, 200)
		f.want("owner", http.MethodPost, roles, `{"name":"ROOT","permissions":["*"]}`, 200)
		root, _ := f.orgs.FindRoleByOrgAndName(ctx, o2, "ROOT")
		// Nor give out, shrink or delete a role above their own.
		f.want("admin", http.MethodPut, member+"/mia/role", `{"role":"ROOT"}`, 403)
		f.want("admin", http.MethodPut, member+"/admin/role", `{"role":"ROOT"}`, 403)
		f.want("admin", http.MethodPut, roles+"/"+root.ID, `{"permissions":["organization:read"]}`, 403)
		f.want("admin", http.MethodDelete, roles+"/"+root.ID, "", 403)
		f.want("admin", http.MethodPut, member+"/mia/role", `{"role":"VIEWER"}`, 200)
		// A member holding it is out of an admin's reach too.
		f.want("owner", http.MethodPut, member+"/rex/role", `{"role":"ROOT"}`, 200)
		f.want("admin", http.MethodDelete, member+"/rex", "", 403)
		f.want("admin", http.MethodPut, member+"/rex/role", `{"role":"MEMBER"}`, 403)
		// Every permission is still not the OWNER role.
		f.want("rex", http.MethodPut, member+"/rex/role", `{"role":"OWNER"}`, 403)
		f.want("rex", http.MethodDelete, member+"/owner", "", 403)
		f.want("rex", http.MethodPut, member+"/admin/role", `{"role":"ROOT"}`, 200)
		if f.role(o2, "owner") != rbac.RoleOwner || f.role(o2, "rex") != "ROOT" || f.role(o2, "mia") != "VIEWER" {
			t.Fatalf("owner=%s rex=%s mia=%s", f.role(o2, "owner"), f.role(o2, "rex"), f.role(o2, "mia"))
		}
	})
}

// M2. Moving a project took project:update, which a project OWNER holds whatever their organization role, and any
// membership of the target: a plain member could carry the organization's project off to an organization of their own.
func TestProjectMoveIsDecidedByBothOrganizations(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	src := f.org("src", map[string]string{"owner": rbac.RoleOwner, "pat": rbac.RoleMember, "sam": rbac.RoleMember, "lee": rbac.RoleMember})
	dst := f.org("dst", map[string]string{"pat": rbac.RoleOwner, "sam": rbac.RoleMember, "tom": rbac.RoleAdmin})
	p, err := f.projects.Insert(ctx, &project.Project{Name: "prod", Status: project.StatusEnabled, OrganizationID: src,
		Memberships: []project.Membership{{Sub: "pat", Role: project.RoleOwner}, {Sub: "sam", Role: project.RoleOwner}, {Sub: "lee", Role: project.RoleMember}},
		Services:    []any{}, CustomInfo: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	move := "/project/" + p.ID + "/organization"
	to := func(id string) string { return fmt.Sprintf(`{"organizationId":%q}`, id) }

	// pat is a project OWNER and owns the target, but is a plain member of the source.
	f.want("pat", http.MethodPut, move, to(dst), 403)
	if got := f.project(p.ID); got.OrganizationID != src || len(got.Memberships) != 3 {
		t.Fatalf("a refused move changed the project: %+v", got)
	}
	// The source's owner cannot push it into an organization they are not in,
	f.want("owner", http.MethodPut, move, to(dst), 404)
	// nor into one where they may not create projects.
	if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: dst, Name: "VIEWER", Permissions: []string{rbac.OrganizationRead}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.orgs.AddMember(ctx, dst, "owner", "VIEWER"); err != nil {
		t.Fatal(err)
	}
	f.want("owner", http.MethodPut, move, to(dst), 403)
	if got := f.project(p.ID); got.OrganizationID != src {
		t.Fatalf("moved: %+v", got)
	}

	// Allowed on both sides: an owner of the source who may create projects in the target.
	if err := f.orgs.UpdateMemberRole(ctx, dst, "owner", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	f.want("owner", http.MethodPut, move, to(dst), 200)
	got := f.project(p.ID)
	if got.OrganizationID != dst {
		t.Fatalf("not moved: %+v", got)
	}
	for sub, want := range map[string]string{
		"owner": project.RoleMember, // the mover, kept; a plain member of the target, as if they had created it there
		"pat":   project.RoleOwner,  // an owner of the target keeps project OWNER
		"sam":   project.RoleMember, // a plain member of the target does not
		"lee":   "",                 // not in the target organization
		"tom":   "",                 // never on the project; reaches it as an admin of the target
	} {
		if role := projectRole(got, sub); role != want {
			t.Errorf("%s on the moved project: %q, want %q (%+v)", sub, role, want, got.Memberships)
		}
	}
	f.want("lee", http.MethodGet, "/project/"+p.ID, "", 404)
	f.want("owner", http.MethodGet, "/project/"+p.ID, "", 200)
	f.want("tom", http.MethodGet, "/project/"+p.ID, "", 200)
}

// M4. The older cloud read routes asked for membership only. A custom role is a list of what its holders may do, so
// one without project:cloud_resource:read must not read the project's resources through them.
func TestLegacyCloudReadsNeedTheReadPermission(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember})
	for name, perms := range map[string][]string{
		"ACCOUNTANT": {rbac.OrganizationRead, rbac.BillingProfileRead, rbac.BillingProfileReadInvoices},
		"STAFFING":   {rbac.OrganizationRead, rbac.ProjectManageMembers},
		"READER":     {rbac.OrganizationRead, rbac.ProjectCloudResourceRead},
	} {
		if _, err := f.orgs.InsertRole(ctx, &org.Role{OrganizationID: o, Name: name, Permissions: perms}); err != nil {
			t.Fatal(err)
		}
	}
	f.person("bill", "hr", "ro")
	for sub, role := range map[string]string{"bill": "ACCOUNTANT", "hr": "STAFFING", "ro": "READER"} {
		if _, err := f.orgs.AddMember(ctx, o, sub, role); err != nil {
			t.Fatal(err)
		}
	}
	var ms []project.Membership
	for _, sub := range []string{"owner", "mia", "bill", "hr", "ro"} {
		ms = append(ms, project.Membership{Sub: sub, Role: project.RoleMember})
	}
	p, err := f.projects.Insert(ctx, &project.Project{Name: "prod", Status: project.StatusEnabled, OrganizationID: o,
		Memberships: ms, Services: []any{}, CustomInfo: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "srv-1", "projectId": p.ID, "serviceId": "svc", "externalId": "100", "type": cloud.TypeServer,
		"data": pgdoc.M{"name": "db-primary"}})

	reads := []struct{ method, path, body string }{
		{http.MethodPost, "/project/" + p.ID + "/resource?type=SERVER", "{}"},
		{http.MethodGet, "/project/" + p.ID + "/cloud/srv-1", ""},
		{http.MethodPost, "/project/" + p.ID + "/cloud/action", `{"type":"SERVER","action":"LIST_FLAVORS"}`},
		{http.MethodGet, "/init/" + p.ID, ""},
		{http.MethodGet, "/search/" + p.ID, ""},
		{http.MethodGet, "/project/" + p.ID + "/cost-info", ""},
		{http.MethodGet, "/project/" + p.ID + "/quota-usage", ""},
		{http.MethodGet, "/project/" + p.ID + "/resources/counts", ""},
		{http.MethodGet, "/project/" + p.ID + "/resource/count", ""},
		{http.MethodGet, "/project/" + p.ID + "/resource-types", ""},
		{http.MethodGet, "/project/" + p.ID + "/gpu-capacity", ""},
		{http.MethodGet, "/project/" + p.ID + "/members", ""},
	}
	for _, rd := range reads {
		// A member of the project whose role does not read cloud resources is refused, and told so (403, not the
		// 404 of a project that is not theirs).
		code, body := f.do("bill", rd.method, rd.path, rd.body)
		if code != http.StatusForbidden {
			t.Errorf("%s %s without project:cloud_resource:read: %d %s, want 403", rd.method, rd.path, code, body)
		}
		if strings.Contains(body, "db-primary") {
			t.Errorf("%s %s leaked a resource: %s", rd.method, rd.path, body)
		}
		// The built-in roles and a custom role that names the permission read as before.
		for _, sub := range []string{"mia", "owner", "ro"} {
			if code, body := f.do(sub, rd.method, rd.path, rd.body); code != http.StatusOK {
				t.Errorf("%s %s as %s: %d %s, want 200", rd.method, rd.path, sub, code, body)
			}
		}
	}
	// The resource is really behind the list route, so the 403 above kept something back.
	if _, body := f.do("mia", http.MethodGet, "/search/"+p.ID, ""); !strings.Contains(body, "db-primary") {
		t.Errorf("search as a member does not show the project's server: %s", body)
	}
	// The member list is also for those who manage the members.
	f.want("hr", http.MethodGet, "/project/"+p.ID+"/members", "", 200)
	f.want("hr", http.MethodGet, "/search/"+p.ID, "", 403)
}

// L1. Redeeming a promotion code mints credit on the organization's billing profile and uses up the organization's
// one redemption: a change to the profile, which membership alone must not allow.
func TestPromotionRedeemNeedsBillingProfileUpdate(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "mia": rbac.RoleMember})
	f.person("stranger")
	if err := f.orgs.Update(ctx, o, pgdoc.M{"billingProfileId": "bp-1"}); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": "bp-1", "organizationId": o, "status": billing.StatusActive})
	mustInsert(t, f.db, "promotionCode", pgdoc.M{"code": "WELCOME", "amount": 10})
	for _, table := range []string{"promotionalCredit", "promotionCodeRedemption"} {
		if err := f.db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	promotion.NewHandler(f.billing, org.PromotionRedeemTarget(f.orgSvc, f.orgPolicy, user.NewRepo(f.db))).Routes(r)
	redeem := func(sub string) int {
		req := httptest.NewRequest(http.MethodPost, "/promotion/bp-1/code?code=WELCOME", nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}
	credits := func() int64 {
		n, err := f.db.C("promotionalCredit").Count(ctx, pgdoc.M{})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if code := redeem("mia"); code != http.StatusForbidden {
		t.Fatalf("a member redeemed: %d", code)
	}
	if code := redeem("stranger"); code != http.StatusNotFound {
		t.Fatalf("a non-member: %d, want the profile's 404", code)
	}
	if _, err := f.db.C("users").SetFields(ctx, pgdoc.M{"sub": "owner"}, pgdoc.M{"deletingAt": time.Now()}, nil); err != nil {
		t.Fatal(err)
	}
	if code := redeem("owner"); code != http.StatusUnauthorized {
		t.Fatalf("an owner whose deletion started: %d, want 401", code)
	}
	if n := credits(); n != 0 {
		t.Fatalf("%d credits minted by refused redeems", n)
	}
	if code := redeem("admin"); code != http.StatusOK {
		t.Fatalf("an admin could not redeem: %d", code)
	}
	if n := credits(); n != 1 {
		t.Fatalf("%d credits after the admin's redeem, want 1", n)
	}
}

// auditEvents waits for the first event that matches filter: the handlers write them in the background.
func auditEvents(t *testing.T, db *pgdoc.DB, filter pgdoc.M) []audit.AuditEvent {
	t.Helper()
	var events []audit.AuditEvent
	waitFor(t, fmt.Sprintf("an audit event %v", filter), func() bool {
		if err := db.C("auditEvent").Find(t.Context(), filter, &events); err != nil {
			t.Fatal(err)
		}
		return len(events) > 0
	})
	return events
}

// The organization's log names the people it removed, and of somebody who was never a member only the id that was sent.
func TestRemovedStrangerIsNotNamedInTheAuditLog(t *testing.T) {
	f := newAuthzFixture(t)
	f.org("a", map[string]string{"mia": rbac.RoleMember})
	b := f.org("b", map[string]string{"bob": rbac.RoleOwner, "max": rbac.RoleMember})
	c := f.org("c", map[string]string{"bob": rbac.RoleOwner, "max": rbac.RoleMember})

	f.want("bob", http.MethodDelete, "/organizations/"+b+"/member/mia", "", 200)
	got := auditEvents(t, f.db, pgdoc.M{"organizationId": b, "action": audit.ActionRemoveMember})
	if md := got[0].ResourceMetadata; len(md) != 1 || md["member.sub"] != "mia" {
		t.Errorf("a stranger: %v", md)
	}
	f.want("bob", http.MethodDelete, "/organizations/"+c+"/member/max", "", 200)
	got = auditEvents(t, f.db, pgdoc.M{"organizationId": c, "action": audit.ActionRemoveMember})
	if md := got[0].ResourceMetadata; md["member.email"] != "max@example.invalid" {
		t.Errorf("a member: %v", md)
	}
}

// The organization's audit log is for its owners, its admins and a role that holds organization:audit.
func TestOrganizationAuditLogNeedsItsPermission(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"olga": rbac.RoleOwner, "adam": rbac.RoleAdmin, "mia": rbac.RoleMember})
	f.person("aud", "rea")
	for sub, permission := range map[string]string{"aud": rbac.OrganizationAudit, "rea": rbac.OrganizationRead} {
		role := strings.ToUpper(sub)
		if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: role, Permissions: []string{permission}}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.orgs.AddMember(t.Context(), o, sub, role); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/organizations/" + o + "/audit", "/organizations/" + o + "/audit/export"} {
		for _, sub := range []string{"olga", "adam", "aud"} {
			f.want(sub, http.MethodGet, path, "", 200)
		}
		for _, sub := range []string{"mia", "rea"} {
			if code, body := f.do(sub, http.MethodGet, path, ""); code != http.StatusForbidden || !strings.Contains(body, `"permission":"organization:audit"`) {
				t.Errorf("%s as %s: %d %s", path, sub, code, body)
			}
		}
	}
}

// An ADMIN got organization:audit later: a manager who covers what an ADMIN held before still removes one, and makes none.
func TestAdminIsStillRemovedByWhoCoveredThemBefore(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"olga": rbac.RoleOwner, "adam": rbac.RoleAdmin, "mia": rbac.RoleMember})
	f.person("lead")
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: "LEAD", Permissions: []string{rbac.OrganizationRead,
		rbac.OrganizationUpdate, rbac.OrganizationManageMembers, rbac.OrganizationManageRoles, "project:*", "billing_profile:*"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.orgs.AddMember(t.Context(), o, "lead", "LEAD"); err != nil {
		t.Fatal(err)
	}
	member := "/organizations/" + o + "/member/"
	f.want("lead", http.MethodPut, member+"mia/role", `{"role":"ADMIN"}`, 403)
	f.want("lead", http.MethodDelete, member+"adam", "", 200)
}

// organization:update lets the holder of a custom role change the organization, as it does an owner and an admin.
func TestOrganizationUpdateNeedsItsPermission(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"olga": rbac.RoleOwner, "adam": rbac.RoleAdmin, "mia": rbac.RoleMember, "edi": "EDITOR", "del": "DELETER"})
	for name, permission := range map[string]string{"EDITOR": rbac.OrganizationUpdate, "DELETER": rbac.OrganizationDelete} {
		if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: o, Name: name, Permissions: []string{permission}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, sub := range []string{"olga", "adam", "edi"} {
		if code, body := f.do(sub, http.MethodPut, "/organizations/"+o, `{"name":"by `+sub+`"}`); code != http.StatusOK || !strings.Contains(body, `"name":"by `+sub+`"`) {
			t.Errorf("as %s: %d %s", sub, code, body)
		}
	}
	// The answer has the time of this change, not the one from before it.
	stamp := func(method, body string) string {
		t.Helper()
		_, answer := f.do("olga", method, "/organizations/"+o, body)
		var got struct{ Data struct{ UpdatedAt time.Time } }
		if err := json.Unmarshal([]byte(answer), &got); err != nil || got.Data.UpdatedAt.IsZero() {
			t.Fatalf("no updatedAt in %s: %v", answer, err)
		}
		return got.Data.UpdatedAt.Truncate(time.Millisecond).String()
	}
	if put, stored := stamp(http.MethodPut, `{"description":"new"}`), stamp(http.MethodGet, ""); put != stored {
		t.Errorf("the update answers updatedAt %s, stored is %s", put, stored)
	}
	for _, sub := range []string{"mia", "del"} {
		f.want(sub, http.MethodPut, "/organizations/"+o, `{"name":"not mine"}`, http.StatusForbidden)
	}
	f.person("out")
	f.want("out", http.MethodPut, "/organizations/"+o, `{"name":"not mine"}`, http.StatusNotFound)
	// Only an owner deletes it. A role from before that rule, or with every right, is told so as any other: 403.
	for _, sub := range []string{"adam", "del"} {
		f.want(sub, http.MethodDelete, "/organizations/"+o, "", http.StatusForbidden)
	}
	if code, body := f.do("olga", http.MethodGet, "/organizations/"+o+"/roles/permissions", ""); code != http.StatusOK || strings.Contains(body, rbac.OrganizationDelete) {
		t.Errorf("the permissions a role can be given: %d %s", code, body)
	}
	f.want("olga", http.MethodPost, "/organizations/"+o+"/roles", `{"name":"CLOSER","permissions":["organization:delete"]}`, http.StatusBadRequest)
	f.want("olga", http.MethodDelete, "/organizations/"+o, "", http.StatusOK)
}
