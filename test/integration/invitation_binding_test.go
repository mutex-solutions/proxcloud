//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// provenAs makes an account whose address the identity provider has verified.
func (f *authzFixture) provenAs(sub, email string) {
	f.t.Helper()
	now := time.Now().UTC()
	mustInsert(f.t, f.db, "users", user.User{Sub: sub, Email: email, EmailConfirmedAt: &now})
}

// sendInvite posts an invitation as sub and answers its token, read from the link in the answer.
func (f *authzFixture) sendInvite(sub, path, body string) string {
	f.t.Helper()
	code, out := f.do(sub, http.MethodPost, path, body)
	var env struct {
		Data struct {
			InviteURL string `json:"inviteUrl"`
		} `json:"data"`
	}
	if code != http.StatusAccepted || json.Unmarshal([]byte(out), &env) != nil {
		f.t.Fatalf("invite %s %s as %s: %d %s", path, body, sub, code, out)
	}
	_, token, ok := strings.Cut(env.Data.InviteURL, "invite-token=")
	if !ok {
		f.t.Fatalf("no token in %s", out)
	}
	return token
}

// joinedOf reads sub's row of the organization's member list as an owner sees it.
func (f *authzFixture) joinedOf(owner, orgID, sub string) *org.Joined {
	f.t.Helper()
	code, out := f.do(owner, http.MethodGet, "/organizations/"+orgID+"/members", "")
	var env struct {
		Data []org.MemberDto `json:"data"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(out), &env) != nil {
		f.t.Fatalf("members: %d %s", code, out)
	}
	for _, m := range env.Data {
		if m.Sub == sub {
			return m.Joined
		}
	}
	f.t.Fatalf("%s is not in the member list: %s", sub, out)
	return nil
}

// P1 of v0.15.0: an invitation binds to the proven address that accepts it, both kinds alike.
func TestInvitationBindsToTheProvenAddress(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := context.Background()
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "alice": rbac.RoleMember})
	p, err := f.projects.Insert(ctx, &project.Project{Name: "p", Status: project.StatusEnabled, OrganizationID: o,
		Memberships: []project.Membership{{Sub: "alice", Role: project.RoleOwner}}})
	if err != nil {
		t.Fatal(err)
	}
	orgInvite := func(email string) string {
		return f.sendInvite("owner", "/organizations/"+o+"/member", `{"email":"`+email+`","role":"MEMBER"}`)
	}
	projectInvite := func(sender, email string) string {
		return f.sendInvite(sender, "/project-invites/invite", `{"email":"`+email+`","projectId":"`+p.ID+`"}`)
	}
	inProject := func(sub string) bool { return f.project(p.ID).IsMember(sub) }

	t.Run("a member does not need to confirm an address to avoid a second invitation", func(t *testing.T) {
		if _, err := f.db.C("users").SetFields(ctx, map[string]any{"sub": "alice"}, map[string]any{"email": "Alice@Example.invalid"}, []string{"emailConfirmedAt"}); err != nil {
			t.Fatal(err)
		}
		if code, _ := f.do("owner", http.MethodPost, "/project-invites/invite", `{"email":"alice@example.invalid","projectId":"`+p.ID+`"}`); code != http.StatusBadRequest {
			t.Fatalf("invitation to a member: %d, want 400", code)
		}
		// An unproven address cannot keep the real owner from being invited.
		f.provenAs("alice-owner", "ALICE@example.Invalid")
		projectInvite("owner", "alice@example.invalid")
	})

	t.Run("a proven account accepts both kinds, and the member list says how it signed in", func(t *testing.T) {
		// D2: an address Google vouched for once counts as proven; the inviter sees who accepted and how.
		f.person("kate", "liam")
		token := orgInvite("kate@example.invalid")
		if code, out := f.doRC(&httpx.RequestContext{Sub: "kate", IdP: "google"}, http.MethodPost, "/organization-invites/accept/"+token, ""); code != http.StatusAccepted {
			t.Fatalf("accept: %d %s", code, out)
		}
		if j := f.joinedOf("owner", o, "kate"); j == nil || j.Invitation != "organization" || j.Method != "google" || j.InvitedBy != "owner" {
			t.Fatalf("kate joined %+v", j)
		}
		token = projectInvite("alice", "liam@example.invalid")
		f.want("liam", http.MethodPost, "/project-invites/accept/"+token, "", http.StatusAccepted)
		if !inProject("liam") || f.role(o, "liam") != rbac.RoleMember {
			t.Fatalf("liam: project %v, organization %q", inProject("liam"), f.role(o, "liam"))
		}
		if j := f.joinedOf("owner", o, "liam"); j == nil || j.Invitation != "project" || j.Method != "local" || j.InvitedBy != "alice" {
			t.Fatalf("liam joined %+v", j)
		}
	})

	t.Run("an operator-console invitation records no sender", func(t *testing.T) {
		// The console passes the invitee as the user (admin user-create, project manager).
		f.person("rita")
		rita := &user.User{Sub: "rita", Email: "rita@example.invalid"}
		if err := f.invites.InviteToProject(ctx, rita, rita.Email, p.ID); err != nil {
			t.Fatal(err)
		}
		code, out := f.do("rita", http.MethodGet, "/project-invites/mine", "")
		var env struct {
			Data []struct {
				Token string `json:"token"`
			} `json:"data"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(out), &env) != nil || len(env.Data) != 1 {
			t.Fatalf("mine: %d %s", code, out)
		}
		f.want("rita", http.MethodPost, "/project-invites/accept/"+env.Data[0].Token, "", http.StatusAccepted)
		if j := f.joinedOf("owner", o, "rita"); j == nil || j.Invitation != "project" || j.InvitedBy != "" {
			t.Fatalf("rita joined %+v", j)
		}
	})

	t.Run("an unproven account and the token of a claimed-only address are refused", func(t *testing.T) {
		mustInsert(t, f.db, "users", user.User{Sub: "claimer", Email: "nora@example.invalid"})
		mustInsert(t, f.db, "users", user.User{Sub: "near", Email: "nora+work@example.invalid"}) // another address, the same mask
		orgToken, projToken := orgInvite("nora@example.invalid"), projectInvite("alice", "nora@example.invalid")
		for _, path := range []string{"/organization-invites/", "/organization-invites/accept/", "/project-invites/", "/project-invites/accept/"} {
			method := http.MethodGet
			if strings.HasSuffix(path, "accept/") {
				method = http.MethodPost
			}
			token := orgToken
			if strings.HasPrefix(path, "/project") {
				token = projToken
			}
			if code, out := f.do("claimer", method, path+token, ""); code != http.StatusForbidden || strings.Contains(out, "other_address") {
				t.Fatalf("%s as an unproven account: %d %s", path, code, out)
			}
			if code, out := f.do("near", method, path+token, ""); code != http.StatusForbidden || !strings.Contains(out, `"reason":"other_address"`) ||
				!strings.Contains(out, "n***@example.invalid") || strings.Contains(out, "nora@") {
				t.Fatalf("%s as an unproven account with another address: %d %s", path, code, out)
			}
		}
		if code, out := f.do("claimer", http.MethodGet, "/project-invites/mine", ""); code != http.StatusOK || strings.Contains(out, projToken) {
			t.Fatalf("an unproven account lists the invitation: %d %s", code, out)
		}
		// Another proven account holding the link: refused, the address masked.
		f.person("other")
		code, out := f.do("other", http.MethodPost, "/project-invites/accept/"+projToken, "")
		if code != http.StatusForbidden || !strings.Contains(out, "n***@example.invalid") || strings.Contains(out, "nora@") {
			t.Fatalf("another account: %d %s", code, out)
		}
		if f.role(o, "claimer") != "" || f.role(o, "other") != "" || inProject("claimer") || inProject("other") {
			t.Fatal("someone joined on another's invitation")
		}
	})

	t.Run("the token of the request decides, also when the browser did not tell of it first", func(t *testing.T) {
		now := time.Now()
		for _, kind := range []string{"organization", "project"} {
			sub := "ines-" + kind
			email := sub + "@example.invalid"
			f.person(sub)
			path := "/" + kind + "-invites/"
			var token string
			if kind == "project" {
				token = projectInvite("alice", email)
			} else {
				token = orgInvite(email)
			}
			rc := func(verified bool, issued time.Time) *httpx.RequestContext {
				return &httpx.RequestContext{Sub: sub, Email: email, EmailVerified: verified, SignInIssuedAt: issued, GivenName: "Token"}
			}
			if code, out := f.doRC(rc(false, now.Add(time.Minute)), http.MethodPost, path+"accept/"+token, ""); code != http.StatusForbidden {
				t.Fatalf("%s with a newer unverified token: %d %s", kind, code, out)
			}
			// The older one that vouched for the address does not bring the proof back.
			if code, out := f.doRC(rc(true, now.Add(-time.Minute)), http.MethodPost, path+"accept/"+token, ""); code != http.StatusForbidden {
				t.Fatalf("%s with the older token: %d %s", kind, code, out)
			}
			if code, out := f.doRC(rc(true, now.Add(time.Minute)), http.MethodGet, path+"mine", ""); code != http.StatusOK || strings.Contains(out, token) {
				t.Fatalf("%s: an unproven account lists the invitation: %d %s", kind, code, out)
			}
			// A key has no claims of its own.
			if code, out := f.doRC(&httpx.RequestContext{Sub: sub, Email: email, EmailVerified: true, PAT: true}, http.MethodPost, path+"accept/"+token, ""); code != http.StatusForbidden {
				t.Fatalf("%s with a key: %d %s", kind, code, out)
			}
			if f.role(o, sub) != "" || inProject(sub) {
				t.Fatalf("%s joined without a proven address", sub)
			}
			if code, out := f.doRC(rc(true, now.Add(2*time.Minute)), http.MethodPost, path+"accept/"+token, ""); code != http.StatusAccepted {
				t.Fatalf("%s with the newest token: %d %s", kind, code, out)
			}
			if ok, err := f.db.C("users").Exists(ctx, map[string]any{"sub": sub, "firstName": "Token"}); err != nil || ok {
				t.Fatalf("an invitation changed the name: %v", err)
			}
		}
	})

	t.Run("ASCII case matches; non-ASCII case and look-alikes do not", func(t *testing.T) {
		f.person("mixed")
		f.want("mixed", http.MethodPost, "/project-invites/accept/"+projectInvite("alice", "Mixed@Example.INVALID "), "", http.StatusAccepted)
		if !inProject("mixed") {
			t.Fatal("an invitation in another ASCII case did not reach its address")
		}
		for sub, pair := range map[string][2]string{
			"kelvin":   {"\u212aate2@example.invalid", "kate2@example.invalid"},      // the Kelvin sign folds to "k" in Unicode
			"cyrillic": {"k\u0430te3@example.invalid", "kate3@example.invalid"},      // a Cyrillic a
			"accent":   {"\u00c9mile@example.invalid", "\u00e9mile@example.invalid"}, // case of a non-ASCII letter
			"nbsp":     {"hal@example.invalid\u00a0", "hal@example.invalid"},         // a non-ASCII space is a byte of the address
		} {
			f.provenAs(sub, pair[0])
			token := orgInvite(pair[1])
			if code, out := f.do(sub, http.MethodGet, "/organization-invites/mine", ""); code != http.StatusOK || strings.Contains(out, token) {
				t.Fatalf("%s lists the invitation of %s: %d %s", pair[0], pair[1], code, out)
			}
			f.want(sub, http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusForbidden)
			f.want(sub, http.MethodPost, "/project-invites/accept/"+projectInvite("alice", pair[1]), "", http.StatusForbidden)
			if f.role(o, sub) != "" || inProject(sub) {
				t.Fatalf("%s joined on the invitation of %s", pair[0], pair[1])
			}
		}
	})

	t.Run("a sender who lost the right: refused, and nothing is half-joined", func(t *testing.T) {
		f.person("omar", "pia")
		token := projectInvite("alice", "omar@example.invalid")
		pr := f.project(p.ID)
		pr.Memberships = append(membershipsBut(pr, "alice"), project.Membership{Sub: "alice", Role: project.RoleMember})
		if err := f.projects.Save(ctx, pr); err != nil {
			t.Fatal(err)
		}
		f.want("omar", http.MethodPost, "/project-invites/accept/"+token, "", http.StatusForbidden)
		if f.role(o, "omar") != "" || inProject("omar") {
			t.Fatal("joined on the invitation of someone who can no longer send it")
		}
		// The project refuses the join (suspended): the organization membership goes with it.
		token = projectInvite("owner", "pia@example.invalid")
		pr = f.project(p.ID)
		pr.Status = project.StatusDisabled
		if ok, err := f.projects.SaveIfStatus(ctx, pr, project.StatusEnabled); err != nil || !ok {
			t.Fatal(ok, err)
		}
		f.want("pia", http.MethodPost, "/project-invites/accept/"+token, "", http.StatusBadRequest)
		if f.role(o, "pia") != "" || inProject("pia") {
			t.Fatalf("half-joined: organization %q, project %v", f.role(o, "pia"), inProject("pia"))
		}
		pr = f.project(p.ID)
		pr.Status = project.StatusEnabled
		if ok, err := f.projects.SaveIfStatus(ctx, pr, project.StatusDisabled); err != nil || !ok {
			t.Fatal(ok, err)
		}
	})

	t.Run("TD3: under require-SSO an outside address takes organization:manage_members", func(t *testing.T) {
		required := false
		f.invites.SetSSORule(func(_ context.Context, orgID, email string) (bool, error) {
			return required && orgID == o && !strings.HasSuffix(email, "@example.invalid"), nil
		})
		defer f.invites.SetSSORule(nil)
		pr := f.project(p.ID)
		pr.Memberships = append(membershipsBut(pr, "alice"), project.Membership{Sub: "alice", Role: project.RoleOwner})
		if err := f.projects.Save(ctx, pr); err != nil {
			t.Fatal(err)
		}
		f.provenAs("ext", "ext@gmail.example")
		before := projectInvite("alice", "ext@gmail.example") // sent before the organization required SSO
		required = true
		send := func(sender, email string) int {
			code, _ := f.do(sender, http.MethodPost, "/project-invites/invite", `{"email":"`+email+`","projectId":"`+p.ID+`"}`)
			return code
		}
		if code := send("alice", "x@gmail.example"); code != http.StatusForbidden {
			t.Fatalf("a project owner invites an outside address: %d", code)
		}
		if _, body := f.do("alice", http.MethodPost, "/project-invites/invite", `{"email":"x@gmail.example","projectId":"`+p.ID+`"}`); !strings.Contains(body, "requires single sign-on") || !strings.Contains(body, `"permission":"organization:manage_members"`) {
			t.Fatalf("the refusal does not say why and which permission is missing: %s", body)
		}
		if code := send("alice", "q@example.invalid"); code != http.StatusAccepted {
			t.Fatalf("a project owner invites an address of the organization: %d", code)
		}
		if code := send("owner", "x@gmail.example"); code != http.StatusAccepted {
			t.Fatalf("an organization owner invites an outside address: %d", code)
		}
		// Checked again at accept: alice's earlier invitation no longer admits.
		f.want("ext", http.MethodPost, "/project-invites/accept/"+before, "", http.StatusForbidden)
		if f.role(o, "ext") != "" || inProject("ext") {
			t.Fatal("an outside address joined on a project owner's invitation under require-SSO")
		}
	})

	t.Run("token lookups are rate limited per account", func(t *testing.T) {
		f.person("busy")
		for i := 0; i < org.InviteLookupsPerMinute; i++ {
			f.want("busy", http.MethodGet, "/organization-invites/no-such-token", "", http.StatusOK)
		}
		f.want("busy", http.MethodGet, "/organization-invites/no-such-token", "", http.StatusTooManyRequests)
		for i := 0; i < org.InviteLookupsPerMinute; i++ {
			f.want("busy", http.MethodPost, "/project-invites/decline/no-such-token", "", http.StatusAccepted)
		}
		f.want("busy", http.MethodPost, "/project-invites/decline/no-such-token", "", http.StatusTooManyRequests)
	})
}

