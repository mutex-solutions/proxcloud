package project

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"golang.org/x/time/rate"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultNativeChangeBody(t *testing.T) {
	large := strings.Repeat("a", 33<<10)
	for _, tc := range []struct {
		op, name, body string
		want           bool
	}{
		{"write", "shop/db", `{"data":{"user":"demo"},"options":{"cas":3}}`, true}, // bao kv put -cas=3
		{"write", "shop/db", `{"data":{"user":"demo"},"options":{}}`, false},       // bao kv put
		{"write", "shop/db", `{"data":{"user":"demo"}}`, false},
		{"write", "shop/db", `{"data":{"user":"demo"},"options":{"cas":null}}`, false},
		{"write", "shop/db", `{"data":{"user":"demo"},"options":{"cas":-1}}`, false},
		{"write", "shop/db", `{"data":{"user":"demo"},"options":{"cas":3,"cas":4}}`, false},
		{"write", "shop/db", `{"data":{"user":7},"options":{"cas":3}}`, false},
		{"write", "shop/db", `{"data":{"user":{"name":"demo"}},"options":{"cas":3}}`, false},
		{"write", "shop/db", `{"data":{},"options":{"cas":3}}`, false},
		{"write", "shop/db", `{"data":{"user":"` + large + `"},"options":{"cas":3}}`, false},
		{"write", "shop/db", `{"data":{"user":"demo"},"options":{"cas":3},"max_versions":1}`, false},
		{"write", "shop/../db", `{"data":{"user":"demo"},"options":{"cas":3}}`, false},
		{"delete", "shop/db", `{"versions":["3"]}`, true}, // bao kv delete -versions=3
		{"undelete", "shop/db", `{"versions":[3]}`, true},
		{"delete", "shop/db", `{"versions":["2","3"]}`, false},
		{"delete", "shop/db", `{"versions":["0"]}`, false},
		{"delete", "shop/db", `{"versions":["1.5"]}`, false},
		{"delete", "shop/db", `{"versions":[]}`, false},
		{"undelete", "shop/db", `{}`, false},
		{"destroy", "shop/db", `{"versions":["3"]}`, false},
		{"encrypt", "orders", `{"plaintext":"ZGVtbw=="}`, true},
		{"encrypt", "orders", `{"plaintext":"demo!"}`, false},
		{"encrypt", "orders", `{"plaintext":"ZGVtbw==","type":"aes256-gcm96"}`, false},
		{"encrypt", "orders", `{"batch_input":[{"plaintext":"ZGVtbw=="}]}`, false},
		{"encrypt", "orders/other", `{"plaintext":"ZGVtbw=="}`, false},
		{"decrypt", "orders", `{"ciphertext":"vault:v1:demo"}`, true},
		{"decrypt", "orders", `{"ciphertext":""}`, false},
		{"decrypt", "orders", `{"ciphertext":"vault:v1:demo","context":"x"}`, false},
	} {
		q, err := nativeChange(tc.op, tc.name, []byte(tc.body))
		if (err == nil) != tc.want {
			t.Errorf("%s %.80s: %v", tc.op, tc.body, err)
		}
		if tc.want && (q.path+q.key != tc.name || q.cas+q.version != 3 && q.path != "" || q.path != "" && vaultPermission(q.action) != rbac.VaultWrite) {
			t.Errorf("%s: wrong operation", tc.body)
		}
	}
}

// changeUpstream is a Vault with KV versions and Transit. It records whose
// token each data request carries.
type changeUpstream struct {
	t       *testing.T
	mu      sync.Mutex
	rows    map[string]any
	secrets map[string]map[string]any
	used    map[string]int // operation and token
}

