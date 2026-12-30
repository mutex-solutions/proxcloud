package vault

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"testing"
)

func authGrant(token, policy string, ttl int) map[string]any {
	return map[string]any{"client_token": token, "accessor": "fixture-accessor", "policies": []string{policy}, "token_policies": []string{policy}, "token_type": "service", "lease_duration": ttl, "renewable": false}
}

func TestVaultScopedLogins(t *testing.T) {
	const rid = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
	const sid = "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"
	const role = "pc-kv-write"
	scope := "p-" + project + "-" + project
	var revoked []string
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.RawQuery != "" {
			t.Error("unexpected method or query")
		}
		tok, ns := r.Header.Get("X-Vault-Token"), r.Header.Get("X-Vault-Namespace")
		switch r.URL.Path {
		case "/v1/auth/approle/login":
			var b map[string]string
			if json.NewDecoder(r.Body).Decode(&b) != nil || !reflect.DeepEqual(b, map[string]string{"role_id": rid, "secret_id": sid}) || tok != "" || ns != "" {
				t.Error("credential outside fixed login")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": authGrant("parent", provisionerPolicy, 300)})
		case "/v1/auth/token/create/" + role:
			var b map[string]any
			if json.NewDecoder(r.Body).Decode(&b) != nil || b["ttl"] != "60s" || b["renewable"] != false || b["no_default_policy"] != true || !reflect.DeepEqual(b["policies"], []any{role}) || tok != "parent" || ns != scope {
				t.Error("unscoped child creation")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": authGrant("child", role, 60)})
		case "/v1/auth/token/revoke-self":
			revoked = append(revoked, tok+":"+ns)
			w.WriteHeader(204)
		default:
			t.Error("unexpected route")
			w.WriteHeader(404)
		}
	})
	stop := errors.New("operation stopped")
	err := c.WithProvisioner(ctx, rid, sid, func(p string) error {
		return (Namespace{c, scope}).WithProjectToken(ctx, p, role, func(child string) error {
			if child != "child" {
				t.Error("wrong operation token")
			}
			cancel()
			return stop
		})
	})
	if err != stop || !slices.Equal(revoked, []string{"child:" + scope, "parent:"}) {
		t.Fatal("did not revoke both scoped grants after cancellation")
	}
}

func TestVaultRefusesUnexpectedGrant(t *testing.T) {
	const role = "pc-transit-read"
	for _, which := range []string{"extra policy", "identity", "missing field", "other role", "root", "excess TTL", "renewable", "batch", "no token", "parent reused", "revocation failed"} {
		t.Run(which, func(t *testing.T) {
			var revokes, uses int
			c := fake(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/auth/token/revoke-self" {
					revokes++
					if which == "revocation failed" {
						w.WriteHeader(403)
					} else {
						w.WriteHeader(204)
					}
					return
				}
				g := authGrant("dummy", role, 60)
				switch which {
				case "extra policy":
					g["policies"] = []string{role, "default"}
				case "identity":
					g["identity_policies"] = []string{"admin"}
				case "missing field":
					delete(g, "renewable")
				case "other role":
					g["token_policies"] = []string{"pc-transit-admin"}
				case "root":
					g["policies"] = []string{"root"}
				case "excess TTL":
					g["lease_duration"] = 61
				case "renewable":
					g["renewable"] = true
				case "batch":
					g["token_type"] = "batch"
				case "no token":
					g["client_token"] = ""
				case "parent reused":
					g["client_token"] = "parent"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"auth": g})
			})
			ns := Namespace{c, "p-" + project + "-" + project}
			err := ns.WithProjectToken(t.Context(), "parent", role, func(string) error { uses++; return nil })
			if err == nil || (uses == 1) != (which == "revocation failed") || (revokes == 1) != (which != "no token" && which != "parent reused") {
				t.Fatal("unexpected grant reached callback or cleanup failed")
			}
		})
	}
	if (Namespace{}).WithProjectToken(t.Context(), "parent", "root", func(string) error { return nil }) != ErrInvalid {
		t.Fatal("unknown role accepted")
	}
}
