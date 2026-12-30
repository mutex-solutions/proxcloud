package server

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
)

var updateOpenAPI = flag.Bool("update", false, "rewrite openapi.json from the registered customer routes")

// openAPIPathExcluded: prefixes and paths outside the customer API's document (docs/api.md).
func openAPIPathExcluded(p string) bool {
	for _, prefix := range []string{"/api/v1/admin/", "/api/v1/internal/"} {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return p == "/api/v1/admin" || p == "/api/v1/internal"
}

// openAPIPlaceholder matches a path parameter in a route, as chi.Walk reports it.
var openAPIPlaceholder = regexp.MustCompile(`\{([^}]+)\}`)

// openAPICanonicalPaths maps each route template to its canonical form: placeholders in the same position of the
// same hierarchy get one name (preferring "id"), because OpenAPI forbids two path items that differ only in
// placeholder names (e.g. POST /api/v1/orders/{billingProfileId} and GET /api/v1/orders/{id} share one item).
func openAPICanonicalPaths(routes map[string]string) map[string]string {
	byNorm := map[string][][]string{}
	for _, route := range routes {
		norm := openAPIPlaceholder.ReplaceAllString(route, "{}")
		names := openAPIPlaceholder.FindAllStringSubmatch(route, -1)
		list := make([]string, len(names))
		for i, n := range names {
			list[i] = n[1]
		}
		byNorm[norm] = append(byNorm[norm], list)
	}
	canon := map[string]string{}
	for norm, lists := range byNorm {
		parts := strings.Split(norm, "{}")
		var b strings.Builder
		for i, part := range parts {
			b.WriteString(part)
			if i == len(parts)-1 {
				break
			}
			names := make([]string, 0, len(lists))
			for _, l := range lists {
				names = append(names, l[i])
			}
			sort.Strings(names)
			name := names[0]
			for _, n := range names {
				if n == "id" {
					name = "id"
					break
				}
			}
			b.WriteString("{" + name + "}")
		}
		for _, route := range routes {
			if openAPIPlaceholder.ReplaceAllString(route, "{}") == norm {
				canon[route] = b.String()
			}
		}
	}
	return canon
}

// openAPICustomerRoutes walks the real app router (zero-value handlers: only route registration runs) and returns
// the customer operations, "METHOD /canonical-path" -> the route's canonical template.
func openAPICustomerRoutes(t *testing.T) map[string]string {
	t.Helper()
	raw := map[string]string{}
	err := chi.Walk(appRoutes(t), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if method == "CONNECT" || !strings.HasPrefix(route, "/api/v1/") || openAPIPathExcluded(route) {
			return nil
		}
		raw[method+" "+route] = route
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 150 {
		t.Fatalf("only %d customer routes walked: the walk proves too little", len(raw))
	}
	canon := openAPICanonicalPaths(raw)
	out := map[string]string{}
	for k, route := range raw {
		method := k[:strings.IndexByte(k, ' ')]
		ck := method + " " + canon[route]
		if other, ok := out[ck]; ok {
			t.Fatalf("routes %s and %s canonicalise to the same operation %s", other, route, ck)
		}
		out[ck] = canon[route]
	}
	return out
}

// openAPIOperation is one operation of the generated document: what -update writes for a route with no entry yet.
func openAPIOperation(method, path string, public bool) map[string]any {
	var id strings.Builder
	id.WriteString(strings.ToLower(method))
	for _, seg := range strings.Split(strings.TrimPrefix(path, "/api/v1/"), "/") {
		if seg == "" {
			continue
		}
		if name, ok := strings.CutPrefix(seg, "{"); ok {
			id.WriteString("By" + strings.ToUpper(name[:1]) + strings.TrimSuffix(name[1:], "}"))
			continue
		}
		for _, w := range regexp.MustCompile(`[-_]`).Split(seg, -1) {
			if w != "" {
				id.WriteString(strings.ToUpper(w[:1]) + w[1:])
			}
		}
	}
	tag := strings.SplitN(strings.TrimPrefix(path, "/api/v1/"), "/", 2)[0]
	resp := map[string]any{
		"200":     map[string]any{"$ref": "#/components/responses/Success"},
		"default": map[string]any{"$ref": "#/components/responses/Error"},
	}
	op := map[string]any{"operationId": id.String(), "tags": []string{tag}, "responses": resp}
	if public {
		op["security"] = []any{}
	} else {
		resp["401"] = map[string]any{"$ref": "#/components/responses/Unauthorized"}
	}
	if names := openAPIPlaceholder.FindAllStringSubmatch(path, -1); len(names) > 0 {
		params := make([]any, 0, len(names))
		for _, n := range names {
			params = append(params, map[string]any{"name": n[1], "in": "path", "required": true, "schema": map[string]any{"type": "string"}})
		}
		op["parameters"] = params
	}
	return op
}

// TestOpenAPIParity: every registered customer route is in the document and every documented operation is a
// registered customer route; path parameters are declared; every $ref resolves. -update adds missing operations
// (leaving existing ones, with their shapes, as they are) and drops operations of routes that no longer exist.
func TestOpenAPIParity(t *testing.T) {
	routes := openAPICustomerRoutes(t)
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatalf("document: %v", err)
	}
	if doc["openapi"] != "3.1.0" {
		t.Fatalf("openapi = %v, want 3.1.0", doc["openapi"])
	}
	paths, _ := doc["paths"].(map[string]any)

	// OpenAPI Paths Object: templated paths with the same hierarchy but different placeholder names are identical.
	byNorm := map[string]string{}
	for p := range paths {
		norm := openAPIPlaceholder.ReplaceAllString(p, "{}")
		if other, ok := byNorm[norm]; ok {
			t.Errorf("documented paths %s and %s are identical per the OpenAPI Paths Object rule", other, p)
		}
		byNorm[norm] = p
	}

	documented := map[string]bool{}
	for p, item := range paths {
		for m := range item.(map[string]any) {
			documented[strings.ToUpper(m)+" "+p] = true
		}
	}
	var missing, extra []string
	for k := range routes {
		if !documented[k] {
			missing = append(missing, k)
		}
	}
	for k := range documented {
		if _, ok := routes[k]; !ok {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)

	if *updateOpenAPI {
		for _, k := range extra {
			method, p, _ := strings.Cut(k, " ")
			item := paths[p].(map[string]any)
			delete(item, strings.ToLower(method))
			if len(item) == 0 {
				delete(paths, p)
			}
		}
		for _, k := range missing {
			method, p, _ := strings.Cut(k, " ")
			item, _ := paths[p].(map[string]any)
			if item == nil {
				item = map[string]any{}
				paths[p] = item
			}
			item[strings.ToLower(method)] = openAPIOperation(method, p, auth.IsPublic(openAPIPlaceholder.ReplaceAllString(p, "x1")))
		}
		out, err := json.MarshalIndent(doc, "", " ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("openapi.json", append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("openapi.json updated: +%d -%d operations", len(missing), len(extra))
		return
	}
	if len(missing)+len(extra) > 0 {
		t.Fatalf("routed but not documented: %v\ndocumented but not routed: %v\nrun: go test ./internal/server -run TestOpenAPIParity -update", missing, extra)
	}

	for p, item := range paths {
		for m, raw := range item.(map[string]any) {
			op := raw.(map[string]any)
			declared := map[string]bool{}
			for _, list := range []any{op["parameters"], item.(map[string]any)["parameters"]} {
				if arr, ok := list.([]any); ok {
					for _, x := range arr {
						if pm, ok := x.(map[string]any); ok {
							declared[fmt.Sprint(pm["name"])] = true
						}
					}
				}
			}
			for _, pm := range openAPIPlaceholder.FindAllStringSubmatch(p, -1) {
				if !declared[pm[1]] {
					t.Errorf("%s %s: path parameter %s not declared", m, p, pm[1])
				}
			}
		}
	}

	for _, ref := range regexp.MustCompile(`"\$ref":\s*"#/([^"]+)"`).FindAllStringSubmatch(string(openAPIJSON), -1) {
		var cur any = doc
		for _, part := range strings.Split(ref[1], "/") {
			m, _ := cur.(map[string]any)
			cur = m[part]
		}
		if cur == nil {
			t.Errorf("unresolved $ref #/%s", ref[1])
		}
	}
}

// TestOpenAPIPermissionRefusal: the details of a 403 are documented field for field.
func TestOpenAPIPermissionRefusal(t *testing.T) {
	var doc struct {
		Components struct {
			Schemas map[string]struct{ Properties map[string]any }
		}
	}
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	at := &rbac.Place{ID: "x", Name: "x"}
	for schema, v := range map[string]any{
		"PermissionRefusal": rbac.Refusal{Code: "x", Permission: "x", Description: "x", Project: at, Organization: at, Role: "x", RoleIn: "x", GrantedBy: []string{"x"}},
		"Place":             at,
	} {
		b, _ := json.Marshal(v)
		var sent map[string]any
		_ = json.Unmarshal(b, &sent)
		got, want := slices.Sorted(maps.Keys(doc.Components.Schemas[schema].Properties)), slices.Sorted(maps.Keys(sent))
		if !slices.Equal(got, want) {
			t.Errorf("%s: documented %v, sent %v", schema, got, want)
		}
	}
}

func sortedJSONKeys(t *testing.T, v any) []string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	if err := json.Unmarshal(b, &sent); err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(sent))
}

// TestOpenAPIProjectShapes: the documented project, list, member and resource-count shapes are the ones the project
// types serialize. A populated value fixes the documented properties (including fields deliberately kept out of API
// answers); a zero value fixes the required set, since omitempty fields are the ones a zero value leaves out.
func TestOpenAPIProjectShapes(t *testing.T) {
	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string       `json:"required"`
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, tc := range []struct {
		schema       string
		zero, filled any
	}{
		{
			"Project", project.Project{},
			project.Project{
				ID: "p1", Name: "prod", Status: project.StatusEnabled, Data: map[string]any{"k": "v"}, Owner: "sub1",
				Memberships: []project.Membership{{Sub: "sub1", Role: project.RoleOwner}}, OrganizationID: "org1",
				BillingProfileID: "bp1", CustomInfo: map[string]any{"k": "v"},
				Services: []any{map[string]any{"serviceId": "svc1"}}, PublicNetworkIds: []string{"net1"},
				PublicNetworksVisible: true, GpuCapacityVisible: true, Quota: map[string]any{"gpu": map[string]any{"*": 1}},
				ProvisionFailures: map[string]project.ProvisionFailure{"svc1": {Message: "failed", At: now}},
				FunctionQuota:     map[string]any{"functions": 1}, ScheduledForDeletionAt: &now,
				StatusBeforeDeletion: project.StatusEnabled, DisabledByOperator: true, BillingStoppedAt: &now,
				CreatedAt: &now, UpdatedAt: &now,
			},
		},
		{
			"ProjectView", project.ProjectView{},
			project.ProjectView{
				ID: "p1", Name: "prod", Status: project.StatusEnabled, BillingProfileID: "bp1", OrganizationID: "org1",
				Memberships: []project.Membership{{Sub: "sub1", Role: project.RoleMember}}, CreatedAt: &now,
				ResourcesCount:        []project.ResourceCount{{Type: "SERVER", Count: 1}},
				PublicNetworksVisible: true, GpuCapacityVisible: true,
			},
		},
		{"ProjectMembership", project.Membership{}, project.Membership{Sub: "sub1", Role: project.RoleOwner}},
		{
			"ProjectMember", project.ProjectUser{},
			project.ProjectUser{UserID: "u1", Sub: "sub1", FirstName: "Ada", LastName: "Lovelace", Email: "ada@example.org", Role: project.RoleOwner},
		},
		{"ProjectResourceCount", project.ResourceCount{}, project.ResourceCount{Type: "SERVER", Count: 1}},
	} {
		schema, ok := doc.Components.Schemas[tc.schema]
		if !ok {
			t.Errorf("schema %s is not documented", tc.schema)
			continue
		}
		gotProps := slices.Sorted(maps.Keys(schema.Properties))
		wantProps := sortedJSONKeys(t, tc.filled)
		if !slices.Equal(gotProps, wantProps) {
			t.Errorf("%s: documented properties %v, serialized %v", tc.schema, gotProps, wantProps)
		}
		gotRequired := slices.Clone(schema.Required)
		slices.Sort(gotRequired)
		wantRequired := sortedJSONKeys(t, tc.zero)
		if !slices.Equal(gotRequired, wantRequired) {
			t.Errorf("%s: documented required %v, always serialized %v", tc.schema, gotRequired, wantRequired)
		}
	}
}

// TestOpenAPIProjectOperations: the project CRUD and membership operations name their request bodies, query parameters
// and response data schemas.
func TestOpenAPIProjectOperations(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	for _, tc := range []struct {
		method, path string
		dataRef      string
		body         []string
		required     []string
		query        []string
	}{
		{"GET", "/api/v1/project", "#/components/schemas/ProjectView", nil, nil, []string{"limit", "offset"}},
		{"POST", "/api/v1/project", "#/components/schemas/Project", []string{"name", "organizationId", "memberSubs"}, []string{"name", "organizationId"}, nil},
		{"GET", "/api/v1/project/{id}", "#/components/schemas/Project", nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}", "#/components/schemas/Project", nil, nil, []string{"cascade"}},
		{"DELETE", "/api/v1/project/{id}/now", "#/components/schemas/Project", nil, nil, nil},
		{"DELETE", "/api/v1/project/{id}/cancel", "#/components/schemas/Project", nil, nil, nil},
		{"POST", "/api/v1/project/{id}/rename", "#/components/schemas/Project", []string{"name"}, []string{"name"}, nil},
		{"PUT", "/api/v1/project/{id}/organization", "#/components/schemas/Project", []string{"organizationId"}, []string{"organizationId"}, nil},
		{"GET", "/api/v1/project/{id}/members", "#/components/schemas/ProjectMember", nil, nil, []string{"limit", "offset"}},
		{"POST", "/api/v1/project/{id}/members", "#/components/schemas/Project", []string{"userSub", "role"}, []string{"userSub"}, nil},
		{"PUT", "/api/v1/project/{id}/members/{sub}/role", "#/components/schemas/Project", []string{"role"}, []string{"role"}, nil},
		{"DELETE", "/api/v1/project/{id}/members", "#/components/schemas/Project", nil, nil, []string{"sub"}},
	} {
		pathItem, ok := paths[tc.path].(map[string]any)
		if !ok {
			t.Errorf("%s %s: path is not documented", tc.method, tc.path)
			continue
		}
		op, ok := pathItem[strings.ToLower(tc.method)].(map[string]any)
		if !ok {
			t.Errorf("%s %s: operation is not documented", tc.method, tc.path)
			continue
		}
		resp := op["responses"].(map[string]any)["200"].(map[string]any)
		schema := resp["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
		data := schema["properties"].(map[string]any)["data"].(map[string]any)
		ref, _ := data["$ref"].(string)
		if data["type"] == "array" {
			ref, _ = data["items"].(map[string]any)["$ref"].(string)
		}
		if ref != tc.dataRef {
			t.Errorf("%s %s: data schema = %q, want %q", tc.method, tc.path, ref, tc.dataRef)
		}
		rb, hasBody := op["requestBody"].(map[string]any)
		if (tc.body != nil) != hasBody {
			t.Errorf("%s %s: requestBody present = %v, want %v", tc.method, tc.path, hasBody, tc.body != nil)
			continue
		}
		if hasBody {
			bodySchema := rb["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			gotBody := slices.Sorted(maps.Keys(bodySchema["properties"].(map[string]any)))
			wantBody := slices.Clone(tc.body)
			slices.Sort(wantBody)
			if !slices.Equal(gotBody, wantBody) {
				t.Errorf("%s %s: request properties %v, want %v", tc.method, tc.path, gotBody, wantBody)
			}
			gotRequired := slices.Clone(tc.required)
			slices.Sort(gotRequired)
			if raw, ok := bodySchema["required"].([]any); ok {
				documented := make([]string, len(raw))
				for i, v := range raw {
					documented[i] = v.(string)
				}
				slices.Sort(documented)
				if !slices.Equal(documented, gotRequired) {
					t.Errorf("%s %s: required request properties %v, want %v", tc.method, tc.path, documented, gotRequired)
				}
			} else if len(gotRequired) > 0 {
				t.Errorf("%s %s: no required request properties documented, want %v", tc.method, tc.path, gotRequired)
			}
		}
		var gotQuery []string
		if params, ok := op["parameters"].([]any); ok {
			for _, raw := range params {
				pm, _ := raw.(map[string]any)
				if ref, ok := pm["$ref"].(string); ok {
					parts := strings.Split(ref, "/")
					components := doc["components"].(map[string]any)
					parameters := components["parameters"].(map[string]any)
					pm, _ = parameters[parts[len(parts)-1]].(map[string]any)
				}
				if pm["in"] == "query" {
					gotQuery = append(gotQuery, fmt.Sprint(pm["name"]))
				}
			}
		}
		slices.Sort(gotQuery)
		wantQuery := slices.Clone(tc.query)
		slices.Sort(wantQuery)
		if !slices.Equal(gotQuery, wantQuery) {
			t.Errorf("%s %s: query parameters %v, want %v", tc.method, tc.path, gotQuery, wantQuery)
		}
	}
}

// TestOpenAPIServed: GET /openapi.json answers the embedded document without a credential, and /livez (the liveness
// target) answers ok without one. Both are public, so the gate passes them to their handlers.
func TestOpenAPIServed(t *testing.T) {
	h := appRouter(&auth.Authenticator{}, mcp.New(slog.Default(), nil, "", "", ""))
	for _, c := range []struct {
		path string
		body []byte
		ct   string
	}{
		{"/openapi.json", openAPIJSON, "application/json"},
		{"/livez", []byte("ok"), "text/plain; charset=utf-8"},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, c.path, nil))
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != c.ct || !bytes.Equal(w.Body.Bytes(), c.body) {
			t.Errorf("%s: %d %q, %d bytes, want 200 %q", c.path, w.Code, w.Header().Get("Content-Type"), w.Body.Len(), c.ct)
		}
	}
}
