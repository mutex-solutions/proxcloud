//go:build integration

package integration

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// An ORG OWNER/ADMIN can reach every project in their org even without an explicit
// project membership (parity with the project list), while a non-owner org member or a
// stranger is still denied. Also covers editing a project member's role.
func TestProjectAccess_OrgOwnerInheritsAndRoleEdit(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	orgRepo := org.NewRepo(db)
	projRepo := project.NewRepo(db)
	if err := orgRepo.EnsureIndexes(ctx); err != nil {
		t.Fatalf("ensure indexes: %v", err)
	}
	svc := project.NewService(projRepo, orgRepo, billing.NewRepo(db), user.NewRepo(db), nil)

	o, err := orgRepo.Insert(ctx, &org.Organization{Name: "Acme", CustomInfo: map[string]any{}})
	if err != nil {
		t.Fatalf("insert org: %v", err)
	}
	if _, err := orgRepo.AddMember(ctx, o.ID, "owner1", rbac.RoleOwner); err != nil { // org owner, NOT on the project
		t.Fatalf("add org owner: %v", err)
	}
	if _, err := orgRepo.AddMember(ctx, o.ID, "outsider", rbac.RoleMember); err != nil { // org member, NOT on the project
		t.Fatalf("add org member: %v", err)
	}
	// A project member is a member of the project's organization: the membership counts only then.
	for _, sub := range []string{"pmember", "powner"} {
		if _, err := orgRepo.AddMember(ctx, o.ID, sub, rbac.RoleMember); err != nil {
			t.Fatalf("add org member %s: %v", sub, err)
		}
	}
	p, err := projRepo.Insert(ctx, &project.Project{
		Name: "Proj", Status: project.StatusEnabled, OrganizationID: o.ID,
		Memberships: []project.Membership{
			{Sub: "pmember", Role: project.RoleMember},
			{Sub: "powner", Role: project.RoleOwner},
		},
		Services: []any{}, CustomInfo: map[string]any{},
	})
	if err != nil {
		t.Fatalf("insert project: %v", err)
	}

	// Fix: org OWNER not listed on the project can still open it.
	if got, err := svc.GetProject(ctx, "owner1", p.ID); err != nil || got == nil {
		t.Fatalf("org owner should reach the project, got err=%v", err)
	}
	// An explicit project member still works.
	if got, err := svc.GetProject(ctx, "pmember", p.ID); err != nil || got == nil {
		t.Fatalf("project member should reach the project, got err=%v", err)
	}
	// A non-owner org member who is not on the project is still denied (404).
	if got, _ := svc.GetProject(ctx, "outsider", p.ID); got != nil {
		t.Error("a non-owner org member not on the project must be denied")
	}
	// A total stranger is denied.
	if got, _ := svc.GetProject(ctx, "stranger", p.ID); got != nil {
		t.Error("a stranger must be denied")
	}

	// Role edit: promote a MEMBER to project OWNER, then demote back.
	if _, was, err := svc.UpdateMemberRole(ctx, p.ID, "pmember", project.RoleOwner, nil); err != nil || was != project.RoleMember {
		t.Fatalf("promote member to owner: %v, was %q", err, was)
	}
	if upd, _ := svc.GetProjectByID(ctx, p.ID); upd == nil || !upd.IsUserOwner("pmember") {
		t.Error("pmember should now be a project OWNER")
	}
	if _, was, err := svc.UpdateMemberRole(ctx, p.ID, "pmember", project.RoleMember, nil); err != nil || was != project.RoleOwner { // 2 owners, demote is fine
		t.Fatalf("demote back to member: %v, was %q", err, was)
	}
	// An unknown role is rejected.
	if _, _, err := svc.UpdateMemberRole(ctx, p.ID, "powner", "SUPERUSER", nil); err == nil {
		t.Error("an unknown role must be rejected")
	}
	// The last remaining owner cannot be demoted.
	if _, _, err := svc.UpdateMemberRole(ctx, p.ID, "powner", project.RoleMember, nil); err == nil {
		t.Error("the last remaining project owner must not be demotable")
	}
	// A removal names the role as it is stored, for the audit log.
	mustInsert(t, db, "users", pgdoc.M{"sub": "pmember"})
	if _, was, err := svc.RemoveMember(ctx, p.ID, "pmember", nil); err != nil || was != project.RoleMember {
		t.Errorf("remove a member: %v, was %q", err, was)
	}
}

