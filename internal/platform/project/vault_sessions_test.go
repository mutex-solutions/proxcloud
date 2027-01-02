package project

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultSessionAdminOnly(t *testing.T) {
	_, _, _, f := runtimeFixture()
	for _, action := range []string{vaultSessionList, vaultSessionRevoke} {
		f.Patterns = []string{rbac.VaultRead, rbac.VaultWrite}
		if vaultRights(f, action) == nil {
			t.Fatal("non-admin session management")
		}
		f.Patterns = []string{rbac.VaultAdmin}
		if vaultRights(f, action) != nil {
			t.Fatal("admin denied")
		}
	}
	for _, tc := range []struct {
		id, body string
		ok       bool
	}{
		{vaultRandomID(), `{}`, true}, {appDigest("not-a-handle"), `{}`, false}, {vaultRandomID(), `{"accessor":"other"}`, false},
	} {
		r := httptest.NewRequest("POST", "/?serviceId=store&location=pve", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		route := chi.NewRouteContext()
		route.URLParams.Add("sessionId", tc.id)
		q := vaultRequest{project: vaultProjectID, action: vaultSessionRevoke}
		if err := q.parse(r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))); (err == nil) != tc.ok {
			t.Fatal("session selector")
		}
	}
}

func TestVaultSessionHumanProofAndCeiling(t *testing.T) {
	ctx := t.Context()
	_, g, owner, f := runtimeFixture()
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	rc := &httpx.RequestContext{SignInExpiry: time.Now().Add(12 * time.Minute), Sub: "customer", Issuer: "https://id.invalid", Azp: "console", IdP: "provider", Email: "member@example.invalid", EmailVerified: true, SSOScope: true}
	rc.Entra = &httpx.EntraClaims{Tenant: "tenant-id", Object: "object-id", Home: "home-id", Email: rc.Email, EmailOwner: true}
	var stale bool
	h := Handler{vaultGuard: func(_ context.Context, got *httpx.RequestContext) error {
		if stale {
			return vault.ErrUnavailable
		}
		if got.Sub != rc.Sub || got.Email != rc.Email || !got.EmailVerified || got.Issuer != rc.Issuer || got.Azp != rc.Azp || got.IdP != rc.IdP || !got.SSOScope || got.Entra == nil || *got.Entra != *rc.Entra {
			return vault.ErrDenied
		}
		return nil
	}}
	const token = "sample-native-bearer"
	s, err := h.newHumanSession(ctx, rc, f, g.row, "epoch", token, "sample-accessor", time.Now().Add(time.Minute), false)
	if err != nil {
		t.Fatal(err)
	}
	doc, id, err := pgdoc.Marshal(s)
	if err != nil || id != appDigest(token) || strings.Contains(string(doc), token) {
		t.Fatal("incorrect token storage")
	}
	var got vaultSessionRow
	if pgdoc.Unmarshal(doc, id, &got) != nil || h.authorizeHuman(ctx, got, g.row, "epoch", vaultReveal, f) != nil {
		t.Fatal("round trip denied")
	}
	view, err := got.view()
	b, _ := json.Marshal(view)
	if err != nil || view.ID != s.PublicID || view.Principal != rc.Sub {
		t.Fatal("missing session metadata")
	}
	for _, private := range []string{id, token, s.Accessor, rc.Email, rc.IdP, rc.Issuer, rc.Entra.Tenant, rc.Entra.Object, rc.Entra.Home, f.MembershipID, g.row.Namespace.Path} {
		if strings.Contains(string(b), private) {
			t.Fatal("private session metadata exposed")
		}
	}
	if h.authorizeHuman(ctx, got, g.row, "epoch", vaultWrite, f) == nil || h.authorizeHuman(ctx, got, g.row, "epoch", vaultSessionList, f) == nil {
		t.Fatal("ceiling raised")
	}
	got.Human.Write = true
	if h.authorizeHuman(ctx, got, g.row, "epoch", vaultWrite, f) != nil {
		t.Fatal("writer refused")
	}
	reduced := f
	reduced.Patterns = []string{rbac.ProjectCloudResourceAPIAcc, rbac.VaultRead}
	if h.authorizeHuman(ctx, got, g.row, "epoch", vaultWrite, reduced) == nil || h.authorizeHuman(ctx, got, g.row, "epoch", vaultReveal, reduced) != nil {
		t.Fatal("current role ignored")
	}
	for _, mode := range []string{"membership", "removed", "read", "api", "generation", "scope", "epoch", "expired", "blocked", "kind", "broker", "sso"} {
		candidate, facts := got, f
		u := *got.Human
		candidate.Human = &u
		switch mode {
		case "membership":
			facts.MembershipID = "new"
		case "removed":
			facts.OrgMember = false
		case "read":
			facts.Patterns = []string{rbac.ProjectCloudResourceAPIAcc}
		case "api":
			facts.Patterns = []string{rbac.VaultRead}
		case "generation":
			candidate.Scope.Namespace.ID = "other"
		case "scope":
			candidate.Scope.Owner.Cluster = "other"
		case "epoch":
			u.Epoch = "changed"
		case "expired":
			candidate.Expires = time.Now()
		case "blocked":
			candidate.Blocked = true
		case "kind":
			candidate.Kind = vaultAppSession
		case "broker":
			u.IdP = "other"
		case "sso":
			u.SSOScope = false
		}
		if h.authorizeHuman(ctx, candidate, g.row, "epoch", vaultReveal, facts) == nil {
			t.Fatal("accepted", mode)
		}
	}
	stale = true
	if h.authorizeHuman(ctx, got, g.row, "epoch", vaultReveal, f) != vault.ErrUnavailable {
		t.Fatal("stale provider data accepted")
	}
}

