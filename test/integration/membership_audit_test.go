//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// orgEvents waits for n events that the organization's own audit log shows for the action and resource type.
func orgEvents(t *testing.T, db *pgdoc.DB, orgID, action, resource string, n int) []audit.AuditEvent {
	t.Helper()
	f := audit.Filter{OrganizationID: orgID, RequestInterface: audit.InterfaceClientArea, Action: action, ResourceType: resource}
	var events []audit.AuditEvent
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var err error
		if events, err = audit.NewRepo(db).QueryAll(t.Context(), f, 100); err != nil {
			t.Fatal(err)
		}
		if len(events) >= n || time.Now().After(deadline) {
			break
		}
	}
	if len(events) != n {
		t.Fatalf("%s %s in the organization's audit log: %d events, want %d: %+v", action, resource, len(events), n, events)
	}
	slices.Reverse(events) // oldest first
	return events
}

func wantMeta(t *testing.T, ev audit.AuditEvent, want map[string]any) {
	t.Helper()
	for k, v := range want {
		if fmt.Sprint(ev.ResourceMetadata[k]) != fmt.Sprint(v) {
			t.Errorf("%s: %s = %v, want %v (%v)", ev.Action, k, ev.ResourceMetadata[k], v, ev.ResourceMetadata)
		}
	}
}

func (f *authzFixture) newProject(orgID string, members map[string]string) string {
	f.t.Helper()
	p := &project.Project{Name: "p", Status: project.StatusEnabled, OrganizationID: orgID}
	for sub, role := range members {
		p.Memberships = append(p.Memberships, project.Membership{Sub: sub, Role: role})
	}
	p, err := f.projects.Insert(f.t.Context(), p)
	if err != nil {
		f.t.Fatal(err)
	}
	return p.ID
}

func TestProjectMemberChangesAreInTheAuditLog(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember})
	pid := f.newProject(orgID, map[string]string{"owner": project.RoleOwner})
	base := "/project/" + pid + "/members"

	f.want("owner", http.MethodDelete, base+"?sub=mia", "", http.StatusBadRequest) // no member yet: no event
	f.want("owner", http.MethodPost, base, `{"userSub":"mia"}`, http.StatusOK)
	f.want("owner", http.MethodPut, base+"/mia/role", `{"role":"OWNER"}`, http.StatusOK)
	f.want("owner", http.MethodPut, base+"/mia/role", `{"role":"MEMBER"}`, http.StatusOK)
	f.want("mia", http.MethodDelete, base+"?sub=owner", "", http.StatusForbidden)
	f.want("owner", http.MethodDelete, base+"?sub=mia", "", http.StatusOK)

	added := orgEvents(t, f.db, orgID, audit.ActionAddMember, audit.ResourceProject, 1)[0]
	wantMeta(t, added, map[string]any{"member.sub": "mia", "member.email": "mia@example.invalid", "newRole": "MEMBER"})
	roles := orgEvents(t, f.db, orgID, audit.ActionChangeRole, audit.ResourceProject, 2)
	slices.SortFunc(roles, func(a, b audit.AuditEvent) int { // the two background writes may swap
		return strings.Compare(fmt.Sprint(a.ResourceMetadata["oldRole"]), fmt.Sprint(b.ResourceMetadata["oldRole"]))
	})
	wantMeta(t, roles[0], map[string]any{"member.sub": "mia", "oldRole": "MEMBER", "newRole": "OWNER"})
	wantMeta(t, roles[1], map[string]any{"member.sub": "mia", "oldRole": "OWNER", "newRole": "MEMBER"})
	removed := orgEvents(t, f.db, orgID, audit.ActionRemoveMember, audit.ResourceProject, 1)[0]
	wantMeta(t, removed, map[string]any{"member.sub": "mia", "oldRole": "MEMBER"})
	for _, ev := range []audit.AuditEvent{added, roles[0], removed} {
		if ev.Actor == nil || ev.Actor.ID != "owner" || ev.ProjectID != pid || ev.ResourceID != pid {
			t.Errorf("%s: actor %+v project %q", ev.Action, ev.Actor, ev.ProjectID)
		}
	}
}

