//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/projectinvite"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// operatorCall is a request of the operator console on the fixture's database.
func (f *authzFixture) operatorCall(method, path, body string) (int, string) {
	f.t.Helper()
	const iss, cid = "test-iss", "test-cid"
	r := chi.NewRouter()
	h := admin.NewHandler(admin.NewRepo(f.db), nil, user.NewRepo(f.db), nil, nil, nil, nil, nil,
		audit.NewService(audit.NewRepo(f.db), slog.Default()), nil, "", iss, cid)
	h.SetProjectInviteCleanup(f.inviteRepo.DeleteOfPerson)
	h.Routes(r)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid})))
	return w.Code, w.Body.String()
}

// A project that the operator moves keeps the people of its new organization only, and nobody is its OWNER there by a role
// that the old organization gave.
func TestOperatorMoveFollowsTheTargetOrganization(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	src := f.org("src", map[string]string{"owner": rbac.RoleOwner, "pat": rbac.RoleMember, "sam": rbac.RoleMember, "lee": rbac.RoleMember})
	dst := f.org("dst", map[string]string{"pat": rbac.RoleAdmin, "sam": rbac.RoleMember, "tom": rbac.RoleOwner})
	p, err := f.projects.Insert(ctx, &project.Project{Name: "prod", Status: project.StatusEnabled, OrganizationID: src,
		Memberships: []project.Membership{{Sub: "pat", Role: project.RoleOwner}, {Sub: "sam", Role: project.RoleOwner}, {Sub: "lee", Role: project.RoleOwner}},
		Services:    []any{}, CustomInfo: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"owner", "lee", "pat"} { // owner reached the project through the old organization alone
		mustInsert(t, f.db, "access_tokens", pgdoc.M{"_id": "t-" + sub, "projectId": p.ID, "principal": pgdoc.M{"type": "user", "id": sub}})
	}
	if code, body := f.operatorCall(http.MethodPut, "/admin/project/"+p.ID, fmt.Sprintf(`{"name":"prod","organizationId":%q}`, dst)); code != http.StatusOK {
		t.Fatalf("operator move: %d %s", code, body)
	}
	got := f.project(p.ID)
	if got.OrganizationID != dst {
		t.Fatalf("not moved: %+v", got)
	}
	for sub, want := range map[string]string{
		"pat": project.RoleOwner,  // an admin of the target
		"sam": project.RoleMember, // a plain member of it
		"lee": "",                 // not in it
		"tom": "",                 // reaches the project by the role in the organization
	} {
		if role := projectRole(got, sub); role != want {
			t.Errorf("%s on the moved project: %q, want %q", sub, role, want)
		}
	}
	left, err := f.db.C("access_tokens").Distinct(ctx, "principal.id", pgdoc.M{"projectId": p.ID})
	if err != nil || len(left) != 1 || left[0] != "pat" {
		t.Errorf("tokens after the move belong to %v (%v), want pat", left, err)
	}
}

// An operator's add that waits behind a move does not put a member of the old organization on the moved project, and one
// that waits behind a removal from the organization does not add the removed person.
func TestOperatorAddWaitsForAMoveAndARemoval(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *authzFixture, ctx context.Context, projectID, src, dst string) error
		want   int
	}{
		"move": {func(f *authzFixture, ctx context.Context, projectID, src, dst string) error {
			if _, err := f.db.C("project").SetByID(ctx, projectID, pgdoc.M{"organizationId": dst}, nil); err != nil {
				return err
			}
			return project.SettleOperatorMove(ctx, f.db, f.orgs, projectID, src, dst, audit.AuditEvent{})
		}, http.StatusConflict},
		"removal": {func(f *authzFixture, ctx context.Context, _, src, _ string) error {
			return f.orgs.RemoveMember(ctx, src, "lee")
		}, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAuthzFixture(t)
			src := f.org("src", map[string]string{"owner": rbac.RoleOwner, "lee": rbac.RoleMember})
			dst := f.org("dst", map[string]string{"tom": rbac.RoleOwner})
			pid := f.newProject(src, nil)
			lee, err := user.NewRepo(f.db).FindBySub(t.Context(), "lee")
			if err != nil {
				t.Fatal(err)
			}
			code := make(chan int, 1)
			if err := f.orgs.InOrganization(t.Context(), dst, func(ctx context.Context) error {
				if err := tc.change(f, ctx, pid, src, dst); err != nil {
					return err
				}
				go func() {
					c, _ := f.operatorCall(http.MethodPost, "/admin/projects/manage", fmt.Sprintf(`{"userId":%q,"projectId":%q,"role":"OWNER"}`, lee.ID, pid))
					code <- c
				}()
				return f.waitForLock(ctx)
			}, src); err != nil {
				t.Fatal(err)
			}
			if got := <-code; got != tc.want {
				t.Errorf("add: %d, want %d", got, tc.want)
			}
			if role := projectRole(f.project(pid), "lee"); role != "" {
				t.Errorf("lee is %s of the project", role)
			}
		})
	}
}

