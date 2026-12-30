package vault

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestVaultVerifyEnginesNeverRepairs(t *testing.T) {
	replies := map[string]string{
		"sys/mounts/secret":   `{"data":{"type":"kv","options":{"version":"2"}}}`,
		"sys/mounts/transit":  `{"data":{"type":"transit"}}`,
		"secret/config":       `{"data":{"max_versions":10,"cas_required":true,"delete_version_after":"0s"}}`,
		"transit/config/keys": `{"data":{"disable_upsert":true}}`,
	}
	for _, missing := range []string{"", "sys/mounts/secret", "sys/mounts/transit", "secret/config", "transit/config/keys"} {
		seen := map[string]bool{}
		transport := historyTransport(func(r *http.Request) (*http.Response, error) {
			path := strings.TrimPrefix(r.URL.RequestURI(), "/v1/")
			body := replies[path]
			if r.Method != "GET" || r.Header.Get("X-Vault-Namespace") != "child" || r.Header.Get("X-Vault-Token") != "fixture" || body == "" || seen[path] {
				t.Fatal("unexpected mutation, retry or scope")
			}
			seen[path] = true
			if path == missing {
				body = `{"data":{}}`
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		n := Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}
		if err := n.VerifyEngines(t.Context(), "fixture"); (err == nil) != (missing == "") || missing == "" && len(seen) != 4 {
			t.Fatalf("engine check for %q", missing)
		}
	}
}
