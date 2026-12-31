package vault

import (
	"encoding/json"
	"errors"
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

func TestAppPolicyMatrix(t *testing.T) {
	for _, tt := range []struct {
		name, path, acl string
		grant           AppPolicy
		allows          map[string]string
		denies          []string
	}{
		{"legacy reader", "shop/db", `path "secret/data/shop/db" { capabilities = ["read"] }`, AppPolicy{},
			map[string]string{"secret/data/shop/db": "read"}, []string{"secret/data/shop/api", "secret/metadata/shop", "secret/metadata/shop/db"}},
		{"exact update", "shop/db", `path "secret/data/shop/db" { capabilities = ["update"] }`, AppPolicy{Kind: AppKVPath, Update: true},
			map[string]string{"secret/data/shop/db": "update"}, []string{"secret/data/shop/db/another", "secret/delete/shop/db", "secret/metadata/shop"}},
		{"prefix", "shop/orders", `path "secret/data/shop/orders/*" { capabilities = ["read", "update"] }
path "secret/metadata/shop/orders/*" { capabilities = ["list"] }`, AppPolicy{Kind: AppKVPrefix, Read: true, List: true, Update: true},
			map[string]string{"secret/data/shop/orders/db": "read update", "secret/metadata/shop/orders": "list", "secret/metadata/shop/orders/inner/": "list"},
			[]string{"secret/data/shop/orders", "secret/data/shop/orders/", "secret/data/shop/orders-old/db", "secret/metadata/shop", "secret/metadata/shop/orders-old", "secret/data/shop/orders/../else", "secret/delete/shop/orders/db"}},
		{"list only", "shop", `path "secret/metadata/shop/*" { capabilities = ["list"] }`, AppPolicy{Kind: AppKVPrefix, List: true},
			map[string]string{"secret/metadata/shop/": "list"}, []string{"secret/data/shop/db", "secret/metadata/"}},
		{"encrypt", "orders", `path "transit/encrypt/orders" { capabilities = ["update"] }`, AppPolicy{Kind: AppTransit, Encrypt: true},
			map[string]string{"transit/encrypt/orders": "update"}, []string{"transit/decrypt/orders", "transit/encrypt/another", "transit/keys/orders"}},
		{"decrypt", "orders", `path "transit/decrypt/orders" { capabilities = ["update"] }`, AppPolicy{Kind: AppTransit, Decrypt: true},
			map[string]string{"transit/decrypt/orders": "update"}, []string{"transit/encrypt/orders", "transit/decrypt/another", "transit/keys/orders"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.grant.ACL(tt.path); got != tt.acl+revokeOwnToken {
				t.Fatalf("wrong policy: %s", got)
			}
			for path, want := range tt.allows {
				if got := strings.Join(tt.grant.Capabilities(tt.path, path), " "); got != want {
					t.Errorf("%s: %s, want %s", path, got, want)
				}
			}
			for _, path := range tt.denies {
				if got := tt.grant.Capabilities(tt.path, path); len(got) != 0 {
					t.Errorf("%s unexpectedly got %v", path, got)
				}
			}
		})
	}
}

func TestRemoveUnrecordedApp(t *testing.T) {
	for _, mode := range []string{"no mount", "nothing", "policy only", "complete", "foreign policy", "foreign role", "other mount", "unavailable"} {
		t.Run(mode, func(t *testing.T) {
			g := AppGrant{ID: strings.Repeat("a", 24), CredentialID: strings.Repeat("b", 24), Path: "shop/db", Days: 90}
			settings := map[string]any{"bind_secret_id": true, "token_no_default_policy": true, "token_policies": []string{g.name()}, "token_type": "service", "token_ttl": 300,
				"token_max_ttl": 300, "token_explicit_max_ttl": 300, "token_period": 0, "secret_id_ttl": g.ttl(), "secret_id_num_uses": 0}
			rows := map[string]any{"sys/auth": map[string]any{"approle/": map[string]string{"type": "approle"}}, g.role() + "/role-id": map[string]string{"role_id": fixtureRoleID}}
			policy := map[string]string{"name": g.name(), "policy": g.acl()}
			switch mode {
			case "no mount":
				rows["sys/auth"] = map[string]any{}
			case "other mount":
				rows["sys/auth"] = map[string]any{"approle/": map[string]string{"type": "userpass"}}
			case "policy only":
				rows[g.policy()] = policy
			case "complete", "unavailable":
				rows[g.policy()], rows[g.role()] = policy, settings
			case "foreign policy":
				policy["policy"] = "foreign"
				rows[g.policy()] = policy
			case "foreign role":
				settings["token_ttl"] = 301
				rows[g.policy()], rows[g.role()] = policy, settings
			}
			deletes := 0
			n := Namespace{path: "scope", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: historyTransport(func(r *http.Request) (*http.Response, error) {
				p, code := strings.TrimPrefix(r.URL.RequestURI(), "/v1/"), 200
				switch {
				case mode == "unavailable" && p == g.role():
					code = 503
				case r.Method == "DELETE":
					deletes++
					delete(rows, p)
					code = 204
				case r.Method != "GET":
					t.Fatal("unexpected operation")
				case rows[p] == nil:
					code = 404
				}
				b, _ := json.Marshal(map[string]any{"data": rows[p]})
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
			})}}}
			want := map[string]int{"policy only": 1, "complete": 2}[mode]
			ok := mode == "no mount" || mode == "nothing" || want > 0
			if err := n.RemoveApp(t.Context(), "parent", g, "", "", false, nil); (err == nil) != ok || deletes != want {
				t.Fatal("wrong decision", err, deletes)
			}
			if n.RemoveApp(t.Context(), "parent", g, fixtureRoleID, "", false, func() error { return nil }) != ErrInvalid {
				t.Fatal("half a record accepted")
			}
		})
	}
}