func TestGuestFirstRequests(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	users := user.NewRepo(f.db)
	account.NewHandler(users, nil, nil).Routes(f.router)
	// A two-step insert followed by an update would violate this check on the first write.
	if _, err := f.db.Pool.Exec(ctx, `ALTER TABLE users ADD CHECK (
		doc->>'sub' NOT IN ('guest', 'init') OR (doc ? 'guest' AND doc ? 'ssoAlias' AND NOT doc ? 'emailConfirmedAt'))`); err != nil {
		t.Fatal(err)
	}
	guest := httpx.Guest{OrganizationID: "org", TenantID: "tenant", ObjectID: "object", HomeTenantID: "home", Email: "guest@example.invalid"}
	rc := httpx.RequestContext{Sub: "guest", Email: guest.Email, EmailVerified: true, IdP: "org-acme", Guest: &guest, SignInIssuedAt: time.Now().UTC()}
	start := make(chan struct{})
	codes := make(chan int, 2)
	for range 2 {
		go func(rc httpx.RequestContext) {
			<-start
			code, _ := f.doRC(&rc, http.MethodGet, "/account/details", "")
			codes <- code
		}(rc)
	}
	close(start)
	for range 2 {
		if code := <-codes; code != http.StatusOK {
			t.Errorf("first request: %d", code)
		}
	}
	if n, err := f.db.C("users").Count(ctx, pgdoc.M{"sub": rc.Sub}); err != nil || n != 1 {
		t.Fatalf("first requests made %d rows: %v", n, err)
	}
	// POST /user with init takes its claims directly rather than going through Require.
	init := func(rc httpx.RequestContext) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/user", strings.NewReader("init=1&guest=foreign"))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Guest", "foreign")
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &rc)))
		if w.Code != http.StatusOK {
			t.Fatalf("init: %d", w.Code)
		}
	}
	rc.Sub = "init"
	init(rc)
	for _, sub := range []string{"init", "guest"} {
		u, err := users.FindBySub(ctx, sub)
		if err != nil || u == nil || u.Guest == nil || *u.Guest != guest || u.SSOAlias != rc.IdP || u.EmailConfirmedAt != nil {
			t.Fatalf("%s: missing guest binding or confirmed address: %+v, %v", sub, u, err)
		}
	}
	init(httpx.RequestContext{Sub: "ordinary"})
	rc.Sub = "ordinary"
	init(rc)
	if u, err := users.FindBySub(ctx, rc.Sub); err != nil || u == nil || u.Guest != nil || u.EmailVerified() {
		t.Fatalf("existing account acquired a guest binding or confirmation: %+v, %v", u, err)
	}
}

