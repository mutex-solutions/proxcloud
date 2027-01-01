//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
)

// staffed is an organization with two projects. hana, whose custom role holds organization:manage_members and nothing
// else, is in "open" and not in "closed"; the OWNER olga and the ADMIN adam are in neither.
func staffed(t *testing.T) (f *authzFixture, orgID, open, closed string) {
	t.Helper()
	f = newAuthzFixture(t)
	orgID = f.org("acme", map[string]string{"olga": rbac.RoleOwner, "adam": rbac.RoleAdmin, "hana": "STAFF"})
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: orgID, Name: "STAFF", Permissions: []string{rbac.OrganizationManageMembers}}); err != nil {
		t.Fatal(err)
	}
	return f, orgID, f.newProject(orgID, map[string]string{"hana": project.RoleMember}), f.newProject(orgID, nil)
}

func inviteBody(sub, role string, projectIDs ...string) string {
	body := map[string]any{"email": sub + "@example.invalid", "role": role}
	if projectIDs != nil {
		body["projectIds"] = projectIDs
	}
	b, _ := json.Marshal(body)
	return string(b)
}

// joined checks the organization role of sub and which of the projects they are in.
func (f *authzFixture) joined(orgID, sub, role string, in, out []string) {
	f.t.Helper()
	if got := f.role(orgID, sub); got != role {
		f.t.Errorf("%s is %q in the organization, want %q", sub, got, role)
	}
	for _, id := range in {
		if !f.project(id).IsMember(sub) {
			f.t.Errorf("%s is not in project %s", sub, id)
		}
	}
	for _, id := range out {
		if f.project(id).IsMember(sub) {
			f.t.Errorf("%s is in project %s", sub, id)
		}
	}
}

// organization:manage_members brings people into the organization and the projects its holder is in, not into another one.
func TestOrganizationInvitationReachesWhatItsSenderSees(t *testing.T) {
	f, orgID, open, closed := staffed(t)
	member := "/organizations/" + orgID + "/member"
	f.person("lin", "all", "none", "byolga", "byadam", "listed")

	for _, ids := range [][]string{{closed}, {open, closed}} {
		body := inviteBody("lin", rbac.RoleMember, ids...)
		if code := f.sameAsMissing("hana", http.MethodPost, member, body, closed); code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, code)
		}
	}
	if got := f.orgInvites("olga", orgID); len(got) != 0 {
		t.Fatalf("a refused invitation was stored: %v", got)
	}

	f.join("hana", orgID, "lin", inviteBody("lin", rbac.RoleMember, open))
	f.joined(orgID, "lin", rbac.RoleMember, []string{open}, []string{closed})
	f.join("hana", orgID, "none", inviteBody("none", rbac.RoleMember, []string{}...))
	f.joined(orgID, "none", rbac.RoleMember, nil, []string{open, closed})

	// No list is what the sender sees when they send it, and the pending list says so.
	f.want("hana", http.MethodPost, member, inviteBody("all", rbac.RoleMember), http.StatusAccepted)
	if got := f.orgInvites("hana", orgID)["all@example.invalid"].ProjectIDs; !slices.Equal(got, []string{open}) {
		t.Errorf("an invitation to every project of its sender lists %v, want %s", got, open)
	}
	later := f.newProject(orgID, map[string]string{"hana": project.RoleMember})
	f.want("all", http.MethodPost, "/organization-invites/accept/"+f.inviteToken("all", orgID), "", http.StatusAccepted)
	f.joined(orgID, "all", rbac.RoleMember, []string{open}, []string{closed, later})

	// An OWNER and an ADMIN see every project, in it or not.
	for _, sender := range []string{"olga", "adam"} {
		f.join(sender, orgID, "by"+sender, inviteBody("by"+sender, rbac.RoleMember))
		f.joined(orgID, "by"+sender, rbac.RoleMember, []string{open, closed, later}, nil)
	}
	f.join("adam", orgID, "listed", inviteBody("listed", rbac.RoleMember, closed))
	f.joined(orgID, "listed", rbac.RoleMember, []string{closed}, []string{open})
}