// An invitation is for somebody who is not a member: it is used up when the person becomes one another way, and a removal
// takes one that is pending along, so a removed person comes back by a new invitation only.
func TestRemovedMemberNeedsANewInvitation(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	f.person("kate")
	member := "/organizations/" + o + "/member"
	invite := func() string {
		f.want("owner", http.MethodPost, member, `{"email":"kate@example.invalid","role":"ADMIN"}`, http.StatusAccepted)
		return f.inviteToken("kate", o)
	}
	f.want("owner", http.MethodPost, member, `{"email":"ben@example.invalid","role":"MEMBER"}`, http.StatusAccepted)
	invite()
	if _, err := f.orgs.AddMember(t.Context(), o, "kate", rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	if got := f.orgInvites("owner", o); len(got) != 1 || got["ben@example.invalid"].ID == "" {
		t.Fatalf("pending after kate became a member: %+v", got)
	}
	token := invite() // the route does not say that kate is a member
	f.want("owner", http.MethodDelete, member+"/kate", "", http.StatusOK)
	f.want("kate", http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusNotFound)
	if role := f.role(o, "kate"); role != "" {
		t.Fatalf("the removed member is back as %q", role)
	}
	if got := f.orgInvites("owner", o); len(got) != 1 || got["ben@example.invalid"].ID == "" {
		t.Fatalf("pending after the removal: %+v", got)
	}
	f.want("kate", http.MethodPost, "/organization-invites/accept/"+invite(), "", http.StatusAccepted)
	if role := f.role(o, "kate"); role != rbac.RoleAdmin {
		t.Fatalf("after a new invitation: %q", role)
	}
}

// A project invitation makes a member of the organization too, so a removal from the organization takes the person's pending
// ones to its projects along, on every way out. Those of other people and of other organizations stay.
func TestRemovedMemberNeedsANewProjectInvitation(t *testing.T) {
	f := newAuthzFixture(t)
	o, other := f.org("acme", map[string]string{"owner": rbac.RoleOwner}), f.org("other", map[string]string{"owner": rbac.RoleOwner})
	p, q := f.newProject(o, nil), f.newProject(other, nil)
	invite := func(sub, projectID string) string {
		return f.sendInvite("owner", "/project-invites/invite", fmt.Sprintf(`{"email":"%s@example.invalid","projectId":%q}`, sub, projectID))
	}
	accept := func(sub, token string, want int) {
		t.Helper()
		f.want(sub, http.MethodPost, "/project-invites/accept/"+token, "", want)
	}
	f.person("ben")
	bens := invite("ben", p)
	for name, remove := range map[string]func(sub string){
		"organization": func(sub string) {
			f.want("owner", http.MethodDelete, "/organizations/"+o+"/member/"+sub, "", http.StatusOK)
		},
		"operator": func(sub string) {
			if code, body := f.operatorCall(http.MethodDelete, "/admin/organizations/"+o+"/member/"+sub, ""); code != http.StatusOK {
				t.Fatalf("operator removal: %d %s", code, body)
			}
		},
		"every organization": func(sub string) {
			if err := f.orgs.LeaveAll(t.Context(), sub, project.EndPersonCredentials); err != nil {
				t.Fatal(err)
			}
		},
	} {
		sub := "kate-" + strings.ReplaceAll(name, " ", "-")
		f.person(sub)
		if _, err := f.orgs.AddMember(t.Context(), o, sub, rbac.RoleMember); err != nil {
			t.Fatal(err)
		}
		token, elsewhere := invite(sub, p), invite(sub, q)
		remove(sub)
		accept(sub, token, http.StatusNotFound)
		if role := f.role(o, sub); role != "" || f.project(p).IsMember(sub) {
			t.Fatalf("%s: the removed member is back as %q", name, role)
		}
		accept(sub, elsewhere, http.StatusAccepted)
		// A new one brings them back, also into a project that an earlier time left them on.
		token = invite(sub, p)
		if _, err := f.db.C("project").PushToArray(t.Context(), pgdoc.M{"_id": p}, "memberships", project.Membership{Sub: sub, Role: project.RoleOwner}); err != nil {
			t.Fatal(err)
		}
		accept(sub, token, http.StatusAccepted)
		if role := projectRole(f.project(p), sub); f.role(o, sub) != rbac.RoleMember || role != project.RoleMember {
			t.Fatalf("%s: after a new invitation %q in the organization, %q in the project", name, f.role(o, sub), role)
		}
	}
	accept("ben", bens, http.StatusAccepted)
}

// An accept of a project invitation that waits behind a removal or a revoke admits nobody: it reads the invitation again,
// and the right of its sender.
func TestProjectInvitationEndedWhileAccepting(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "kate": rbac.RoleMember, "boss": rbac.RoleAdmin})
	p := f.newProject(o, nil)
	for name, end := range map[string]func(ctx context.Context, token string) error{
		"sender":  func(ctx context.Context, _ string) error { return f.orgs.RemoveMember(ctx, o, "boss") },
		"removal": func(ctx context.Context, _ string) error { return f.orgs.RemoveMember(ctx, o, "kate") },
		"revoke": func(ctx context.Context, token string) error {
			_, err := f.db.C("projectInvite").DeleteMany(ctx, pgdoc.M{"token": token})
			return err
		},
	} {
		if f.role(o, "kate") == "" {
			if _, err := f.orgs.AddMember(t.Context(), o, "kate", rbac.RoleMember); err != nil {
				t.Fatal(err)
			}
		}
		sender, want := "owner", http.StatusNotFound
		if name == "sender" {
			sender, want = "boss", http.StatusForbidden
		}
		token := f.sendInvite(sender, "/project-invites/invite", fmt.Sprintf(`{"email":"kate@example.invalid","projectId":%q}`, p))
		code := f.answerBehind(o, "kate", http.MethodPost, "/project-invites/accept/"+token, func(ctx context.Context) error { return end(ctx, token) })
		if code != want || f.project(p).IsMember("kate") {
			t.Errorf("%s: accept %d, want %d; in the project: %t", name, code, want, f.project(p).IsMember("kate"))
		}
		if role := f.role(o, "kate"); name == "removal" && role != "" {
			t.Errorf("the removed member is back as %q", role)
		}
	}
}