// Only a member of the organization can be added to its project: nobody else would lose the project with the membership.
func TestAddMemberNeedsTheOrganization(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	orgs, projects := org.NewRepo(db), project.NewRepo(db)
	svc := project.NewService(projects, orgs, billing.NewRepo(db), user.NewRepo(db), nil)
	mustInsert(t, db, "organization", pgdoc.M{"_id": "o1", "name": "o1"})
	mustInsert(t, db, "organization", pgdoc.M{"_id": "o2", "name": "o2"})
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "name": "p1", "organizationId": "o1", "status": project.StatusEnabled, "services": []any{},
		"memberships": []pgdoc.M{{"sub": "owner", "role": project.RoleOwner}}})
	for sub, o := range map[string]string{"owner": "o1", "colleague": "o1", "outsider": "o2"} {
		mustInsert(t, db, "users", pgdoc.M{"sub": sub, "email": sub + "@example.org"})
		if _, err := orgs.AddMember(ctx, o, sub, rbac.RoleMember); err != nil {
			t.Fatal(err)
		}
	}
	_, err := svc.AddMember(ctx, "p1", "outsider", project.RoleMember, nil)
	var he *httpx.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusBadRequest {
		t.Errorf("somebody of another organization: %v", err)
	}
	if p, err := projects.FindByID(ctx, "p1"); err != nil || p == nil || p.IsMember("outsider") {
		t.Errorf("the outsider is in the project: %+v %v", p, err)
	}
	if p, err := svc.AddMember(ctx, "p1", "colleague", project.RoleMember, nil); err != nil || !p.IsMember("colleague") {
		t.Errorf("a colleague: %v", err)
	}
}

// A project that moves to another organization takes along only who is a member there: everybody else, the tokens of the
// old organization and the service accounts lose it.
func TestMovedProjectIsClosedToItsOldOrganization(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	orgs, projects := org.NewRepo(db), project.NewRepo(db)
	svc := project.NewService(projects, orgs, billing.NewRepo(db), user.NewRepo(db), nil)
	for sub, in := range map[string][]string{"mover": {"o1", "o2"}, "both": {"o1", "o2"}, "left": {"o1"}, "admin": {"o1"}} {
		mustInsert(t, db, "users", pgdoc.M{"sub": sub, "email": sub + "@example.org"})
		for _, o := range in {
			if ok, err := db.C("organization").Exists(ctx, pgdoc.M{"_id": o}); err != nil {
				t.Fatal(err)
			} else if !ok {
				mustInsert(t, db, "organization", pgdoc.M{"_id": o, "name": o})
			}
			role := rbac.RoleMember
			if sub == "mover" || sub == "admin" {
				role = rbac.RoleOwner
			}
			if _, err := orgs.AddMember(ctx, o, sub, role); err != nil {
				t.Fatal(err)
			}
		}
	}
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "name": "p1", "organizationId": "o1", "status": project.StatusEnabled, "services": []any{},
		"memberships": []pgdoc.M{{"sub": "mover", "role": project.RoleOwner}, {"sub": "both", "role": project.RoleOwner}, {"sub": "left", "role": project.RoleOwner}}})
	for _, sub := range []string{"both", "left", "admin"} {
		mustInsert(t, db, "access_tokens", pgdoc.M{"_id": "token-" + sub, "projectId": "p1", "principal": pgdoc.M{"type": "user", "id": sub}})
	}
	mustInsert(t, db, "service_accounts", pgdoc.M{"_id": "robot", "projectId": "p1", "organizationId": "o1", "name": "robot", "level": "full", "disabled": false})

	p, err := projects.FindByID(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.MoveToOrganization(ctx, p, "o2", "mover", p.Status); err != nil {
		t.Fatal(err)
	}
	if p, err = projects.FindByID(ctx, "p1"); err != nil || p.OrganizationID != "o2" {
		t.Fatalf("not moved: %+v %v", p, err)
	}
	if p.IsMember("left") || !p.IsMember("both") || !p.IsMember("mover") {
		t.Errorf("members after the move: %+v", p.Memberships)
	}
	for _, m := range p.Memberships {
		if m.Sub == "both" && m.Role != project.RoleMember {
			t.Errorf("a plain member of the new organization is %s of the project", m.Role)
		}
	}
	for sub, want := range map[string]bool{"both": true, "left": false, "admin": false} {
		if ok, err := db.C("access_tokens").Exists(ctx, pgdoc.M{"_id": "token-" + sub}); err != nil || ok != want {
			t.Errorf("token of %s: there %v, want %v (%v)", sub, ok, want, err)
		}
	}
	var robot struct {
		Disabled bool `json:"disabled"`
	}
	if ok, err := db.C("service_accounts").Get(ctx, "robot", &robot); err != nil || !ok || !robot.Disabled {
		t.Errorf("the service account still works: %+v %v %v", robot, ok, err)
	}
}
