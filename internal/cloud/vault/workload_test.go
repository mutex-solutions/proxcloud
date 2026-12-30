package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	fixtureRoleID      = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
	fixtureSecretID    = "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"
	fixtureAppAccessor = "cccccccc-cccc-4ccc-cccc-cccccccccccc"
)

func TestVaultAppGrantAndSession(t *testing.T) {
	for _, mode := range []string{"ok", "role drift", "wrong metadata", "foreign ID", "other policy", "long session", "wrong credential", "non-service"} {
		t.Run(mode, func(t *testing.T) {
			g := AppGrant{ID: strings.Repeat("a", 24), CredentialID: strings.Repeat("b", 24), Path: "shop/db", Days: 90}
			rows := map[string]map[string]any{"sys/auth": {"approle/": map[string]any{"type": "approle"}}}
			var issued, destroyed, revoked bool
			transport := historyTransport(func(r *http.Request) (*http.Response, error) {
				p := strings.TrimPrefix(r.URL.RequestURI(), "/v1/")
				token := r.Header.Get("X-Vault-Token")
				if r.Header.Get("X-Vault-Namespace") != "scope" || token != "parent" && p != "auth/approle/login" && p != "auth/token/revoke-self" {
					t.Fatal("wrong scope")
				}
				var in map[string]any
				if r.Body != nil {
					if json.NewDecoder(r.Body).Decode(&in) != nil {
						t.Fatal("invalid JSON")
					}
					r.Body.Close()
				}
				code := 200
				var out any
				switch r.Method + " " + p {
				case "GET sys/auth", "GET " + g.policy(), "GET " + g.role():
					if rows[p] == nil {
						code = 404
					} else {
						out = map[string]any{"data": rows[p]}
					}
				case "POST " + g.policy(), "POST " + g.role():
					if rows[p] != nil {
						t.Fatal("overwrote role")
					}
					if p == g.policy() && in["policy"] != `path "secret/data/shop/db" { capabilities = ["read"] }`+revokeOwnToken {
						t.Fatal("scope wider than exact leaf")
					}
					if p == g.policy() {
						in["name"] = g.name()
					}
					rows[p] = in
					code = 204
					if mode == "role drift" && p == g.role() {
						in["token_explicit_max_ttl"] = 301
					}
				case "GET " + g.role() + "/role-id":
					out = map[string]any{"data": map[string]string{"role_id": fixtureRoleID}}
				case "POST " + g.role() + "/secret-id":
					if in["metadata"] != `{"pc_cred":"`+g.CredentialID+`"}` || in["ttl"] != float64(g.ttl()) {
						t.Fatal("wrong credential scope")
					}
					issued = true
					out = map[string]any{"data": map[string]any{"secret_id": fixtureSecretID, "secret_id_accessor": fixtureAppAccessor, "secret_id_ttl": g.ttl()}}
				case "POST " + g.role() + "/secret-id-accessor/lookup":
					cred := g.CredentialID
					if mode == "wrong metadata" {
						cred = "foreign"
					}
					out = map[string]any{"data": map[string]any{"secret_id_accessor": fixtureAppAccessor, "expiration_time": time.Now().Add(24 * time.Hour), "metadata": map[string]string{"pc_cred": cred}}}
				case "POST " + g.role() + "/secret-id-accessor/destroy":
					if in["secret_id_accessor"] != fixtureAppAccessor {
						t.Fatal("wrong accessor")
					}
					destroyed = true
					code = 204
				case "POST auth/approle/login":
					if token != "" || in["role_id"] != fixtureRoleID || in["secret_id"] != fixtureSecretID {
						t.Fatal("bad app authentication request")
					}
					a := authGrant("workload", g.name(), 300)
					meta := map[string]string{"pc_cred": g.CredentialID, "role_name": g.name()}
					a["metadata"] = meta
					switch mode {
					case "other policy":
						a["policies"] = []string{g.name(), "default"}
					case "long session":
						a["lease_duration"] = 301
					case "wrong credential":
						meta["pc_cred"] = "other"
					case "non-service":
						a["token_type"] = "batch"
					}
					out = map[string]any{"auth": a}
				case "POST auth/token/revoke-self":
					if token != "workload" {
						t.Fatal("wrong revocation")
					}
					revoked = true
					code = 204
				case "POST auth/token/revoke-accessor":
					if in["accessor"] != "fixture-accessor" {
						t.Fatal("wrong token accessor")
					}
					revoked = true
					code = 204
				case "DELETE " + g.policy(), "DELETE " + g.role():
					if !destroyed {
						t.Fatal("deleted before credential invalidation")
					}
					delete(rows, p)
					code = 204
				default:
					t.Fatal("unexpected operation")
				}
				b, _ := json.Marshal(out)
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
			})
			n := Namespace{client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}, path: "scope"}
			c, err := n.IssueApp(t.Context(), "parent", g)
			if mode == "role drift" {
				if err == nil || issued {
					t.Fatal("issued on drift")
				}
				return
			}
			if mode == "wrong metadata" {
				if err == nil || !destroyed || c.Reveal() != "" {
					t.Fatal("unverified credential escaped")
				}
				return
			}
			if err != nil || c.Reveal() != fixtureSecretID || c.RoleID() != fixtureRoleID || c.Accessor() != fixtureAppAccessor || !c.Expiry().After(time.Now()) {
				t.Fatal("issue failed")
			}
			if _, err := n.IssueApp(t.Context(), "parent", g); err == nil {
				t.Fatal("adopted existing role")
			}
			if mode == "foreign ID" {
				if n.RemoveApp(t.Context(), "parent", g, fixtureSecretID, c.Accessor()) == nil || destroyed {
					t.Fatal("deleted foreign role")
				}
				return
			}
			s, err := n.LoginApp(t.Context(), "parent", g, c.RoleID(), c.Reveal())
			if mode != "ok" {
				if err == nil || s.Token() != "" || !revoked {
					t.Fatal("bad token admitted")
				}
				return
			}
			if err != nil || s.Token() != "workload" || s.TTL() != 300 {
				t.Fatal("login failed")
			}
			b, _ := json.Marshal([]any{c, s})
			if string(b) != "[{},{}]" || fmt.Sprintf("%#v %v", c, s) != "[redacted] [redacted]" {
				t.Fatal("credential serialized")
			}
			if n.RevokeAppAccessor(t.Context(), "parent", s.Accessor()) != nil || !revoked || n.RemoveApp(t.Context(), "parent", g, c.RoleID(), c.Accessor()) != nil || len(rows) != 1 {
				t.Fatal("incomplete revoke")
			}
		})
	}
}
func TestVaultAppGrantShape(t *testing.T) {
	for _, path := range []string{"", "*", "shop/*", "a/+", "../db", "a\"", "a/"} {
		if (AppGrant{strings.Repeat("a", 24), strings.Repeat("b", 24), path, 90}).valid() {
			t.Fatal("invalid grant accepted")
		}
	}
	for _, days := range []int{0, -1, 366} {
		if (AppGrant{strings.Repeat("a", 24), strings.Repeat("b", 24), "shop/db", days}).valid() {
			t.Fatal("invalid lifetime accepted")
		}
	}
}
