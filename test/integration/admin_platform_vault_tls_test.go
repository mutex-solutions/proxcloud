//go:build integration

package integration

import (
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Kubernetes accepted B, but the database still has A. C must work without B.
func TestVaultTokenRotationAfterLostCommit(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	const id, op, ns = "pi-01234567", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"
	const path = "/api/v1/namespaces/vault/secrets/bao-" + id + "-acme-cloudflare"
	type object = map[string]any
	var mu sync.Mutex
	objects := map[string]object{
		"/api/v1/namespaces/vault": {"apiVersion": "v1", "kind": "Namespace", "metadata": object{"name": "vault", "uid": ns,
			"labels": object{"installation": id, "app.kubernetes.io/managed-by": platformlife.ManagedBy, "proxcloud.io/vault-operation": op}}, "status": object{"phase": "Active"}},
	}
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		key := r.URL.Path
		obj := objects[key]
		switch r.Method {
		case "GET":
			if obj == nil {
				w.WriteHeader(404)
				return
			}
		case "POST", "PUT":
			var next object
			if json.NewDecoder(r.Body).Decode(&next) != nil {
				w.WriteHeader(400)
				return
			}
			meta := next["metadata"].(object)
			if r.Method == "POST" {
				key += "/" + meta["name"].(string)
				if objects[key] != nil || next["data"] != nil {
					t.Error("unexpected create or credential on POST")
					w.WriteHeader(409)
					return
				}
				meta["uid"] = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(objects)+1)
				meta["resourceVersion"] = "1"
				w.WriteHeader(201)
			} else if key != path || meta["uid"] != obj["metadata"].(object)["uid"] || meta["resourceVersion"] != obj["metadata"].(object)["resourceVersion"] {
				w.WriteHeader(409)
				return
			} else {
				meta["resourceVersion"] = meta["resourceVersion"].(string) + "1"
			}
			obj, objects[key] = next, next
		default:
			w.WriteHeader(405)
			return
		}
		_ = json.NewEncoder(w).Encode(obj)
	}))
	t.Cleanup(api.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})
	config, err := kamajik8s.BuildKubeconfig("pc-platform", api.URL, ca, "test-workload")
	if err != nil {
		t.Fatal(err)
	}
	objects["/api/v1/namespaces/pc-platform/secrets/pc-platform-kubeconfig"] = object{"data": object{"value": base64.StdEncoding.EncodeToString([]byte(config))}}
	enc := textcrypt.New(strings.Repeat("k", 32))
	store := platformlife.NewStore(db, enc)
	store.Keys, err = textcrypt.NewBlobKeys("one", map[string]string{"one": strings.Repeat("k", 32)})
	if err != nil || store.Ensure(ctx) != nil {
		t.Fatal("prepare store")
	}
	in := platformlife.Installation{ID: id, ServiceID: "svc"}
	in.Status.Seed = &platformlife.SeedStatus{APIServer: api.URL, CACert: string(ca)}
	in.Status.Vault = &platformlife.VaultStatus{Onboarding: platformlife.VaultOnboarding{Operation: op, NamespaceUID: ns, Phase: "namespace_prepared"}}
	in.Spec.Vault = &platformlife.VaultSpec{Enabled: true, Host: "vault.example.org", TLS: &platformlife.StoreTLS{Mode: platformlife.StoreTLSACMEDnsCF, ACMEEmail: "ops@example.org"}}
	sec := platformlife.Secrets{ID: id, SeedKubeconfig: &platformlife.SeedKubeconfig{Token: enc.Encrypt("test-seed")}}
	if err := db.C(platformlife.InstallationCollection).Upsert(ctx, id, in); err != nil {
		t.Fatal(err)
	}
	if err := db.C(platformlife.SecretCollection).Upsert(ctx, id, sec); err != nil {
		t.Fatal(err)
	}
	rotate := func(letter string, fail bool) {
		t.Helper()
		token := strings.Repeat(letter, 32)
		_, err := store.SaveStoreACMEToken(ctx, id, platformlife.CertVault, token)
		if (err != nil) != fail || err != nil && !strings.Contains(err.Error(), "lost commit") {
			t.Fatalf("unexpected rotation result: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if objects[path]["data"].(object)["api-token"] != base64.StdEncoding.EncodeToString([]byte(token)) {
			t.Fatal("Kubernetes did not accept the rotation")
		}
	}
	rotate("a", false)
	before, err := store.Secrets(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION lose_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'lost commit'; END $$;
		CREATE CONSTRAINT TRIGGER lose_commit AFTER UPDATE ON "platformSecret" DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION lose_commit()`); err != nil {
		t.Fatal(err)
	}
	rotate("b", true)
	after, err := store.Secrets(ctx, id)
	if err != nil || after.VaultACME != before.VaultACME {
		t.Fatal("rolled back credential changed in PostgreSQL")
	}
	if _, err := db.Pool.Exec(ctx, `DROP FUNCTION lose_commit CASCADE`); err != nil {
		t.Fatal(err)
	}
	rotate("c", false)
}
