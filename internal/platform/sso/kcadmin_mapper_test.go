package sso

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"
)

// keycloakClaim reads a claim as Keycloak 26.8.4 does (JsonUtils.splitClaimPath, AbstractClaimMapper.getClaimValue):
// a dot is a step into a nested object unless a backslash escapes it.
func keycloakClaim(token map[string]any, claim string) any {
	var value any = token
	for _, part := range regexp.MustCompile(`(?:\\.|[^\\.])+`).FindAllString(claim, -1) {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[regexp.MustCompile(`\\(.)`).ReplaceAllString(part, "$1")]
	}
	return value
}

func TestGroupsMapperFindsTheClaim(t *testing.T) {
	token := map[string]any{
		"groups":                     "plain",
		"https://example.com/groups": "url",
		"resource":                   map[string]any{"groups": "nested"},
	}
	for _, c := range []struct{ protocol, claim, key, want string }{
		{protoOIDC, "groups", "claim", "plain"},
		{protoOIDC, "https://example.com/groups", "claim", "url"},
		{protoOIDC, `https://example\.com/groups`, "claim", "url"},
		{protoOIDC, "resource.groups", "claim", "nested"},
		{protoSAML, "http://schemas.example.com/groups", "attribute.name", ""}, // no path: sent as it is
	} {
		var rep struct {
			Config map[string]string `json:"config"`
		}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /realms/r/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
		})
		mux.HandleFunc("GET /admin/realms/r/identity-provider/instances/org-1/mappers", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `[]`)
		})
		mux.HandleFunc("POST /admin/realms/r/identity-provider/instances/org-1/mappers", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&rep)
			w.WriteHeader(http.StatusCreated)
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		k, err := NewKCAdmin(srv.URL+"/realms/r", "", "c", "s")
		if err != nil {
			t.Fatal(err)
		}
		if err := k.EnsureGroupsMapper(t.Context(), "org-1", c.protocol, c.claim); err != nil {
			t.Fatal(err)
		}
		sent := rep.Config[c.key]
		if c.protocol == protoSAML {
			if sent != c.claim {
				t.Errorf("SAML attribute %q sent as %q", c.claim, sent)
			}
		} else if got := keycloakClaim(token, sent); got != c.want {
			t.Errorf("claim %q sent as %q: Keycloak reads %v, want %q", c.claim, sent, got, c.want)
		}
	}
}