func TestOrganizationMemberAndRoleChangesNameOldAndNew(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember})
	base := "/organizations/" + orgID
	f.want("owner", http.MethodPut, base+"/member/mia/role", `{"role":"ADMIN"}`, http.StatusOK)
	f.want("owner", http.MethodDelete, base+"/member/mia", "", http.StatusOK)
	wantMeta(t, orgEvents(t, f.db, orgID, audit.ActionChangeRole, audit.ResourceOrganization, 1)[0],
		map[string]any{"member.sub": "mia", "oldRole": "MEMBER", "newRole": "ADMIN"})
	wantMeta(t, orgEvents(t, f.db, orgID, audit.ActionRemoveMember, audit.ResourceOrganization, 1)[0],
		map[string]any{"member.sub": "mia", "oldRole": "ADMIN"})

	_, body := f.do("owner", http.MethodPost, base+"/roles", `{"name":"OPS","permissions":["organization:read"]}`)
	var role struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &role); err != nil || role.Data.ID == "" {
		t.Fatal(err, body)
	}
	f.want("owner", http.MethodPut, base+"/roles/"+role.Data.ID, `{"permissions":["organization:read","project:create"]}`, http.StatusOK)
	changed := orgEvents(t, f.db, orgID, audit.ActionUpdate, audit.ResourceOrganizationRole, 1)[0]
	if len(changed.Changes) != 1 || changed.Changes[0].Field != "permissions" || changed.Changes[0].OldValue != `["organization:read"]` ||
		!strings.Contains(fmt.Sprint(changed.Changes[0].NewValue), "project:create") {
		t.Errorf("role change: %+v", changed.Changes)
	}

	// A declined invitation is gone from the list, so the log has to say what became of it.
	f.person("new")
	f.want("owner", http.MethodPost, base+"/member", `{"email":"new@example.invalid","role":"MEMBER"}`, http.StatusAccepted)
	var inv struct {
		Token string `json:"token"`
	}
	if found, err := f.db.C("organizationInvite").FindOne(t.Context(), pgdoc.M{"organizationId": orgID}, &inv); err != nil || !found {
		t.Fatal(found, err)
	}
	f.want("new", http.MethodPost, "/organization-invites/decline/"+inv.Token, "", http.StatusAccepted)
	declined := orgEvents(t, f.db, orgID, audit.ActionRevokeInvite, audit.ResourceOrganization, 1)[0]
	wantMeta(t, declined, map[string]any{"invitedEmail": "new@example.invalid", "declined": true})
	if declined.Actor.ID != "new" {
		t.Errorf("declined by %+v", declined.Actor)
	}
}

