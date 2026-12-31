package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestFinishSignIn(t *testing.T) {
	client := SignIn{Issuer: "https://id.example.org/realms/customers", ClientSecret: "s"}
	const state, code, nonce = "st_x", "a.b-c.d", "n1"
	type fields = map[string]any
	for name, tc := range map[string]struct {
		change  func(config, auth, claims fields)
		want    error
		asked   bool // the code reached OpenBao
		revoked bool
	}{
		"local":    {asked: true},
		"brokered": {change: func(_, _, claims fields) { claims["idp"] = "org-1" }, asked: true},
		"writer": {change: func(_, a, claims fields) {
			claims["role"], a["policies"], a["token_policies"] = "writer", []string{cliWrite}, []string{cliWrite}
		}, asked: true},
		"another issuer":  {change: func(c, _, _ fields) { c["oidc_discovery_url"] = "https://old.example.org" }, want: ErrConfiguration},
		"another client":  {change: func(c, _, _ fields) { c["oidc_client_id"] = "console" }, want: ErrConfiguration},
		"no scope proof":  {change: func(_, _, claims fields) { delete(claims, "proxcloud_sso") }, want: ErrIdentity, asked: true, revoked: true},
		"no subject":      {change: func(_, _, claims fields) { delete(claims, "sub") }, want: ErrIdentity, asked: true, revoked: true},
		"no address":      {change: func(_, _, claims fields) { delete(claims, "email") }, want: ErrIdentity, asked: true, revoked: true},
		"unknown role":    {change: func(_, _, claims fields) { claims["role"] = "admin" }, want: ErrIdentity, asked: true, revoked: true},
		"another policy":  {change: func(_, a, _ fields) { a["policies"] = []string{cliWrite} }, want: ErrIdentity, asked: true, revoked: true},
		"identity policy": {change: func(_, a, _ fields) { a["identity_policies"] = []string{"x"} }, want: ErrIdentity, asked: true, revoked: true},
		"too long":        {change: func(_, a, _ fields) { a["lease_duration"] = cliMaxSeconds + 1 }, want: ErrIdentity, asked: true, revoked: true},
		"batch token":     {change: func(_, a, _ fields) { a["token_type"] = "batch" }, want: ErrIdentity, asked: true, revoked: true},
		"no token":        {change: func(_, a, _ fields) { a["client_token"] = "" }, want: ErrIdentity, asked: true},
	} {
		config := fields{"oidc_discovery_url": client.Issuer, "oidc_client_id": SignInClient}
		claims := fields{"role": "reader", "sub": "alice", "email": "alice@example.org", "proxcloud_sso": "true"}
		auth := fields{"client_token": "person-token", "accessor": "person-accessor", "policies": []string{cliRead}, "token_policies": []string{cliRead}, "token_type": "service", "lease_duration": cliMaxSeconds, "renewable": true, "metadata": claims}
		if tc.change != nil {
			tc.change(config, auth, claims)
		}
		asked, revoked := false, false
		n := Namespace{path: "p-one", client: &Client{origin: "https://vault.example.org:9445/v1/", http: &http.Client{Transport: historyTransport(func(r *http.Request) (*http.Response, error) {
			var answer any
			token := r.Header.Get("X-Vault-Token")
			if r.Header.Get("X-Vault-Namespace") != "p-one" {
				t.Error(name, "without the namespace")
			}
			switch r.Method + " " + r.URL.Path {
			case "GET /v1/auth/oidc/config":
				answer = fields{"data": config}
			case "GET /v1/auth/oidc/oidc/callback":
				asked = true
				if token != "" || r.URL.RawQuery != "client_nonce=n1&code=a.b-c.d&state=st_x" {
					t.Error(name, "wrong exchange", r.URL.RawQuery)
				}
				answer = fields{"auth": auth}
			case "POST /v1/auth/token/revoke-self":
				revoked = token == "person-token"
			default:
				t.Error("unexpected", r.Method, r.URL.Path)
			}
			b, _ := json.Marshal(answer)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
		})}}}
		g, err := n.FinishSignIn(t.Context(), "parent", client, state, code, nonce)
		if err != tc.want || asked != tc.asked || revoked != tc.revoked || (err != nil) != (g == SignInGrant{}) {
			t.Error(name, err, asked, revoked)
		}
		if err == nil && (g.Token() != "person-token" || g.Subject != "alice" || g.Email != "alice@example.org" || g.Write != (name == "writer") || (g.IdP != "") != (name == "brokered")) {
			t.Error(name, "wrong grant")
		}
		if s := fmt.Sprintf("%v %+v %#v", g, g, g); strings.Contains(s, "person-") || strings.Contains(s, "alice") {
			t.Error("grant in log formatting")
		}
		for _, bad := range [][3]string{{"", code, nonce}, {state, "", nonce}, {state + ",ns=p-two", code, nonce}, {state, "a&namespace=p-two", nonce}, {state, code, "a b"}} {
			asked = false
			if _, err := n.FinishSignIn(t.Context(), "parent", client, bad[0], bad[1], bad[2]); err != ErrInvalid || asked {
				t.Error("accepted", bad, err)
			}
		}
	}
}
