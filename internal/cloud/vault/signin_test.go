package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
)

// signInFixture answers like OpenBao 2.7.4: a config read never has the client
// secret, a read has more fields than were written, and a role stays until it
// is deleted.
type signInFixture struct {
	rows  map[string]map[string]any
	log   []string
	drift string // a field that a read shows changed
	start string // the auth_url of the next sign-in
}

func newSignInFixture() (*signInFixture, Namespace) {
	f := &signInFixture{rows: map[string]map[string]any{"sys/auth": {"token/": map[string]any{"type": "ns_token"}}}, start: "https://id.example.org/realms/customers/protocol/openid-connect/auth?state=st_x"}
	n := Namespace{path: "p-one"}
	for _, p := range projectPolicies {
		if p.name == cliRead || p.name == cliWrite {
			f.rows["sys/policies/acl/"+p.name] = map[string]any{"name": p.name, "policy": p.acl + revokeOwnToken}
			f.rows["auth/token/roles/"+p.name] = map[string]any{"allowed_policies": []string{p.name}, "token_no_default_policy": true, "renewable": false, "orphan": true, "token_type": "service", "token_explicit_max_ttl": cliMaxSeconds, "token_period": 0}
		}
	}
	n.client = &Client{origin: "https://vault.example.org:9445/v1/", http: &http.Client{Transport: historyTransport(func(r *http.Request) (*http.Response, error) {
		path, code := strings.TrimPrefix(r.URL.RequestURI(), "/v1/"), 200
		f.log = append(f.log, r.Method+" "+path)
		answer := map[string]any{}
		switch {
		case r.Header.Get("X-Vault-Namespace") != "p-one" || (r.Header.Get("X-Vault-Token") == "") != (path == "auth/oidc/oidc/auth_url"):
			code = 403
		case path == "auth/oidc/oidc/auth_url":
			answer["auth_url"] = f.start
		case r.Method == "DELETE":
			delete(f.rows, path)
			code = 204
		case r.Method == "POST":
			var in map[string]any
			if json.NewDecoder(r.Body).Decode(&in) != nil {
				code = 400
				break
			}
			if kind, ok := strings.CutPrefix(path, "sys/auth/"); ok {
				f.rows["sys/auth"][kind+"/"] = in
			} else {
				f.rows[path] = in
			}
			code = 204
		case f.rows[path] == nil:
			code = 404
		default:
			answer = maps.Clone(f.rows[path])
			delete(answer, "oidc_client_secret")
			if path == "auth/oidc/config" {
				answer["status"] = "valid"
			}
			if _, ok := answer[f.drift]; ok && strings.HasPrefix(path, "auth/oidc/") {
				answer[f.drift] = "changed"
			}
		}
		b, _ := json.Marshal(map[string]any{"data": answer})
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})}}
	return f, n
}