// A new invitation replaces the pending one of the same address, so it takes what revoking that one takes.
func TestReplacingAnInvitationTakesTheRightToRevokeIt(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin})
	member := "/organizations/" + o + "/member"
	f.want("owner", http.MethodPost, member, `{"email":"boss@example.invalid","role":"OWNER"}`, http.StatusAccepted)
	before := f.orgInvites("owner", o)["boss@example.invalid"]
	again := `{"email":"boss@example.invalid","role":"MEMBER"}`
	f.want("admin", http.MethodPost, member, again, http.StatusForbidden)
	if got := f.orgInvites("owner", o)["boss@example.invalid"]; got.ID != before.ID || got.Role != rbac.RoleOwner {
		t.Fatalf("a refused invitation changed the pending one: %+v", got)
	}
	f.want("owner", http.MethodPost, member, again, http.StatusAccepted)
	if got := f.orgInvites("owner", o); len(got) != 1 || got["boss@example.invalid"].Role != rbac.RoleMember {
		t.Fatalf("after the owner's new invitation: %+v", got)
	}
}

// waitForLock returns once another session of the test's database waits for a lock.
func (f *authzFixture) waitForLock(ctx context.Context) error {
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		var waits bool
		if err := f.db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock')`).Scan(&waits); err != nil || waits {
			return err
		}
	}
	return fmt.Errorf("the request never waited for a lock")
}

