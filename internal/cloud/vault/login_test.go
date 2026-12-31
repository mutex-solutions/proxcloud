package vault

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"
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

func TestVaultIssueCLI(t *testing.T) {
	scope := "p-" + project + "-" + project
	for _, tc := range []struct {
		name  string
		left  time.Duration
		write bool
		role  string
		max   int
		drift string
		fails bool
	}{
		{name: "source ends first", left: 12 * time.Minute, role: cliRead, max: 720}, {name: "one hour", left: 9 * time.Hour, write: true, role: cliWrite, max: 3600},
		{name: "source ended", left: -time.Second, fails: true}, {name: "under a second", left: 500 * time.Millisecond, role: cliRead, fails: true},
		{name: "longer lease", left: 12 * time.Minute, role: cliRead, drift: "lease_duration", fails: true}, {name: "other policy", left: 12 * time.Minute, role: cliRead, drift: "policies", fails: true},
		{name: "changed role", left: 12 * time.Minute, role: cliRead, drift: "role", fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asked, revokes int
			c := fake(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Vault-Namespace") != scope {
					t.Error("outside the namespace")
				}
				reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
				switch r.URL.Path {
				case "/v1/sys/policies/acl/" + tc.role:
					acl := ""
					for _, p := range projectPolicies {
						if p.name == tc.role {
							acl = p.acl + revokeOwnToken
						}
					}
					reply(map[string]any{"data": map[string]string{"name": tc.role, "policy": acl}})
				case "/v1/auth/token/roles/" + tc.role:
					max := cliMaxSeconds
					if tc.drift == "role" {
						max++
					}
					reply(map[string]any{"data": map[string]any{"allowed_policies": []string{tc.role}, "token_no_default_policy": true, "renewable": false, "orphan": true, "token_type": "service", "token_explicit_max_ttl": max, "token_period": 0}})
				case "/v1/auth/token/create/" + tc.role:
					var b map[string]any
					_ = json.NewDecoder(r.Body).Decode(&b)
					ttl, _ := time.ParseDuration(b["ttl"].(string))
					asked = int(ttl / time.Second)
					if b["explicit_max_ttl"] != b["ttl"] || b["renewable"] != false || b["no_default_policy"] != true {
						t.Error("unbounded token")
					}
					g := authGrant("cli", tc.role, asked)
					switch tc.drift {
					case "lease_duration":
						g[tc.drift] = asked + 1
					case "policies":
						g[tc.drift] = []string{tc.role, "default"}
					}
					reply(map[string]any{"auth": g})
				case "/v1/auth/token/revoke-self":
					revokes++
					w.WriteHeader(204)
				default:
					t.Error("unexpected route", r.URL.Path)
				}
			})
			end := time.Now().Add(tc.left)
			s, expires, err := (Namespace{c, scope}).IssueCLI(t.Context(), "parent", tc.write, end)
			if (err != nil) != tc.fails || (s.Token() == "cli") == tc.fails {
				t.Fatal("unexpected answer", err)
			}
			if issuedBad := tc.drift == "lease_duration" || tc.drift == "policies"; (revokes == 1) != issuedBad || revokes > 1 {
				t.Fatal("revocations", revokes)
			}
			if !tc.fails && (asked > tc.max || asked < tc.max-30 || expires.After(end) || s.Accessor() == "") {
				t.Fatal("lifetime", asked, expires, end)
			}
		})
	}
}

// The restored storage no longer knows the token, so its revocation fails.
func TestVaultRestoreLoginKeepsTheResult(t *testing.T) {
	login := bootstrapRoles().Snapshot
	stop := errors.New("result of the restore")
	for _, grant := range []string{restorePolicy, snapshotPolicy} {
		c := fake(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/auth/approle/login" {
				w.WriteHeader(403)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"auth": authGrant("restore", grant, restoreTTL)})
		})
		for _, want := range []error{nil, stop} {
			ran := false
			err := c.WithVaultRestore(t.Context(), login.RoleID, login.SecretID, func(string) error { ran = true; return want })
			if ran != (grant == restorePolicy) || ran && err != want || !ran && err == nil {
				t.Fatal("wrong login used or result lost", grant, ran, err)
			}
		}
	}
}