// approleMax is how long a SecretID of the fake lives at most. As in OpenBao, it
// is 32 days unless the mount has its own maximum.
func approleMax(t *testing.T, auth map[string]any) time.Duration {
	mount, _ := auth["approle/"].(map[string]any)
	config, ok := mount["config"].(map[string]any)
	if !ok {
		return 32 * 24 * time.Hour
	}
	d, err := time.ParseDuration(config["max_lease_ttl"].(string))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestVaultAppGrantAndSession(t *testing.T) {
	for _, mode := range []string{"ok", "a year", "mount of 32 days", "short login on a mount of 32 days", "voter clock ahead", "voter clock behind", "lives too long", "lost role delete", "lost policy delete", "role drift", "wrong metadata", "foreign ID", "expired", "other policy", "long session", "wrong credential", "non-service"} {
		t.Run(mode, func(t *testing.T) {
			g := AppGrant{ID: strings.Repeat("a", 24), CredentialID: strings.Repeat("b", 24), Path: "shop/db", Days: 90}
			rows := map[string]map[string]any{"sys/auth": {}}
			var skew time.Duration // the voter's clock against ours
			switch mode {
			case "a year":
				g.Days = 365
			case "short login on a mount of 32 days":
				g.Days = 32
				fallthrough
			case "mount of 32 days":
				rows["sys/auth"]["approle/"] = map[string]any{"type": "approle"}
			case "voter clock ahead":
				skew = 10 * time.Minute
			case "voter clock behind":
				skew = -10 * time.Minute
			}
			var created time.Time
			var life time.Duration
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
				case "POST sys/auth/approle":
					if rows["sys/auth"]["approle/"] != nil {
						t.Fatal("mounted twice")
					}
					rows["sys/auth"]["approle/"] = in
					code = 204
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
					created, life = time.Now().Add(skew), min(time.Duration(g.ttl())*time.Second, approleMax(t, rows["sys/auth"]))
					out = map[string]any{"data": map[string]any{"secret_id": fixtureSecretID, "secret_id_accessor": fixtureAppAccessor, "secret_id_ttl": int(life.Seconds())}}
				case "POST " + g.role() + "/secret-id-accessor/lookup":
					cred := g.CredentialID
					if mode == "wrong metadata" {
						cred = "foreign"
					}
					if mode == "lives too long" {
						life += time.Second
					}
					out = map[string]any{"data": map[string]any{"secret_id_accessor": fixtureAppAccessor, "creation_time": created, "expiration_time": created.Add(life), "metadata": map[string]string{"pc_cred": cred}}}
				case "POST " + g.role() + "/secret-id-accessor/destroy":
					if in["secret_id_accessor"] != fixtureAppAccessor {
						t.Fatal("wrong accessor")
					}
					if destroyed { // OpenBao answers an accessor that it does not have with a plain error
						code, out = 500, map[string]any{"errors": []string{"1 error occurred:\n\t* failed to find accessor entry for secret_id_accessor: \"" + fixtureAppAccessor + "\"\n\n"}}
						break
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
					if p == g.policy() && rows[g.role()] != nil {
						t.Fatal("deleted the policy before the role")
					}
					destroyed = true // the role takes its SecretIDs with it
					delete(rows, p)
					if mode == "lost role delete" && p == g.role() || mode == "lost policy delete" && p == g.policy() {
						return nil, io.ErrUnexpectedEOF
					}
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
			if mode == "wrong metadata" || mode == "lives too long" || mode == "mount of 32 days" {
				if err == nil || !destroyed || c.Reveal() != "" || errors.Is(err, ErrConfiguration) != (mode == "mount of 32 days") {
					t.Fatal("unverified credential escaped", err)
				}
				return
			}
			if left := time.Until(c.Expiry()); left > time.Duration(g.ttl())*time.Second || left < time.Duration(g.ttl())*time.Second+min(skew, 0)-time.Minute {
				t.Fatal("login does not live as long as asked", left, err)
			}
			if err != nil || c.Reveal() != fixtureSecretID || c.RoleID() != fixtureRoleID || c.Accessor() != fixtureAppAccessor || !c.Expiry().After(time.Now()) {
				t.Fatal("issue failed")
			}
			if _, err := n.IssueApp(t.Context(), "parent", g); err == nil {
				t.Fatal("adopted existing role")
			}
			if mode == "foreign ID" {
				if n.RemoveApp(t.Context(), "parent", g, fixtureSecretID, c.Accessor(), false, func() error { return nil }) == nil || destroyed {
					t.Fatal("deleted foreign role")
				}
				return
			}
			if mode == "expired" {
				destroyed = true // the periodic tidy of OpenBao removes the SecretID and its accessor, not the role
				remove := func(saved error) error {
					return n.RemoveApp(t.Context(), "parent", g, c.RoleID(), c.Accessor(), false, func() error { return saved })
				}
				if remove(ErrUnavailable) != ErrUnavailable || rows[g.role()] == nil {
					t.Fatal("deleted without a saved checkpoint")
				}
				if err := remove(nil); err != nil || len(rows) != 1 {
					t.Fatal("an expired login cannot be revoked", err)
				}
				return
			}
			if strings.HasPrefix(mode, "lost ") {
				checkpoint := false
				remove := func() error {
					return n.RemoveApp(t.Context(), "parent", g, c.RoleID(), c.Accessor(), checkpoint, func() error { checkpoint = true; return nil })
				}
				if remove() == nil || !checkpoint || rows[g.role()] != nil {
					t.Fatal("lost delete not checkpointed")
				}
				if mode == "lost role delete" {
					checkpoint = false
					if remove() == nil || rows[g.policy()] == nil {
						t.Fatal("unproven role absence removed policy")
					}
					checkpoint = true
					rows[g.policy()]["policy"] = "foreign"
					if remove() == nil || rows[g.policy()] == nil {
						t.Fatal("replaced policy removed")
					}
					rows[g.policy()]["policy"] = g.acl()
				}
				mode = "retry"
				if remove() != nil || remove() != nil || len(rows) != 1 {
					t.Fatal("incomplete retry")
				}
				return
			}
			s, err := n.LoginApp(t.Context(), "parent", g, c.RoleID(), c.Reveal())
			switch mode {
			case "other policy", "long session", "wrong credential", "non-service":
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
			if n.RemoveApp(t.Context(), "parent", g, c.RoleID(), c.Accessor(), false, nil) == nil || destroyed {
				t.Fatal("cleanup started without a checkpoint")
			}
			if n.RevokeAppAccessor(t.Context(), "parent", s.Accessor()) != nil || !revoked || n.RemoveApp(t.Context(), "parent", g, c.RoleID(), c.Accessor(), false, func() error { return nil }) != nil || len(rows) != 1 {
				t.Fatal("incomplete revoke")
			}
		})
	}
}

// The portal checks the workload itself: a role and a policy, never a SecretID.
func TestGrantWithoutSecret(t *testing.T) {
	g := AppGrant{ID: strings.Repeat("a", 24), CredentialID: strings.Repeat("b", 24), Path: "shop", Days: 90, Grant: AppPolicy{Kind: AppKVPrefix, Read: true, List: true}, NoSecret: true}
	rows := map[string]map[string]any{"sys/auth": {}}
	secrets, logins := 0, 0
	n := Namespace{path: "scope", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: historyTransport(func(r *http.Request) (*http.Response, error) {
		p, code := strings.TrimPrefix(r.URL.RequestURI(), "/v1/"), 200
		if r.Method != "GET" {
			code = 204
		}
		var in map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&in)
		}
		switch r.Method + " " + p {
		case "GET sys/auth", "GET " + g.role(), "GET " + g.policy(), "GET " + g.role() + "/role-id":
			if rows[p] == nil {
				code = 404
			}
		case "POST sys/auth/approle":
			rows["sys/auth"] = map[string]any{"approle/": in}
		case "POST " + g.policy():
			in["name"] = g.name()
			rows[p] = in
		case "POST " + g.role():
			rows[p], rows[p+"/role-id"] = in, map[string]any{"role_id": fixtureRoleID}
		case "DELETE " + g.role(), "DELETE " + g.policy():
			delete(rows, p)
		case "POST " + g.role() + "/secret-id":
			if in["metadata"] != `{"pc_cred":"`+g.CredentialID+`"}` || in["ttl"] != float64(60) || in["num_uses"] != float64(1) || r.Header.Get("X-Vault-Token") != "parent" {
				t.Error("SecretID for more than one login", in)
			}
			secrets++
			b, _ := json.Marshal(map[string]any{"data": map[string]any{"secret_id": fixtureSecretID, "secret_id_accessor": fixtureAppAccessor, "secret_id_ttl": 60}})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
		case "POST auth/approle/login":
			if in["role_id"] != fixtureRoleID || in["secret_id"] != fixtureSecretID || r.Header.Get("X-Vault-Token") != "" {
				t.Error("wrong login", in)
			}
			logins++
			a := authGrant("workload", g.name(), 300)
			a["metadata"] = map[string]string{"pc_cred": g.CredentialID, "role_name": g.name()}
			b, _ := json.Marshal(map[string]any{"auth": a})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
		default:
			t.Fatal("unexpected operation", r.Method, p)
		}
		b, _ := json.Marshal(map[string]any{"data": rows[p]})
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})}}}
	if _, err := n.IssueApp(t.Context(), "parent", g); err != ErrInvalid || len(rows["sys/auth"]) != 0 {
		t.Fatal("issued a SecretID", err)
	}
	if role, err := n.CreateApp(t.Context(), "parent", g); err != nil || role != fixtureRoleID || rows[g.policy()]["policy"] != g.Grant.ACL(g.Path) {
		t.Fatal("no role or another policy", role, err)
	}
	if _, err := n.CreateApp(t.Context(), "parent", g); err != ErrIdentity {
		t.Fatal("adopted an existing role", err)
	}
	if s, err := n.LoginWorkload(t.Context(), "parent", g, fixtureRoleID); err != nil || s.Token() != "workload" || s.TTL() != 300 || secrets != 1 || logins != 1 {
		t.Fatal("no session for a checked workload", err, secrets, logins)
	}
	withSecret := g
	withSecret.NoSecret = false
	if _, err := n.LoginWorkload(t.Context(), "parent", withSecret, fixtureRoleID); err != ErrInvalid || secrets != 1 {
		t.Fatal("made a SecretID for a grant that has one", err)
	}
	checkpoints := 0
	checkpoint := func() error { checkpoints++; return nil }
	if n.RemoveApp(t.Context(), "parent", g, fixtureRoleID, fixtureAppAccessor, false, checkpoint) != ErrInvalid || rows[g.role()] == nil {
		t.Fatal("removed by the handles of another kind")
	}
	if err := n.RemoveApp(t.Context(), "parent", g, fixtureRoleID, "", false, checkpoint); err != nil || checkpoints != 1 || rows[g.role()] != nil || rows[g.policy()] != nil {
		t.Fatal("role or policy left behind", err)
	}
}

func TestVaultAppGrantShape(t *testing.T) {
	for _, path := range []string{"", "*", "shop/*", "a/+", "../db", "a\"", "a/"} {
		if (AppGrant{ID: strings.Repeat("a", 24), CredentialID: strings.Repeat("b", 24), Path: path, Days: 90}).valid() {
			t.Fatal("invalid grant accepted")
		}
	}
	for _, days := range []int{0, -1, 366} {
		if (AppGrant{ID: strings.Repeat("a", 24), CredentialID: strings.Repeat("b", 24), Path: "shop/db", Days: days}).valid() {
			t.Fatal("invalid lifetime accepted")
		}
	}
}
