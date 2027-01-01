//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// plainSecret is the product's shape of a plain secret (internal/platform/admin/hmackey.go hmacPlainSecret).
// A bare "sk" prefix is not enough: sealed text is random base64 and starts with "sk" about once in 4,096 runs.
var plainSecret = regexp.MustCompile(`^sk[0-9a-f]{40}$`)

func storedSecret(t *testing.T, db *pgdoc.DB, id string) string {
	t.Helper()
	var doc struct {
		SecretKey string `json:"secretKey"`
	}
	if found, err := db.C("hmac_keys").FindOne(context.Background(), pgdoc.M{"_id": id}, &doc); err != nil || !found {
		t.Fatalf("row %s: found=%v err=%v", id, found, err)
	}
	return doc.SecretKey
}

// TestPlainSecretShape: sealed text that happens to start with "sk" (CI run 46799429873) is not plain.
func TestPlainSecretShape(t *testing.T) {
	sealedLike := "skfBP4pw" + strings.Repeat("A", 99) + "=" // base64 of salt[16] || iv[16] || 48 cipher bytes
	if plainSecret.MatchString(sealedLike) {
		t.Fatalf("sealed text %q taken as plain", sealedLike)
	}
	if !plainSecret.MatchString(admin.NewAdminAPIKey("x")["secretKey"].(string)) {
		t.Fatal("a generated secret is not plain")
	}
}

// TestSealStoredHmacKeys converts plain rows once, and the secret still opens afterwards.
func TestSealStoredHmacKeys(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	enc := textcrypt.New("test-key")
	plain := "sk" + strings.Repeat("ab", 20)
	mustInsert(t, db, "hmac_keys", pgdoc.M{"_id": "pkold", "secretKey": plain, "purpose": "admin-api"})
	fresh := admin.NewAdminAPIKey("new")
	freshID, _ := fresh["_id"].(string)
	freshPlain, _ := fresh["secretKey"].(string)
	mustInsert(t, db, "hmac_keys", admin.SealHmacKey(enc, fresh))

	if s := storedSecret(t, db, freshID); s == freshPlain || plainSecret.MatchString(s) {
		t.Fatalf("a new key is stored as %q", s)
	}
	if fresh["secretKey"] != freshPlain {
		t.Fatal("sealing changed the doc the one-time response reads")
	}

	n, err := admin.SealStoredHmacKeys(ctx, db.C("hmac_keys"), enc)
	if err != nil || n != 1 {
		t.Fatalf("converted %d, %v; want the one plain row", n, err)
	}
	sealed := storedSecret(t, db, "pkold")
	if sealed == plain {
		t.Fatal("the plain row is still plain")
	}
	if got, ok := admin.OpenHmacSecret(enc, sealed); !ok || got != plain {
		t.Fatalf("open = %q, %v", got, ok)
	}
	if got, ok := admin.OpenHmacSecret(enc, storedSecret(t, db, freshID)); !ok || got != freshPlain {
		t.Fatalf("open new = %q, %v", got, ok)
	}

	if n, err := admin.SealStoredHmacKeys(ctx, db.C("hmac_keys"), enc); err != nil || n != 0 {
		t.Fatalf("second run converted %d, %v", n, err)
	}
	if storedSecret(t, db, "pkold") != sealed {
		t.Fatal("the second run sealed a sealed row again")
	}

	// No key: nothing is claimed to be protected, and nothing breaks.
	if n, err := admin.SealStoredHmacKeys(ctx, db.C("hmac_keys"), textcrypt.New("")); err != nil || n != 0 {
		t.Fatalf("with no key: %d, %v", n, err)
	}
}

// TestOpenHmacSecretFailsClosed: under another key the stored text must not become the secret.
func TestOpenHmacSecretFailsClosed(t *testing.T) {
	plain := "sk" + strings.Repeat("cd", 20)
	sealed := textcrypt.New("old-key").Encrypt(plain)
	if got, ok := admin.OpenHmacSecret(textcrypt.New("new-key"), sealed); ok {
		t.Fatalf("opened under the wrong key: %q", got)
	}
	if _, ok := admin.OpenHmacSecret(textcrypt.New(""), sealed); ok {
		t.Fatal("opened with no key")
	}
	if got, ok := admin.OpenHmacSecret(textcrypt.New("new-key"), plain); !ok || got != plain {
		t.Fatalf("a row from before sealing: %q, %v", got, ok)
	}
}