func TestPrepareSignIn(t *testing.T) {
	client := SignIn{Issuer: "https://id.example.org/realms/customers", ClientSecret: "client-secret", CA: "CA"}
	f, n := newSignInFixture()
	for role, policy := range map[string]string{SignInReader: cliRead, SignInWriter: cliWrite} {
		if err := n.PrepareSignIn(t.Context(), "parent", client, role, []string{"alice", "bob"}); err != nil {
			t.Fatal(role, err)
		}
		got := f.rows["auth/oidc/role/"+role]
		claims, _ := got["bound_claims"].(map[string]any)
		if fmt.Sprint(claims) != "map[azp:proxcloud-vault email_verified:true proxcloud_sso:true sub:[alice bob]]" || got["user_claim"] != "sub" || got["bound_claims_type"] != "string" ||
			fmt.Sprint(got["allowed_redirect_uris"]) != "[https://vault.example.org/ui/vault/auth/oidc/oidc/callback http://localhost:8250/oidc/callback]" ||
			fmt.Sprint(got["token_policies"]) != "["+policy+"]" || got["token_no_default_policy"] != true || got["token_type"] != "service" ||
			got["token_ttl"] != 3600.0 || got["token_max_ttl"] != 3600.0 || got["token_explicit_max_ttl"] != 3600.0 || got["token_period"] != 0.0 || got["verbose_oidc_logging"] != false {
			t.Error("wrong role", role, got)
		}
	}
	if c := f.rows["auth/oidc/config"]; c["oidc_discovery_url"] != client.Issuer || c["oidc_client_id"] != SignInClient || c["oidc_client_secret"] != "client-secret" || c["oidc_discovery_ca_pem"] != "CA" || c["namespace_in_state"] != true || c["default_role"] != SignInReader {
		t.Error("wrong client", c)
	}
	// A rotated secret arrives with the next sign-in, and a member who left is gone.
	client.ClientSecret = "rotated"
	if err := n.PrepareSignIn(t.Context(), "parent", client, SignInReader, []string{"bob"}); err != nil || f.rows["auth/oidc/config"]["oidc_client_secret"] != "rotated" ||
		fmt.Sprint(f.rows["auth/oidc/role/reader"]["bound_claims"].(map[string]any)["sub"]) != "[bob]" {
		t.Error("stale role or client", err)
	}
	if err := n.PrepareSignIn(t.Context(), "parent", client, SignInReader, nil); err != ErrDenied || f.rows["auth/oidc/role/reader"] != nil || f.rows["auth/oidc/role/writer"] == nil {
		t.Error("empty role kept", err)
	}

	for _, drift := range []string{"bound_claims", "allowed_redirect_uris", "token_policies", "token_no_default_policy", "token_explicit_max_ttl", "oidc_discovery_url", "namespace_in_state"} {
		f, n := newSignInFixture()
		f.drift = drift
		if err := n.PrepareSignIn(t.Context(), "parent", client, SignInReader, []string{"alice"}); err != ErrConfiguration {
			t.Error("accepted", drift, err)
		}
	}
	f, n = newSignInFixture()
	f.rows["sys/auth"]["oidc/"] = map[string]any{"type": "jwt"}
	if err := n.PrepareSignIn(t.Context(), "parent", client, SignInReader, []string{"alice"}); err != ErrConfiguration || f.rows["auth/oidc/config"] != nil {
		t.Error("took over another mount", err)
	}
	f, n = newSignInFixture()
	if err := n.PrepareSignIn(t.Context(), "parent", client, SignInReader, nil); err != ErrDenied || f.rows["sys/auth"]["oidc/"] != nil {
		t.Error("mount without a reader", err)
	}
	for _, bad := range []struct {
		role     string
		subjects []string
		client   SignIn
	}{{"admin", []string{"alice"}, client}, {SignInReader, []string{"alice", ""}, client}, {SignInReader, []string{"alice"}, SignIn{}}} {
		f, n := newSignInFixture()
		if err := n.PrepareSignIn(t.Context(), "parent", bad.client, bad.role, bad.subjects); err != ErrInvalid || len(f.log) != 0 {
			t.Error("accepted", bad.role, bad.subjects, err)
		}
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", client, client, client), "rotated") {
		t.Error("client secret in log formatting")
	}
}

func TestSignInURL(t *testing.T) {
	client := SignIn{Issuer: "https://id.example.org/realms/customers", ClientSecret: "s"}
	const browser = "https://vault.example.org/ui/vault/auth/oidc/oidc/callback"
	for redirect, ok := range map[string]bool{browser: true, browser + "?namespace=p-one": true, "http://localhost:8250/oidc/callback": true,
		browser + "?namespace=p-two": false, "http://localhost:8251/oidc/callback": false, "https://evil.example/ui/vault/auth/oidc/oidc/callback": false, "": false} {
		f, n := newSignInFixture()
		got, err := n.SignInURL(t.Context(), client, SignInReader, redirect, "nonce")
		if ok != (err == nil && got == f.start) || !ok && len(f.log) != 0 {
			t.Error(redirect, got, err)
		}
	}
	for _, start := range []string{"", "https://evil.example/auth", "http://id.example.org/auth", "https://id.example.org@evil.example/auth", "https://x@id.example.org/auth"} {
		f, n := newSignInFixture()
		f.start = start
		if got, err := n.SignInURL(t.Context(), client, SignInWriter, browser, ""); err == nil || got != "" {
			t.Error("sent a person to", start)
		}
	}
	_, n := newSignInFixture()
	if _, err := n.SignInURL(t.Context(), client, "admin", browser, ""); err != ErrInvalid {
		t.Error("unknown role", err)
	}
	if _, err := n.SignInURL(t.Context(), client, SignInReader, browser, "a b"); err != ErrInvalid {
		t.Error("bad nonce", err)
	}
}