// answerBehind is the answer of sub's request that waits for the member lock of the organization while change is written.
func (f *authzFixture) answerBehind(orgID, sub, method, path string, change func(ctx context.Context) error) int {
	f.t.Helper()
	code := make(chan int, 1)
	err := f.orgs.InOrganization(f.t.Context(), orgID, func(ctx context.Context) error {
		go func() {
			c, _ := f.do(sub, method, path, "")
			code <- c
		}()
		if err := f.waitForLock(ctx); err != nil {
			return err
		}
		return change(ctx)
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return <-code
}

// A revoke that is answered before the join is written wins: the accept reads the invitation again under the member lock.
func TestRevokedWhileAcceptingAdmitsNobody(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	f.person("kate")
	f.want("owner", http.MethodPost, "/organizations/"+o+"/member", `{"email":"kate@example.invalid","role":"MEMBER"}`, http.StatusAccepted)
	token := f.inviteToken("kate", o)
	code := f.answerBehind(o, "kate", http.MethodPost, "/organization-invites/accept/"+token, func(ctx context.Context) error {
		_, err := f.db.C("organizationInvite").DeleteMany(ctx, pgdoc.M{"token": token})
		return err
	})
	if code != http.StatusNotFound {
		t.Errorf("accept of a revoked invitation: %d, want 404", code)
	}
	if role := f.role(o, "kate"); role != "" {
		t.Errorf("joined as %q on a revoked invitation", role)
	}
}

// The same for a project invitation: a revoke that is answered while the accept is checked wins, and nobody joins the
// project or its organization.
func TestProjectInviteRevokedWhileAcceptingAdmitsNobody(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	p := f.newProject(o, map[string]string{"owner": project.RoleOwner})
	f.person("kate")
	token := f.sendInvite("owner", "/project-invites/invite", `{"email":"kate@example.invalid","projectId":"`+p+`"}`)
	id := f.projectInviteID(token)
	f.invites.SetSSORule(func(context.Context, string, string) (bool, error) { // asked after the accept has read the invitation
		f.want("owner", http.MethodDelete, "/project-invites/project/"+p+"/"+id, "", http.StatusOK)
		return false, nil
	})
	f.want("kate", http.MethodPost, "/project-invites/accept/"+token, "", http.StatusNotFound)
	if role := f.role(o, "kate"); role != "" {
		t.Errorf("joined the organization as %q on a revoked invitation", role)
	}
	if got, err := f.projects.FindByID(t.Context(), p); err != nil || got.IsMember("kate") {
		t.Errorf("joined the project on a revoked invitation (%v)", err)
	}
}

// A join that cannot be written leaves the project invitation pending.
func TestProjectInviteStaysWhenTheJoinFails(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	p := f.newProject(o, map[string]string{"owner": project.RoleOwner})
	f.person("kate")
	token := f.sendInvite("owner", "/project-invites/invite", `{"email":"kate@example.invalid","projectId":"`+p+`"}`)
	if _, err := f.db.C("project").SetByID(t.Context(), p, pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	f.want("kate", http.MethodPost, "/project-invites/accept/"+token, "", http.StatusBadRequest)
	if role := f.role(o, "kate"); role != "" {
		t.Errorf("joined the organization alone as %q", role)
	}
	f.projectInviteID(token)
}

// A revoke that waited while the invitation was used up ended nothing and says so.
func TestProjectInviteUsedUpMeanwhileIsNotRevoked(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	p := f.newProject(o, map[string]string{"owner": project.RoleOwner})
	f.person("kate")
	id := f.projectInviteID(f.sendInvite("owner", "/project-invites/invite", `{"email":"kate@example.invalid","projectId":"`+p+`"}`))
	code := make(chan int, 1)
	if err := f.db.WithTx(t.Context(), func(ctx context.Context) error {
		if _, err := f.db.C("projectInvite").DeleteByID(ctx, id); err != nil { // as an accept that is not committed yet
			return err
		}
		go func() {
			c, _ := f.do("owner", http.MethodDelete, "/project-invites/project/"+p+"/"+id, "")
			code <- c
		}()
		return f.waitForLock(ctx)
	}); err != nil {
		t.Fatal(err)
	}
	if got := <-code; got != http.StatusNotFound {
		t.Errorf("revoke of a used invitation: %d, want 404", got)
	}
	orgEvents(t, f.db, o, audit.ActionDelete, audit.ResourceProjectInvite, 0)
}

// Declining a project invitation that was replaced while the decline waited keeps the new one, and nothing is logged.
func TestDecliningAnOldProjectInvitationKeepsItsReplacement(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	p := f.newProject(o, map[string]string{"owner": project.RoleOwner})
	f.person("kate")
	token := f.sendInvite("owner", "/project-invites/invite", `{"email":"kate@example.invalid","projectId":"`+p+`"}`)
	id, invites := f.projectInviteID(token), f.db.C("projectInvite")
	const decisions = "project-invite-decisions-v1"
	code, replaced := make(chan int, 1), make(chan error, 1)
	// The decline takes the lock twice: to look the invitation up, and to decide. The replacement queues between the two.
	if err := f.db.WithTx(t.Context(), func(ctx context.Context) error {
		if err := f.db.LockXact(ctx, decisions); err != nil {
			return err
		}
		go func() {
			c, _ := f.do("kate", http.MethodPost, "/project-invites/decline/"+token, "")
			code <- c
		}()
		lockWaits(t, f.db, "the lookup of the decline", 1)
		go func() {
			replaced <- f.db.WithTx(t.Context(), func(ctx context.Context) error {
				if err := f.db.LockXact(ctx, decisions); err != nil {
					return err
				}
				if err := f.waitForLock(ctx); err != nil { // the decline has read the old one
					return err
				}
				if _, err := invites.DeleteByID(ctx, id); err != nil {
					return err
				}
				_, err := invites.InsertOne(ctx, pgdoc.M{"email": "kate@example.invalid", "projectId": p, "token": "new",
					"invitedBy": "owner", "expiresAt": time.Now().UTC().Add(time.Hour), "deliveryMode": "legacy"})
				return err
			})
		}()
		lockWaits(t, f.db, "the replacement", 2)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-replaced; err != nil {
		t.Fatal(err)
	}
	if got := <-code; got != http.StatusAccepted {
		t.Errorf("decline of a replaced invitation: %d, want 202", got)
	}
	f.projectInviteID("new")
	f.want("kate", http.MethodPost, "/project-invites/decline/new", "", http.StatusAccepted)
	orgEvents(t, f.db, o, audit.ActionDelete, audit.ResourceProjectInvite, 1) // the second decline alone
}

func (f *authzFixture) projectInviteID(token string) string {
	f.t.Helper()
	var inv struct {
		ID string `json:"id"`
	}
	if found, err := f.db.C("projectInvite").FindOne(f.t.Context(), pgdoc.M{"token": token}, &inv); err != nil || !found || inv.ID == "" {
		f.t.Fatalf("no pending project invitation: %v", err)
	}
	return inv.ID
}

// Declining an invitation ends that one only: one that replaced it while the decline waited stays, and nothing is logged.
func TestDecliningAnOldInvitationKeepsItsReplacement(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	f.person("kate")
	f.want("owner", http.MethodPost, "/organizations/"+o+"/member", `{"email":"kate@example.invalid","role":"MEMBER"}`, http.StatusAccepted)
	invites, token := f.db.C("organizationInvite"), f.inviteToken("kate", o)
	code := f.answerBehind(o, "kate", http.MethodPost, "/organization-invites/decline/"+token, func(ctx context.Context) error {
		if _, err := invites.DeleteMany(ctx, pgdoc.M{"token": token}); err != nil {
			return err
		}
		_, err := invites.InsertOne(ctx, &org.Invite{OrganizationID: o, Email: "kate@example.invalid", Role: rbac.RoleMember,
			Token: "new", InvitedBy: "owner", ExpiresAt: time.Now().Add(time.Hour)})
		return err
	})
	if code != http.StatusAccepted {
		t.Errorf("decline of a replaced invitation: %d, want 202", code)
	}
	if got := f.inviteToken("kate", o); got != "new" {
		t.Errorf("pending after the decline: %q", got)
	}
	f.want("kate", http.MethodPost, "/organization-invites/decline/new", "", http.StatusAccepted)
	if got := f.orgInvites("owner", o); len(got) != 0 {
		t.Errorf("pending after declining the new one: %+v", got)
	}
	orgEvents(t, f.db, o, audit.ActionRevokeInvite, audit.ResourceOrganization, 1) // the second decline alone
}

type countedMail struct{ n int }

func (m *countedMail) SendTemplate(context.Context, string, []string, map[string]any) error {
	m.n++
	return nil
}

// Each kind of invitation has a limit per sender and per address of that sender; past it nothing is stored and no mail goes out.
func TestInvitationsAreLimited(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin})
	p, err := f.projSvc.CreateProject(t.Context(), "owner", "prod", o, nil)
	if err != nil {
		t.Fatal(err)
	}
	users, as := user.NewRepo(f.db), audit.NewService(audit.NewRepo(f.db), slog.Default())
	for name, tc := range map[string]struct {
		path, body, table string
		routes            func(mail *countedMail, r chi.Router)
	}{
		"organization": {"/organizations/" + o + "/member", `{"email":%q,"role":"MEMBER"}`, "organizationInvite", func(mail *countedMail, r chi.Router) {
			h := org.NewHandler(f.orgSvc, f.orgPolicy, f.orgs, users, as)
			h.SetInviteMail(mail, "https://console.example.invalid")
			h.Routes(r)
		}},
		"project": {"/project-invites/invite", `{"email":%q,"projectId":"` + p.ID + `"}`, "projectInvite", func(mail *countedMail, r chi.Router) {
			projectinvite.NewHandler(projectinvite.NewRepo(f.db), users, f.projSvc, f.orgs, as, mail, "https://console.example.invalid").Routes(r)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			mail := &countedMail{}
			r := chi.NewRouter()
			tc.routes(mail, r)
			invite := func(sub, email string, want int) {
				t.Helper()
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(fmt.Sprintf(tc.body, email)))
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub})))
				if w.Code != want {
					t.Fatalf("%s invites %s: %d %s, want %d", sub, email, w.Code, w.Body, want)
				}
			}
			long := strings.Repeat("a", user.MaxAddress-len("@example.invalid")) + "@example.invalid"
			for range org.InvitesPerMinute + 1 {
				invite("owner", "a"+long, http.StatusBadRequest) // too long for an address: uses up none of the limit below
			}
			if n, err := f.db.C(tc.table).Count(t.Context(), pgdoc.M{"email": "a" + long}); err != nil || n != 0 || mail.n != 0 {
				t.Fatalf("an address that is too long: %d invitations, %d mails (%v)", n, mail.n, err)
			}
			for range org.InvitesPerAddress {
				invite("owner", "one@example.invalid", http.StatusAccepted)
			}
			last, err := f.db.C(tc.table).Distinct(t.Context(), "token", pgdoc.M{"email": "one@example.invalid"})
			if err != nil {
				t.Fatal(err)
			}
			invite("owner", " One@example.invalid", http.StatusTooManyRequests)
			if now, err := f.db.C(tc.table).Distinct(t.Context(), "token", pgdoc.M{"email": "one@example.invalid"}); err != nil || fmt.Sprint(now) != fmt.Sprint(last) {
				t.Fatalf("a refused invitation changed what is stored: %v, before %v (%v)", now, last, err)
			}
			sent := org.InvitesPerAddress
			for i := org.InvitesPerAddress + 1; i < org.InvitesPerMinute; i++ {
				invite("owner", fmt.Sprintf("p%d@example.invalid", i), http.StatusAccepted)
				sent++
			}
			invite("owner", "late@example.invalid", http.StatusTooManyRequests)
			if mail.n != sent {
				t.Errorf("%d mails, want %d", mail.n, sent)
			}
			invite("admin", "one@example.invalid", http.StatusAccepted) // somebody else's limit
			invite("admin", long, http.StatusAccepted)
		})
	}
}