// TestAdminGeneratedHmacKeyIsSealed drives the operator's endpoint: the response shows the secret once, the row
// does not hold it, and the reads never return it.
func TestAdminGeneratedHmacKeyIsSealed(t *testing.T) {
	db := freshPG(t)
	const iss, cid = "https://kc/realms/master", "admin"
	handler := admin.NewHandler(admin.NewRepo(db), nil, user.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, "", iss, cid)
	enc := textcrypt.New("test-key")
	handler.SetHmacEncryptor(enc)
	h := chi.NewRouter()
	handler.Routes(h)
	rc := &httpx.RequestContext{Sub: "op-1", Issuer: iss, Azp: cid}

	w := doAdmin(h, rc, "POST", "/admin/hmac-keys", `{"description":"x"}`)
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("the answer with the new secret has Cache-Control %q", got)
	}
	if w.Code != 200 {
		t.Fatalf("generate: %d %s", w.Code, w.Body)
	}
	data := dataOf(t, w)
	id, _ := data["id"].(string)
	secret, _ := data["secretKey"].(string)
	if !plainSecret.MatchString(secret) {
		t.Fatalf("the response's secret = %q", secret)
	}
	stored := storedSecret(t, db, id)
	if stored == secret || strings.Contains(stored, secret) {
		t.Fatal("the row holds the secret in plain text")
	}
	if got, ok := admin.OpenHmacSecret(enc, stored); !ok || got != secret {
		t.Fatalf("open = %q, %v", got, ok)
	}
	for _, path := range []string{"/admin/hmac-keys", "/admin/hmac-keys/" + id} {
		w := doAdmin(h, rc, "GET", path, "")
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		if strings.Contains(w.Body.String(), "secretKey") || strings.Contains(w.Body.String(), stored) {
			t.Errorf("%s returned the secret field: %s", path, w.Body)
		}
	}
}

// TestOpenHmacSecretWrongKeyNeverOpens: CBC without a MAC unpads about 1 in 256 wrong-key texts; none may open.
func TestOpenHmacSecretWrongKeyNeverOpens(t *testing.T) {
	plain := "sk" + strings.Repeat("ab", 20)
	wrong := textcrypt.New("new-key")
	for i := 0; i < 2000; i++ {
		if got, ok := admin.OpenHmacSecret(wrong, textcrypt.New("old-key").Encrypt(plain)); ok {
			t.Fatalf("round %d opened under the wrong key: %q", i, got)
		}
	}
}

// An operator's delete says in the audit log what was deleted, also where the id has a form of its own or where the
// path names the thing after what it belongs to. A delete that found nothing writes no event.
func TestOperatorDeleteNamesWhatItDeleted(t *testing.T) {
	db := freshPG(t)
	const iss, cid = "https://kc/realms/master", "admin"
	handler := admin.NewHandler(admin.NewRepo(db), nil, user.NewRepo(db), nil, nil, nil, nil, nil, audit.NewService(audit.NewRepo(db), slog.Default()), nil, "", iss, cid)
	h := chi.NewRouter()
	handler.Routes(h)
	do := func(path string) {
		t.Helper()
		if w := doAdmin(h, &httpx.RequestContext{Sub: "op-1", Issuer: iss, Azp: cid}, "DELETE", path, ""); w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	key := admin.NewAdminAPIKey("ci of the shop")
	id, secret := key["_id"].(string), key["secretKey"].(string)
	mustInsert(t, db, "hmac_keys", key)
	orgID := mustInsertID(t, db, "organization", pgdoc.M{"name": "acme"})
	roleID := mustInsertID(t, db, "roleDefinition", pgdoc.M{"organizationId": orgID, "name": "VIEWER", "permissions": []string{"organization:read"}})

	do("/admin/hmac-keys/pkunknown") // nothing there: no event
	do("/admin/hmac-keys/" + id)
	do("/admin/organizations/" + orgID + "/roles/" + roleID)

	role := auditEvents(t, db, pgdoc.M{"resourceType": "ORGANIZATION_ROLE"})[0]
	if role.ResourceID != roleID || role.ResourceMetadata["organizationId"] != orgID {
		t.Errorf("a role: %+v", role)
	}
	events := auditEvents(t, db, pgdoc.M{"resourceType": "HMAC_KEY"})
	if len(events) != 1 || events[0].ResourceID != id || len(events[0].Changes) != 1 || events[0].Changes[0].OldValue != "ci of the shop" {
		t.Errorf("a key: %+v", events)
	}
	if b, _ := json.Marshal(events); strings.Contains(string(b), secret) {
		t.Errorf("the event holds the secret: %s", b)
	}
}
