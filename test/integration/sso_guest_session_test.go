//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const guestTenantID = "aaaaaaaa-0000-4000-8000-00000000000a"
const guestObjectID = "bbbbbbbb-0000-4000-8000-00000000000b"
const guestHomeID = "cccccccc-0000-4000-8000-00000000000c"
const guestEmail = "person@partner.test"

func (e *ssoEnv) entraProvider(t *testing.T, orgID, access string) *sso.Provider {
	t.Helper()
	e.kc.mu.Lock()
	e.kc.issuer = "https://login.microsoftonline.com/" + guestTenantID + "/v2.0"
	e.kc.mu.Unlock()
	return e.configure(t, orgID, func(r *sso.PutRequest) {
		r.DiscoveryURL = e.kc.URL + "/" + guestTenantID + "/v2.0/.well-known/openid-configuration"
		r.GuestAccess = &access
	})
}

func (e *ssoEnv) markGuest(t *testing.T, p *sso.Provider, sub, alias string) {
	t.Helper()
	_, err := e.users.FromClaims(t.Context(), user.Claims{Sub: sub, IdP: alias, Email: guestEmail, EmailVerified: true,
		Guest: &httpx.Guest{OrganizationID: p.OrganizationID, TenantID: guestTenantID, ObjectID: guestObjectID, HomeTenantID: guestHomeID, Email: guestEmail}})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSSOGuestSessions(t *testing.T) {
	for _, state := range []struct {
		name, access              string
		enabled, operatorDisabled bool
		session, personalToken    string
	}{
		{"on", sso.GuestsInvited, true, false, "", ""},
		{"off", "", true, false, sso.RefusedDomain, sso.RefusedDomain},
		{"disabled by organization", sso.GuestsAll, false, false, sso.RefusedIdPDisabled, sso.RefusedDomain},
		{"disabled by operator", sso.GuestsAll, true, true, sso.RefusedIdPDisabled, sso.RefusedDomain},
	} {
		t.Run(state.name, func(t *testing.T) {
			e := newSSOEnv(t)
			ctx := t.Context()
			id := e.org(t, "Acme", "owner")
			other := e.org(t, "Other", "other-owner")
			q := e.configure(t, other, nil)
			p := e.entraProvider(t, id, state.access)
			p.Enabled, p.OperatorDisabled = state.enabled, state.operatorDisabled
			if err := e.repo.SaveProvider(ctx, p); err != nil {
				t.Fatal(err)
			}
			e.markGuest(t, p, "guest", p.Alias)
			e.markGuest(t, p, "unbound", p.Alias)
			// An older version that removed the provider left a mark without an alias.
			if _, err := e.db.C("users").SetFields(ctx, pgdoc.M{"sub": "unbound"}, pgdoc.M{}, []string{"ssoAlias"}); err != nil {
				t.Fatal(err)
			}
			if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "owner", Email: "owner@acme.test"}); err != nil {
				t.Fatal(err)
			}
			e.kc.mu.Lock()
			e.kc.instances["google"] = map[string]any{"alias": "google", "enabled": true}
			e.kc.mu.Unlock()
			bound := brokered("guest", p.Alias, guestEmail)
			if state.session == "" {
				// Use an in-domain address so this also exercises the existing domain gate.
				e.verified(t, id, "acme.test")
				bound.Email = "guest@acme.test"
				bound.Entra = &httpx.EntraClaims{Tenant: guestTenantID, Object: guestObjectID, Home: guestHomeID}
			}
			op := local("guest", guestEmail)
			op.Azp = "proxcloud-admin"
			pat := &httpx.RequestContext{Sub: "guest", Issuer: ssoIssuer, PAT: true}
			first := local("first", guestEmail)
			first.Entra = &httpx.EntraClaims{Tenant: guestTenantID}
			foreign := local("first", guestEmail)
			foreign.Entra = &httpx.EntraClaims{Tenant: guestHomeID}
			for _, c := range []struct {
				name string
				rc   *httpx.RequestContext
				want string
			}{
				{"bound provider", bound, state.session},
				{"password", local("guest", guestEmail), sso.RefusedIdPMismatch},
				{"google", brokered("guest", "google", guestEmail), sso.RefusedIdPMismatch},
				{"other organization", brokered("guest", q.Alias, guestEmail), sso.RefusedIdPMismatch},
				{"operator client", op, ""},
				{"API token", pat, state.personalToken},
				{"missing binding", brokered("unbound", p.Alias, guestEmail), sso.RefusedIdPMismatch},
				{"own member password", local("owner", "owner@acme.test"), ""},
				{"no account, claims", first, sso.RefusedIdPMismatch},
				{"no account, no claims", local("first", guestEmail), ""},
				{"no account, foreign claims", foreign, ""},
			} {
				if got := e.svc.Guard(ctx, c.rc); got != c.want {
					t.Errorf("%s: Guard = %q, want %q", c.name, got, c.want)
				}
			}
			if got := e.svc.GuardToken(ctx, "guest"); got != state.personalToken {
				t.Errorf("GuardToken = %q, want %q", got, state.personalToken)
			}
			if got := e.svc.GuardVault(ctx, local("guest", guestEmail), "proxcloud-ui"); got != sso.RefusedIdPMismatch {
				t.Errorf("GuardVault = %q, want %q", got, sso.RefusedIdPMismatch)
			}
		})
	}
}

// An older version removes the provider and leaves the guest's mark, with no Entra provider on the site any more.
func TestSSOGuestLeftByAnOlderVersion(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	p := e.entraProvider(t, e.org(t, "Acme", "owner"), sso.GuestsInvited)
	e.markGuest(t, p, "guest", p.Alias)
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: "owner", Email: "owner@acme.test"}); err != nil {
		t.Fatal(err)
	}
	if err := e.db.C("org_sso_retired_alias").Upsert(ctx, p.Alias, pgdoc.M{}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.C("users").SetFields(ctx, pgdoc.M{"sub": "guest"}, pgdoc.M{}, []string{"ssoAlias"}); err != nil {
		t.Fatal(err)
	}
	if err := e.repo.DeleteProvider(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		rc   *httpx.RequestContext
		want string
	}{
		"guest's password": {local("guest", guestEmail), sso.RefusedIdPMismatch},
		"guest's token":    {&httpx.RequestContext{Sub: "guest", Issuer: ssoIssuer, PAT: true}, sso.RefusedDomain},
		"anybody else":     {local("owner", "owner@acme.test"), ""},
	} {
		if got := e.svc.Guard(ctx, c.rc); got != c.want {
			t.Errorf("%s: Guard = %q, want %q", name, got, c.want)
		}
	}
}

