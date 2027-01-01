package sso

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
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
		mappers := map[string]idpMapper{}
		mux := http.NewServeMux()
		mux.HandleFunc("POST /realms/r/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
		})
		mux.HandleFunc("GET /admin/realms/r/identity-provider/instances/org-1/mappers", func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprint(w, `[]`)
		})
		mux.HandleFunc("POST /admin/realms/r/identity-provider/instances/org-1/mappers", func(w http.ResponseWriter, r *http.Request) {
			var mapper idpMapper
			if err := json.NewDecoder(r.Body).Decode(&mapper); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mappers[mapper.Name] = mapper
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
		origin := mappers[groupsAliasMapperName]
		if origin.Kind != "hardcoded-attribute-idp-mapper" || origin.Config["syncMode"] != "FORCE" ||
			origin.Config["attribute"] != groupsAliasMapperName || origin.Config["attribute.value"] != "org-1" {
			t.Fatalf("%s groups source mapper: %+v", c.protocol, origin)
		}
		groups := mappers[groupsMapperName]
		scoped := mappers[groupsAttribute("org-1")]
		if scoped.Kind != groups.Kind || scoped.Config["syncMode"] != "FORCE" ||
			scoped.Config["user.attribute"] != "idp_groups.org-1" || scoped.Config[c.key] != groups.Config[c.key] {
			t.Fatalf("%s scoped groups mapper: %+v", c.protocol, scoped)
		}
		sent := groups.Config[c.key]
		if c.protocol == protoSAML {
			if sent != c.claim {
				t.Errorf("SAML attribute %q sent as %q", c.claim, sent)
			}
		} else if got := keycloakClaim(token, sent); got != c.want {
			t.Errorf("claim %q sent as %q: Keycloak reads %v, want %q", c.claim, sent, got, c.want)
		}
	}
}

func TestEntraMappersAreMadeOnceAndUpdated(t *testing.T) {
	type mapper struct {
		ID     string            `json:"id"`
		Name   string            `json:"name"`
		Alias  string            `json:"identityProviderAlias"`
		Type   string            `json:"identityProviderMapper"`
		Config map[string]string `json:"config"`
	}
	stored := []mapper{{ID: "groups", Name: groupsMapperName}}
	lists, made, updated := 0, 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("POST /realms/r/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
	})
	const path = "/admin/realms/r/identity-provider/instances/org-1/mappers"
	mux.HandleFunc("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
		lists++
		_ = json.NewEncoder(w).Encode(stored)
	})
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		var m mapper
		_ = json.NewDecoder(r.Body).Decode(&m)
		m.ID = "id-" + m.Name
		stored = append(stored, m)
		made++
		w.WriteHeader(http.StatusCreated)
	})
	mux.HandleFunc("PUT "+path+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		var m mapper
		_ = json.NewDecoder(r.Body).Decode(&m)
		for i := range stored {
			if stored[i].ID == r.PathValue("id") && m.ID == stored[i].ID && m.Name == stored[i].Name {
				stored[i] = m
				updated++
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	k, err := NewKCAdmin(srv.URL+"/realms/r", "", "c", "s")
	if err != nil {
		t.Fatal(err)
	}
	for pass, want := range [][3]int{{1, 5, 0}, {2, 5, 0}, {3, 5, 5}} {
		if pass == 2 { // unchanged mappers stay as they are, changed ones are written again
			for i := range stored[1:] {
				stored[i+1].Config = map[string]string{"syncMode": "IMPORT"}
			}
		}
		if err := k.EnsureEntraMappers(t.Context(), "org-1"); err != nil {
			t.Fatal(err)
		}
		if got := [3]int{lists, made, updated}; got != want {
			t.Errorf("pass %d: lists, made, updated %v, want %v", pass+1, got, want)
		}
		claims := map[string]string{}
		for _, m := range stored[1:] {
			if m.Alias != "org-1" || m.Type != "oidc-user-attribute-idp-mapper" || m.Config["syncMode"] != "FORCE" || m.Config["user.attribute"] != m.Name {
				t.Errorf("mapper %+v", m)
			}
			claims[m.Name] = m.Config["claim"]
		}
		for name, claim := range map[string]string{"entra_tid": "tid", "entra_oid": "oid", "entra_idp": "idp", "entra_email": "email", "entra_edov": "xms_edov"} {
			if claims[name] != claim {
				t.Errorf("%s reads %q, want %q", name, claims[name], claim)
			}
		}
	}
	if stored[0].Config != nil {
		t.Errorf("the groups mapper changed: %+v", stored[0])
	}
}

// Keycloak answers 404 when the instance or a mapper went meanwhile. That is no success: a mapper would be missing.
func TestEntraMappersNotFoundIsAnError(t *testing.T) {
	const path = "/admin/realms/r/identity-provider/instances/org-1/mappers"
	for _, c := range []struct{ name, list, missing string }{
		{"the instance", `[]`, "GET " + path},
		{"a new mapper", `[]`, "POST " + path},
		{"a listed mapper", `[{"id":"gone","name":"entra_edov"}]`, "PUT " + path + "/gone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			asked := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/token"):
					fmt.Fprint(w, `{"access_token":"tok","expires_in":300}`)
				case r.Method+" "+r.URL.Path == c.missing:
					asked = true
					w.WriteHeader(http.StatusNotFound)
				case r.Method == http.MethodGet:
					fmt.Fprint(w, c.list)
				}
			}))
			t.Cleanup(srv.Close)
			k, err := NewKCAdmin(srv.URL+"/realms/r", "", "c", "s")
			if err != nil {
				t.Fatal(err)
			}
			if err := k.EnsureEntraMappers(t.Context(), "org-1"); err == nil || !asked {
				t.Errorf("error %v, asked %v", err, asked)
			}
		})
	}
}