func TestGuestInvitations(t *testing.T) {
	f := newAuthzFixture(t)
	ctx := t.Context()
	users := user.NewRepo(f.db)
	account.NewHandler(users, nil, nil).Routes(f.router)
	own := f.org("acme", map[string]string{"owner": rbac.RoleOwner})
	other := f.org("other", map[string]string{"owner": rbac.RoleOwner})
	p, q := f.newProject(own, nil), f.newProject(other, nil)
	g := &httpx.Guest{OrganizationID: own, TenantID: "tenant", ObjectID: "object", HomeTenantID: "home", Email: "guest@example.invalid"}
	rc := &httpx.RequestContext{Sub: "guest", Email: g.Email, EmailVerified: true, IdP: "org-acme", Guest: g}
	inviteOrg := func(orgID string) string {
		return f.sendInvite("owner", "/organizations/"+orgID+"/member", `{"email":"Guest@Example.invalid","role":"MEMBER","projectIds":[]}`)
	}
	inviteProject := func(projectID string) string {
		return f.sendInvite("owner", "/project-invites/invite", `{"email":"Guest@Example.invalid","projectId":"`+projectID+`"}`)
	}
	orgToken, projectToken := inviteOrg(own), inviteProject(p)
	if found, err := f.orgs.HasPendingInvite(ctx, own, " Guest@Example.invalid "); err != nil || !found {
		t.Fatalf("pending invitation: %t, %v", found, err)
	}
	mustInsert(t, f.db, "organizationInvite", org.Invite{OrganizationID: other, Email: g.Email, Token: "expired", ExpiresAt: time.Now().Add(-time.Hour)})
	if found, err := f.orgs.HasPendingInvite(ctx, other, g.Email); err != nil || found {
		t.Fatalf("expired or another organization's invitation counted: %t, %v", found, err)
	}
	if inv, err := f.orgs.PendingInvite(ctx, "expired"); err != nil || inv != nil {
		t.Fatalf("expired token matched: %v", err)
	}
	otherOrgToken, otherProjectToken := inviteOrg(other), inviteProject(q)
	mustInsert(t, f.db, "projectInvite", pgdoc.M{"projectId": "gone", "email": g.Email, "token": "missing-project", "expiresAt": time.Now().Add(time.Hour)})
	if code, _ := f.doRC(rc, http.MethodGet, "/organizations", ""); code != http.StatusOK {
		t.Fatalf("first request: %d", code)
	}
	unverified := func() {
		t.Helper()
		if u, err := users.FindVerifiedByEmail(ctx, g.Email); err != nil || u != nil {
			t.Fatalf("verified lookup for a guest: %+v, %v", u, err)
		}
	}
	unverified()
	if n, err := f.db.C("users").SetFields(ctx, pgdoc.M{"sub": rc.Sub}, pgdoc.M{"emailConfirmedAt": time.Now().UTC()}, nil); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	unverified()
	code, body := f.do(rc.Sub, http.MethodGet, "/account/details", "")
	var details account.AccountDetailsDTO
	if code != http.StatusOK || json.Unmarshal([]byte(body), &details) != nil || details.GuestSignInPath != "/sso/org-acme" || details.EmailConfirmedAt != nil {
		t.Fatalf("guest account details: %d %s", code, body)
	}

	// The profile address changes. Only the original invitation address still counts.
	rc.Email = "changed@example.invalid"
	for _, tc := range []struct{ base, allowed, denied string }{
		{"/organization-invites/", orgToken, otherOrgToken},
		{"/project-invites/", projectToken, otherProjectToken},
	} {
		code, out := f.doRC(rc, http.MethodGet, tc.base+"mine", "")
		var list struct{ Data []struct{ Token string } }
		if code != http.StatusOK || json.Unmarshal([]byte(out), &list) != nil || len(list.Data) != 1 || list.Data[0].Token != tc.allowed {
			t.Fatalf("%smine: want only the guest's invitation, got status %d, count %d", tc.base, code, len(list.Data))
		}
		for action, method := range map[string]string{"": http.MethodGet, "accept/": http.MethodPost, "decline/": http.MethodPost} {
			code, out := f.doRC(rc, method, tc.base+action+tc.denied, "")
			if code != http.StatusForbidden || !strings.Contains(out, "invite another address") {
				t.Fatalf("%s%s: foreign invitation: %d", tc.base, action, code)
			}
		}
		if code, _ := f.doRC(rc, http.MethodPost, tc.base+"accept/"+tc.allowed, ""); code != http.StatusAccepted {
			t.Fatalf("%saccept: %d", tc.base, code)
		}
	}
	if code, out := f.do(rc.Sub, http.MethodGet, "/project-invites/missing-project", ""); code != http.StatusNotFound || strings.Contains(out, "gone") {
		t.Fatalf("missing project: %d %s", code, out)
	}
	if f.role(own, rc.Sub) != rbac.RoleMember || !f.project(p).IsMember(rc.Sub) || f.role(other, rc.Sub) != "" || f.project(q).IsMember(rc.Sub) {
		t.Fatal("guest did not join exactly the invited organization and project")
	}
	if pending, err := f.orgs.PendingInvite(ctx, orgToken); err != nil || pending != nil {
		t.Fatalf("accepted invitation still pending: %v", err)
	}
	if found, err := f.orgs.HasPendingInvite(ctx, own, g.Email); err != nil || found {
		t.Fatalf("accepted invitation counted: %t, %v", found, err)
	}
	wantMeta(t, orgEvents(t, f.db, own, audit.ActionAcceptInvite, audit.ResourceOrganization, 1)[0], map[string]any{
		"member.guestTenantId": g.TenantID, "member.guestObjectId": g.ObjectID, "member.guestHomeTenantId": g.HomeTenantID,
	})

	// An operator can also add the person elsewhere. That organization sees no guest identity.
	if _, err := f.orgs.AddMember(ctx, other, rc.Sub, rbac.RoleMember); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{own, other} {
		code, out := f.do("owner", http.MethodGet, "/organizations/"+id+"/members", "")
		if code != http.StatusOK || !strings.Contains(out, rc.Email) || strings.Contains(out, `"guest":`) != (id == own) ||
			strings.Contains(out, `"guest":{"homeTenantId":"home"}`) != (id == own) {
			t.Fatalf("member list: %d %s", code, out)
		}
	}
	// Move a project while checking the sender, after looking up the token. Membership in
	// the destination organization must not make this invitation valid there.
	moving := f.newProject(own, nil)
	token := inviteProject(moving)
	f.invites.SetSSORule(func(ctx context.Context, _, _ string) (bool, error) {
		_, err := f.projSvc.MoveToOrganization(ctx, f.project(moving), other, "owner", project.StatusEnabled)
		return false, err
	})
	code, _ = f.doRC(rc, http.MethodPost, "/project-invites/accept/"+token, "")
	if moved := f.project(moving); code != http.StatusForbidden || moved.OrganizationID != other || moved.IsMember(rc.Sub) {
		t.Fatalf("accept during project move: status %d, organization %s, joined %t", code, moved.OrganizationID, moved.IsMember(rc.Sub))
	}
	f.want("owner", http.MethodDelete, "/organizations/"+other+"/member/"+rc.Sub, "", http.StatusOK)
	removed := orgEvents(t, f.db, other, audit.ActionRemoveMember, audit.ResourceOrganization, 1)[0]
	for key := range removed.ResourceMetadata {
		if strings.HasPrefix(key, "member.guest") {
			t.Errorf("foreign audit contains %s", key)
		}
	}
	// A guest's address counts in the guest's organization alone: a removal there takes the pending invitation along, and
	// neither joining nor leaving another organization touches the one that it sent to the same address.
	inviteOrg(own)
	f.want("owner", http.MethodDelete, "/organizations/"+own+"/member/"+rc.Sub, "", http.StatusOK)
	for id, want := range map[string]bool{own: false, other: true} {
		if found, err := f.orgs.HasPendingInvite(ctx, id, g.Email); err != nil || found != want {
			t.Errorf("pending invitation of %s after the removals: %t (%v), want %t", id, found, err, want)
		}
	}
}

func membershipsBut(p *project.Project, sub string) []project.Membership {
	var out []project.Membership
	for _, m := range p.Memberships {
		if m.Sub != sub {
			out = append(out, m)
		}
	}
	return out
}
