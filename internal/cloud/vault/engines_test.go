package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// Check the exact, ordered wire contract including namespace and credential.
type exchange struct {
	method, path, token, body string
	status                    int
	response                  string
}

func script(t *testing.T, scope string, calls ...exchange) *Client {
	t.Helper()
	var mu sync.Mutex
	index := 0
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		if index != len(calls) {
			t.Errorf("completed %d of %d exchanges", index, len(calls))
		}
	})
	return fake(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if index >= len(calls) {
			t.Error("unexpected extra request")
			w.WriteHeader(500)
			return
		}
		want := calls[index]
		index++
		ns := scope
		if strings.HasPrefix(want.path, "sys/namespaces/") {
			ns = ""
		}
		if r.RequestURI != "/v1/"+want.path || r.Method != want.method || r.Header.Get("X-Vault-Namespace") != ns || r.Header.Get("X-Vault-Token") != want.token {
			t.Errorf("unexpected route or credentials at request %d", index)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error("unable to read request")
		}
		if want.body != "" {
			var got, expected any
			if r.Header.Get("Content-Type") != "application/json" || json.Unmarshal(body, &got) != nil || json.Unmarshal([]byte(want.body), &expected) != nil || !reflect.DeepEqual(got, expected) {
				t.Errorf("wrong payload at request %d", index)
			}
		} else if len(body) > 0 {
			t.Error("expected no body")
		}
		w.WriteHeader(want.status)
		io.WriteString(w, want.response)
	})
}

func TestCreateReadbackMustMatch(t *testing.T) {
	i, _ := NewIntent(project, "r1")
	metadata := map[string]string{"pc_project": project, "pc_service": "r1"}
	first, _ := json.Marshal(identity{ID: "first", Path: i.Path + "/", Metadata: metadata})
	second, _ := json.Marshal(identity{ID: "second", Path: i.Path + "/", Metadata: metadata})
	body, _ := json.Marshal(map[string]any{"custom_metadata": metadata})
	path := "sys/namespaces/" + i.Path
	c := script(t, "", exchange{"GET", path, "control", "", 404, ""}, exchange{"POST", path, "control", string(body), 200, string(first)}, exchange{"GET", path, "control", "", 200, string(second)})
	if ack, err := c.ReconcileNamespace(t.Context(), "control", i); err != ErrIdentity || ack != (Binding{i, "first"}) {
		t.Error("accepted replacement or lost original acknowledgement")
	}
}

func TestReconcileNamespaceDoesNotPostAfterUnprovenLookup(t *testing.T) {
	i, _ := NewIntent(project, "r1")
	foreign, _ := json.Marshal(identity{ID: "foreign", Path: i.Path + "/", Metadata: map[string]string{"pc_project": project, "pc_service": "other"}})
	path := "sys/namespaces/" + i.Path
	for _, tc := range []struct {
		code     int
		response string
		want     error
	}{
		{403, "", ErrDenied}, {503, "", ErrUnavailable}, {200, string(foreign), ErrIdentity},
	} {
		c := script(t, "", exchange{"GET", path, "control", "", tc.code, tc.response})
		if got, err := c.ReconcileNamespace(t.Context(), "control", i); got != (Binding{}) || err != tc.want {
			t.Errorf("lookup status %d: returned binding or wrong error: %v", tc.code, err)
		}
	}
}