func TestSSOGuestRemoval(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	actor := &user.User{Sub: "owner"}
	id := e.org(t, "Acme", actor.Sub)
	p := e.entraProvider(t, id, "") // even tokens already refused while guest access is off must be removed
	e.markGuest(t, p, "guest", p.Alias)
	e.markGuest(t, p, "missing-in-keycloak", p.Alias)
	for _, sub := range []string{"guest", "missing-in-keycloak"} {
		if _, err := e.orgs.AddMember(ctx, id, sub, rbac.RoleMember); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.users.FromClaims(ctx, user.Claims{Sub: actor.Sub, IdP: p.Alias, Email: "owner@acme.test", EmailVerified: true}); err != nil {
		t.Fatal(err)
	}
	oldToken := time.Now().Add(-time.Minute)
	e.kc.mu.Lock()
	e.kc.users["guest"] = &fakeKCUser{email: guestEmail, links: []string{p.Alias}, verified: true}
	e.kc.users[actor.Sub] = &fakeKCUser{email: "owner@acme.test", links: []string{p.Alias}, verified: true}
	e.kc.users["already-unverified"] = &fakeKCUser{email: guestEmail, links: []string{p.Alias}}
	e.kc.userPutDeny = true
	e.kc.mu.Unlock()
	e.markGuest(t, p, "already-unverified", p.Alias)

	proj, err := e.db.C("project").InsertOne(ctx, pgdoc.M{"organizationId": id, "memberships": []pgdoc.M{{"sub": "guest"}, {"sub": actor.Sub}}})
	if err != nil {
		t.Fatal(err)
	}
	credentials := map[string]map[string]string{}
	for _, c := range []string{"client_api_keys", "registry_tokens", "access_tokens", "sandbox_api_keys"} {
		credentials[c] = map[string]string{}
		for _, sub := range []string{"guest", actor.Sub} {
			doc := pgdoc.M{"sub": sub, "projectId": proj}
			if c == "access_tokens" {
				doc = pgdoc.M{"projectId": proj, "principal": pgdoc.M{"type": "user", "id": sub}}
			}
			if c == "sandbox_api_keys" {
				doc["projectId"] = "elsewhere" // the end of the membership takes the keys of the organization's projects
			}
			key, err := e.db.C(c).InsertOne(ctx, doc)
			if err != nil {
				t.Fatal(err)
			}
			credentials[c][sub] = key
		}
	}
	if err := e.db.C("auditEvent").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if got := e.svc.GuardToken(ctx, "guest"); got != sso.RefusedDomain {
		t.Fatalf("guest token with access off: %q", got)
	}

	wantStatus(t, e.svc.Delete(ctx, actor, id), http.StatusBadGateway)
	if got := e.svc.Guard(ctx, local("guest", guestEmail)); got != sso.RefusedIdPMismatch {
		t.Errorf("guest password during removal: %q", got)
	}
	if got := e.svc.GuardToken(ctx, "guest"); got != sso.RefusedDomain {
		t.Errorf("guest token during removal: %q", got)
	}
	if got := e.svc.Guard(ctx, brokered("guest", p.Alias, guestEmail)); got != sso.RefusedIdPDisabled {
		t.Errorf("retired guest session: %q", got)
	}
	first := local("first", guestEmail)
	first.Entra = &httpx.EntraClaims{Tenant: guestTenantID}
	if got := e.svc.Guard(ctx, first); got != sso.RefusedIdPMismatch {
		t.Errorf("unbound Entra session while last provider retires: %q", got)
	}
	if u, err := e.users.FindBySub(ctx, "guest"); err != nil || u == nil || u.Guest == nil || u.SSOAlias != p.Alias {
		t.Fatalf("failed cleanup released guest binding: %v", err)
	}
	if d := e.svc.DiscoverGuest(ctx, "", p.Alias); d != (sso.Discovery{}) {
		t.Error("retired alias was discoverable")
	}
	e.kc.mu.Lock()
	e.kc.userPutDeny = false
	e.kc.mu.Unlock()
	if _, err := e.db.Pool.Exec(ctx, `CREATE FUNCTION fail_guest_provider_delete() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected provider removal failure'; END; $$;
		CREATE TRIGGER fail_guest_provider_delete BEFORE DELETE ON org_identity_provider
		FOR EACH ROW EXECUTE FUNCTION fail_guest_provider_delete()`); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Delete(ctx, actor, id); err == nil {
		t.Fatal("provider deletion should fail")
	}
	if got := e.svc.Guard(ctx, local("guest", guestEmail)); got != sso.RefusedIdPMismatch {
		t.Errorf("failed provider deletion released guest binding: %q", got)
	}
	if _, err := e.db.Pool.Exec(ctx, `DROP TRIGGER fail_guest_provider_delete ON org_identity_provider`); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.Delete(ctx, actor, id); err != nil {
		t.Fatal(err)
	}
	e.kc.mu.Lock()
	guestVerified, ownerVerified := e.kc.users["guest"].verified, e.kc.users[actor.Sub].verified
	e.kc.mu.Unlock()
	if guestVerified || !ownerVerified {
		t.Fatalf("Keycloak email verification: guest=%v, owner=%v", guestVerified, ownerVerified)
	}
	for _, sub := range []string{"guest", "missing-in-keycloak", "already-unverified", actor.Sub} {
		own := sub == actor.Sub
		u, err := e.users.FindBySub(ctx, sub)
		if err != nil || u == nil || u.Guest != nil || u.SSOAlias != "" || u.EmailVerified() != own {
			t.Fatalf("wrong released account state for %s: %v", sub, err)
		}
		m, err := e.orgs.FindMember(ctx, id, sub)
		if err != nil || (m != nil) != own {
			t.Errorf("wrong organization membership for %s: %v", sub, err)
		}
		ok, err := e.db.C("project").Exists(ctx, pgdoc.M{"_id": proj, "memberships": pgdoc.M{"$contains": pgdoc.M{"sub": sub}}})
		if err != nil || ok != own {
			t.Errorf("wrong project membership for %s: %v", sub, err)
		}
	}
	for c, keys := range credentials {
		for sub, key := range keys {
			if ok, err := e.db.C(c).Exists(ctx, pgdoc.M{"_id": key}); err != nil || ok != (sub == actor.Sub) {
				t.Errorf("wrong %s credential state for %s: %v", c, sub, err)
			}
		}
	}
	if u, err := e.users.FromClaims(ctx, user.Claims{Sub: "guest", Email: guestEmail, EmailVerified: true, IssuedAt: oldToken}); err != nil || u.EmailVerified() {
		t.Errorf("old token confirmed a former guest's address: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		events, err := audit.NewRepo(e.db).QueryAll(ctx, audit.Filter{OrganizationID: id, Action: audit.ActionRemoveMember}, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) == 2 {
			for _, ev := range events {
				if ev.ResourceType != audit.ResourceOrganization || ev.ResourceMetadata["member.guestObjectId"] != guestObjectID {
					t.Errorf("guest audit missing organization or binding")
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("member removal audit count: %d, want 2", len(events))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// firstSight is the first request of a person: the sign-in rules of svc, then the row.
func (e *ssoEnv) firstSight(ctx context.Context, svc *sso.Service, rc *httpx.RequestContext) (*user.User, string) {
	if code := svc.Guard(ctx, rc); code != "" {
		return nil, code
	}
	e.users.SetFirstSight(svc.FirstSight)
	u, err := e.users.FromClaims(ctx, user.ClaimsOf(rc))
	if err != nil {
		return nil, err.Error()
	}
	return u, ""
}

func (e *ssoEnv) kcUser(sub string) fakeKCUser {
	e.kc.mu.Lock()
	defer e.kc.mu.Unlock()
	return *e.kc.users[sub]
}

// A person whom the guard refused has a Keycloak account whose address only the provider vouched for (Trust Email). It never
// becomes an ordinary account with a confirmed address by a password: refused while the provider is there, unconfirmed
// afterwards, also with the tokens of before. An address that was proven without the provider keeps its proof.
func TestSSOBrokerOnlyProof(t *testing.T) {
	for _, c := range []struct {
		name              string
		access            string // "": no claim of Entra is mapped
		upgraded, noRealm bool   // a provider from before the mark; the realm job has not run either
	}{
		{"guests on", sso.GuestsInvited, false, false},
		{"guests never on", "", false, false},
		{"provider from before the mark", "", true, false},
		{"provider from before the mark, realm job not run", "", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newSSOEnv(t)
			ctx := t.Context()
			second := restartedSSOService(t, e, e.kc.URL)
			if got := second.Guard(ctx, local("anybody", "anybody@mail.test")); got != "" { // its rules are older than the provider
				t.Fatal(got)
			}
			e.kc.noOrigin = c.noRealm
			actor := &user.User{Sub: "owner"}
			id := e.org(t, "Acme", actor.Sub)
			p := e.entraProvider(t, id, c.access)
			e.verified(t, id, "acme.test")
			mark := p.Alias
			if c.upgraded {
				mark = ""
				if _, err := e.db.C("org_identity_provider").SetFields(ctx, pgdoc.M{"_id": p.ID}, pgdoc.M{}, []string{"marksAccounts"}); err != nil {
					t.Fatal(err)
				}
			} else if !p.MarksAccounts {
				t.Fatal("a new provider does not mark its accounts")
			}
			e.kc.mu.Lock()
			for _, sub := range []string{"refused", "again", "later"} {
				e.kc.users[sub] = &fakeKCUser{email: sub + "@partner.test", links: []string{p.Alias}, creds: 1, verified: true, origin: mark}
			}
			e.kc.users["own"] = &fakeKCUser{email: "own@acme.test", links: []string{p.Alias}, creds: 1, verified: true, origin: mark}
			e.kc.users["plain"] = &fakeKCUser{email: "plain@mail.test", creds: 1, verified: true}
			e.kc.mu.Unlock()
			if !c.noRealm {
				if err := e.svc.Reconcile(ctx); err != nil {
					t.Fatal(err)
				}
				if got := e.kcUser("refused"); got.origin != p.Alias || !got.verified {
					t.Fatalf("after the reconcile: %+v", got)
				}
			}
			// Linked after a sign-in to it, with its own proof, and never seen here.
			e.kc.mu.Lock()
			e.kc.users["independent"] = &fakeKCUser{email: "independent@partner.test", links: []string{p.Alias}, creds: 1, verified: true}
			e.kc.mu.Unlock()

			session := func(sub string, issued time.Time) *httpx.RequestContext {
				rc := local(sub, e.kcUser(sub).email)
				rc.SignInIssuedAt = issued
				if c.access != "" && sub != "plain" {
					rc.Entra = &httpx.EntraClaims{Tenant: guestTenantID, Object: guestObjectID, Home: guestHomeID}
				}
				return rc
			}
			old, newer := time.Now().Add(-2*time.Minute), time.Now().Add(-time.Minute)
			for name, svc := range map[string]*sso.Service{"first": e.svc, "second": second} {
				if u, got := e.firstSight(ctx, svc, session("refused", old)); u != nil || got != sso.RefusedIdPMismatch || !e.kcUser("refused").verified {
					t.Errorf("%s replica, provider there: %q, account %v", name, got, u != nil)
				}
			}
			if u, got := e.firstSight(ctx, second, session("plain", old)); got != "" || !u.EmailVerified() {
				t.Errorf("an account without a provider: %q", got)
			}
			if c.access == "" { // with the claims its own people sign in through the provider first
				if u, got := e.firstSight(ctx, e.svc, session("own", old)); got != "" || !u.EmailVerified() {
					t.Errorf("an address in the organization's domain: %q", got)
				}
			}

			if err := e.svc.Delete(ctx, actor, id); err != nil {
				t.Fatal(err)
			}
			e.kc.mu.Lock()
			for _, u := range e.kc.users {
				u.links = nil // as Keycloak does
			}
			denied := !c.noRealm
			e.kc.userPutDeny = denied
			e.kc.mu.Unlock()
			if denied {
				if u, got := e.firstSight(ctx, e.svc, session("refused", old)); u != nil || got != sso.RefusedUnavailable {
					t.Errorf("the proof could not be cleared: %q", got)
				}
				e.kc.mu.Lock()
				e.kc.userPutDeny = false
				e.kc.mu.Unlock()
			}
			second = restartedSSOService(t, e, e.kc.URL) // its rules knew the provider for up to a minute more
			for sub, svc := range map[string]*sso.Service{"refused": e.svc, "again": second} {
				for _, issued := range []time.Time{old, newer} {
					if u, got := e.firstSight(ctx, svc, session(sub, issued)); got != "" || u.EmailVerified() || e.kcUser(sub).verified {
						t.Errorf("%s: %q, the provider's proof outlived it", sub, got)
					}
				}
				if u, got := e.firstSight(ctx, svc, session(sub, time.Now().Add(time.Second))); got != "" || !u.EmailVerified() {
					t.Errorf("%s: a confirmation made afterwards does not count: %q", sub, got)
				}
			}
			independent := !c.noRealm // without the attribute a link is all there is
			if u, got := e.firstSight(ctx, e.svc, session("independent", newer)); got != "" || u.EmailVerified() != independent || e.kcUser("independent").verified != independent {
				t.Errorf("an address proven without the provider: %q", got)
			}
		})
	}
}

// Keycloak checks an account's whole profile at each write, so it can refuse one whose name a provider gave. Such an account
// without a row here, holding nothing but its link, goes; it does not stop the mark of the others, nor a removal of the
// provider. One that holds more stays, and only a 400 is such a refusal.
func TestSSOAccountThatKeycloakRefuses(t *testing.T) {
	setup := func(t *testing.T) (*ssoEnv, string, *sso.Provider) {
		e := newSSOEnv(t)
		id := e.org(t, "Acme", "owner")
		p := e.entraProvider(t, id, "")
		e.verified(t, id, "acme.test")
		if _, err := e.db.C("org_identity_provider").SetFields(t.Context(), pgdoc.M{"_id": p.ID}, pgdoc.M{}, []string{"marksAccounts"}); err != nil {
			t.Fatal(err)
		}
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		for _, sub := range []string{"a-refused", "b-plain"} { // Keycloak lists the refused one first
			e.kc.users[sub] = &fakeKCUser{email: sub + "@acme.test", links: []string{p.Alias}, verified: true, refused: sub == "a-refused"}
		}
		return e, id, p
	}
	there := func(e *ssoEnv, sub string) bool {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		return e.kc.users[sub] != nil
	}
	marks := func(t *testing.T, e *ssoEnv, id string) bool {
		t.Helper()
		p, err := e.repo.ProviderForOrg(t.Context(), id)
		if err != nil || p == nil {
			t.Fatal(p, err)
		}
		return p.MarksAccounts
	}
	t.Run("removal", func(t *testing.T) {
		e, id, _ := setup(t)
		if err := e.svc.Delete(t.Context(), &user.User{Sub: "owner"}, id); err != nil {
			t.Fatal(err)
		}
		if there(e, "a-refused") || e.kcUser("b-plain").verified {
			t.Error("the provider's proof outlived it")
		}
		if p, err := e.repo.ProviderForOrg(t.Context(), id); err != nil || p != nil {
			t.Errorf("the provider is still there: %v", err)
		}
	})
	t.Run("reconcile", func(t *testing.T) {
		e, id, p := setup(t)
		if err := e.svc.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		if there(e, "a-refused") || e.kcUser("b-plain").origin != p.Alias || !marks(t, e, id) {
			t.Error("the accounts are not marked")
		}
	})
	t.Run("an account that holds more", func(t *testing.T) {
		e, id, p := setup(t)
		e.kc.mu.Lock()
		e.kc.users["a-refused"].creds = 1
		e.kc.mu.Unlock()
		if err := e.svc.Reconcile(t.Context()); err == nil || !strings.Contains(err.Error(), "a-refused: status 400") {
			t.Errorf("the error does not name the account and the status: %v", err)
		}
		if !there(e, "a-refused") || e.kcUser("b-plain").origin != p.Alias || marks(t, e, id) {
			t.Error("the account with a password is gone, or it kept the mark from the other one")
		}
	})
	// The person corrects the profile and comes in through another replica after Keycloak refused the write.
	signIn := func(t *testing.T, e *ssoEnv, p *sso.Provider) error {
		_, err := user.NewRepo(e.db).FromClaims(t.Context(), user.Claims{Sub: "a-refused", IdP: p.Alias, Email: "a-refused@acme.test", EmailVerified: true})
		return err
	}
	t.Run("a first sign-in before the delete", func(t *testing.T) {
		e, _, p := setup(t)
		e.kc.onRefused = func() {
			if err := signIn(t, e, p); err != nil {
				t.Error(err)
			}
		}
		if err := e.svc.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		if row, err := e.users.FindBySub(t.Context(), "a-refused"); err != nil || row == nil || !there(e, "a-refused") {
			t.Errorf("the account of somebody with a row is gone: %+v, %v", row, err)
		}
	})
	t.Run("a first sign-in during the delete", func(t *testing.T) {
		e, _, p := setup(t)
		answer := make(chan error, 1)
		e.kc.onUserDel = func() {
			go func() { answer <- signIn(t, e, p) }()
			time.Sleep(300 * time.Millisecond)
		}
		if err := e.svc.Reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-answer; !errors.Is(err, user.ErrDeleted) {
			t.Errorf("a first sign-in to a deleted account: %v", err)
		}
		if row, err := e.users.FindBySub(t.Context(), "a-refused"); err != nil || row != nil || there(e, "a-refused") {
			t.Errorf("a row without an account: %+v, %v", row, err)
		}
	})
	// The sign-in of the deleted account passes every rule: its token is valid, and its provider is there.
	first := func(t *testing.T, e *ssoEnv, p *sso.Provider) (*user.User, string) {
		return e.firstSight(t.Context(), e.svc, brokered("a-refused", p.Alias, "a-refused@acme.test"))
	}
	deny := func(e *ssoEnv, status int) {
		e.kc.mu.Lock()
		defer e.kc.mu.Unlock()
		e.kc.userDelDeny = status
	}
	t.Run("the answer to the delete is lost", func(t *testing.T) {
		e, _, p := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		e.kc.onUserDel = func() { cancel(); time.Sleep(200 * time.Millisecond) }
		if err := e.svc.Reconcile(ctx); err == nil {
			t.Fatal("no error")
		}
		if there(e, "a-refused") {
			t.Fatal("the account is still there")
		}
		if u, got := first(t, e, p); u != nil || got != user.ErrDeleted.Error() {
			t.Errorf("a first sign-in to a deleted account: %+v, %q", u, got)
		}
		e.kc.onUserDel = nil
		if err := e.svc.Reconcile(t.Context()); err != nil {
			t.Error(err)
		}
	})
	for name, again := range map[string]func(e *ssoEnv){ // the delete is not known to have worked
		"deleted at the next pass": func(*ssoEnv) {},
		"written at the next pass": func(e *ssoEnv) { e.kc.users["a-refused"].refused = false },
		"no longer disposable":     func(e *ssoEnv) { e.kc.users["a-refused"].creds = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			e, _, p := setup(t)
			deny(e, http.StatusServiceUnavailable)
			if err := e.svc.Reconcile(t.Context()); err == nil {
				t.Fatal("no error")
			}
			if u, got := first(t, e, p); u != nil || got != user.ErrDeleted.Error() {
				t.Errorf("a first sign-in meanwhile: %+v, %q", u, got)
			}
			deny(e, 0)
			e.kc.mu.Lock()
			again(e)
			e.kc.mu.Unlock()
			_ = e.svc.Reconcile(t.Context()) // fails for the one with a password
			if u, got := first(t, e, p); (u != nil) != there(e, "a-refused") || there(e, "a-refused") == (name == "deleted at the next pass") {
				t.Errorf("account there %t, sign-in %q", there(e, "a-refused"), got)
			}
		})
	}
	t.Run("keycloak refuses the delete", func(t *testing.T) {
		e, _, p := setup(t)
		deny(e, http.StatusForbidden)
		if err := e.svc.Reconcile(t.Context()); err == nil {
			t.Fatal("no error")
		}
		if u, got := first(t, e, p); u == nil || !there(e, "a-refused") {
			t.Errorf("the account is there, and its person is refused: %q", got)
		}
	})
	t.Run("another failure", func(t *testing.T) {
		e, id, _ := setup(t)
		e.kc.mu.Lock()
		e.kc.userPutDeny = true
		e.kc.mu.Unlock()
		wantStatus(t, e.svc.Delete(t.Context(), &user.User{Sub: "owner"}, id), http.StatusBadGateway)
		if !there(e, "a-refused") || !there(e, "b-plain") {
			t.Error("an account was deleted although Keycloak refused nothing about it")
		}
	})
}

// A guest's first request that passed every check while the provider is being removed makes no row, and a password session
// afterwards cannot confirm the address.
func TestSSOGuestFirstSightDuringRemoval(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "owner")
	p := e.entraProvider(t, id, sso.GuestsAll)
	e.markGuest(t, p, "known", p.Alias)
	e.kc.mu.Lock()
	for _, sub := range []string{"known", "late"} {
		e.kc.users[sub] = &fakeKCUser{email: guestEmail, links: []string{p.Alias}, verified: true, origin: p.Alias}
	}
	e.kc.mu.Unlock()
	rc := guestLogin(p, "late")
	if got := e.svc.Guard(ctx, rc); got != "" {
		t.Fatal(got)
	}
	answer := make(chan error, 1)
	e.kc.onUserPut = func() { // the removal has listed the guests and has not released them yet
		e.kc.mu.Lock()
		e.kc.onUserPut = nil
		e.kc.mu.Unlock()
		go func() {
			_, err := e.users.FromClaims(t.Context(), user.ClaimsOf(rc))
			answer <- err
		}()
		time.Sleep(300 * time.Millisecond)
	}
	if err := e.svc.Delete(ctx, &user.User{Sub: "owner"}, id); err != nil {
		t.Fatal(err)
	}
	if err := <-answer; !errors.Is(err, user.ErrGuestReleased) {
		t.Errorf("first request during the removal: %v", err)
	}
	password := local("late", guestEmail)
	password.SignInIssuedAt = time.Now()
	if u, got := e.firstSight(ctx, e.svc, password); got != "" || u.EmailVerified() || u.SSOAlias != "" {
		t.Errorf("password session afterwards: %q, %+v", got, u)
	}
	// A late request of somebody who was a guest does not bind the released account again.
	if u, err := e.users.FromClaims(ctx, user.Claims{Sub: "known", IdP: p.Alias, Email: guestEmail, EmailVerified: true, Guest: rc.Guest}); err != nil || u.SSOAlias != "" || u.EmailVerified() {
		t.Errorf("released account: %v, %+v", err, u)
	}
}

// duringBody is a request body that runs fn when the handler reads it: after it knows the person, before it writes.
type duringBody struct {
	io.Reader
	fn func()
}

func (b *duringBody) Read(p []byte) (int, error) {
	if fn := b.fn; fn != nil {
		b.fn = nil
		fn()
	}
	return b.Reader.Read(p)
}

// Every credential that acts as a person: one whose request was under way when the provider went is not made, whether the
// handler had read the person before (as a guest) or reads them afterwards (released, an ordinary account).
func TestSSOGuestCredentialsDuringRemoval(t *testing.T) {
	const never, afterRead, beforeRead = "never", "after the person is read", "before the person is read"
	for _, c := range []struct {
		name, path, body, table string
		pat                     bool // made with an API token of the guest, not in a session
	}{
		{"API token", "/user/api-keys", `{}`, "client_api_keys", false},
		{"project token", "/project/%s/access-tokens", `{"name":"t","level":"read"}`, "access_tokens", false},
		{"sandbox key", "/project/%s/sandbox-api-keys", `{}`, "sandbox_api_keys", false},
		{"sandbox key by API token", "/project/%s/sandbox-api-keys", `{}`, "sandbox_api_keys", true},
	} {
		for _, when := range []string{never, afterRead, beforeRead} {
			t.Run(c.name+", removed "+when, func(t *testing.T) {
				ctx := t.Context()
				f := newAuthzFixture(t)
				e := newSSOEnvWithProjects(t, f.db, f.projSvc)
				account.NewHandler(e.users, audit.NewService(audit.NewRepo(f.db), slog.New(slog.DiscardHandler)), f.db.C("client_api_keys")).Routes(f.router)
				f.projH.SetProjectTokens(f.db.C("access_tokens"), 90)
				f.projH.SetSandboxKeys(f.db.C("sandbox_api_keys"))
				p := e.entraProvider(t, f.org("Acme", map[string]string{"owner": rbac.RoleOwner}), sso.GuestsAll)
				e.markGuest(t, p, "guest", p.Alias)
				project := f.newProject(f.org("The guest's own", map[string]string{"guest": rbac.RoleOwner}), map[string]string{"guest": "OWNER"})
				rc := guestLogin(p, "guest")
				if c.pat {
					rc = &httpx.RequestContext{Sub: "guest", Issuer: ssoIssuer, PAT: true}
				}
				if got := e.svc.Guard(ctx, rc); got != "" {
					t.Fatal(got)
				}
				remove := func() {
					if err := e.svc.Delete(ctx, &user.User{Sub: "owner"}, p.OrganizationID); err != nil {
						t.Error(err)
					}
				}
				body := &duringBody{Reader: strings.NewReader(c.body)}
				switch when {
				case afterRead:
					body.fn = remove
				case beforeRead:
					remove()
				}
				removed := when != never
				path := c.path
				if strings.Contains(path, "%s") {
					path = fmt.Sprintf(path, project)
				}
				req := httptest.NewRequest(http.MethodPost, path, body)
				req = req.WithContext(httpx.WithRC(req.Context(), rc))
				w := httptest.NewRecorder()
				f.router.ServeHTTP(w, req)
				n, err := f.db.C(c.table).Count(ctx, pgdoc.M{})
				if err != nil {
					t.Fatal(err)
				}
				if want := map[bool]int{false: 200, true: 403}[removed]; w.Code != want || (n == 0) != removed {
					t.Errorf("answer %d %s, want %d; %d credentials", w.Code, w.Body, want, n)
				}
			})
		}
	}
}

func TestSSOGuestRegistryTokenDuringRemoval(t *testing.T) {
	f := newRegFixture(t)
	const alias = "org-0123456789ab"
	guest := httpx.Guest{OrganizationID: "o", TenantID: guestTenantID, ObjectID: guestObjectID, HomeTenantID: guestHomeID, Email: guestEmail}
	if _, err := f.db.C("users").SetFields(t.Context(), pgdoc.M{"sub": sbxA}, pgdoc.M{"ssoAlias": alias, "guest": guest}, nil); err != nil {
		t.Fatal(err)
	}
	f.mint(sbxA, "pa", `{"name":"before"}`)
	body := &duringBody{Reader: strings.NewReader(`{"name":"late"}`), fn: func() { mustInsert(t, f.db, "org_sso_retired_alias", pgdoc.M{"_id": alias}) }}
	req := httptest.NewRequest(http.MethodPost, "/project/pa/registry/tokens", body)
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sbxA})))
	if n, err := f.db.C("registry_tokens").Count(t.Context(), pgdoc.M{"name": "late"}); err != nil || n != 0 || w.Code != http.StatusForbidden {
		t.Errorf("answer %d %s, %d tokens, %v", w.Code, w.Body, n, err)
	}

	// The guard let the guest in, and the handler reads the account after the removal released it.
	if err := user.NewRepo(f.db).ClearSSOAlias(t.Context(), alias); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodPost, "/project/pa/registry/tokens", strings.NewReader(`{"name":"late"}`))
	w = httptest.NewRecorder()
	f.router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sbxA, IdP: alias, Guest: &guest})))
	if n, err := f.db.C("registry_tokens").Count(t.Context(), pgdoc.M{"name": "late"}); err != nil || n != 0 || w.Code != http.StatusForbidden {
		t.Errorf("released account: answer %d %s, %d tokens, %v", w.Code, w.Body, n, err)
	}
}

