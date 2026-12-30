package vault

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

type evidenceTransport func(*http.Request) (*http.Response, error)

func (fn evidenceTransport) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestVaultEvidenceChecksExactAuditAndBreakGlass(t *testing.T) {
	const role = "aaaaaaaa-aaaa-4aaa-aaaa-aaaaaaaaaaaa"
	const secret = "bbbbbbbb-bbbb-4bbb-bbbb-bbbbbbbbbbbb"
	badAudit, badPolicy := false, false
	const base = "/v1/auth/approle/role/" + BreakGlassRole
	c := &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: evidenceTransport(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("X-Vault-Token") != "fixture-attestor" || req.Header.Get("X-Vault-Namespace") != "" || req.URL.RawQuery != "" {
			t.Fatal("wrong credential, scope or query")
		}
		var raw string
		switch req.Method + " " + req.URL.Path {
		case "GET /v1/sys/audit":
			raw = fmt.Sprintf(`{"data":{"to-stdout/":{"type":"file","options":{"file_path":"stdout","log_raw":"%t"}}}}`, badAudit)
		case "GET /v1/sys/policies/acl/" + BreakGlassRole:
			p := BreakGlassPolicy
			if badPolicy {
				p += "\n# unexpected policy"
			}
			b, _ := json.Marshal(p)
			raw = `{"data":{"policy":` + string(b) + `}}`
		case "GET " + base:
			raw = `{"data":{"bind_secret_id":true,"token_no_default_policy":true,"token_policies":["pc-vault-break-glass"],"token_type":"service","token_ttl":100,"token_max_ttl":300,"token_period":0}}`
		case "GET " + base + "/role-id":
			raw = `{"data":{"role_id":"` + role + `"}}`
		case "POST " + base + "/secret-id/lookup":
			var body map[string]string
			if json.NewDecoder(req.Body).Decode(&body) != nil || len(body) != 1 || body["secret_id"] != secret {
				t.Fatal("unbounded or wrong lookup")
			}
			raw = `{"data":{"secret_id_accessor":"cccccccc-cccc-4ccc-cccc-cccccccccccc","secret_id_num_uses":1}}`
		default:
			t.Fatal("unexpected request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}}
	if err := c.VerifyAudit(t.Context(), "fixture-attestor"); err != nil {
		t.Fatal(err)
	}
	badAudit = true
	if err := c.VerifyAudit(t.Context(), "fixture-attestor"); err != ErrIdentity {
		t.Fatal("accepted raw audit", err)
	}
	if err := c.VerifyBreakGlass(t.Context(), "fixture-attestor", role, secret); err != nil {
		t.Fatal(err)
	}
	badPolicy = true
	if err := c.VerifyBreakGlass(t.Context(), "fixture-attestor", role, secret); err != ErrIdentity {
		t.Fatal("accepted different policy", err)
	}
}
