//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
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
	p := e.configure(t, orgID, func(r *sso.PutRequest) {
		r.DiscoveryURL = e.kc.URL + "/" + guestTenantID + "/v2.0/.well-known/openid-configuration"
	})
	p.GuestAccess = access
	if err := e.repo.SaveProvider(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	return p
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
			e.markGuest(t, p, "unbound", "")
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
	for _, c := range []string{"client_api_keys", "registry_tokens", "access_tokens"} {
		credentials[c] = map[string]string{}
		for _, sub := range []string{"guest", actor.Sub} {
			doc := pgdoc.M{"sub": sub, "projectId": proj}
			if c == "access_tokens" {
				doc = pgdoc.M{"projectId": proj, "principal": pgdoc.M{"type": "user", "id": sub}}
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
	first.Entra = &httpx.EntraClaims{Tenant: guestHomeID}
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
