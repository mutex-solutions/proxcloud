package project

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// signInVault keeps what it is sent, and a state for one use in the mount of
// one namespace, as OpenBao 2.7.4 does.
type signInVault struct {
	sync.Mutex
	rows    map[string]map[string]any // namespace + " " + path
	states  map[string][3]string      // namespace, role, nonce
	claims  map[string]any            // of the next ID token
	live    map[string]string         // accessor of each token that is not revoked
	issued  int
	started int
}

func (s *signInVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Lock()
	defer s.Unlock()
	ns, path := r.Header.Get("X-Vault-Namespace"), strings.TrimPrefix(r.URL.Path, "/v1/")
	key, in := ns+" "+path, map[string]any{"name": path[strings.LastIndex(path, "/")+1:]}
	if r.Method == "POST" {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	switch {
	case path == "auth/oidc/oidc/auth_url":
		s.started++
		state := fmt.Sprint("st_", s.started)
		s.states[state] = [3]string{ns, in["role"].(string), in["client_nonce"].(string)}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]string{"auth_url": "https://id.example.org/auth?state=" + state}})
	case path == "auth/oidc/oidc/callback":
		q := r.URL.Query()
		flow, ok := s.states[q.Get("state")]
		if ok && flow[0] == ns {
			delete(s.states, q.Get("state"))
		}
		if !ok || flow[0] != ns || flow[2] != q.Get("client_nonce") || q.Get("code") != "private-code" {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"errors":["OpenBao login failed. Expired or missing OAuth state."]}`)
			return
		}
		s.issued++
		token, accessor := fmt.Sprint("synthetic-token-", s.issued), fmt.Sprint("accessor-", s.issued)
		s.live[token] = accessor
		role, metadata := s.rows[ns+" auth/oidc/role/"+flow[1]], map[string]any{"role": flow[1]}
		for claim, key := range role["claim_mappings"].(map[string]any) {
			if value, ok := s.claims[claim]; ok {
				metadata[key.(string)] = value
			}
		}
		policies := role["token_policies"]
		json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": token, "accessor": accessor, "policies": policies, "token_policies": policies,
			"token_type": "service", "lease_duration": 3600, "renewable": true, "metadata": metadata}})
	case path == "auth/token/revoke-self":
		delete(s.live, r.Header.Get("X-Vault-Token"))
		w.WriteHeader(204)
	case path == "auth/token/revoke-accessor":
		maps.DeleteFunc(s.live, func(_, accessor string) bool { return accessor == in["accessor"] })
		w.WriteHeader(204)
	case r.Method == "POST":
		if path == "sys/auth/oidc" {
			key, in = ns+" sys/auth", map[string]any{"oidc/": in}
		}
		s.rows[key] = in
		w.WriteHeader(204)
	case s.rows[key] == nil:
		w.WriteHeader(404)
	default:
		json.NewEncoder(w).Encode(map[string]any{"data": s.rows[key]})
	}
}

// Two projects, each with its own namespace. Local and brokered people sign in
// through the real client and the real sign-in rules.
func TestVaultSignInSessionPostgres(t *testing.T) {
	ctx := t.Context()
	const issuer, provider = "https://id.example.org/realms/customers", "org-0123456789ab"
	bao := &signInVault{rows: map[string]map[string]any{}, states: map[string][3]string{}, live: map[string]string{}}
	client := revocationClient(t, bao)
	one, two := vaultNativeFixture(t), vaultNativeFixture(t)
	handlers := map[string]*Handler{}
	signIn := vault.SignIn{Issuer: issuer, ClientSecret: "synthetic-secret"}
	for _, f := range []nativeFixture{one, two} {
		b := f.scope.Namespace
		bao.rows[" sys/namespaces/"+b.Path] = map[string]any{"id": b.ID, "path": b.Path + "/", "custom_metadata": map[string]string{"pc_project": b.ProjectID, "pc_service": b.ServiceID}}
		for path, row := range map[string]map[string]any{"sys/mounts/secret": {"type": "kv", "options": map[string]string{"version": "2"}}, "sys/mounts/transit": {"type": "transit"}, "sys/auth": {},
			"secret/config": {"max_versions": 10, "cas_required": true, "delete_version_after": "0s"}, "transit/config/keys": {"disable_upsert": true}} {
			bao.rows[b.Path+" "+path] = row
		}
		n, err := client.VerifyNamespace(ctx, "parent", b)
		if err != nil || n.PrepareProjectPolicies(ctx, "parent") != nil {
			t.Fatal("setup", err)
		}
		if ok, err := f.db.C("users").SetByID(ctx, "u", pgdoc.M{"email": "member@example.org"}, nil); err != nil || !ok {
			t.Fatal(err)
		}
		now := time.Now()
		rules := sso.NewRepo(f.db)
		if err := rules.EnsureIndexes(ctx); err != nil {
			t.Fatal(err)
		}
		for table, row := range map[string]any{
			"org_identity_provider": sso.Provider{ID: "idp", OrganizationID: f.scope.Owner.Organization, Alias: provider, Protocol: "oidc", Enabled: true},
			"org_sso_domain":        sso.Domain{ID: "domain", Domain: "example.org", OrganizationID: f.scope.Owner.Organization, VerifiedDomain: "example.org", VerifiedAt: &now},
		} {
			if _, err := f.db.C(table).InsertOne(ctx, row); err != nil {
				t.Fatal(table, err)
			}
		}
		h := f.handler(client)
		orgs := org.NewRepo(f.db)
		h.SetVaultGuard(sso.NewService(rules, nil, nil, orgs, org.NewPolicy(orgs), user.NewRepo(f.db), h.audit, nil, nil, slog.Default(), sso.Options{MainIssuer: issuer}), "console")
		h.SetVaultSignIn(signIn)
		handlers[b.Path] = h
	}
	first, second := one.scope.Namespace.Path, two.scope.Namespace.Path
	if first == second {
		t.Fatal("one namespace")
	}
	const site, nonce = "pi-1234abcd", "nonce1"
	local := func() map[string]any {
		return map[string]any{"sub": "customer", "email": "member@example.org", "proxcloud_sso": "true"}
	}
	with := func(key string, value any) map[string]any {
		c := local()
		if c[key] = value; value == nil {
			delete(c, key)
		}
		return c
	}
	calm := func(h *Handler) *Handler { // the rate limit has its own test
		h.vaultRates.mu.Lock()
		h.vaultRates.buckets = nil
		h.vaultRates.mu.Unlock()
		return h
	}
	start := func(ns, role string) string {
		t.Helper()
		address, err := calm(handlers[ns]).VaultNativeSignIn(ctx, site, ns, role, "https://example.com/ui/vault/auth/oidc/oidc/callback?namespace="+ns, nonce)
		u, _ := url.Parse(address)
		if err != nil || u.Query().Get("state") == "" {
			t.Fatal("no sign-in", err)
		}
		return u.Query().Get("state")
	}
	finish := func(ns, state, nonce string, claims map[string]any) (string, vault.NativeSession, error) {
		bao.Lock()
		bao.claims = claims
		bao.Unlock()
		return calm(handlers[ns]).VaultNativeSignInFinish(ctx, site, ns, state, "private-code", nonce)
	}
	policy := func(ns, token string) string {
		s, err := calm(handlers[ns]).VaultNativeSession(ctx, site, ns, token)
		if err != nil {
			return err.Error()
		}
		return s.Policy
	}
	delivered := map[string]string{} // token to its namespace
	refuse := func(name, ns, state, nonce string, claims map[string]any, want error) {
		t.Helper()
		if token, _, err := finish(ns, state, nonce, claims); err != want || token != "" {
			t.Errorf("%s: %v, want %v", name, err, want)
		}
		bao.Lock()
		defer bao.Unlock()
		if got := slices.Sorted(maps.Keys(bao.live)); !slices.Equal(got, slices.Sorted(maps.Keys(delivered))) {
			t.Errorf("%s: usable tokens %v", name, got)
		}
		for _, f := range []nativeFixture{one, two} {
			sessions := 0
			for _, owner := range delivered {
				if owner == f.scope.Namespace.Path {
					sessions++
				}
			}
			if n, err := f.db.C(vaultSessionTable).Count(ctx, pgdoc.M{"human.client": vault.SignInClient}); err != nil || int(n) != sessions {
				t.Errorf("%s: %d sessions, want %d %v", name, n, sessions, err)
			}
		}
	}

	brokered := with("idp", provider)
	for _, tc := range []struct {
		ns, role, policy string
		claims           map[string]any
	}{{first, "", "pc-kv-cli-read", local()}, {second, "writer", "pc-kv-cli-write", brokered}} {
		state := start(tc.ns, tc.role)
		other := map[string]string{first: second, second: first}[tc.ns]
		refuse("state of another namespace", other, state, nonce, tc.claims, vault.ErrDenied)
		token, session, err := finish(tc.ns, state, nonce, tc.claims)
		if err != nil || session.Policy != tc.policy || time.Until(session.Expires) > time.Hour || policy(tc.ns, token) != tc.policy {
			t.Fatal("no usable session", err, session)
		}
		delivered[token] = tc.ns
		if policy(other, token) != vault.ErrDenied.Error() {
			t.Error("token of another namespace")
		}
		refuse("replay", tc.ns, state, nonce, tc.claims, vault.ErrDenied)
	}
	var row vaultSessionRow
	for token, ns := range delivered {
		f := map[string]nativeFixture{first: one, second: two}[ns]
		if ok, err := f.db.C(vaultSessionTable).Get(ctx, appDigest(token), &row); err != nil || !ok || row.Scope != f.scope || row.Human.Issuer != issuer || row.Human.Subject != "customer" || (row.Human.IdP == provider) != (ns == second) {
			t.Error("wrong session record", ok, err)
		}
	}

	refuse("wrong nonce", first, start(first, ""), "nonce2", local(), vault.ErrDenied)
	refuse("no nonce", first, start(first, ""), "", local(), vault.ErrDenied)
	refuse("unknown state", first, "st_none", nonce, local(), vault.ErrDenied)
	for _, claim := range []string{"sub", "email", "proxcloud_sso"} {
		refuse("without "+claim, first, start(first, ""), nonce, with(claim, nil), vault.ErrDenied)
	}
	refuse("a stranger", first, start(first, ""), nonce, with("sub", "stranger"), vault.ErrDenied)
	refuse("another provider", first, start(first, ""), nonce, with("idp", "org-ffffffffffff"), vault.ErrDenied)
	outside := with("idp", provider)
	outside["email"] = "member@example.net"
	refuse("address outside the provider's domain", first, start(first, ""), nonce, outside, vault.ErrDenied)

	state := start(first, "")
	bao.rows[first+" auth/oidc/config"]["oidc_discovery_url"] = "https://old.example.org"
	issued := bao.issued
	refuse("another issuer", first, state, nonce, local(), vault.ErrDenied)
	if bao.issued != issued {
		t.Error("code sent to another issuer")
	}

	// Neither the session nor its audit record can be missing.
	for table, check := range map[string]string{`"auditEvent"`: `doc->>'outcome' <> 'SUCCESS'`, vaultSessionTable: `false`} {
		state := start(first, "")
		if _, err := one.db.Pool.Exec(ctx, `ALTER TABLE `+table+` ADD CONSTRAINT no_row CHECK (`+check+`) NOT VALID`); err != nil {
			t.Fatal(err)
		}
		refuse("without "+table, first, state, nonce, local(), vault.ErrUnavailable)
		if _, err := one.db.Pool.Exec(ctx, `ALTER TABLE `+table+` DROP CONSTRAINT no_row`); err != nil {
			t.Fatal(err)
		}
	}

	// The rights at the end of the sign-in count, not those at its start.
	members := one.db.C("organization_members")
	usable := func(want string) {
		t.Helper()
		for token, ns := range delivered {
			if got := policy(ns, token); ns == first && got != want {
				t.Errorf("session: %s, want %s", got, want)
			}
		}
	}
	state = start(first, "")
	reduced := one.member
	reduced.Roles = []string{rbac.RoleMember}
	if ok, err := members.Replace(ctx, reduced.ID, reduced); err != nil || !ok {
		t.Fatal(err)
	}
	refuse("reduced role", first, state, nonce, local(), vault.ErrDenied)
	usable(vault.ErrDenied.Error())
	if ok, err := members.Replace(ctx, one.member.ID, one.member); err != nil || !ok {
		t.Fatal(err)
	}
	usable("pc-kv-cli-read")
	state = start(first, "")
	if err := handlers[first].users.MarkDeleting(ctx, "u"); err != nil {
		t.Fatal(err)
	}
	usable(vault.ErrDenied.Error())
	refuse("account deletion started", first, state, nonce, local(), vault.ErrDenied)
	if _, err := one.db.C("users").SetByID(ctx, "u", nil, []string{"deletingAt"}); err != nil {
		t.Fatal(err)
	}
	state = start(first, "")
	if _, err := members.DeleteByID(ctx, one.member.ID); err != nil {
		t.Fatal(err)
	}
	refuse("removed member", first, state, nonce, local(), vault.ErrDenied)
	usable(vault.ErrDenied.Error())

	// A portal request with a token of this client is not a native session.
	h := handlers[second]
	rc := &httpx.RequestContext{Sub: "customer", Issuer: issuer, Azp: vault.SignInClient, SSOScope: true, Email: "member@example.org", EmailVerified: true}
	if h.vaultGuard(ctx, rc) != nil || h.vaultGuard(httpx.WithRC(ctx, rc), rc) != vault.ErrDenied {
		t.Error("portal accepts the client of the sign-in")
	}
	state = start(second, "")
	h.SetVaultSignIn(vault.SignIn{})
	refuse("switched off", second, state, nonce, local(), vault.ErrNotFound)
	for token, ns := range delivered {
		if policy(ns, token) != vault.ErrDenied.Error() {
			t.Error("session outlives the sign-in client")
		}
	}

	for _, f := range []nativeFixture{one, two} {
		if n, err := f.db.C("auditEvent").Count(ctx, pgdoc.M{"action": vaultNativeOIDC, "outcome": audit.OutcomeSuccess, "requestInterface": "VAULT_NATIVE", "actor.id": "customer", "actor.displayName": "Sam Lee"}); err != nil || n != 1 {
			t.Error("sign-ins without an audit record", n, err)
		}
		var stored int
		if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM "auditEvent" WHERE doc::text ~ 'private-code|synthetic|st_|nonce|accessor'`).Scan(&stored); err != nil || stored != 0 {
			t.Error("audit holds a code, state or token", stored, err)
		}
	}
}
