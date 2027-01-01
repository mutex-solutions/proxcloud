//go:build integration

package integration

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// realmProvider puts an identity provider the operator added to the customer realm (a sign-in for
// everybody, no organization's) into the fake Keycloak, on or turned off.
func (e *ssoEnv) realmProvider(alias string, on bool) {
	e.kc.mu.Lock()
	defer e.kc.mu.Unlock()
	e.kc.instances[alias] = map[string]any{"alias": alias, "enabled": on}
}

// A session through a provider the operator added to the realm is a session of nobody's
// organization. Next to organization SSO it is judged like a password session: it passes unless an
// enforcing organization covers the person, it never opens an account an organization's provider
// made, and it never becomes a binding. A provider the operator turned off, and an alias the realm
// does not hold (a provider the operator deleted), are refused with and without organization providers.
func TestSSOGuardRealmLevelProviders(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	e.realmProvider("google", true)
	e.realmProvider("microsoft", false)
	// The realm holds it and it is on, but the name is in the product's own namespace: an
	// organization's provider whose document this replica does not know yet must never count as
	// a provider for everybody (it would escape the verified-domain rule).
	e.realmProvider("org-aaaaaaaaaaaa", true)

	check := func(name string, rc *httpx.RequestContext, want string) {
		t.Helper()
		if got := e.svc.Guard(ctx, rc); got != want {
			t.Errorf("%s: got %q want %q", name, got, want)
		}
	}

	// No organization has SSO yet.
	check("no organization provider: realm-level provider", brokered("g0", "google", "g0@mail.test"), "")
	check("no organization provider: turned-off realm-level provider", brokered("m0", "microsoft", "m0@mail.test"), sso.RefusedIdPDisabled)
	check("no organization provider: alias the realm does not hold", brokered("x0", "gitlab", "x0@mail.test"), sso.RefusedIdPDisabled)

	open, strict := e.org(t, "Open", "open-owner"), e.org(t, "Strict", "strict-owner")
	e.verified(t, open, "open.test")
	e.verified(t, strict, "strict.test")
	po := e.configure(t, open, nil)
	ps := e.configure(t, strict, func(r *sso.PutRequest) { r.EnforceSSO, r.BreakGlassSubs = true, []string{"strict-owner"} })

	// Accounts the organizations' own providers made, and two rows an older version wrote: before
	// this rule the alias of any provider was stored as the binding.
	for sub, c := range map[string]user.Claims{
		"bound-open":   {Email: "bob@open.test", IdP: po.Alias},
		"bound-strict": {Email: "sam@strict.test", IdP: ps.Alias},
		"legacy":       {Email: "old@mail.test"},
		"legacy-open":  {Email: "lena@open.test"},
	} {
		c.Sub, c.EmailVerified = sub, true
		if _, err := e.users.FromClaims(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	for _, sub := range []string{"legacy", "legacy-open"} {
		if _, err := e.db.C("users").SetFieldsOne(ctx, pgdoc.M{"sub": sub}, pgdoc.M{"ssoAlias": "google"}, nil); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name string
		rc   *httpx.RequestContext
		want string
	}{
		{"realm-level provider next to organization providers", brokered("g1", "google", "g1@mail.test"), ""},
		{"address in the domain of an organization that does not enforce", brokered("g2", "google", "dave@open.test"), ""},
		{"address in the domain of an enforcing organization", brokered("g3", "google", "eve@strict.test"), sso.RefusedRequired},
		{"break-glass owner of the enforcing organization", brokered("strict-owner", "google", "boss@strict.test"), ""},
		{"account bound to the provider of an organization that does not enforce", brokered("bound-open", "google", "bob@open.test"), sso.RefusedIdPMismatch},
		{"same account, address rewritten to an outside one", brokered("bound-open", "google", "bob@mail.test"), sso.RefusedIdPMismatch},
		{"account bound to the provider of an enforcing organization", brokered("bound-strict", "google", "sam@mail.test"), sso.RefusedIdPMismatch},
		{"row an older version bound to the realm-level alias", brokered("legacy", "google", "old@mail.test"), ""},
		{"turned-off realm-level provider", brokered("m1", "microsoft", "m1@mail.test"), sso.RefusedIdPDisabled},
		{"alias the realm does not hold", brokered("x1", "gitlab", "x1@mail.test"), sso.RefusedIdPDisabled},
		{"unknown alias in the product's namespace", brokered("x2", "org-unknown", "x2@mail.test"), sso.RefusedIdPDisabled},
		{"realm instance in the product's namespace with no organization", brokered("x3", "org-aaaaaaaaaaaa", "x3@mail.test"), sso.RefusedIdPDisabled},
		{"realm-level provider on an operator client", func() *httpx.RequestContext {
			rc := brokered("g4", "google", "g4@mail.test")
			rc.Azp = "proxcloud-admin"
			return rc
		}(), sso.RefusedOperator},
		// The organizations' own sessions are judged as before.
		{"organization provider, own domain", brokered("bound-open", po.Alias, "bob@open.test"), ""},
		{"password session in the enforcing domain", local("loc", "loc@strict.test"), sso.RefusedRequired},
	} {
		check(c.name, c.rc, c.want)
	}

	// The alias of a realm-level provider is never stored as a binding, at the first sign-in or later.
	created, err := e.users.FromClaims(ctx, user.Claims{Sub: "g1", Email: "g1@mail.test", EmailVerified: true, IdP: "google"})
	if err != nil {
		t.Fatal(err)
	}
	if created.SSOAlias != "" {
		t.Errorf("first sign-in stored the realm-level alias as a binding: %q", created.SSOAlias)
	}
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "plain", Email: "carol@open.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	later, err := e.users.FromClaims(ctx, user.Claims{Sub: "plain", Email: "carol@open.test", EmailVerified: true, IdP: "google"})
	if err != nil {
		t.Fatal(err)
	}
	if stored, _ := e.users.FindBySub(ctx, "plain"); later.SSOAlias != "" || stored == nil || stored.SSOAlias != "" {
		t.Errorf("a later sign-in stored the realm-level alias as a binding: %q", later.SSOAlias)
	}
	// So the organization that owns the address's domain can still claim that account, and then it is bound.
	check("organization provider claims the unbound account of its domain", brokered("plain", po.Alias, "carol@open.test"), "")
	if bound, err := e.users.FromClaims(ctx, user.Claims{Sub: "plain", Email: "carol@open.test", EmailVerified: true, IdP: po.Alias}); err != nil || bound.SSOAlias != po.Alias {
		t.Fatalf("binding to the organization's provider: %+v %v", bound, err)
	}
	check("realm-level provider on the account once it is bound", brokered("plain", "google", "carol@open.test"), sso.RefusedIdPMismatch)

	// The same for a row an older version bound to the realm-level alias: the stored "google" must
	// not keep the organization's alias out. If it did, the row would read as not bound for ever,
	// and a person removed at the organization's provider would get back in through Google.
	check("older row, before the organization's provider claims it", brokered("legacy-open", "google", "lena@open.test"), "")
	check("organization provider claims the older row of its domain", brokered("legacy-open", po.Alias, "lena@open.test"), "")
	claimed, err := e.users.FromClaims(ctx, user.Claims{Sub: "legacy-open", Email: "lena@open.test", EmailVerified: true, IdP: po.Alias})
	if err != nil {
		t.Fatal(err)
	}
	if stored, _ := e.users.FindBySub(ctx, "legacy-open"); claimed.SSOAlias != po.Alias || stored == nil || stored.SSOAlias != po.Alias {
		t.Errorf("the organization's provider did not replace the realm-level alias of an older row: returned %q, stored %+v", claimed.SSOAlias, stored)
	}
	check("realm-level provider on the older row once it is claimed", brokered("legacy-open", "google", "lena@open.test"), sso.RefusedIdPMismatch)
}

// First sign-in through a realm-level provider joins nothing: an address inside the verified domain
// of an organization that adds people on first sign-in gets no membership and no project. Only that
// organization's own provider does that. The address is as proven as the token says, never more.
func TestSSORealmLevelSessionJoinsNothing(t *testing.T) {
	e := newSSOEnv(t)
	ctx := context.Background()
	e.realmProvider("google", true)
	id := e.org(t, "Acme", "owner")
	e.verified(t, id, "acme.test")
	if _, err := e.db.C("project").InsertOne(ctx, pgdoc.M{"_id": "p1", "organizationId": id, "name": "p1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.orgs.AddMember(ctx, id, "actor", rbac.RoleAdmin); err != nil { // who configure saves as
		t.Fatal(err)
	}
	ids := []string{"p1"}
	p := e.configure(t, id, func(r *sso.PutRequest) { r.DefaultProjectIDs = &ids })
	if !p.AutoProvision {
		t.Fatal("the organization must add people on first sign-in for this test to mean anything")
	}

	// POST /user as the console sends it after sign-in, behind the guard, as pkg/auth runs it.
	acct := account.NewHandler(e.users, audit.NewService(audit.NewRepo(e.db), slog.New(slog.NewTextHandler(io.Discard, nil))), e.db.C("client_api_keys"))
	acct.SetProvisioner(e.svc)
	r := chi.NewRouter()
	acct.Routes(r)
	firstSignIn := func(rc *httpx.RequestContext) *user.User {
		t.Helper()
		if code := e.svc.Guard(ctx, rc); code != "" {
			t.Fatalf("guard refused %s through %q: %s", rc.Email, rc.IdP, code)
		}
		req := httptest.NewRequest(http.MethodPost, "/user", strings.NewReader("init=1"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != http.StatusOK {
			t.Fatalf("POST /user: %d %s", w.Code, w.Body)
		}
		u, err := e.users.FindBySub(ctx, rc.Sub)
		if err != nil || u == nil {
			t.Fatalf("no user row for %s: %v", rc.Sub, err)
		}
		return u
	}
	joined := func(sub string) (member bool, projects []string, asked bool) {
		t.Helper()
		m, err := e.orgs.FindMember(ctx, id, sub)
		if err != nil {
			t.Fatal(err)
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		projects, asked = e.added[sub]
		return m != nil, projects, asked
	}

	dave := firstSignIn(brokered("dave", "google", "dave@acme.test"))
	if member, projects, asked := joined("dave"); member || asked {
		t.Errorf("a realm-level session joined the organization of its address's domain: member=%v projects=%v", member, projects)
	}
	if dave.SSOAlias != "" {
		t.Errorf("a realm-level session was bound: %q", dave.SSOAlias)
	}
	if !dave.EmailVerified() {
		t.Error("the provider said the address is verified, the row says it is not")
	}
	unproven := brokered("erin", "google", "erin@acme.test")
	unproven.EmailVerified = false
	if erin := firstSignIn(unproven); erin.EmailVerified() {
		t.Error("an address the provider did not verify counts as proven because of the provider it came through")
	}

	// Control: the same first sign-in through the organization's own provider does join.
	firstSignIn(brokered("frank", p.Alias, "frank@acme.test"))
	if member, projects, _ := joined("frank"); !member || len(projects) != 1 || projects[0] != "p1" {
		t.Errorf("control: the organization's provider did not add its person: member=%v projects=%v", member, projects)
	}
	if m, _ := e.orgs.FindMember(ctx, id, "frank"); m != nil && m.Role() != rbac.RoleMember {
		t.Errorf("control: role %q", m.Role())
	}
}
