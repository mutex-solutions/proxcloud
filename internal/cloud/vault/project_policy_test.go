package vault

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// In-memory transport only. Readback is independent of the configuration
// request so a successful POST is insufficient to satisfy these tests.
func projectPolicyFixture(t *testing.T, drift string) (Namespace, *int) {
	t.Helper()
	rows := map[string]map[string]any{}
	writes := 0
	transport := historyTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("X-Vault-Token") != "fixture" || r.Header.Get("X-Vault-Namespace") != "child" {
			t.Fatal("wrong provisioning scope")
		}
		path := r.URL.RequestURI()
		name := path[strings.LastIndex(path, "/")+1:]
		isRole := path == "/v1/auth/token/roles/"+name
		if !isRole && path != "/v1/sys/policies/acl/"+name {
			t.Fatal("unexpected path")
		}
		status, body := 200, ``
		switch r.Method {
		case "POST":
			writes++
			if rows[path] != nil {
				t.Fatal("attempt to overwrite existing ACL")
			}
			var data map[string]any
			if json.NewDecoder(r.Body).Decode(&data) != nil {
				t.Fatal("invalid payload")
			}
			r.Body.Close()
			if !isRole {
				text, _ := data["policy"].(string)
				if !strings.Contains(text, "auth/token/revoke-self") || strings.Contains(text, "sys/") || strings.Contains(text, "sudo") || strings.Contains(text, "export") || strings.Contains(text, "secret/destroy/") != (name == ProjectKVAdmin) || strings.Contains(text, `"delete"`) != (name == ProjectTransitManage) {
					t.Fatal("unexpected capabilities")
				}
				data["name"] = name
				if drift == "policy" {
					data["policy"] = "foreign"
				}
			} else if data["orphan"] != true {
				t.Fatal("OpenBao denies a project token that is a child of the provisioner token")
			} else if drift != "" {
				if drift == "allowed_policies_glob" || drift == "allowed_entity_aliases" || drift == "allowed_policies" {
					data[drift] = []string{"*"}
				} else {
					delete(data, drift)
				}
			}
			rows[path] = data
			status = 204
		case "GET":
			if rows[path] == nil {
				status = 404
			} else {
				b, _ := json.Marshal(map[string]any{"data": rows[path]})
				body = string(b)
			}
		default:
			t.Fatal("unexpected HTTP method")
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}, &writes
}

func TestVaultEmptyProjectProof(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		empty  bool
	}{
		{200, `{"data":{"keys":[]}}`, true}, {404, `{"errors":[]}`, true},
		{404, "", false}, {404, `{"errors":["unsupported path"]}`, false},
		{200, `{"data":{"keys":["directory/"]}}`, false}, {200, `{"data":{}}`, false}, {403, `{}`, false},
	} {
		calls := 0
		transport := historyTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != "GET" || r.Header.Get("X-Vault-Namespace") != "child" || r.URL.RequestURI() != []string{"/v1/secret/metadata?list=true", "/v1/transit/keys?list=true"}[calls-1] {
				t.Fatal("unexpected request")
			}
			return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
		})
		n := Namespace{path: "child", client: &Client{origin: "https://fixture.invalid/v1/", http: &http.Client{Transport: transport}}}
		if err := n.VerifyEmptyProject(t.Context(), "fixture"); (err == nil) != tc.empty || tc.empty && calls != 2 {
			t.Fatal("unsafe empty inventory decision")
		}
	}
}

func TestVaultFixedProjectPolicyLifecycle(t *testing.T) {
	ctx := context.Background()
	n, writes := projectPolicyFixture(t, "")
	if n.VerifyProjectPolicy(ctx, "fixture", "foreign") != ErrInvalid || n.VerifyProjectPolicy(ctx, "fixture", ProjectKVRead) != ErrNotFound || *writes != 0 {
		t.Fatal("verification performed a write or accepted an unknown role")
	}
	for range 2 {
		if err := n.PrepareProjectPolicies(ctx, "fixture"); err != nil || *writes != 18 {
			t.Fatal("unexpected setup", err, *writes)
		}
	}
	for _, name := range []string{cliRead, cliWrite, ProjectKVRead, ProjectKVWrite, ProjectKVRestore, ProjectKVAdmin, ProjectTransitRead, ProjectTransitWrite, ProjectTransitAdmin} {
		if n.VerifyProjectPolicy(ctx, "fixture", name) != nil {
			t.Errorf("missing role %s", name)
		}
	}
	for range 2 {
		if err := n.PrepareTransitManagement(ctx, "fixture"); err != nil || n.VerifyProjectPolicy(ctx, "fixture", ProjectTransitManage) != nil || *writes != 20 {
			t.Fatal("management role setup must be idempotent", err)
		}
	}
	for _, p := range projectPolicies {
		if aclAllows(t, p.acl, "transit/keys/demo", "delete") || aclAllows(t, p.acl, "transit/keys/demo/config", "update") {
			t.Fatal("normal operation token can manage deletions", p.name)
		}
	}
	for _, drift := range []string{"policy", "allowed_policies", "allowed_policies_glob", "allowed_entity_aliases", "token_no_default_policy", "renewable", "orphan", "token_type", "token_period", "token_explicit_max_ttl"} {
		n, writes := projectPolicyFixture(t, drift)
		if n.PrepareProjectPolicies(ctx, "fixture") != ErrConfiguration {
			t.Errorf("accepted unsafe %s", drift)
		}
		before := *writes
		if n.PrepareProjectPolicies(ctx, "fixture") != ErrConfiguration || *writes != before {
			t.Errorf("overwrote unsafe %s", drift)
		}
	}
}