func TestSSOGuestOnlyOwnerBlocksRemoval(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "guest")
	p := e.entraProvider(t, id, sso.GuestsAll)
	e.markGuest(t, p, "guest", p.Alias)
	err := e.svc.Delete(ctx, &user.User{Sub: "guest"}, id)
	wantStatus(t, err, http.StatusConflict)
	if err.Error() != "Make somebody who is not a guest an owner first" {
		t.Errorf("wrong owner error: %v", err)
	}
	if got := e.svc.GuardToken(ctx, "guest"); got != "" {
		t.Errorf("guest token after refused removal: %q", got)
	}
	if d := e.svc.DiscoverGuest(ctx, "", p.Alias); !d.Found {
		t.Error("refused removal retired the provider")
	}
}

func TestSSOForeignUserSweepKeepsYoungAccounts(t *testing.T) {
	e := newSSOEnv(t)
	p := e.entraProvider(t, e.org(t, "Acme", "owner"), sso.GuestsInvited)
	e.kc.mu.Lock()
	for id, ts := range map[string]int64{"new": time.Now().Add(-time.Minute).UnixMilli(), "old": time.Now().Add(-11 * time.Minute).UnixMilli(), "no-timestamp": 0} {
		e.kc.users[id] = &fakeKCUser{email: id + "@partner.test", links: []string{p.Alias}, createdAt: ts}
	}
	e.kc.mu.Unlock()
	if err := e.svc.SweepForeignUsers(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	e.kc.mu.Lock()
	defer e.kc.mu.Unlock()
	if len(e.kc.users) != 1 || e.kc.users["new"] == nil {
		t.Fatalf("sweep left %d accounts, want only the young account", len(e.kc.users))
	}
}

// Once the provider is gone nothing finds the accounts it left behind, so its removal takes the foreign ones that hold
// nothing along, of any age, and does not end before it could check them.
func TestSSORemovalTakesRefusedAccountsAlong(t *testing.T) {
	e := newSSOEnv(t)
	ctx, actor := t.Context(), &user.User{Sub: "owner"}
	id := e.org(t, "Acme", actor.Sub)
	e.verified(t, id, "acme.test")
	p := e.entraProvider(t, id, sso.GuestsInvited)
	e.markGuest(t, p, "guest", p.Alias)
	young := time.Now().Add(-time.Minute).UnixMilli()
	e.kc.mu.Lock()
	e.kc.users = map[string]*fakeKCUser{
		"refused":     {email: "refused@partner.test", links: []string{p.Alias}, createdAt: young},
		"refused-old": {email: "old@partner.test", links: []string{p.Alias}},
		"guest":       {email: guestEmail, links: []string{p.Alias}, createdAt: young},
		"password":    {email: "password@partner.test", links: []string{p.Alias}, creds: 1, createdAt: young},
		"two-links":   {email: "two@partner.test", links: []string{p.Alias, "google"}, createdAt: young},
		"own-domain":  {email: "person@acme.test", links: []string{p.Alias}, createdAt: young},
		"other":       {email: "other@partner.test", links: []string{"google"}, createdAt: young},
	}
	e.kc.mu.Unlock()

	for _, refused := range []map[string]int{
		{"credentials": http.StatusForbidden}, {"credentials": http.StatusNotFound},
		{"federated-identity": http.StatusNotFound}, {"users": http.StatusNotFound}, // no answer is not an empty one
		{"credentials": http.StatusOK}, {"federated-identity": http.StatusOK}, {"users": http.StatusOK}, // null
	} {
		e.kc.mu.Lock()
		e.kc.userReads = refused
		e.kc.mu.Unlock()
		wantStatus(t, e.svc.Delete(ctx, actor, id), http.StatusBadGateway)
		e.kc.mu.Lock()
		if rep := e.kc.instances[p.Alias]; rep == nil || rep["enabled"] != false {
			t.Errorf("%v: the instance must be there and off: %v", refused, rep)
		}
		if len(e.kc.users) != 7 {
			t.Errorf("%v: accounts removed without a check: %d left", refused, len(e.kc.users))
		}
		e.kc.userReads = nil
		e.kc.mu.Unlock()
	}

	if err := e.svc.Delete(ctx, actor, id); err != nil {
		t.Fatal(err)
	}
	e.kc.mu.Lock()
	defer e.kc.mu.Unlock()
	if e.kc.instances[p.Alias] != nil {
		t.Error("the instance is still in Keycloak")
	}
	for _, sub := range []string{"refused", "refused-old"} {
		if e.kc.users[sub] != nil {
			t.Errorf("%s still holds its address", sub)
		}
	}
	for _, sub := range []string{"guest", "password", "two-links", "own-domain", "other"} {
		if e.kc.users[sub] == nil {
			t.Errorf("%s was removed", sub)
		}
	}
}

// A sweep of another replica that deletes an account while a removal reads the list would move the next page, and the
// account at its start would be left behind without a link.
func TestSSORemovalReadsItsAccountsAlone(t *testing.T) {
	e := newSSOEnv(t)
	ctx, actor := t.Context(), &user.User{Sub: "owner"}
	id := e.org(t, "Acme", actor.Sub)
	e.verified(t, id, "acme.test")
	p := e.entraProvider(t, id, sso.GuestsInvited)
	other := restartedSSOService(t, e, e.kc.URL)
	if err := other.SweepForeignUsers(ctx, nil); err != nil { // it has read the rules before the removal
		t.Fatal(err)
	}
	swept := false
	e.kc.mu.Lock()
	e.kc.users["old"] = &fakeKCUser{email: "a@partner.test", links: []string{p.Alias}}
	for i := range 999 {
		e.kc.users[fmt.Sprintf("own-%d", i)] = &fakeKCUser{email: fmt.Sprintf("m%03d@acme.test", i), links: []string{p.Alias}}
	}
	e.kc.users["refused"] = &fakeKCUser{email: "z@partner.test", links: []string{p.Alias}, createdAt: time.Now().UnixMilli()}
	e.kc.onPage = func(first int) {
		if first > 0 && !swept {
			swept = true
			if err := other.SweepForeignUsers(ctx, nil); err != nil {
				t.Errorf("a sweep beside a removal: %v", err)
			}
		}
	}
	e.kc.mu.Unlock()
	if err := e.svc.Delete(ctx, actor, id); err != nil {
		t.Fatal(err)
	}
	e.kc.mu.Lock()
	defer e.kc.mu.Unlock()
	if !swept || e.kc.users["old"] != nil || e.kc.users["refused"] != nil || len(e.kc.users) != 999 {
		t.Errorf("swept %t, %d accounts left, the refused one: %v", swept, len(e.kc.users), e.kc.users["refused"])
	}
}

// An operator deletes a user without the provider's lock. When that moves the list a removal reads, the removal ends
// before it deletes the provider, and the next one finds every account.
func TestSSORemovalNoticesAnAccountDeletedMeanwhile(t *testing.T) {
	for _, own := range []int{999, 1000} { // the refused account is the last of the first page, or alone on the second
		t.Run(fmt.Sprint(own), func(t *testing.T) {
			e := newSSOEnv(t)
			ctx, actor := t.Context(), &user.User{Sub: "owner"}
			id := e.org(t, "Acme", actor.Sub)
			e.verified(t, id, "acme.test")
			p := e.entraProvider(t, id, sso.GuestsInvited)
			operator, err := sso.NewKCAdmin(ssoIssuer, e.kc.URL+"/realms/customers", "proxcloud-idp-admin", "s")
			if err != nil {
				t.Fatal(err)
			}
			deleted := false
			e.kc.mu.Lock()
			for i := range own {
				e.kc.users[fmt.Sprintf("own-%d", i)] = &fakeKCUser{email: fmt.Sprintf("m%04d@acme.test", i), links: []string{p.Alias}}
			}
			e.kc.users["refused"] = &fakeKCUser{email: "z@partner.test", links: []string{p.Alias}}
			e.kc.onPage = func(first int) {
				if first > 0 && !deleted {
					deleted = true
					if err := operator.DeleteUser(ctx, "own-0"); err != nil {
						t.Error(err)
					}
				}
			}
			e.kc.mu.Unlock()
			wantStatus(t, e.svc.Delete(ctx, actor, id), http.StatusBadGateway)
			e.kc.mu.Lock()
			if rep := e.kc.instances[p.Alias]; !deleted || rep == nil || rep["enabled"] != false || e.kc.users["refused"] == nil {
				t.Errorf("deleted %t, the instance must be there and off: %v", deleted, rep)
			}
			e.kc.mu.Unlock()
			if err := e.svc.Delete(ctx, actor, id); err != nil {
				t.Fatal(err)
			}
			e.kc.mu.Lock()
			defer e.kc.mu.Unlock()
			if e.kc.instances[p.Alias] != nil || e.kc.users["refused"] != nil || len(e.kc.users) != own-1 {
				t.Errorf("%d accounts left, the refused one: %v", len(e.kc.users), e.kc.users["refused"])
			}
		})
	}
}

// A provider that could not be turned off still makes accounts: its removal does not begin to look for them.
func TestSSORemovalNeedsTheProviderOff(t *testing.T) {
	e := newSSOEnv(t)
	ctx, actor := t.Context(), &user.User{Sub: "owner"}
	id := e.org(t, "Acme", actor.Sub)
	e.verified(t, id, "acme.test")
	p := e.entraProvider(t, id, sso.GuestsInvited)
	read := false
	e.kc.mu.Lock()
	e.kc.users["refused"] = &fakeKCUser{email: "refused@partner.test", links: []string{p.Alias}}
	e.kc.onPage = func(int) { read = true }
	e.kc.putCode = http.StatusNotFound
	e.kc.mu.Unlock()
	wantStatus(t, e.svc.Delete(ctx, actor, id), http.StatusBadGateway)
	e.kc.mu.Lock()
	if read || e.kc.instances[p.Alias] == nil || e.kc.users["refused"] == nil {
		t.Errorf("the removal went on: list read %t, instance %v, account %v", read, e.kc.instances[p.Alias], e.kc.users["refused"])
	}
	e.kc.putCode = 0
	e.kc.mu.Unlock()
	if err := e.svc.Delete(ctx, actor, id); err != nil {
		t.Fatal(err)
	}
	e.kc.mu.Lock()
	defer e.kc.mu.Unlock()
	if e.kc.instances[p.Alias] != nil || e.kc.users["refused"] != nil {
		t.Errorf("left behind: instance %v, account %v", e.kc.instances[p.Alias], e.kc.users["refused"])
	}
}

// A reconcile that read the provider before its removal began does not turn it on again once the removal failed.
func TestSSOReconcileLeavesARetiredProviderOff(t *testing.T) {
	e := newSSOEnv(t)
	ctx, actor := t.Context(), &user.User{Sub: "owner"}
	id := e.org(t, "Acme", actor.Sub)
	p := e.entraProvider(t, id, sso.GuestsInvited)
	other := restartedSSOService(t, e, e.kc.URL)
	var removal error
	e.kc.mu.Lock()
	e.kc.userReads = map[string]int{"users": http.StatusForbidden}
	e.kc.onInstance = func() { removal = e.svc.Delete(ctx, actor, id) } // the reconcile has its list, not the lock
	e.kc.mu.Unlock()
	if err := other.Reconcile(ctx); err != nil {
		t.Errorf("reconcile beside a removal: %v", err)
	}
	wantStatus(t, removal, http.StatusBadGateway)
	e.kc.mu.Lock()
	if rep := e.kc.instances[p.Alias]; rep == nil || rep["enabled"] != false {
		t.Errorf("the provider is on again: %v", rep)
	}
	e.kc.userReads = nil
	e.kc.mu.Unlock()
	if err := e.svc.Delete(ctx, actor, id); err != nil {
		t.Errorf("the removal cannot be finished: %v", err)
	}
}

func TestSSOGuestDiscovery(t *testing.T) {
	e := newSSOEnv(t)
	ctx := t.Context()
	id := e.org(t, "Acme", "owner")
	other := e.org(t, "Other", "other-owner")
	e.verified(t, id, "acme.test")
	e.verified(t, other, "other.test")
	off := e.entraProvider(t, other, "")
	p := e.entraProvider(t, id, sso.GuestsInvited)
	for _, c := range []struct {
		token, email, orgID string
		duration            time.Duration
	}{
		{"guest-invite", guestEmail, id, time.Hour},
		{"expired", guestEmail, id, -time.Hour},
		{"own-domain", "member@acme.test", id, time.Hour},
		{"other-domain", "member@other.test", id, time.Hour},
		{"reserved", "member@ops.test", id, time.Hour},
		{"access-off", guestEmail, other, time.Hour},
	} {
		if _, err := e.db.C("organizationInvite").InsertOne(ctx, org.Invite{OrganizationID: c.orgID, Email: c.email, Token: c.token, ExpiresAt: time.Now().Add(c.duration)}); err != nil {
			t.Fatal(err)
		}
	}
	r := chi.NewRouter()
	sso.NewHandler(e.svc, nil, nil, ssoIssuer, nil).Routes(r)
	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/auth/sso/discover", strings.NewReader(body)))
		return w
	}
	inputs := []struct {
		body   string
		status int
		found  bool
	}{
		{`{"invitation":"guest-invite"}`, 200, true},
		{`{"invitation":"expired"}`, 200, false},
		{`{"invitation":"unknown"}`, 200, false},
		{`{"invitation":"own-domain"}`, 200, false},
		{`{"invitation":"other-domain"}`, 200, false},
		{`{"invitation":"reserved"}`, 200, false},
		{`{"invitation":"access-off"}`, 200, false},
		{fmt.Sprintf(`{"provider":%q}`, p.Alias), 200, true},
		{fmt.Sprintf(`{"provider":%q}`, off.Alias), 200, false},
		{`{"provider":"unknown"}`, 200, false},
		{fmt.Sprintf(`{"email":%q}`, guestEmail), 200, false},
		{`{"email":"m@acme.test"}`, 200, true},
		{`{}`, 200, false},
		{`{"email":"","invitation":"guest-invite"}`, 400, false},
		{`{"email":"m@acme.test","provider":"unknown"}`, 400, false},
		{`{"invitation":"guest-invite","provider":"unknown"}`, 400, false},
	}
	for i, c := range inputs {
		w := post(c.body)
		if w.Code != c.status {
			t.Errorf("form %d: status %d, want %d", i, w.Code, c.status)
		}
		if c.status != 200 {
			continue
		}
		var envelope httpx.Response[sso.Discovery]
		want := sso.Discovery{}
		if c.found {
			want = sso.Discovery{Found: true, Alias: p.Alias, ProviderName: p.ProviderName}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || envelope.Data == nil || *envelope.Data != want {
			t.Errorf("form %d: unexpected discovery response: %v", i, err)
		}
	}
	if err := e.svc.OperatorSetDisabled(ctx, "operator", id, true); err != nil {
		t.Fatal(err)
	}
	if d := e.svc.DiscoverGuest(ctx, "guest-invite", ""); d != (sso.Discovery{}) {
		t.Error("disabled provider was discoverable by invitation")
	}
	if d := e.svc.DiscoverGuest(ctx, "", p.Alias); d != (sso.Discovery{}) {
		t.Error("disabled provider was discoverable by alias")
	}
	for i := len(inputs); i < 30; i++ {
		if got := post(inputs[i%3].body).Code; got != http.StatusOK {
			t.Fatalf("request %d: status %d", i+1, got)
		}
	}
	for _, i := range []int{0, 7, 10} {
		if got := post(inputs[i].body).Code; got != http.StatusTooManyRequests {
			t.Errorf("form %d: over shared limit status %d, want 429", i, got)
		}
	}
}