func TestProjectInvitationsAreInTheOrganizationsAuditLog(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner})
	pid := f.newProject(orgID, map[string]string{"owner": project.RoleOwner})
	f.person("yes", "no", "late", "ops")
	invite := func(sub string) (id, token string) {
		t.Helper()
		f.want("owner", http.MethodPost, "/project-invites/invite", `{"email":"`+sub+`@example.invalid","projectId":"`+pid+`"}`, http.StatusAccepted)
		var inv struct {
			ID    string `json:"id"`
			Token string `json:"token"`
		}
		if found, err := f.db.C("projectInvite").FindOne(t.Context(), pgdoc.M{"email": sub + "@example.invalid"}, &inv); err != nil || !found {
			t.Fatal(found, err)
		}
		return inv.ID, inv.Token
	}
	_, yes := invite("yes")
	_, no := invite("no")
	late, _ := invite("late")
	f.want("yes", http.MethodPost, "/project-invites/accept/"+yes, "", http.StatusAccepted)
	f.want("no", http.MethodPost, "/project-invites/decline/"+no, "", http.StatusAccepted)
	f.want("owner", http.MethodDelete, "/project-invites/project/"+pid+"/"+late, "", http.StatusOK)

	orgEvents(t, f.db, orgID, audit.ActionInvite, audit.ResourceProjectInvite, 3)
	accepted := orgEvents(t, f.db, orgID, audit.ActionAcceptInvite, audit.ResourceProjectInvite, 1)[0]
	wantMeta(t, accepted, map[string]any{"invitedBy": "owner", "joinedOrganization": true})
	if accepted.Actor.ID != "yes" || accepted.ProjectID != pid {
		t.Errorf("accepted: %+v by %+v", accepted, accepted.Actor)
	}
	ended := map[string]string{}
	for _, ev := range orgEvents(t, f.db, orgID, audit.ActionDelete, audit.ResourceProjectInvite, 2) {
		ended[fmt.Sprint(ev.ResourceMetadata["invitedEmail"])] = ev.Actor.ID
	}
	if ended["no@example.invalid"] != "no" || ended["late@example.invalid"] != "owner" {
		t.Errorf("declined and revoked: %v", ended)
	}

	// The operator console names the invitee; they did not invite themselves.
	if err := f.invites.InviteToProject(t.Context(), &user.User{Sub: "ops"}, "ops@example.invalid", pid); err != nil {
		t.Fatal(err)
	}
	byOperator := 0
	for _, ev := range orgEvents(t, f.db, orgID, audit.ActionInvite, audit.ResourceProjectInvite, 4) {
		if ev.Actor.Type == audit.ActorAdmin && ev.Actor.ID == "" && ev.ResourceMetadata["invitedEmail"] == "ops@example.invalid" {
			byOperator++
		}
	}
	if byOperator != 1 {
		t.Errorf("%d invitations by the operator, want 1", byOperator)
	}
}

// credentials gives sub one of each token of the project, and answers how many are left.
func (f *authzFixture) credentials(projectID, sub string) func() int64 {
	f.t.Helper()
	id := sub + "/" + projectID + "/" + pgdoc.NewID()
	mustInsert(f.t, f.db, "access_tokens", pgdoc.M{"_id": "a" + id, "projectId": projectID, "principal": pgdoc.M{"type": "user", "id": sub}})
	mustInsert(f.t, f.db, "sandbox_api_keys", pgdoc.M{"_id": "s" + id, "projectId": projectID, "sub": sub})
	mustInsert(f.t, f.db, "registry_tokens", pgdoc.M{"_id": "r" + id, "projectId": projectID, "kind": "user", "sub": sub, "registryId": "reg"})
	return func() (n int64) {
		f.t.Helper()
		for table, prefix := range map[string]string{"access_tokens": "a", "sandbox_api_keys": "s", "registry_tokens": "r"} {
			c, err := f.db.C(table).Count(f.t.Context(), pgdoc.M{"_id": prefix + id})
			if err != nil {
				f.t.Fatal(err)
			}
			n += c
		}
		return n
	}
}