func (u *changeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	defer u.mu.Unlock()
	path, token := strings.TrimPrefix(r.URL.RequestURI(), "/v1/"), r.Header.Get("X-Vault-Token")
	var in map[string]any
	if r.ContentLength > 0 && json.NewDecoder(r.Body).Decode(&in) != nil {
		u.t.Error("invalid request")
	}
	answer := func(data any) { json.NewEncoder(w).Encode(map[string]any{"data": data}) }
	refuse := func(code int, problems ...string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"errors": append([]string{}, problems...)})
	}
	mount, rest, _ := strings.Cut(path, "/")
	op, name, _ := strings.Cut(rest, "/")
	if u.rows[path] == nil && (mount == "secret" || mount == "transit") {
		u.used[r.Method+" "+mount+"/"+op+" "+token]++
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	switch {
	case r.Method == "GET" && u.rows[path] != nil:
		answer(u.rows[path])
	case r.Method == "GET" && mount == "secret" && op == "metadata" && u.secrets[name] != nil:
		answer(u.secrets[name])
	case r.Method == "GET":
		refuse(404)
	case strings.HasPrefix(path, "sys/policies/acl/"), strings.HasPrefix(path, "auth/token/roles/"):
		in["name"] = path[strings.LastIndex(path, "/")+1:]
		u.rows[path] = in
		w.WriteHeader(204)
	case strings.HasPrefix(path, "auth/token/create/"):
		json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{"client_token": "console-child", "accessor": "child", "policies": in["policies"], "token_policies": in["policies"], "token_type": "service", "lease_duration": 60, "renewable": false}})
	case path == "auth/token/revoke-self":
		w.WriteHeader(204)
	case mount == "secret" && op == "data":
		s := u.secrets[name]
		if s == nil {
			s = map[string]any{"current_version": 0, "created_time": now, "versions": map[string]any{}, "custom_metadata": map[string]any{}}
		}
		current := s["current_version"].(int)
		if in["options"].(map[string]any)["cas"] != float64(current) {
			refuse(400, "check-and-set parameter did not match the current version")
			return
		}
		s["current_version"] = current + 1
		s["versions"].(map[string]any)[fmt.Sprint(current+1)] = map[string]any{"created_time": now, "deletion_time": "", "destroyed": false}
		u.secrets[name] = s
		answer(map[string]any{"version": current + 1})
	case mount == "secret" && op == "metadata":
		u.secrets[name]["custom_metadata"] = in["custom_metadata"]
		w.WriteHeader(204)
	case mount == "secret" && (op == "delete" || op == "undelete"):
		deleted := ""
		if op == "delete" {
			deleted = now
		}
		u.secrets[name]["versions"].(map[string]any)[fmt.Sprint(in["versions"].([]any)[0])].(map[string]any)["deletion_time"] = deleted
		w.WriteHeader(204)
	case path == "transit/encrypt/orders":
		answer(map[string]string{"ciphertext": "vault:v1:" + in["plaintext"].(string)})
	case path == "transit/decrypt/orders":
		answer(map[string]string{"plaintext": strings.TrimPrefix(in["ciphertext"].(string), "vault:v1:")})
	default:
		u.t.Error("unexpected operation", r.Method, path)
		refuse(404)
	}
}

