package vault

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestTransitDecryptionFloor(t *testing.T) {
	// The provider, not the portal, interprets ciphertext versions.
	metadata := strings.Replace(keyJSON, `"latest_version":1`, `"latest_version":2`, 1)
	retired := false
	transport := historyTransport(func(r *http.Request) (*http.Response, error) {
		var body, reply string
		if r.Body != nil {
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			body = string(b)
		}
		status := 200
		switch r.Method + " " + r.URL.RequestURI() {
		case "GET /v1/transit/keys/demo":
			reply = metadata
		case "POST /v1/transit/keys/demo/config":
			if body != `{"min_decryption_version":2}` || retired {
				t.Fatal("unexpected key configuration")
			}
			retired = true
			metadata = strings.Replace(metadata, `"min_decryption_version":1`, `"min_decryption_version":2`, 1)
		case "POST /v1/transit/decrypt/demo":
			reply = `{"data":{"plaintext":"YQ=="}}`
			if retired && body == `{"ciphertext":"vault:v1:old"}` {
				status, reply = 400, `{"errors":["version too old"]}`
			}
		default:
			t.Fatal("unexpected key operation")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	n := Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}
	ctx := t.Context()
	if _, err := n.Decrypt(ctx, "reader", "demo", "vault:v1:old"); err != nil {
		t.Fatal(err)
	}
	if _, err := n.SetMinDecryption(ctx, "manager", "demo", 1, 1); err != ErrConflict || retired {
		t.Fatal("stale configuration accepted")
	}
	if k, err := n.SetMinDecryption(ctx, "manager", "demo", 2, 2); err != nil || k.MinDecryption != 2 {
		t.Fatal("floor not confirmed", err)
	}
	if _, err := n.Decrypt(ctx, "reader", "demo", "vault:v1:old"); err != ErrInvalid {
		t.Fatal("old ciphertext accepted")
	}
	if _, err := n.Decrypt(ctx, "reader", "demo", "vault:v2:new"); err != nil {
		t.Fatal(err)
	}
}

func TestTransitGuardedDelete(t *testing.T) {
	const path = "transit/keys/demo"
	key := exchange{"GET", path, "manager", "", 200, keyJSON}
	armed := key
	armed.response = strings.Replace(keyJSON, `"deletion_allowed":false`, `"deletion_allowed":true`, 1)
	enable := exchange{"POST", path + "/config", "manager", `{"deletion_allowed":true}`, 204, ""}
	reset := exchange{"POST", path + "/config", "manager", `{"deletion_allowed":false}`, 204, ""}
	remove := exchange{"DELETE", path, "manager", "", 204, ""}
	lostEnable, failedDelete := enable, remove
	lostEnable.status, failedDelete.status = 503, 503
	for _, tc := range []struct {
		name  string
		calls []exchange
		want  error
	}{
		{"verified absent", []exchange{enable, armed, remove, {"GET", path, "manager", "", 404, `{"errors":[]}`}}, nil},
		{"edge 404", []exchange{enable, armed, remove, {"GET", path, "manager", "", 404, ""}}, ErrUnavailable},
		{"lost enable", []exchange{lostEnable, armed, reset, key}, ErrUnavailable},
		{"enable not applied", []exchange{enable, key, key}, ErrUnavailable},
		{"failed deletion", []exchange{enable, armed, failedDelete, armed, reset, key}, ErrUnavailable},
		{"still present", []exchange{enable, armed, remove, armed, reset, key}, ErrUnavailable},
		{"reset not applied", []exchange{enable, armed, failedDelete, armed, reset, armed}, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := Namespace{script(t, "child", append([]exchange{key, key}, tc.calls...)...), "child"}
			if n.DeleteKey(t.Context(), "manager", "demo", "other", 1) != ErrInvalid || n.DeleteKey(t.Context(), "manager", "demo", "demo", 2) != ErrConflict {
				t.Fatal("confirmation or expected version ignored")
			}
			if err := n.DeleteKey(t.Context(), "manager", "demo", "demo", 1); err != tc.want {
				t.Fatal("wrong deletion outcome", err)
			}
		})
	}
}

func TestTransitInterruptedDeleteRepairsOnlyProtection(t *testing.T) {
	const role = ProjectTransitManage
	policy, _ := json.Marshal(map[string]any{"data": map[string]string{"name": role, "policy": transitManageACL}})
	grant, _ := json.Marshal(map[string]any{"auth": authGrant("manager", role, 60)})
	armed := strings.Replace(keyJSON, `"deletion_allowed":false`, `"deletion_allowed":true`, 1)
	c := script(t, "child",
		exchange{"GET", "sys/policies/acl/" + role, "service", "", 200, string(policy)},
		exchange{"GET", "auth/token/roles/" + role, "service", "", 200, `{"data":{"allowed_policies":["pc-transit-manage"],"token_no_default_policy":true,"renewable":false,"orphan":true,"token_type":"service","token_explicit_max_ttl":60,"token_period":0}}`},
		exchange{"POST", "auth/token/create/" + role, "service", `{"policies":["pc-transit-manage"],"ttl":"60s","explicit_max_ttl":"60s","renewable":false,"no_default_policy":true,"type":"service"}`, 200, string(grant)},
		exchange{"GET", "transit/keys/demo", "manager", "", 200, armed},
		exchange{"POST", "transit/keys/demo/config", "manager", `{"deletion_allowed":false}`, 204, ""},
		exchange{"GET", "transit/keys/demo", "manager", "", 200, keyJSON},
		exchange{"POST", "auth/token/revoke-self", "manager", "", 204, ""})
	if gone, err := (Namespace{c, "child"}).RecoverKeyDelete(t.Context(), "service", "demo", 1); err != nil || gone {
		t.Fatal("failed to restore deletion protection", err)
	}
}