func TestLeavingEndsTheTokensForGood(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner, "mia": rbac.RoleMember, "max": rbac.RoleMember, "adam": rbac.RoleAdmin})
	p1 := f.newProject(orgID, map[string]string{"owner": project.RoleOwner, "mia": project.RoleMember, "max": project.RoleMember})
	p2 := f.newProject(orgID, map[string]string{"owner": project.RoleOwner, "mia": project.RoleMember})
	left := func(what string, n func() int64, want int64) {
		t.Helper()
		if got := n(); got != want {
			t.Errorf("%s: %d tokens left, want %d", what, got, want)
		}
	}
	// What mia made for a service account belongs to the project.
	mustInsert(t, f.db, "access_tokens", pgdoc.M{"_id": "machine", "projectId": p1, "madeBy": "mia", "principal": pgdoc.M{"type": "service_account", "id": "sa"}})
	mustInsert(t, f.db, "registry_tokens", pgdoc.M{"_id": "machine", "projectId": p1, "kind": "service_account", "serviceAccountId": "sa", "madeBy": "mia"})
	mustInsert(t, f.db, "sandbox_api_keys", pgdoc.M{"_id": "machine", "serviceProjectId": p1, "kind": "service_account", "serviceAccountId": "sa", "madeBy": "mia"})

	mia1, mia2, max1 := f.credentials(p1, "mia"), f.credentials(p2, "mia"), f.credentials(p1, "max")
	f.want("owner", http.MethodDelete, "/project/"+p1+"/members?sub=mia", "", http.StatusOK)
	left("removed from the project", mia1, 0)
	left("the person's other project", mia2, 3)
	left("another member", max1, 3)
	if used, err := f.db.C("registry_tokens").Exists(t.Context(), pgdoc.M{"projectId": p1, "kind": "revoked", "registryId": "reg"}); err != nil || !used {
		t.Errorf("the project's use of the registry is forgotten: %v %v", used, err)
	}

	// Left over from a removal before this rule: adding the person again does not wake it.
	old := f.credentials(p1, "mia")
	f.want("owner", http.MethodPost, "/project/"+p1+"/members", `{"userSub":"mia"}`, http.StatusOK)
	left("a leftover of the project", old, 0)
	// An organization admin could reach the project all along, so being added takes nothing.
	adam := f.credentials(p1, "adam")
	f.want("owner", http.MethodPost, "/project/"+p1+"/members", `{"userSub":"adam"}`, http.StatusOK)
	left("an admin who is added", adam, 3)

	mia1 = f.credentials(p1, "mia")
	f.want("owner", http.MethodDelete, "/organizations/"+orgID+"/member/mia", "", http.StatusOK)
	left("removed from the organization, first project", mia1, 0)
	left("removed from the organization, second project", mia2, 0)
	old = f.credentials(p2, "mia")
	if _, err := f.orgs.AddMember(t.Context(), orgID, "mia", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	left("a leftover of the organization", old, 0)

	for _, table := range []string{"access_tokens", "registry_tokens", "sandbox_api_keys"} {
		if ok, err := f.db.C(table).Exists(t.Context(), pgdoc.M{"_id": "machine"}); err != nil || !ok {
			t.Errorf("the service account's row in %s is gone: %v", table, err)
		}
	}
}

func TestMoveEndsTheTokensOfWhoStaysBehind(t *testing.T) {
	f := newAuthzFixture(t)
	from := f.org("from", map[string]string{"mover": rbac.RoleOwner, "both": rbac.RoleMember, "stays": rbac.RoleMember, "admin": rbac.RoleAdmin})
	to := f.org("to", map[string]string{"mover": rbac.RoleOwner, "both": rbac.RoleMember})
	pid := f.newProject(from, map[string]string{"mover": project.RoleOwner, "both": project.RoleMember, "stays": project.RoleMember})
	both, stays, admin := f.credentials(pid, "both"), f.credentials(pid, "stays"), f.credentials(pid, "admin")
	f.want("mover", http.MethodPut, "/project/"+pid+"/organization", `{"organizationId":"`+to+`"}`, http.StatusOK)
	if b, s, a := both(), stays(), admin(); b != 3 || s != 0 || a != 0 {
		t.Errorf("tokens left: member of both %d, member who stays %d, admin who stays %d; want 3, 0, 0", b, s, a)
	}
	gone := orgEvents(t, f.db, from, audit.ActionUpdate, audit.ResourceProject, 1)[0]
	wantMeta(t, gone, map[string]any{"removedMembers": []string{"stays"}})
	for _, ev := range []audit.AuditEvent{gone, orgEvents(t, f.db, to, audit.ActionUpdate, audit.ResourceProject, 1)[0]} {
		if len(ev.Changes) != 1 || ev.Changes[0].OldValue != from || ev.Changes[0].NewValue != to {
			t.Errorf("move: %+v", ev.Changes)
		}
	}
}