// What the sender sees is asked again when the invitation is accepted, also of one that was made before this was checked.
func TestOrganizationInvitationAsksWhatItsSenderStillSees(t *testing.T) {
	f, orgID, open, closed := staffed(t)
	second := f.newProject(orgID, map[string]string{"hana": project.RoleMember})
	member := "/organizations/" + orgID + "/member"
	people := []string{"both", "every", "one", "oldevery", "oldlisted", "demoted", "late"}
	f.person(people...)
	accept := func(sub string, status int) {
		t.Helper()
		f.want(sub, http.MethodPost, "/organization-invites/accept/"+f.inviteToken(sub, orgID), "", status)
	}
	for _, body := range map[string]string{"both": inviteBody("both", rbac.RoleMember, open, second), "every": inviteBody("every", rbac.RoleMember),
		"one": inviteBody("one", rbac.RoleMember, open), "oldevery": inviteBody("oldevery", rbac.RoleMember), "oldlisted": inviteBody("oldlisted", rbac.RoleMember)} {
		f.want("hana", http.MethodPost, member, body, http.StatusAccepted)
	}
	// As an earlier version stored them: every project, and a list with a project that the sender is not in.
	for sub, ids := range map[string]any{"oldevery": nil, "oldlisted": []string{closed, second}} {
		if _, err := f.db.C("organizationInvite").SetFieldsOne(context.Background(), pgdoc.M{"email": sub + "@example.invalid"}, pgdoc.M{"projectIds": ids}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.orgInvites("olga", orgID)["oldevery@example.invalid"]; got.ID == "" || got.ProjectIDs != nil {
		t.Fatalf("fixture: %+v", got)
	}
	f.want("adam", http.MethodPost, member, inviteBody("demoted", rbac.RoleMember), http.StatusAccepted)
	f.want("olga", http.MethodDelete, "/project/"+open+"/members?sub=hana", "", http.StatusOK)
	f.want("olga", http.MethodPut, member+"/adam/role", `{"role":"STAFF"}`, http.StatusOK)

	for _, sub := range []string{"both", "every", "oldevery", "oldlisted"} {
		accept(sub, http.StatusAccepted)
		f.joined(orgID, sub, rbac.RoleMember, []string{second}, []string{open, closed})
	}
	for _, sub := range []string{"one", "demoted"} { // nothing is left: the organization alone
		accept(sub, http.StatusAccepted)
		f.joined(orgID, sub, rbac.RoleMember, nil, []string{open, second, closed})
	}

	// A sender who may not invite any more is refused as before.
	f.want("hana", http.MethodPost, member, inviteBody("late", rbac.RoleMember, second), http.StatusAccepted)
	f.want("olga", http.MethodPut, member+"/hana/role", `{"role":"MEMBER"}`, http.StatusOK)
	accept("late", http.StatusForbidden)
	f.joined(orgID, "late", "", nil, []string{open, second, closed})
}

// ADMIN opens every project, which no permission does: a custom role with all of them does not grant it, not to its own
// holder either.
func TestAdminIsGrantedByWhoSeesEveryProject(t *testing.T) {
	f, orgID, _, closed := staffed(t)
	f.person("root", "lin", "old")
	if _, err := f.orgs.InsertRole(t.Context(), &org.Role{OrganizationID: orgID, Name: "ROOT", Permissions: []string{"*", "vault:*"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.orgs.AddMember(t.Context(), orgID, "root", "ROOT"); err != nil {
		t.Fatal(err)
	}
	member := "/organizations/" + orgID + "/member"
	admin := `{"role":"ADMIN"}`
	f.want("root", http.MethodPut, member+"/root/role", admin, http.StatusForbidden)
	f.want("root", http.MethodPut, member+"/hana/role", admin, http.StatusForbidden)
	if code, body := f.do("root", http.MethodPost, member, inviteBody("lin", rbac.RoleAdmin)); code != http.StatusForbidden || !strings.Contains(body, "opens every project") {
		t.Errorf("invite as ADMIN: %d %s", code, body)
	}
	f.want("root", http.MethodGet, "/project/"+closed, "", http.StatusNotFound)

	// An invitation to ADMIN that is pending at the upgrade.
	f.want("root", http.MethodPost, member, inviteBody("old", rbac.RoleMember), http.StatusAccepted)
	if _, err := f.db.C("organizationInvite").SetFieldsOne(t.Context(), pgdoc.M{"email": "old@example.invalid"}, pgdoc.M{"role": rbac.RoleAdmin}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("old", http.MethodPost, "/organization-invites/accept/"+f.inviteToken("old", orgID), "", http.StatusForbidden)

	// Taking the role away needs no sight of the projects, and who sees them all grants it as before.
	f.want("root", http.MethodPut, member+"/adam/role", `{"role":"ROOT"}`, http.StatusOK)
	f.want("olga", http.MethodPut, member+"/adam/role", admin, http.StatusOK)
	f.join("adam", orgID, "lin", inviteBody("lin", rbac.RoleAdmin))
	f.want("lin", http.MethodGet, "/project/"+closed, "", http.StatusOK)
}