// Members hold a custom role by its name. One that was deleted leaves its name on them, and a new role of that name would
// be theirs unasked: the name is free again once nobody carries it, on the organization's route and on the operator's.
func TestDeletedRoleNameIsNotTakenOver(t *testing.T) {
	f := newAuthzFixture(t)
	for name, tc := range map[string]struct {
		roles string
		call  func(method, path, body string) (int, string)
	}{
		"organization": {"/organizations/%s/roles", func(method, path, body string) (int, string) { return f.do("owner", method, path, body) }},
		"operator":     {"/admin/organizations/%s/roles", f.operatorCall},
	} {
		t.Run(name, func(t *testing.T) {
			o := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
			roles, member := fmt.Sprintf(tc.roles, o), "/organizations/"+o+"/member"
			create := func(permission string, want int, says string) (id string) {
				t.Helper()
				code, body := tc.call(http.MethodPost, roles, `{"name":"ops","permissions":["`+permission+`"]}`)
				if code != want || !strings.Contains(body, says) {
					t.Fatalf("create: %d %s, want %d %q", code, body, want, says)
				}
				var out struct {
					Data struct {
						ID string `json:"id"`
					} `json:"data"`
				}
				if err := json.Unmarshal([]byte(body), &out); err != nil {
					t.Fatal(err)
				}
				return out.Data.ID
			}
			allowed := func() bool {
				t.Helper()
				ok, err := f.orgPolicy.HasPermission(t.Context(), "mia-"+name, o, rbac.OrganizationUpdate)
				if err != nil {
					t.Fatal(err)
				}
				return ok
			}
			id := create(rbac.OrganizationRead, http.StatusOK, "OPS")
			f.person("mia-" + name)
			if _, err := f.orgs.AddMember(t.Context(), o, "mia-"+name, "OPS"); err != nil {
				t.Fatal(err)
			}
			f.want("owner", http.MethodPost, member, `{"email":"new@example.invalid","role":"OPS"}`, http.StatusAccepted)
			if code, body := tc.call(http.MethodDelete, roles+"/"+id, ""); code != http.StatusOK {
				t.Fatalf("delete: %d %s", code, body)
			}
			create(rbac.OrganizationUpdate, http.StatusBadRequest, "Members of this organization still have")
			if allowed() {
				t.Fatal("the holder of the deleted role has the permissions of the new one")
			}
			f.want("owner", http.MethodPut, member+"/mia-"+name+"/role", `{"role":"MEMBER"}`, http.StatusOK)
			create(rbac.OrganizationUpdate, http.StatusBadRequest, "Pending invitations of this organization still have")
			f.want("owner", http.MethodDelete, "/organizations/"+o+"/invites/"+f.orgInvites("owner", o)["new@example.invalid"].ID, "", http.StatusOK)
			create(rbac.OrganizationUpdate, http.StatusOK, "OPS")
			if allowed() {
				t.Fatal("a MEMBER has the permissions of the new role")
			}
		})
	}
}