func TestOperatorMemberChangesEndTokensAndNameThePerson(t *testing.T) {
	f := newAuthzFixture(t)
	orgID := f.org("o", map[string]string{"owner": rbac.RoleOwner})
	pid := f.newProject(orgID, map[string]string{"owner": project.RoleOwner})
	mustInsert(t, f.db, "users", pgdoc.M{"_id": "u-mia", "sub": "mia", "email": "mia@example.invalid"})
	const iss, cid = "test-iss", "test-cid"
	as := audit.NewService(audit.NewRepo(f.db), nil)
	h := admin.NewHandler(admin.NewRepo(f.db), nil, user.NewRepo(f.db), nil, nil, nil, nil, nil, as, nil, "", iss, cid)
	r := chi.NewRouter()
	h.Routes(r)
	call := func(method, path, body string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
	}
	seen := 0
	change := func(oldRole, newRole any) {
		t.Helper()
		seen++
		var events []audit.AuditEvent
		for deadline := time.Now().Add(5 * time.Second); len(events) < seen && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			var err error
			if events, err = audit.NewRepo(f.db).QueryAll(t.Context(), audit.Filter{RequestInterface: audit.InterfaceAdminArea}, 100); err != nil {
				t.Fatal(err)
			}
		}
		if len(events) != seen {
			t.Fatalf("%d operator events, want %d", len(events), seen)
		}
		ev := events[0] // newest first
		if ev.Actor.ID != "admin-sub" || len(ev.Changes) != 1 || ev.Changes[0] != (audit.PropertyChange{Field: "member.mia", OldValue: oldRole, NewValue: newRole}) {
			t.Errorf("event %d: %+v by %+v, want member.mia %v to %v", seen, ev.Changes, ev.Actor, oldRole, newRole)
		}
	}

	leftover := f.credentials(pid, "mia")
	call(http.MethodPost, "/admin/organizations/"+orgID+"/member", `{"userId":"u-mia","role":"MEMBER"}`)
	change(nil, "MEMBER")
	if n := leftover(); n != 0 {
		t.Errorf("added to the organization: %d old tokens work again", n)
	}
	leftover = f.credentials(pid, "mia")
	call(http.MethodPost, "/admin/projects/manage", `{"userId":"u-mia","projectId":"`+pid+`","role":"MEMBER"}`)
	change(nil, "MEMBER")
	if n := leftover(); n != 0 {
		t.Errorf("added to the project: %d old tokens work again", n)
	}
	tokens := f.credentials(pid, "mia")
	call(http.MethodPost, "/admin/projects/manage/remove", `{"projectId":"`+pid+`","sub":"mia"}`)
	change("MEMBER", nil)
	if n := tokens(); n != 0 {
		t.Errorf("removed from the project: %d tokens left", n)
	}
	call(http.MethodPut, "/admin/organizations/"+orgID+"/member/mia/role", `{"role":"ADMIN"}`)
	change("MEMBER", "ADMIN")
	tokens = f.credentials(pid, "mia")
	call(http.MethodDelete, "/admin/organizations/"+orgID+"/member/mia", "")
	change("ADMIN", nil)
	if n := tokens(); n != 0 {
		t.Errorf("removed from the organization: %d tokens left", n)
	}
}

func TestSSOTestKeepsTheTypedURLOutOfTheAuditLog(t *testing.T) {
	e := newSSOEnv(t)
	orgID := e.org(t, "acme", "owner")
	for _, u := range []string{"https://drill:PW@idp.test/x", "https://idp.test/x?token=PW", "https//drill:PW@idp.test/x"} {
		e.svc.Test(t.Context(), &user.User{Sub: "owner"}, orgID, "oidc", u)
	}
	hosts := map[any]int{}
	for _, ev := range orgEvents(t, e.db, orgID, "sso.tested", "", 3) {
		if raw, _ := json.Marshal(ev); strings.Contains(string(raw), "PW") {
			t.Errorf("the audit event holds the password: %s", raw)
		}
		hosts[ev.ResourceMetadata["host"]]++
	}
	if hosts["idp.test"] != 2 {
		t.Errorf("hosts %v, want idp.test twice", hosts)
	}
}