func TestPrepareEngines(t *testing.T) {
	i, _ := NewIntent(project, "r1")
	b := Binding{i, "owned"}
	owner, _ := json.Marshal(identity{ID: b.ID, Path: i.Path + "/", Metadata: map[string]string{"pc_project": project, "pc_service": "r1"}})
	verify := exchange{"GET", "sys/namespaces/" + i.Path, "control", "", 200, string(owner)}
	kv := exchange{"GET", "sys/mounts/secret", "control", "", 200, `{"data":{"type":"kv","options":{"version":"2"}}}`}
	transit := exchange{"GET", "sys/mounts/transit", "control", "", 200, `{"data":{"type":"transit"}}`}
	create := exchange{"POST", "sys/mounts/transit", "control", `{"type":"transit"}`, 204, ""}
	config := []exchange{
		{"POST", "secret/config", "control", `{"cas_required":true,"max_versions":10,"delete_version_after":"0s"}`, 204, ""},
		{"GET", "secret/config", "control", "", 200, `{"data":{"cas_required":true,"max_versions":10,"delete_version_after":"0s"}}`},
		{"POST", "transit/config/keys", "control", `{"disable_upsert":true}`, 200, `{}`},
		{"GET", "transit/config/keys", "control", "", 200, `{"data":{"disable_upsert":true}}`},
	}
	t.Run("first install interrupted then resumed", func(t *testing.T) {
		calls := []exchange{verify,
			{"GET", "sys/mounts/secret", "control", "", 400, `{"errors":["No secret engine mount at secret/"]}`},
			{"GET", "sys/mounts/transit", "control", "", 404, ""},
			{"POST", "sys/mounts/secret", "control", `{"type":"kv","options":{"version":"2"}}`, 204, ""}, kv,
			{"POST", "sys/mounts/transit", "control", `{"type":"transit"}`, 503, ""},
			verify, kv, {"GET", "sys/mounts/transit", "control", "", 404, ""}, create, transit,
		}
		c := script(t, i.Path, append(calls, config...)...)
		if err := c.PrepareEngines(t.Context(), "control", b); err != ErrUnavailable {
			t.Error("partial provisioning did not fail")
		}
		if err := c.PrepareEngines(t.Context(), "control", b); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("refuse KV v1 before mutation", func(t *testing.T) {
		c := script(t, i.Path, verify, exchange{"GET", "sys/mounts/secret", "control", "", 200, `{"data":{"type":"kv","options":{"version":"1"}}}`})
		if err := c.PrepareEngines(t.Context(), "control", b); err != ErrConfiguration {
			t.Error("adopted wrong engine")
		}
	})
	t.Run("unknown client error is not an absent mount", func(t *testing.T) {
		c := script(t, i.Path, verify, exchange{"GET", "sys/mounts/secret", "control", "", 400, `{"errors":["No secret engine mount at transit/"]}`})
		if err := c.PrepareEngines(t.Context(), "control", b); err != ErrInvalid {
			t.Error("unexpected response treated as permission to create")
		}
	})
	t.Run("upsert still enabled", func(t *testing.T) {
		calls := append([]exchange{verify, kv, transit}, config...)
		calls[len(calls)-1].response = `{"data":{"disable_upsert":false}}`
		c := script(t, i.Path, calls...)
		if err := c.PrepareEngines(t.Context(), "control", b); err != ErrConfiguration {
			t.Error("accepted failed configuration")
		}
	})
	t.Run("binding replaced", func(t *testing.T) {
		c := script(t, i.Path, verify)
		if err := c.PrepareEngines(t.Context(), "control", Binding{i, "other"}); err != ErrIdentity {
			t.Error("configured foreign namespace")
		}
	})
}

const keyJSON = `{"data":{"name":"demo","type":"aes256-gcm96","latest_version":1,"min_decryption_version":1,"exportable":false,"allow_plaintext_backup":false,"deletion_allowed":false,"derived":false}}`

func TestTransitContract(t *testing.T) {
	first := exchange{"GET", "transit/keys/demo", "manager", "", 200, keyJSON}
	second := first
	second.response = strings.Replace(keyJSON, `"latest_version":1`, `"latest_version":2`, 1)
	c := script(t, "verified",
		exchange{"GET", "transit/keys/demo", "manager", "", 404, `{"errors":[]}`},
		exchange{"POST", "transit/keys/demo", "manager", `{"type":"aes256-gcm96","derived":false,"exportable":false,"allow_plaintext_backup":false}`, 204, ""}, first,
		first, first, exchange{"POST", "transit/keys/demo/rotate", "manager", "", 204, ""}, second, second,
		exchange{"POST", "transit/encrypt/demo", "workload", `{"plaintext":"Zml4dHVyZQ=="}`, 200, `{"data":{"ciphertext":"vault:v2:opaque"}}`},
		exchange{"POST", "transit/decrypt/demo", "workload", `{"ciphertext":"vault:v2:opaque"}`, 200, `{"data":{"plaintext":"Zml4dHVyZQ=="}}`},
	)
	n := Namespace{c, "verified"}
	ctx := t.Context()
	if key, err := n.CreateKey(ctx, "manager", "demo"); err != nil || key.Latest != 1 {
		t.Fatal("create failed", err)
	}
	if _, err := n.CreateKey(ctx, "manager", "demo"); err != ErrConflict {
		t.Fatal("duplicate accepted")
	}
	if key, err := n.RotateKey(ctx, "manager", "demo", 1); err != nil || key.Latest != 2 {
		t.Fatal("rotate failed", err)
	}
	if _, err := n.RotateKey(ctx, "manager", "demo", 1); err != ErrConflict {
		t.Fatal("rotated stale version")
	}
	ciphertext, err := n.Encrypt(ctx, "workload", "demo", []byte("fixture"))
	if err != nil || ciphertext.Value() != "vault:v2:opaque" {
		t.Fatal("encryption contract", err)
	}
	plain, err := n.Decrypt(ctx, "workload", "demo", ciphertext.Value())
	if err != nil || string(plain.Reveal()) != "fixture" {
		t.Fatal("decryption contract", err)
	}
	for _, v := range []any{ciphertext, plain} {
		encoded, _ := json.Marshal(v)
		if string(encoded) != "{}" || fmt.Sprintf("%+v %#v", v, v) != "[redacted] [redacted]" {
			t.Error("unredacted output")
		}
	}
}

func TestTransitRejectsUnsafeOrMissingSettings(t *testing.T) {
	for _, key := range []string{"exportable", "allow_plaintext_backup", "deletion_allowed", "derived"} {
		for _, value := range []string{"null", "true"} {
			body := strings.Replace(keyJSON, `"`+key+`":false`, `"`+key+`":`+value, 1)
			n := Namespace{script(t, "verified", exchange{"GET", "transit/keys/demo", "manager", "", 200, body}), "verified"}
			if _, err := n.Key(t.Context(), "manager", "demo"); err != ErrConfiguration {
				t.Errorf("accepted %s=%s", key, value)
			}
		}
	}
	n := Namespace{script(t, "verified"), "verified"}
	if _, err := n.Encrypt(t.Context(), "child", "nested/demo", []byte("fixture")); err != ErrInvalid {
		t.Error("accepted nested name")
	}
	if _, err := n.Encrypt(t.Context(), "child", "demo", make([]byte, maxPlaintext+1)); err != ErrInvalid {
		t.Error("accepted unbounded input")
	}
	if _, err := n.Decrypt(t.Context(), "child", "demo", strings.Repeat("a", maxCiphertext+1)); err != ErrInvalid {
		t.Error("accepted unbounded input")
	}
}

func TestUnroutableKey(t *testing.T) {
	// framework.GenericNameRegex of OpenBao, which anchors it.
	route := regexp.MustCompile(`^\w(([\w-.]+)?\w)?$`)
	for _, name := range []string{"a", "_", "orders", "Orders_2", "a.b-c", "a--b", strings.Repeat("a", 64), "-", "-a", "a-", "a.", "shop.orders-"} {
		if !ValidKey(name) || RoutableKey(name) != route.MatchString(name) {
			t.Errorf("%q: OpenBao has a route: %v", name, route.MatchString(name))
		}
	}
	for _, name := range []string{"", ".", ".a", "a/b", "a\n", strings.Repeat("a", 65)} {
		if RoutableKey(name) {
			t.Errorf("%q accepted", name)
		}
	}
	n := Namespace{script(t, "verified", exchange{"GET", "transit/keys/orders-", "manager", "", 404, `{"errors":["1 error occurred:\n\t* unsupported path\n\n"]}`}), "verified"}
	if _, err := n.Key(t.Context(), "manager", "orders-"); err != ErrUnavailable {
		t.Error("a missing route was taken for a missing key", err)
	}
}