// The operations of the command line, and its races with the console over the
// same version and the last place in the inventory.
func TestVaultNativeChangesPostgres(t *testing.T) {
	ctx := t.Context()
	f := vaultNativeFixture(t)
	scope, id := f.scope, f.g.target.installation
	namespace := scope.Namespace.Path
	ledger := vaultLedger{Binding: scope.Namespace, Secrets: map[string]vaultSlot{}, Keys: map[string]vaultSlot{"orders": {ID: vaultRandomID()}}}
	inventory := f.db.C("vault_inventory")
	if _, err := inventory.InsertOne(ctx, struct {
		ID string `json:"id"`
		vaultLedger
	}{scope.ID, ledger}); err != nil {
		t.Fatal(err)
	}
	f.v.quota = func(ctx context.Context, id string, site vaultSite) (*vaultQuota, error) {
		site.secretLimit = 3
		return loadVaultQuota(ctx, f.db, id, site)
	}
	const writerToken = "synthetic-writer-token"
	writer := f.person
	human := *writer.Human
	human.Write = true
	writer.ID, writer.PublicID, writer.Human = appDigest(writerToken), vaultRandomID(), &human
	if _, err := f.db.C(vaultSessionTable).InsertOne(ctx, writer); err != nil {
		t.Fatal(err)
	}
	up := &changeUpstream{t: t, secrets: map[string]map[string]any{}, used: map[string]int{}, rows: map[string]any{
		"sys/namespaces/" + namespace: map[string]any{"id": scope.Namespace.ID, "path": namespace + "/", "custom_metadata": map[string]string{"pc_project": scope.Namespace.ProjectID, "pc_service": scope.Namespace.ServiceID}},
		"sys/mounts/secret":           map[string]any{"type": "kv", "options": map[string]string{"version": "2"}},
		"sys/mounts/transit":          map[string]string{"type": "transit"},
		"secret/config":               map[string]any{"max_versions": 10, "cas_required": true, "delete_version_after": "0s"},
		"transit/config/keys":         map[string]bool{"disable_upsert": true},
	}}
	client := revocationClient(t, up)
	ns, err := client.VerifyNamespace(ctx, "parent", scope.Namespace)
	if err != nil || ns.PrepareProjectPolicies(ctx, "parent") != nil {
		t.Fatal("setup", err)
	}
	h := f.handler(client)
	router := chi.NewRouter()
	h.vaultRoutes(router)

	native := func(bearer, op, name, body string) (string, error) {
		answer, err := h.VaultNativeChange(ctx, id, namespace, bearer, op, name, []byte(body))
		if err != nil || answer == nil {
			return "", err
		}
		b, err := json.Marshal(answer)
		return string(b), err
	}
	console := func(path string, cas int) int {
		r := httptest.NewRequest("PUT", "/project/"+vaultProjectID+"/vault/secrets?serviceId=store&location=site", strings.NewReader(fmt.Sprintf(`{"path":%q,"cas":%d,"fields":{"by":"console"}}`, path, cas)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "customer"})))
		_, _ = io.Copy(io.Discard, w.Body)
		return w.Code
	}
	fresh := func() { // the rate limit has its own check below
		h.vaultRates.mu.Lock()
		h.vaultRates.buckets = nil
		h.vaultRates.mu.Unlock()
	}
	t.Run("admission before the project lock", func(t *testing.T) {
		h.vaultRates.mu.Lock()
		h.vaultRates.buckets = map[string]*rate.Limiter{scope.ID: rate.NewLimiter(0, 1)}
		h.vaultRates.swept = time.Now()
		h.vaultRates.mu.Unlock()
		defer fresh()

		unlock, held, err := f.db.TryAdvisoryLock(ctx, "vault:"+scope.ID)
		if err != nil || !held {
			t.Fatal("hold project lock:", held, err)
		}
		defer unlock()
		bounded, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := h.VaultNativeRevoke(bounded, id, namespace, "unknown-token"); err != vault.ErrDenied {
			t.Fatalf("unknown session while project is locked: %v", err)
		}
		const unknownRole = "cccccccc-cccc-4ccc-cccc-cccccccccccc"
		if _, _, err := h.VaultAppNativeLogin(bounded, id, namespace, unknownRole, f.login.Accessor); err != vault.ErrDenied {
			t.Fatalf("unknown login while project is locked: %v", err)
		}

		unlock()
		if _, err := h.VaultNativeSession(ctx, id, namespace, writerToken); err != nil {
			t.Fatalf("valid session lost its budget: %v", err)
		}
		if _, err := h.VaultNativeSession(ctx, id, namespace, writerToken); err != vault.ErrRateLimited {
			t.Fatalf("shared budget not enforced: %v", err)
		}
	})
	// used returns the data requests since the last call and forgets them.
	used := func() map[string]int {
		up.mu.Lock()
		defer up.mu.Unlock()
		out := maps.Clone(up.used)
		clear(up.used)
		return out
	}
	check := func(bearer, op, name, body, want string, refusal error) {
		t.Helper()
		fresh()
		if got, err := native(bearer, op, name, body); err != refusal || got != want {
			t.Errorf("%s %s %s: %s %v, want %s %v", op, name, body, got, err, want, refusal)
		}
	}
	put := func(cas int) string { return fmt.Sprintf(`{"data":{"by":"native"},"options":{"cas":%d}}`, cas) }
	const plain, sealed = `{"plaintext":"ZGVtbw=="}`, `{"ciphertext":"vault:v1:ZGVtbw=="}`

	used()
	for _, bearer := range []string{personToken, appToken, "unrecorded-token"} {
		for op, body := range map[string]string{"write": put(0), "delete": `{"versions":["1"]}`, "undelete": `{"versions":["1"]}`} {
			check(bearer, op, "orders/db", body, "", vault.ErrDenied)
		}
		check(bearer, "encrypt", "orders", plain, "", vault.ErrDenied)
	}
	check(appToken, "decrypt", "orders", sealed, "", vault.ErrDenied)
	check(writerToken, "encrypt", "unknown", plain, "", vault.ErrNotFound)
	check(writerToken, "write", "orders/db", put(1), "", vault.ErrNotFound)
	if n := used(); len(n) != 0 {
		t.Error("refused operations reached the data plane", n)
	}

	check(writerToken, "write", "orders/db", put(0), `{"deletion_time":"","destroyed":false,"version":1}`, nil)
	if n := used(); n["POST secret/data "+writerToken] != 1 || n["POST secret/data parent"] != 0 || n["POST secret/metadata parent"] != 1 || n["POST secret/metadata "+writerToken] != 0 {
		t.Error("wrong tokens for a new secret", n)
	}
	check(writerToken, "write", "orders/db", put(0), "", vault.ErrConflict)
	check(writerToken, "delete", "orders/db", `{"versions":["1"]}`, "", nil)
	check(writerToken, "write", "orders/db", put(1), `{"deletion_time":"","destroyed":false,"version":2}`, nil)
	check(writerToken, "undelete", "orders/db", `{"versions":["1"]}`, "", nil)
	check(writerToken, "encrypt", "orders", plain, `{"ciphertext":"vault:v1:ZGVtbw=="}`, nil)
	check(writerToken, "decrypt", "orders", sealed, `{"plaintext":"ZGVtbw=="}`, nil)
	check(personToken, "decrypt", "orders", sealed, `{"plaintext":"ZGVtbw=="}`, nil)
	for request := range used() {
		if !strings.HasSuffix(request, writerToken) && !strings.HasSuffix(request, personToken) {
			t.Error("operation without the caller's own token:", request)
		}
	}

	// Both writers have the same version, then the same last place.
	var slots vaultLedger
	race := func(name string, cas int, other string) {
		t.Helper()
		fresh()
		var wg sync.WaitGroup
		var fromNative error
		var fromConsole int
		wg.Go(func() { _, fromNative = native(writerToken, "write", name, put(cas)) })
		wg.Go(func() { fromConsole = console(other, cas) })
		wg.Wait()
		if !(fromNative == nil && fromConsole == 409 || fromNative == vault.ErrConflict && fromConsole == 200) {
			t.Errorf("%s and %s at %d: native %v, console %d", name, other, cas, fromNative, fromConsole)
		}
	}
	for cas := 2; cas < 9; cas++ {
		race("orders/db", cas, "orders/db")
	}
	if code := console("orders/second", 0); code != 200 {
		t.Fatal("second secret", code)
	}
	for _, outcome := range []string{"INTENT", audit.OutcomeSuccess} {
		filter := pgdoc.M{"action": vaultWrite, "outcome": outcome, "requestInterface": audit.InterfaceClientArea,
			"organizationId": scope.Owner.Organization, "actor.id": f.member.Sub, "actor.displayName": "Sam Lee"}
		if n, err := f.db.C("auditEvent").Count(ctx, filter); err != nil || n == 0 {
			t.Error("missing console actor", outcome, err)
		}
	}
	for range 10 {
		race("orders/native", 0, "orders/console")
		if ok, err := inventory.Get(ctx, scope.ID, &slots); err != nil || !ok || len(slots.Secrets) != 3 || (&vaultQuota{vaultLedger: slots}).hasPending() {
			t.Fatal("inventory after the race", err, slots.Secrets)
		}
		for _, name := range []string{"orders/native", "orders/console"} {
			delete(slots.Secrets, name)
			up.mu.Lock()
			delete(up.secrets, name)
			up.mu.Unlock()
		}
		if ok, err := inventory.Replace(ctx, scope.ID, slots); err != nil || !ok {
			t.Fatal(err)
		}
	}

	// The same native endpoints enforce a workload's immutable grant before dispatch.
	grant := func(path, item string, policy vault.AppPolicy) {
		t.Helper()
		login, session := f.login, f.app
		login.Path, login.Item, login.Grant = path, item, policy
		session.Path, session.Item, session.Grant = path, item, policy
		if ok, err := f.db.C(vaultLoginTable).Replace(ctx, login.ID, login); !ok || err != nil {
			t.Fatal("save grant", err)
		}
		if ok, err := f.db.C(vaultSessionTable).Replace(ctx, session.ID, session); !ok || err != nil {
			t.Fatal("save session", err)
		}
	}
	used()
	grant("orders", "orders", vault.AppPolicy{Kind: vault.AppKVPrefix, List: true, Update: true})
	up.mu.Lock()
	up.rows["secret/metadata/orders?list=true"] = map[string][]string{"keys": {"db", "second", "foreign"}}
	up.mu.Unlock()
	fresh()
	if list, err := h.VaultNativeList(ctx, id, namespace, appToken, "orders"); err != nil || !slices.Equal(list, []string{"db", "second"}) {
		t.Fatal("prefix list did not intersect committed inventory", list, err)
	}
	if _, err := h.VaultNativeList(ctx, id, namespace, appToken, ""); err != vault.ErrDenied {
		t.Fatal("prefix grant allowed parent LIST", err)
	}
	if _, err := h.VaultAppRead(ctx, id, namespace, appToken, "orders/db", 0); err != vault.ErrDenied {
		t.Fatal("update-only grant could read", err)
	}
	check(appToken, "write", "orders/db", put(0), "", vault.ErrDenied)
	check(appToken, "write", "orders-mirror/db", put(9), "", vault.ErrDenied)
	check(appToken, "write", "orders/db", put(9), `{"deletion_time":"","destroyed":false,"version":10}`, nil)
	grant("orders", ledger.Keys["orders"].ID, vault.AppPolicy{Kind: vault.AppTransit, Encrypt: true})
	check(appToken, "encrypt", "orders", plain, `{"ciphertext":"vault:v1:ZGVtbw=="}`, nil)
	check(appToken, "decrypt", "orders", sealed, "", vault.ErrDenied)
	check(appToken, "encrypt", "other", plain, "", vault.ErrDenied)
	if n := used(); n["POST secret/data "+appToken] != 1 || n["POST transit/encrypt "+appToken] != 1 || len(n) != 2 {
		t.Error("wrong native workload data requests", n)
	}
	// The portal refuses a session whose login has since changed, even for lookup.
	changed := f.login
	changed.Path, changed.Item = "orders", ledger.Keys["orders"].ID
	changed.Grant = vault.AppPolicy{Kind: vault.AppTransit, Encrypt: true, Decrypt: true}
	if ok, err := f.db.C(vaultLoginTable).Replace(ctx, changed.ID, changed); !ok || err != nil {
		t.Fatal("save changed grant", err)
	}
	if _, err := h.VaultNativeSession(ctx, id, namespace, appToken); err != vault.ErrDenied {
		t.Fatal("session survived grant change", err)
	}

	// Without space only what stores nothing new goes on.
	f.g.growth = false
	check(writerToken, "write", "orders/db", put(10), "", vault.ErrNoNewData)
	check(writerToken, "delete", "orders/db", `{"versions":["10"]}`, "", nil)
	check(writerToken, "decrypt", "orders", sealed, `{"plaintext":"ZGVtbw=="}`, nil)
	f.g.growth = true

	// The console and the command line share one rate.
	fresh()
	limited := 0
	for range 40 {
		if h.vaultRates.allow(scope.ID, time.Now()) {
			continue
		}
		if _, err := native(writerToken, "encrypt", "orders", plain); err == vault.ErrRateLimited {
			limited++
		}
	}
	if limited == 0 {
		t.Error("the command line has its own rate")
	}

	can := func() string {
		t.Helper()
		fresh()
		granted, err := h.VaultNativeCapabilities(ctx, id, namespace, writerToken, []string{"secret/data/orders/db"})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(granted["secret/data/orders/db"], " ")
	}
	if got := can(); got != "create read update" {
		t.Error("capabilities of a writer", got)
	}

	if n, err := f.db.C("auditEvent").Count(ctx, pgdoc.M{"action": vaultWrite, "outcome": audit.OutcomeSuccess, "requestInterface": "VAULT_NATIVE", "resourceMetadata.version": 1}); err != nil || n == 0 {
		t.Error("no audit record of the write", n, err)
	}
	var stored int
	if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM "auditEvent" WHERE doc::text ~ 'orders|synthetic|ZGVtbw'`).Scan(&stored); err != nil || stored != 0 {
		t.Error("audit holds a path, value or token", stored, err)
	}
}
