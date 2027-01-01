//go:build integration

package project

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// The sequence of External Secrets Operator: login, read, revoke, and a new login when the token has ended. The cluster
// and Vault are the pinned clients against loopback servers.
func TestVaultKubernetesLogin(t *testing.T) {
	const jwt, secretID, roleID = "synthetic.account.token", "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb", "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
	e := newFnEnv(t)
	v, g, owner, _ := runtimeFixture()
	v.db = e.db
	if _, err := resolveVaultBinding(e.ctx, g, g, g.target, owner, true); err != nil {
		t.Fatal(err)
	}
	scope := g.row
	items := map[string]vaultSlot{"orders/db": {ID: vaultRandomID()}, "orders/cache": {ID: vaultRandomID()}}
	v.quota = func(_ context.Context, _ string, s vaultSite) (*vaultQuota, error) {
		return &vaultQuota{vaultLedger: vaultLedger{Binding: s.binding, Secrets: items, Keys: map[string]vaultSlot{}}, secretLimit: 100, keyLimit: 10}, nil
	}
	put := func(table, id string, doc any) {
		t.Helper()
		if err := e.db.C(table).Ensure(e.ctx); err != nil {
			t.Fatal(err)
		}
		if err := e.db.C(table).Upsert(e.ctx, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	for id, config := range map[string]pgdoc.M{
		"site": {"provider": "proxmox", "region": "az1"},
		"k8s":  {"provider": "kamaji"},
		"store": {"provider": "vault", "platformInstallationId": g.target.installation, "services": pgdoc.M{"vault": pgdoc.M{"az1": true}},
			"region": "az1", "regions": pgdoc.M{"az1": pgdoc.M{}}, externalservice.AttachPolicyKey: false},
	} {
		put("externalService", id, &externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud, Status: externalservice.StatusPrivate, Config: config})
	}
	p := &Project{ID: vaultProjectID, OrganizationID: owner.Organization, Status: StatusEnabled, Services: []any{
		map[string]any{"serviceId": "store", "provider": "vault", "region": "az1"},
		map[string]any{"serviceId": "site", "provider": "proxmox", "region": "az1"},
	}}
	account := vaultWorkload{ClusterID: "row-1", ServiceID: "k8s", ExternalID: "pc-c-1", ClusterUID: "uid-cluster", Namespace: "shop", NamespaceUID: "uid-ns", ServiceAccount: "eso", AccountUID: "uid-eso"}
	login := vaultLogin{ID: vaultRandomID(), Scope: scope, Epoch: appEpoch(p), Item: items["orders/db"].ID, Path: "orders/db", Name: "checkout", Creator: "actor", Credential: vaultRandomID(),
		State: loginActive, Role: roleID, Days: 90, Expires: time.Now().Add(time.Hour).UTC(), Kind: loginKubernetes, Workload: account}
	login.Audience = loginAudience(login.ID)
	put("project", p.ID, p)
	put("vault_bindings", scope.ID, scope)
	put("platformInstallation", g.target.installation, pgdoc.M{"serviceId": "site"})
	put("cloudResource", "row-1", &cloud.CloudResource{ID: "row-1", ProjectID: p.ID, ServiceID: "k8s", ExternalID: "pc-c-1", Type: cloud.TypeKubernetesCluster})
	put(vaultLoginTable, login.ID, login)
	if err := e.db.C(vaultSessionTable).Ensure(e.ctx); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	accountUID, reviews := "uid-eso", 0
	tenant := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		uid := map[string]string{"/api/v1/namespaces/kube-system": "uid-cluster", "/api/v1/namespaces/shop": "uid-ns", "/api/v1/namespaces/shop/serviceaccounts/eso": accountUID}[r.URL.Path]
		if uid != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"uid": uid}})
			return
		}
		var in struct {
			Spec struct {
				Token     string
				Audiences []string
			}
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		reviews++
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"authenticated": in.Spec.Token == jwt, "audiences": in.Spec.Audiences,
			"user": map[string]any{"username": "system:serviceaccount:shop:eso", "uid": accountUID}}})
	}))
	t.Cleanup(tenant.Close)
	kc, err := kamajik8s.BuildKubeconfig("tenant", tenant.URL, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tenant.Certificate().Raw}), "admin")
	if err != nil {
		t.Fatal(err)
	}
	kube := &workloadKube{project: p.ID, kubeconfig: kc, recorded: "site", app: map[string]any{"metadata": map[string]any{"labels": map[string]any{
		kamaji.LabelManagedBy: kamaji.ManagedByValue, kamaji.LabelService: "k8s", kamaji.LabelProject: p.ID}}}}
	e.h.kamajiFor = func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		return kamaji.NewWithAPI(kube, es.KamajiConfig(), es.ID), nil
	}

	name := login.grant().PolicyName()
	role, policy := "auth/approle/role/"+name, "sys/policies/acl/"+name
	version, issued, token := 1, 0, ""
	var revoked []string
	rows := map[string]any{
		"sys/namespaces/" + scope.Namespace.Path: map[string]any{"id": scope.Namespace.ID, "path": scope.Namespace.Path + "/", "custom_metadata": map[string]string{"pc_project": scope.Namespace.ProjectID, "pc_service": scope.Namespace.ServiceID}},
		"sys/mounts/secret":                      map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":                     map[string]string{"type": "transit"},
		"secret/config":                          map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":                    map[string]bool{"disable_upsert": true},
		"sys/auth":                               map[string]any{"approle/": map[string]string{"type": "approle"}},
		role + "/role-id":                        map[string]string{"role_id": roleID},
	}
	client := revocationClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path := strings.TrimPrefix(r.URL.Path, "/v1/")
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		data := rows[path]
		switch r.Method + " " + path {
		case "POST " + role, "POST " + policy:
			in["name"] = name
			rows[path] = in
			w.WriteHeader(204)
			return
		case "POST " + role + "/secret-id":
			issued++
			data = map[string]any{"secret_id": secretID, "secret_id_ttl": 60}
		case "POST auth/approle/login":
			if in["role_id"] != roleID || in["secret_id"] != secretID {
				t.Error("the account reached Vault with", in)
			}
			token = "synthetic-session-" + strconv.Itoa(issued)
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": token, "accessor": "accessor-" + strconv.Itoa(issued), "policies": []string{name}, "token_policies": []string{name},
				"token_type": "service", "lease_duration": 300, "metadata": map[string]string{"pc_cred": login.Credential, "role_name": name}}})
			return
		case "POST auth/token/revoke-accessor":
			revoked = append(revoked, in["accessor"].(string))
			w.WriteHeader(204)
			return
		case "POST auth/token/revoke-self":
			w.WriteHeader(204)
			return
		case "GET secret/data/orders/db":
			if r.Header.Get("X-Vault-Token") != token || r.Header.Get("X-Vault-Namespace") != scope.Namespace.Path {
				t.Error("read without the session's own token")
			}
			data = map[string]any{"data": map[string]string{"password": "v" + strconv.Itoa(version)}, "metadata": map[string]any{"version": version}}
		}
		if data == nil {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	gate := revocationGate{g, client}
	v.access, v.login = gate, gate
	e.h.vaultProvider = &v
	if n, err := client.VerifyNamespace(e.ctx, "parent", scope.Namespace); err != nil {
		t.Fatal(err)
	} else if _, err := n.CreateApp(e.ctx, "parent", login.grant()); err != nil {
		t.Fatal(err)
	}

	signIn := func(role, jwt string) (string, error) {
		bearer, session, err := e.h.VaultKubernetesLogin(e.ctx, g.target.installation, scope.Namespace.Path, role, jwt)
		if left := time.Until(session.Expires); err == nil && (session.Policy != name || left > 5*time.Minute || left < time.Minute) {
			t.Error("wrong session", session)
		}
		return bearer, err
	}
	read := func(bearer, path string) (vault.Secret, error) {
		return e.h.VaultAppRead(e.ctx, g.target.installation, scope.Namespace.Path, bearer, path, 0)
	}

	first, err := signIn(login.ID, jwt)
	if err != nil || first != "synthetic-session-1" || reviews != 1 {
		t.Fatal("the enrolled account got no session", err, reviews)
	}
	if s, err := read(first, "orders/db"); err != nil || s.Version != 1 || s.Reveal()["password"] != "v1" {
		t.Fatal("no value for the enrolled account", err)
	}
	if _, err := read(first, "orders/cache"); err != vault.ErrDenied {
		t.Error("another path:", err)
	}
	if err := e.h.VaultNativeRevoke(e.ctx, g.target.installation, scope.Namespace.Path, first); err != nil || len(revoked) != 1 || revoked[0] != "accessor-1" {
		t.Error("token did not revoke itself", err, revoked)
	}
	if _, err := read(first, "orders/db"); err != vault.ErrDenied {
		t.Error("revoked token:", err)
	}

	// After the end of a token only a new login helps, and it sees the new version.
	second, err := signIn(login.ID, jwt)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := e.db.C(vaultSessionTable).SetByID(e.ctx, appDigest(second), pgdoc.M{"expires": time.Now().Add(-time.Second).UTC()}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	version = 2
	if _, err := read(second, "orders/db"); err != vault.ErrDenied {
		t.Error("ended token:", err)
	}
	third, err := signIn(login.ID, jwt)
	if err != nil || third == second {
		t.Fatal("no new session", err)
	}
	if s, err := read(third, "orders/db"); err != nil || s.Version != 2 {
		t.Error("no new version", err)
	}

	calm := func() { // the rate limit has its own test
		e.h.vaultRates.mu.Lock()
		e.h.vaultRates.buckets = nil
		e.h.vaultRates.mu.Unlock()
	}
	refused := func(what, role, jwt string, reviewed bool) {
		t.Helper()
		calm()
		sent, asked := issued, reviews
		if bearer, err := signIn(role, jwt); err != vault.ErrDenied || bearer != "" || issued != sent || (reviews != asked) != reviewed {
			t.Errorf("%s: %v, %d SecretIDs, %d reviews", what, err, issued-sent, reviews-asked)
		}
	}
	refused("token of nobody", login.ID, "another.account.token", true)
	refused("unknown role", vaultRandomID(), jwt, false)
	refused("role name", login.Name, jwt, false)
	accountUID = "uid-new"
	refused("account that was made again", login.ID, jwt, false)
	accountUID = "uid-eso"
	if _, _, err := e.h.VaultAppNativeLogin(e.ctx, g.target.installation, scope.Namespace.Path, roleID, secretID); err != vault.ErrDenied {
		t.Error("AppRole login with a Kubernetes grant:", err)
	}
	// Each change ends the login and the session that is open.
	for what, change := range map[string]func(l *vaultLogin, p *Project){
		"revoked grant":         func(l *vaultLogin, _ *Project) { l.State = loginBlocked },
		"expired grant":         func(l *vaultLogin, _ *Project) { l.Expires = time.Now().Add(-time.Second) },
		"an AppRole grant":      func(l *vaultLogin, _ *Project) { l.Kind, l.Workload, l.Audience = "", vaultWorkload{}, "" },
		"another generation":    func(l *vaultLogin, _ *Project) { l.Scope.Owner.Seal = "other" },
		"project that moved":    func(_ *vaultLogin, p *Project) { p.VaultTransferID = "transfer" },
		"project that is off":   func(_ *vaultLogin, p *Project) { p.Status = "DISABLED" },
		"Vault without project": func(_ *vaultLogin, p *Project) { p.Services = p.Services[1:] },
	} {
		l, changed := login, *p
		change(&l, &changed)
		put(vaultLoginTable, l.ID, l)
		put("project", p.ID, &changed)
		if changed.VaultTransferID != "" { // never part of an encoded project
			if ok, err := e.db.C("project").SetByID(e.ctx, p.ID, pgdoc.M{"vaultTransferId": changed.VaultTransferID}, nil); err != nil || !ok {
				t.Fatal(err)
			}
		}
		refused(what, login.ID, jwt, false)
		if _, err := read(third, "orders/db"); err != vault.ErrDenied {
			t.Errorf("%s: read says %v", what, err)
		}
	}
	put(vaultLoginTable, login.ID, login)
	put("project", p.ID, p)
	// The review does not know the inventory: this is seen after it, and no SecretID is made.
	path := items["orders/db"]
	items["orders/db"] = vaultSlot{ID: vaultRandomID()}
	refused("secret that was made again", login.ID, jwt, true)
	if _, err := read(third, "orders/db"); err != vault.ErrDenied {
		t.Error("secret that was made again:", err)
	}
	items["orders/db"] = path
	if _, err := read(third, "orders/db"); err != nil {
		t.Error("the session itself was not changed:", err)
	}

	var good, bad, leaked int
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT count(*) FILTER (WHERE doc->>'outcome'=$1 AND doc->'actor'->>'displayName'=$4), count(*) FILTER (WHERE doc->>'outcome'=$2 AND doc->'actor'->>'id'=$3),
		count(*) FILTER (WHERE doc::text ~ 'synthetic|orders|bbbbbbbb') FROM "auditEvent" WHERE doc->>'action'='VAULT_APP_LOGIN'`, audit.OutcomeSuccess, audit.OutcomeFailure, login.ID, login.Name).Scan(&good, &bad, &leaked); err != nil || good != 3 || bad < 3 || leaked != 0 {
		t.Error("audit of the logins", good, bad, leaked, err)
	}
	if err := e.db.Pool.QueryRow(e.ctx, `SELECT count(*) FROM vault_sessions WHERE doc::text ~ 'synthetic|bbbbbbbb'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Error("a session holds a token", leaked, err)
	}
}
