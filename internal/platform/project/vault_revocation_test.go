package project

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

type revocationGate struct {
	*runtimeGateFixture
	client *vault.Client
}

func (g revocationGate) WithVaultProvisioner(_ context.Context, _ *platformlife.Installation, use func(*vault.Client, string) error) error {
	return use(g.client, "parent")
}
func (g revocationGate) VaultNativeReady(context.Context, *platformlife.Installation) error {
	return nil
}
func (g revocationGate) VaultUIReady(context.Context, *platformlife.Installation) bool { return false }

func (g revocationGate) WithVaultGrantChange(ctx context.Context, _, _, _, _ string, _ platformlife.VaultFenceEntry, prepare, apply func(context.Context, *platformlife.Installation, bool) error) error {
	if err := prepare(ctx, &g.in, true); err != nil {
		return err
	}
	return apply(ctx, &g.in, true)
}

// Exercise the real pinned client on a loopback address, never a configured site.
func revocationClient(t *testing.T, handler http.Handler) *vault.Client {
	t.Helper()
	s := httptest.NewUnstartedServer(handler)
	s.Listener.Close()
	// The client fixes the private port. Vary the loopback IP across test runs.
	ip := netip.AddrFrom4([4]byte{127, 0, byte(time.Now().UnixNano() >> 8), 1})
	var err error
	s.Listener, err = net.Listen("tcp4", netip.AddrPortFrom(ip, 9445).String())
	if err != nil {
		t.Fatal(err)
	}
	s.StartTLS()
	t.Cleanup(s.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	der, err := x509.MarshalPKCS8PrivateKey(s.TLS.Certificates[0].PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	client, err := vault.New(s.Certificate().DNSNames[0], ip, cert, cert, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func TestVaultRevocationsPostgres(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx := t.Context()
	v, g, owner, f := runtimeFixture()
	v.db = db
	if _, err := resolveVaultBinding(ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	scope, quota, err := v.appScope(ctx, g.target, owner.Organization, &g.in)
	if err != nil {
		t.Fatal(err)
	}
	v.quota = func(context.Context, string, vaultSite) (*vaultQuota, error) { return quota, nil }
	// Each login has its own role, SecretID and accessor.
	handle := func(kind, id string) string {
		return strings.Repeat(kind, 8) + "-" + id[:4] + "-" + id[4:8] + "-" + id[8:12] + "-" + id[12:]
	}
	var revokes, issued, roleDeletes, policyDeletes atomic.Int32
	logins, sessions := db.C(vaultLoginTable), db.C(vaultSessionTable)
	rows := map[string]any{
		"sys/namespaces/" + scope.Namespace.Path: map[string]any{"id": scope.Namespace.ID, "path": scope.Namespace.Path + "/", "custom_metadata": map[string]string{"pc_project": scope.Namespace.ProjectID, "pc_service": scope.Namespace.ServiceID}},
		"sys/mounts/secret":                      map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":                     map[string]string{"type": "transit"},
		"secret/config":                          map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":                    map[string]bool{"disable_upsert": true},
		"sys/auth":                               map[string]any{"approle/": map[string]string{"type": "approle"}},
	}
	var mu sync.Mutex
	var metadata map[string]string
	accessors := map[string]bool{}
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		var in map[string]any
		if r.Method == "POST" && json.NewDecoder(r.Body).Decode(&in) != nil {
			t.Error("invalid request")
		}
		const role = "auth/approle/role/pc-app-"
		const policy = "sys/policies/acl/pc-app-"
		var login, roleID, accessor string
		if rest, ok := strings.CutPrefix(path, role); ok {
			login = rest[:24]
			roleID, accessor = handle("a", login), handle("c", login)
		}
		switch {
		case path == "auth/token/revoke-accessor":
			if in["accessor"] != "session-accessor" {
				t.Error("wrong accessor")
			}
			if revokes.Add(1) < 3 {
				w.WriteHeader(503)
				return
			}
		case r.Method == "GET":
			data := rows[path]
			if strings.HasSuffix(path, "/role-id") {
				data = map[string]string{"role_id": roleID}
			}
			if data == nil {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		case r.Method == "DELETE" && strings.HasPrefix(path, role):
			var saved vaultLogin
			if ok, err := logins.Get(ctx, login, &saved); err != nil || !ok || saved.State != loginBlocked ||
				(saved.Role != "" || saved.Accessor != "" || saved.RoleDeleting) && (saved.Role != roleID || saved.Kind == "" && saved.Accessor != accessor || !saved.RoleDeleting) {
				t.Error("role DELETE without durable ownership checkpoint")
			}
			delete(rows, path)
			delete(accessors, accessor)
			roleDeletes.Add(1)
			panic(http.ErrAbortHandler) // applied, but no reply
		case r.Method == "DELETE" && strings.HasPrefix(path, policy):
			delete(rows, path)
			policyDeletes.Add(1)
		case strings.HasSuffix(path, "/secret-id"):
			if json.Unmarshal([]byte(in["metadata"].(string)), &metadata) != nil {
				t.Error("bad metadata")
			}
			issued.Add(1)
			accessors[accessor] = true
			fmt.Fprintf(w, `{"data":{"secret_id":%q,"secret_id_accessor":%q,"secret_id_ttl":86400}}`, handle("b", login), accessor)
			return
		case strings.HasSuffix(path, "/secret-id-accessor/lookup"):
			created := time.Now()
			json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"metadata": metadata, "secret_id_accessor": accessor, "creation_time": created, "expiration_time": created.Add(24 * time.Hour)}})
			return
		case strings.HasSuffix(path, "/secret-id-accessor/destroy"):
			if in["secret_id_accessor"] != accessor {
				t.Error("wrong credential")
			}
			if !accessors[accessor] {
				w.WriteHeader(500) // as OpenBao does, not 404
				return
			}
			delete(accessors, accessor)
		case strings.HasPrefix(path, policy):
			in["name"] = strings.TrimPrefix(path, "sys/policies/acl/")
			rows[path] = in
		case strings.HasPrefix(path, role):
			rows[path] = in
		default:
			t.Error("unexpected operation")
		}
		w.WriteHeader(204)
	}))
	gate := revocationGate{g, client}
	v.access, v.login = gate, gate
	h := Handler{vaultProvider: &v}
	a := vaultAudit{event: audit.ClientUserEvent("owner", ""), log: func(context.Context, audit.AuditEvent) error { return nil }}
	a.event.OrganizationID = owner.Organization
	if _, err := db.C("organization_members").InsertOne(ctx, pgdoc.M{"organizationId": owner.Organization, "sub": "owner"}); err != nil {
		t.Fatal(err)
	}

	t.Run("session blocked just after a pass", func(t *testing.T) {
		h.RetryVaultRevocations(ctx)
		s := vaultSessionRow{ID: appDigest(vaultRandomID()), PublicID: vaultRandomID(), Kind: vaultAppSession, LoginID: vaultRandomID(), Scope: scope, Accessor: "session-accessor", Expires: time.Now().Add(5 * time.Minute)}
		if err := v.commitSession(ctx, s, &a); err != nil {
			t.Fatal(err)
		}
		if _, err := v.manageSessions(ctx, g.target, vaultRequest{action: vaultSessionRevoke, sessionID: s.PublicID}, &a); err == nil || revokes.Load() != 1 {
			t.Fatal("first revoke should fail")
		}
		// An older release authorizes any row stored under the token digest, ignores the
		// blocked field and prunes every expired row of the binding.
		blocked := "blocked:" + s.ID
		if found, err := sessions.Exists(ctx, pgdoc.M{"_id": s.ID}); err != nil || found {
			t.Fatal("an older replica still accepts the revoked token")
		}
		h.RetryVaultRevocations(ctx)
		if revokes.Load() != 2 {
			t.Fatal("no retry during token lifetime")
		}
		if ok, err := sessions.SetByID(ctx, blocked, pgdoc.M{"tokenEnd": time.Now().Add(-time.Second)}, nil); err != nil || !ok {
			t.Fatal("cannot shorten portal expiry")
		}
		if _, err := sessions.DeleteMany(ctx, pgdoc.M{"scope.id": scope.ID, "expires": pgdoc.M{"$lte": time.Now().UTC()}}); err != nil {
			t.Fatal(err)
		}
		if found, err := sessions.Exists(ctx, pgdoc.M{"_id": blocked}); err != nil || !found {
			t.Fatal("an older replica pruned the blocked accessor")
		}
		next := s
		next.ID, next.PublicID, next.Accessor = appDigest(vaultRandomID()), vaultRandomID(), "other-accessor"
		if err := v.commitSession(ctx, next, &a); err != nil {
			t.Fatal(err)
		}
		h.RetryVaultRevocations(ctx)
		if found, err := sessions.Exists(ctx, pgdoc.M{"_id": blocked}); err != nil || found || revokes.Load() != 3 {
			t.Fatal("lost the blocked accessor at portal expiry or failed to finish cleanup")
		}
		if ok, err := sessions.SetByID(ctx, next.ID, pgdoc.M{"blocked": true, "tokenEnd": time.Now().Add(-6 * time.Minute)}, nil); err != nil || !ok {
			t.Fatal("cannot set upstream expiry")
		}
		h.RetryVaultRevocations(ctx)
		if found, err := sessions.Exists(ctx, pgdoc.M{"_id": next.ID}); err != nil || found || revokes.Load() != 3 {
			t.Fatal("retried beyond the hard token lifetime")
		}
	})

	t.Run("only the successful audit activates a staged login", func(t *testing.T) {
		a := a
		q := vaultRequest{action: vaultAppCreate, path: "orders/db", appName: "reports", days: 1, appEpoch: "epoch"}
		if err := db.WithTryAdvisoryLock(ctx, "vault:"+scope.ID, func(c context.Context) error {
			if _, err := v.manageApps(c, g.target, q, f, &a); err != nil || a.staged == nil {
				t.Fatal("failed to stage", err)
			}
			return a.staged.commit(c, &a)
		}); err != nil || !a.committed {
			t.Fatal("activation failed", err)
		}
		var saved vaultLogin
		if ok, err := logins.Get(ctx, a.item, &saved); err != nil || !ok || !saved.active(time.Now()) {
			t.Fatal("audited login not active")
		}
	})

	t.Run("Kubernetes login", func(t *testing.T) {
		a := a
		locked := func(q vaultRequest) (vaultAnswer, error) {
			var answer vaultAnswer
			err := db.WithTryAdvisoryLock(ctx, "vault:"+scope.ID, func(c context.Context) (err error) {
				a.staged = nil
				if answer, err = v.manageApps(c, g.target, q, f, &a); err == nil && a.staged != nil {
					err = a.staged.commit(c, &a)
				}
				return err
			})
			return answer, err
		}
		account := vaultWorkload{ClusterID: "row-1", ServiceID: "k8s", ExternalID: "pc-c-1", ClusterUID: "uid-cluster", Namespace: "shop", NamespaceUID: "uid-ns", ServiceAccount: "eso", AccountUID: "uid-eso"}
		g.in.Spec.Vault = &platformlife.VaultSpec{Host: "vault.example.test"}
		q := vaultRequest{action: vaultAppCreate, path: "orders/db", appName: "eso", days: 30, appEpoch: "epoch", esoFields: []string{"username", "db.password"},
			workload: vaultWorkload{ClusterID: "row-1", Namespace: "shop", ServiceAccount: "eso"}}
		for _, refused := range []error{vault.ErrNotFound, vault.ErrUnavailable} {
			q.readWorkload = func(context.Context) (vaultWorkload, error) { return vaultWorkload{}, refused }
			if _, err := locked(q); err != refused {
				t.Fatal("enrolled an account that was not read", err)
			}
		}
		if n, err := logins.Count(ctx, pgdoc.M{"name": "eso"}); err != nil || n != 0 {
			t.Fatal("refused enrolment left a grant", n, err)
		}
		q.readWorkload = func(context.Context) (vaultWorkload, error) { return account, nil }
		metadata = nil
		answer, err := locked(q)
		if err != nil || metadata != nil {
			t.Fatal("not enrolled, or a SecretID was issued", err)
		}
		made, _ := json.Marshal(answer())
		var saved vaultLogin
		if ok, err := logins.Get(ctx, a.item, &saved); err != nil || !ok || saved.Workload != account || saved.Audience != loginAudience(saved.ID) || !saved.active(time.Now()) || !saved.matches(scope, quota) {
			t.Fatal("wrong record", err)
		}
		if saved.Expires.Before(time.Now().AddDate(0, 0, 29)) || saved.Expires.After(time.Now().AddDate(0, 0, 30)) {
			t.Fatal("wrong lifetime", saved.Expires)
		}
		want, _ := json.Marshal(vaultLoginView{ID: saved.ID, Name: "eso", Path: "orders/db", State: loginActive, Expires: saved.Expires, Policy: saved.Grant.ACL(saved.Path), Kubernetes: &vaultKubernetesView{
			ClusterID: "row-1", Namespace: "shop", ServiceAccount: "eso", Role: saved.ID, Audience: saved.Audience, VaultNamespace: scope.Namespace.Path}})
		var result vaultLoginView
		if err := json.Unmarshal(made, &result); err != nil || result.Kubernetes == nil {
			t.Fatal("missing Kubernetes login", err)
		}
		yml := result.Kubernetes.ESOYAML
		result.Kubernetes.ESOYAML = ""
		if metadata, _ := json.Marshal(result); string(metadata) != string(want) || strings.Contains(string(made), handle("a", saved.ID)) || strings.Contains(string(made), "uid-") {
			t.Fatal("wrong answer")
		}
		decoder := yaml.NewDecoder(strings.NewReader(yml))
		name := "proxcloud-vault-" + saved.ID
		for kind, spec := range []map[string]any{
			{"provider": map[string]any{"vault": map[string]any{
				"server": "https://vault.example.test", "namespace": scope.Namespace.Path, "path": "secret", "version": "v2",
				"auth": map[string]any{"kubernetes": map[string]any{"role": saved.ID, "mountPath": "kubernetes",
					"serviceAccountRef": map[string]any{"name": "eso", "audiences": []any{name}}}},
			}}},
			{"refreshPolicy": "Periodic", "refreshInterval": "1m", "secretStoreRef": map[string]any{"kind": "SecretStore", "name": name},
				"target": map[string]any{"name": name, "creationPolicy": "Owner", "deletionPolicy": "Retain"},
				"data": []any{
					map[string]any{"secretKey": "username", "remoteRef": map[string]any{"key": "orders/db", "property": "username"}},
					map[string]any{"secretKey": "db.password", "remoteRef": map[string]any{"key": "orders/db", "property": "db.password"}},
				}},
		} {
			var obj map[string]any
			expected := map[string]any{"apiVersion": "external-secrets.io/v1", "kind": []string{"SecretStore", "ExternalSecret"}[kind],
				"metadata": map[string]any{"name": name, "namespace": "shop"}, "spec": spec}
			if err := decoder.Decode(&obj); err != nil || !reflect.DeepEqual(obj, expected) {
				t.Fatalf("wrong %s in enrollment response: %v", expected["kind"], err)
			}
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			t.Fatal("expected exactly two objects", err)
		}
		list, err := locked(vaultRequest{action: vaultAppList, appEpoch: "epoch"})
		if err != nil {
			t.Fatal(err)
		}
		if listed, _ := json.Marshal(list()); !strings.Contains(string(listed), string(want)) {
			t.Fatal("the list lost it", string(listed))
		}
		if _, err := locked(q); err != vault.ErrConflict {
			t.Fatal("a repeated request made a second grant", err)
		}
		before := issued.Load()
		if _, err := locked(vaultRequest{action: vaultAppReplace, loginID: saved.ID, appEpoch: "epoch"}); err != vault.ErrConflict || issued.Load() != before {
			t.Fatal("a Kubernetes login got a SecretID", err)
		}
		// The role DELETE loses its reply here; maintenance finishes the rest.
		if _, err := locked(vaultRequest{action: vaultAppRevoke, loginID: saved.ID}); err == nil {
			t.Fatal("revoked with an unproven role")
		}
		if ok, err := logins.Get(ctx, saved.ID, &saved); err != nil || !ok || saved.active(time.Now()) || saved.State != loginBlocked {
			t.Fatal("not blocked at once", err)
		}
		h.RetryVaultRevocations(ctx)
		if ok, err := logins.Get(ctx, saved.ID, &saved); err != nil || !ok || saved.State != loginRevoked || roleDeletes.Load() != 1 || policyDeletes.Load() != 1 {
			t.Fatal("role or policy left behind", saved.State, err)
		}
		if n, err := logins.Count(ctx, pgdoc.M{"name": "reports", "state": loginActive}); err != nil || n != 1 {
			t.Fatal("another login was touched", err)
		}
	})

	for _, by := range []string{"maintenance", "revoke"} {
		t.Run("failed first handle write recovered by "+by, func(t *testing.T) {
			a := a
			roleDeletes.Store(0)
			policyDeletes.Store(0)
			if _, err := db.Pool.Exec(ctx, `ALTER TABLE vault_logins ADD CONSTRAINT no_handles CHECK (doc->>'role' = '') NOT VALID`); err != nil {
				t.Fatal(err)
			}
			locked := func(q vaultRequest) error {
				return db.WithTryAdvisoryLock(ctx, "vault:"+scope.ID, func(c context.Context) error {
					_, err := v.manageApps(c, g.target, q, f, &a)
					return err
				})
			}
			err := locked(vaultRequest{action: vaultAppCreate, path: "orders/db", appName: by, days: 1, appEpoch: "epoch"})
			if _, dropErr := db.Pool.Exec(ctx, `ALTER TABLE vault_logins DROP CONSTRAINT no_handles`); dropErr != nil {
				t.Fatal(dropErr)
			}
			id := a.item
			var saved vaultLogin
			if ok, getErr := logins.Get(ctx, id, &saved); err == nil || a.staged != nil || getErr != nil || !ok || saved.State != loginAuthorized || saved.Role != "" {
				t.Fatal("handle write did not fail before its commit", err)
			}
			// The first attempt loses the reply of the role DELETE.
			if by == "revoke" {
				if locked(vaultRequest{action: vaultAppRevoke, loginID: id}) == nil {
					t.Fatal("revoked with an unproven role")
				}
			} else {
				h.RetryVaultRevocations(ctx)
			}
			if ok, err := logins.Get(ctx, id, &saved); err != nil || !ok || saved.State != loginBlocked || roleDeletes.Load() != 1 || policyDeletes.Load() != 0 {
				t.Fatal("interrupted issuance not blocked for cleanup")
			}
			h.RetryVaultRevocations(ctx)
			if ok, err := logins.Get(ctx, id, &saved); err != nil || !ok || saved.State != loginRevoked || roleDeletes.Load() != 1 || policyDeletes.Load() != 1 {
				t.Fatal("role or policy of the interrupted issuance left behind")
			}
		})
	}

	t.Run("replacement", func(t *testing.T) {
		a := a
		manage := func(q vaultRequest) (vaultAnswer, error) {
			a.staged, a.committed, q.appEpoch = nil, false, "epoch"
			var answer vaultAnswer
			err := db.WithTryAdvisoryLock(ctx, "vault:"+scope.ID, func(c context.Context) (err error) {
				if answer, err = v.manageApps(c, g.target, q, f, &a); err == nil && a.staged != nil {
					err = a.staged.commit(c, &a)
				}
				return err
			})
			return answer, err
		}
		get := func(id string) (l vaultLogin) {
			t.Helper()
			if ok, err := logins.Get(ctx, id, &l); err != nil || !ok {
				t.Fatal("login lost", err)
			}
			return l
		}
		signIn := func(l vaultLogin) string {
			t.Helper()
			s := vaultSessionRow{ID: appDigest(vaultRandomID()), PublicID: vaultRandomID(), Kind: vaultAppSession, LoginID: l.ID, Credential: l.Credential, Item: l.Item, Scope: scope, Accessor: "session-accessor", Expires: time.Now().Add(5 * time.Minute)}
			login := a
			login.event.Action = "VAULT_APP_LOGIN"
			if err := v.commitSession(ctx, s, &login); err != nil {
				t.Fatal(err)
			}
			return s.ID
		}
		reads := func(l vaultLogin, session string) bool {
			var s vaultSessionRow
			ok, err := sessions.Get(ctx, session, &s)
			return err == nil && ok && s.allows(l, time.Now())
		}
		if _, err := manage(vaultRequest{action: vaultAppCreate, path: "orders/db", appName: "checkout", days: 1}); err != nil {
			t.Fatal(err)
		}
		old := get(a.item)
		var others int
		if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM vault_logins WHERE doc->>'state' <> 'revoked'`).Scan(&others); err != nil {
			t.Fatal(err)
		}
		for i := others; i < 20; i++ {
			filler := old
			filler.ID, filler.Credential, filler.Name = vaultRandomID(), vaultRandomID(), fmt.Sprintf("filler-%d", i)
			if _, err := logins.InsertOne(ctx, filler); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := manage(vaultRequest{action: vaultAppCreate, path: "orders/db", appName: "one-more", days: 1}); err != vault.ErrConflict {
			t.Fatal("created a 21st login", err)
		}
		if !get(old.ID).LastUsed.IsZero() {
			t.Fatal("unused login has a last use")
		}
		oldSession := signIn(old)
		before := issued.Load()
		answer, err := manage(vaultRequest{action: vaultAppReplace, loginID: old.ID, overlapHours: 2})
		if err != nil {
			t.Fatal("replacement at the limit", err)
		}
		next, was := get(a.item), get(old.ID)
		out := answer().(map[string]any)
		deadline, _ := out["previousExpiresAt"].(time.Time)
		if out["secretId"] != handle("b", next.ID) || next.ID == old.ID || next.Name != old.Name || next.Path != old.Path || !next.active(time.Now()) ||
			!deadline.Equal(was.Expires) || time.Until(deadline) > 2*time.Hour || time.Until(deadline) < 2*time.Hour-time.Minute || was.LastUsed.IsZero() {
			t.Fatal("wrong replacement pair")
		}
		newSession := signIn(next)
		if !reads(was, oldSession) || !reads(next, newSession) || was.active(deadline) || !next.active(deadline) {
			t.Fatal("overlap does not end at the deadline")
		}
		for _, id := range []string{old.ID, next.ID} { // a lost response is never replayed
			if _, err := manage(vaultRequest{action: vaultAppReplace, loginID: id}); err != vault.ErrConflict {
				t.Fatal("second replacement during the overlap", err)
			}
		}
		if issued.Load() != before+1 {
			t.Fatal("minted a second credential")
		}
		list, err := manage(vaultRequest{action: vaultAppList})
		if err != nil {
			t.Fatal(err)
		}
		view := list().(vaultAppListView)
		if len(view.Logins) != 21 || view.CanCreateApp {
			t.Fatal("overlap changed the login limit")
		}
		for _, l := range view.Logins {
			if pair := l.ID == old.ID || l.ID == next.ID; l.CanReplace == pair || l.ID == old.ID && (l.ReplacedBy != next.ID || l.ExpiryWarningDays != 0) {
				t.Fatal("wrong replacement offer", l.Name)
			}
		}
		h.RetryVaultRevocations(ctx)
		if get(old.ID) != was {
			t.Fatal("maintenance cut the overlap")
		}
		// The deadline passes.
		if ok, err := logins.SetByID(ctx, old.ID, pgdoc.M{"expires": time.Now().UTC().Add(-time.Second)}, nil); err != nil || !ok {
			t.Fatal(err)
		}
		if reads(get(old.ID), oldSession) || !reads(next, newSession) {
			t.Fatal("old session outlived the deadline, or the replacement stopped")
		}
		mu.Lock()
		delete(accessors, handle("c", old.ID)) // OpenBao tidies an expired SecretID and its accessor away
		mu.Unlock()
		deletes := roleDeletes.Load()
		for range 3 { // the reply of the first role DELETE is lost
			h.RetryVaultRevocations(ctx)
		}
		if get(old.ID).State != loginRevoked || get(next.ID).State != loginActive || !reads(next, newSession) || roleDeletes.Load() != deletes+1 {
			t.Fatal("cleanup did not revoke exactly the old credential")
		}
		if left, err := sessions.Count(ctx, pgdoc.M{"loginId": old.ID}); err != nil || left != 0 {
			t.Fatal("old session left")
		}
		// No overlap: the old credential stops with the commit, whatever the cleanup does.
		if _, err := manage(vaultRequest{action: vaultAppReplace, loginID: next.ID}); err != nil {
			t.Fatal(err)
		}
		last := get(a.item)
		if cut := get(next.ID); cut.State != loginBlocked || reads(cut, newSession) || !last.active(time.Now()) {
			t.Fatal("immediate cut left the old credential")
		}
		h.RetryVaultRevocations(ctx)
		if get(next.ID).State != loginRevoked || get(last.ID) != last || issued.Load() != before+2 {
			t.Fatal("unfinished cut")
		}
		// Without its audit row the replacement is discarded and the old credential is untouched.
		a.log = func(context.Context, audit.AuditEvent) error { return vault.ErrUnavailable }
		if _, err := manage(vaultRequest{action: vaultAppReplace, loginID: last.ID, overlapHours: 1}); err == nil || get(last.ID) != last {
			t.Fatal("unaudited replacement changed the old credential")
		}
		if _, err := db.Pool.Exec(ctx, `DELETE FROM vault_logins`); err != nil {
			t.Fatal(err)
		}
	})
	roleDeletes.Store(0)
	policyDeletes.Store(0)

	t.Run("discard after audit failure and rotate past unavailable sites", func(t *testing.T) {
		q := vaultRequest{action: vaultAppCreate, path: "orders/db", appName: "orders", days: 1, appEpoch: "epoch"}
		a.log = func(context.Context, audit.AuditEvent) error { return vault.ErrUnavailable }
		if err := db.WithTryAdvisoryLock(ctx, "vault:"+scope.ID, func(c context.Context) error {
			if _, err := v.manageApps(c, g.target, q, f, &a); err != nil || a.staged == nil {
				t.Fatal("failed to stage", err)
			}
			if a.staged.commit(c, &a) == nil {
				t.Fatal("activated without audit")
			}
			a.staged.discard(c)
			return nil
		}); err != nil || roleDeletes.Load() != 1 || policyDeletes.Load() != 0 {
			t.Fatal("discard did not stop at lost role DELETE", err)
		}
		bad := scope
		bad.Owner.Installation = "pi-deadbeef"
		for i := range 32 {
			if _, err := logins.InsertOne(ctx, vaultLogin{ID: fmt.Sprintf("%024x", i), Scope: bad, State: loginBlocked}); err != nil {
				t.Fatal(err)
			}
		}
		h.RetryVaultRevocations(ctx)
		if policyDeletes.Load() != 0 {
			t.Fatal("unbounded first batch")
		}
		h.RetryVaultRevocations(ctx)
		var saved vaultLogin
		if ok, err := logins.Get(ctx, a.item, &saved); err != nil || !ok || saved.State != loginRevoked || roleDeletes.Load() != 1 || policyDeletes.Load() != 1 {
			t.Fatal("blocked sites starved the staged login or its cleanup was replayed")
		}
	})
}