// Uses the existing disposable Unix socket PostgreSQL fixture, not an application database.
func TestVaultSessionPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	v, g, owner, f := runtimeFixture()
	v.db = db
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	h := Handler{svc: NewService(NewRepo(db), nil, nil, nil, nil), policy: NewPolicy(org.NewPolicy(org.NewRepo(db))), users: user.NewRepo(db)}
	p := Project{ID: vaultProjectID, OrganizationID: owner.Organization, Status: StatusEnabled}
	if _, err := db.C("project").InsertOne(ctx, p); err != nil {
		t.Fatal(err)
	}
	member := org.Member{ID: f.MembershipID, OrganizationID: owner.Organization, Sub: "customer", Roles: []string{rbac.RoleAdmin}}
	members := db.C("organization_members")
	if _, err := members.InsertOne(ctx, member); err != nil {
		t.Fatal(err)
	}
	// A console guest has no globally verified address. The saved session
	// must still pass the real guard on each use, with the same Entra identity.
	binding := &httpx.Guest{OrganizationID: owner.Organization, Email: "guest@example.invalid", TenantID: uuid.NewString(), ObjectID: uuid.NewString(), HomeTenantID: uuid.NewString()}
	issuer := "https://login.microsoftonline.com/" + binding.TenantID + "/v2.0"
	providers := sso.NewRepo(db)
	provider := &sso.Provider{OrganizationID: owner.Organization, Alias: "org-acme", Protocol: "oidc", Enabled: true,
		Issuer: issuer, DiscoveryURL: issuer + "/.well-known/openid-configuration", GuestAccess: sso.GuestsInvited}
	if err := providers.InsertProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := h.users.FromClaims(ctx, user.Claims{Sub: member.Sub, IdP: provider.Alias, Guest: binding, Email: binding.Email}); err != nil {
		t.Fatal(err)
	}
	rc := &httpx.RequestContext{SignInExpiry: time.Now().Add(12 * time.Minute), Sub: member.Sub, Issuer: "https://id.invalid", Azp: "console", SSOScope: true,
		IdP: provider.Alias, Email: binding.Email, Entra: &httpx.EntraClaims{Tenant: binding.TenantID, Object: binding.ObjectID, Home: binding.HomeTenantID}}
	guard := sso.NewService(providers, nil, nil, nil, nil, h.users, audit.NewService(audit.NewRepo(db), nil), nil, nil, nil, sso.Options{MainIssuer: rc.Issuer})
	h.SetVaultGuard(guard, rc.Azp)
	s, err := h.newHumanSession(ctx, rc, f, g.row, appEpoch(&p), "sample-native-token", "sample-accessor", time.Now().Add(time.Minute), true)
	if err != nil {
		t.Fatal(err)
	}
	check := func() error { return h.checkHumanSession(ctx, s, g.row, appEpoch(&p), vaultReveal) }
	if err := check(); err != nil {
		t.Fatal(err)
	}
	s.Human.Entra = nil
	if check() != vault.ErrDenied {
		t.Fatal("guest session without Entra claims accepted")
	}
	s.Human.Entra = rc.Entra
	member.Roles = []string{rbac.RoleMember}
	if _, err := members.Replace(ctx, member.ID, member); err != nil || check() == nil {
		t.Fatal("role change not enforced")
	}
	if _, err := members.DeleteByID(ctx, member.ID); err != nil || check() == nil {
		t.Fatal("membership removal not enforced")
	}
	member.ID, member.Roles = vaultRandomID(), []string{rbac.RoleAdmin}
	if _, err := members.InsertOne(ctx, member); err != nil || check() == nil {
		t.Fatal("rejoin revived session")
	}
	a := vaultAudit{event: audit.ClientUserEvent("admin", ""), log: func(context.Context, audit.AuditEvent) error { return nil }}
	a.event.OrganizationID = owner.Organization
	if err := v.commitSession(ctx, s, &a); err != nil {
		t.Fatal(err)
	}
	app := vaultSessionRow{Kind: vaultAppSession, Scope: g.row, LoginID: vaultRandomID(), Credential: vaultRandomID(), Item: vaultRandomID(), Accessor: "app-accessor", Expires: s.Expires}
	for i := 1; i <= 100; i++ {
		app.ID, app.PublicID = appDigest(vaultRandomID()), vaultRandomID()
		err := v.commitSession(ctx, app, &a)
		if i < 100 && err != nil || i == 100 && err != vault.ErrRateLimited {
			t.Fatalf("session %d: %v", i+1, err)
		}
	}
	list, err := v.manageSessions(ctx, g.target, vaultRequest{action: vaultSessionList}, &a)
	if err != nil || len(list().(map[string]any)["sessions"].([]vaultSessionView)) != 100 {
		t.Fatal("mixed session list", err)
	}
	// The fixture refuses provisioner login. Cleanup must fail after the local block.
	q := vaultRequest{action: vaultSessionRevoke, sessionID: s.PublicID}
	for range 2 {
		if _, err := v.manageSessions(ctx, g.target, q, &a); err == nil {
			t.Fatal("missing cleanup reported as success")
		}
		var fresh vaultSessionRow
		if ok, err := db.C(vaultSessionTable).Get(ctx, "blocked:"+s.ID, &fresh); err != nil || !ok || !fresh.Blocked || fresh.Accessor != s.Accessor || !fresh.TokenEnd.Equal(s.Expires) {
			t.Fatal("session block or retry handle lost")
		}
	}
	for _, action := range []string{"create_login", "revoke_login"} {
		l := vaultLogin{ID: vaultRandomID(), Scope: g.row, State: loginAuthorized}
		if action == "revoke_login" {
			l.ID, l.Credential, l.Item, l.State = app.LoginID, app.Credential, app.Item, loginActive
		}
		if _, err := db.C(vaultLoginTable).InsertOne(ctx, l); err != nil {
			t.Fatal(err)
		}
		e := platformlife.VaultFenceEntry{ProjectID: vaultProjectID, SubjectID: l.ID, Action: action}
		for range 2 {
			if err := v.blockPendingGrant(ctx, &g.in, g.target.region, e); err != nil {
				t.Fatal(err)
			}
			if ok, err := db.C(vaultLoginTable).Get(ctx, l.ID, &l); err != nil || !ok || l.State != loginBlocked {
				t.Fatal("login not blocked")
			}
		}
		if action == "revoke_login" {
			if count, err := db.C(vaultSessionTable).Count(ctx, pgdoc.M{"loginId": l.ID, "blocked": true}); err != nil || count != 99 {
				t.Fatal("recovery lost the login's pending session revocations")
			}
		}
		e.ProjectID = vaultRandomID()
		if v.blockPendingGrant(ctx, &g.in, g.target.region, e) == nil {
			t.Fatal("wrong project accepted")
		}
	}
}
