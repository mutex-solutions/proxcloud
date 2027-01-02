package server

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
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
	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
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
	// Do not let duplicate path, operation or schema keys hide a contract on merge.
	if err := jsonv2.Unmarshal(openAPIJSON, &doc); err != nil {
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

	ids := map[string]string{}
	for p, item := range paths {
		for m, raw := range item.(map[string]any) {
			op := raw.(map[string]any)
			id, _ := op["operationId"].(string)
			if other, used := ids[id]; used || id == "" {
				t.Errorf("%s %s: missing or duplicate operationId %q (previous: %s)", m, p, id, other)
			}
			ids[id] = m + " " + p
			// -update adds a starting point, not a finished response contract.
			// Only customer paths are in scope; x-admin-paths is separate.
			responses, _ := op["responses"].(map[string]any)
			if len(responses) == 0 {
				t.Errorf("%s %s: missing responses", m, p)
			}
			for status, raw := range responses {
				r, _ := raw.(map[string]any)
				if r["$ref"] == "#/components/responses/Success" {
					t.Errorf("%s %s: replace the generated %s placeholder with the handler's response", m, p, status)
				}
			}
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

const openAPINoRequestBodyRef = "#/components/requestBodies/NoRequestBody"

func checkOpenAPINoRequestBody(t *testing.T, method, path string, raw any) {
	t.Helper()
	switch strings.ToLower(method) {
	case "post", "put", "patch":
		body, _ := raw.(map[string]any)
		if body["$ref"] != openAPINoRequestBodyRef {
			t.Errorf("%s %s: must explicitly document no request body", method, path)
		}
	default:
		if raw != nil {
			t.Errorf("%s %s: unexpected request body", method, path)
		}
	}
}

func TestOpenAPIBodyCoverage(t *testing.T) {
	doc := cloudCoreDocument(t)
	noBody := cloudCoreObject(t, doc, "components", "requestBodies", "NoRequestBody")
	if content, ok := noBody["content"].(map[string]any); !ok || len(content) != 0 || noBody["required"] != false {
		t.Errorf("NoRequestBody must be optional and declare no request media types: %v", noBody)
	}
	checkContent := func(where string, content map[string]any) {
		t.Helper()
		if len(content) == 0 {
			t.Errorf("%s: no media types declared", where)
		}
		for mime, raw := range content {
			media, _ := raw.(map[string]any)
			schema, _ := media["schema"].(map[string]any)
			if len(schema) == 0 {
				t.Errorf("%s: %s has no explicit schema", where, mime)
			}
		}
	}
	for p, item := range doc["paths"].(map[string]any) {
		for m, raw := range item.(map[string]any) {
			op := raw.(map[string]any)
			where := m + " " + p
			switch m {
			case "post", "put", "patch":
				rb, _ := op["requestBody"].(map[string]any)
				if rb["$ref"] != openAPINoRequestBodyRef {
					content, _ := rb["content"].(map[string]any)
					checkContent(where+" request", content)
				}
			}
			for status, raw := range op["responses"].(map[string]any) {
				if status != "101" && !strings.HasPrefix(status, "2") {
					continue
				}
				resp := raw.(map[string]any)
				desc, _ := resp["description"].(string)
				content, hasContent := resp["content"]
				if status == "101" || status == "204" || m == "head" || strings.Contains(desc, "No response body.") {
					if hasContent || !strings.Contains(desc, "No response body.") {
						t.Errorf("%s %s: document the absence of a body without a content type", where, status)
					}
					continue
				}
				media, _ := content.(map[string]any)
				checkContent(where+" "+status+" response", media)
			}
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
				ID: "p1", Name: "prod", Status: project.StatusDeleteInProgress, RegistryPushesUntil: new(now.Add(time.Hour)), Data: map[string]any{"k": "v"}, Owner: "sub1",
				Memberships: []project.Membership{{Sub: "sub1", Role: project.RoleOwner}}, OrganizationID: "org1",
				BillingProfileID: "bp1", CustomInfo: map[string]any{"k": "v"},
				Services: []any{map[string]any{"serviceId": "svc1"}}, PublicNetworkIds: []string{"net1"},
				PublicNetworksVisible: true, GpuCapacityVisible: true, Quota: map[string]any{"gpu": map[string]any{"*": 1}},
				ProvisionFailures: map[string]project.ProvisionFailure{"svc1": {Message: "failed", At: now}},
				FunctionQuota:     map[string]any{"functions": 1}, ScheduledForDeletionAt: &now,
				StatusBeforeDeletion: project.StatusEnabled, DisabledByOperator: true, BillingStoppedAt: &now, BillingStoppedPayer: "bp1", BillingPayerSince: &now,
				CreatedAt: &now, UpdatedAt: &now,
			},
		},
		{
			"ProjectView", project.ProjectView{},
			project.ProjectView{
				ID: "p1", Name: "prod", Status: project.StatusEnabled, BillingProfileID: "bp1", OrganizationID: "org1",
				Memberships: []project.Membership{{Sub: "sub1", Role: project.RoleMember}}, CreatedAt: &now,
				ResourcesCount:        []project.ResourceCount{{Type: "SERVER", Count: 1}},
				PublicNetworksVisible: true, GpuCapacityVisible: true, DeletionWait: &project.DeletionWait{},
			},
		},
		{"DeletionWait", project.DeletionWait{}, project.DeletionWait{}},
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
		{"DELETE", "/api/v1/project/{id}", "#/components/schemas/Project", nil, nil, []string{"cascade", "vaultKeyCount", "vaultSecretCount"}},
		{"DELETE", "/api/v1/project/{id}/now", "#/components/schemas/Project", nil, nil, []string{"vaultKeyCount", "vaultSecretCount"}},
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

// openAPISchemaAt returns one documented schema as a map.
func openAPISchemaAt(t *testing.T, doc map[string]any, name string) map[string]any {
	t.Helper()
	components := doc["components"].(map[string]any)
	schemas := components["schemas"].(map[string]any)
	schema, ok := schemas[name].(map[string]any)
	if !ok {
		t.Fatalf("schema %s is not documented", name)
	}
	return schema
}

// checkOpenAPISchemaShape compares a documented schema with the JSON keys of a populated Go value
// (its properties) and a zero value (its always-serialized required properties).
func checkOpenAPISchemaShape(t *testing.T, doc map[string]any, name string, zero, filled any, extraProperties ...string) {
	t.Helper()
	schema := openAPISchemaAt(t, doc, name)
	props, _ := schema["properties"].(map[string]any)
	gotProps := slices.Sorted(maps.Keys(props))
	wantProps := append([]string{}, sortedJSONKeys(t, filled)...)
	wantProps = append(wantProps, extraProperties...)
	slices.Sort(wantProps)
	wantProps = slices.Compact(wantProps)
	if !slices.Equal(gotProps, wantProps) {
		t.Errorf("%s: documented properties %v, serialized %v", name, gotProps, wantProps)
	}
	var gotRequired []string
	if raw, ok := schema["required"].([]any); ok {
		for _, v := range raw {
			gotRequired = append(gotRequired, fmt.Sprint(v))
		}
	}
	slices.Sort(gotRequired)
	wantRequired := sortedJSONKeys(t, zero)
	if !slices.Equal(gotRequired, wantRequired) {
		t.Errorf("%s: documented required %v, always serialized %v", name, gotRequired, wantRequired)
	}
}

// TestOpenAPIBillingShapes: the documented billing-profile, bill and cost shapes are the ones the
// handlers' DTOs serialize, and internal fields (the identity-validation document, bill rating
// internals and stored profile settings) are not part of the customer read contract.
func TestOpenAPIBillingShapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	dec := decimal.NewFromInt(5)

	// BillingSummary is built by Summary.MarshalJSON. Financials are omitted when a figure cannot
	// be read, and validationStatus is an optional field of the wire struct.
	summarySchema := openAPISchemaAt(t, doc, "BillingSummary")
	summaryProps, _ := summarySchema["properties"].(map[string]any)
	bp := billing.BillingProfile{
		ID: "bp1", OrganizationID: "org1", Status: billing.StatusActive, Email: "ada@example.org",
		FirstName: "Ada", LastName: "Lovelace", Currency: "EUR", Company: true, CompanyName: "Acme",
		VatCode: "RO1", TaxPayer: true, Address: "1 Main St", City: "Bucharest", County: "Ilfov",
		Country: "RO", ZipCode: "010101", Phone: "+40123456789", DefaultCardID: "card1",
		PaymentMode: billing.PaymentModePostpaid, PaymentGatewayID: "gw1", OverwriteSuspension: true,
		Contacts:              []billing.Contact{{Name: "Ada", Email: "ada@example.org"}},
		PricePlanConfig:       &billing.PricePlanConfiguration{PricePlanIDs: []string{"plan1"}, IncludePublicPricePlans: true, AssignedSince: map[string]time.Time{"plan1": now}, PublicSince: &now},
		CustomInfo:            map[string]any{"k": "v"},
		Verifications:         []any{map[string]any{"k": "v"}},
		ActivationConstraints: []billing.ActivationConstraintPassed{{Source: "EMAIL", PassedAt: &now}},
		CreatedAt:             &now, UpdatedAt: &now, ActivatedAt: &now,
	}
	wantSummaryProps := sortedJSONKeys(t, billing.ToSummary(&bp))
	wantSummaryProps = append(wantSummaryProps, "validationStatus")
	slices.Sort(wantSummaryProps)
	if got := slices.Sorted(maps.Keys(summaryProps)); !slices.Equal(got, wantSummaryProps) {
		t.Errorf("BillingSummary: documented properties %v, serialized %v", got, wantSummaryProps)
	}
	zeroSummary := billing.ToSummary(&billing.BillingProfile{})
	wantSummaryRequired := sortedJSONKeys(t, zeroSummary)
	for _, optional := range []string{"balance", "accountCredit", "currentMonthUsage", "promotionalCredit"} {
		if i := slices.Index(wantSummaryRequired, optional); i >= 0 {
			wantSummaryRequired = slices.Delete(wantSummaryRequired, i, i+1)
		}
	}
	var gotSummaryRequired []string
	if raw, ok := summarySchema["required"].([]any); ok {
		for _, v := range raw {
			gotSummaryRequired = append(gotSummaryRequired, fmt.Sprint(v))
		}
	}
	slices.Sort(gotSummaryRequired)
	if !slices.Equal(gotSummaryRequired, wantSummaryRequired) {
		t.Errorf("BillingSummary: documented required %v, always serialized %v", gotSummaryRequired, wantSummaryRequired)
	}

	bill := billing.BillDto{
		ID: "bill1", Status: string(pricing.BillStatusSent),
		Items: []billing.BillItemDto{{
			Name: "vm", ResourceID: "r1", ResourceType: "instance", ProjectID: "p1",
			Currency: "EUR", NetAmount: json.Number("12.34"),
		}},
		BillingCycle:  &pricing.BillBillingCycle{StartDate: &now, EndDate: &now},
		InvoiceNumber: "INV-2026-1", InvoiceCurrency: "EUR", BillingProfileID: "bp1",
		GrossAmount: json.Number("13.00"), NetAmount: json.Number("12.34"), UnpaidGrossAmount: json.Number("13.00"),
		AppliedAccountCredits:     []pricing.AppliedAccountCredit{{Currency: "EUR", Amount: &dec, InvoiceCurrency: "EUR", GrossAmount: &dec, ExchangeRate: &dec, AccountCreditID: "ac1"}},
		CollectedAmounts:          []pricing.AppliedCollectedCredit{{Currency: "EUR", Amount: &dec, InvoiceCurrency: "EUR", GrossAmount: &dec, ExchangeRate: &dec, CollectTransactionID: "tx1"}},
		AppliedPromotionalCredits: []pricing.AppliedPromotionalCredit{{Currency: "EUR", Amount: &dec, InvoiceCurrency: "EUR", GrossAmount: &dec, ExchangeRate: &dec, PromotionalCreditID: "pc1"}},
		Adjustments:               []pricing.BillAdjustment{{Amount: &dec, Type: pricing.AdjustmentTypeSavingsContract, Description: "discount", ContractID: "c1", SavingsPlanName: "plan", StartDateContract: &now, EndDateContract: &now, PriceAdjustmentRuleID: "r1", PriceAdjustmentRuleName: "rule"}},
		Year:                      2026, Month: 12, SentAt: &now, DueAt: &now, CreatedAt: &now, UpdatedAt: &now,
	}
	ciZero := billing.CostInfoMap(decimal.Zero, decimal.Zero, map[string]any{}, map[string]any{}, []any{})
	ciFilled := billing.CostInfoMap(decimal.NewFromInt(1), decimal.NewFromInt(2),
		map[string]any{"Compute": json.Number("1")}, map[string]any{"Networking": json.Number("2")},
		[]any{map[string]any{
			"resource":       map[string]any{"id": "r1", "type": "SERVER", "name": "web", "data": map[string]any{"server": map[string]any{"id": "r1"}}},
			"currentCost":    json.Number("1"),
			"forecastedCost": json.Number("1"),
		}})
	costResourceZero := map[string]any{"id": "", "type": "", "name": "", "data": map[string]any{}}
	costResourceFilled := map[string]any{"id": "r1", "type": "SERVER", "name": "web", "data": map[string]any{"server": map[string]any{"id": "r1"}}, "createdAt": now}
	topPriceZero := map[string]any{"resource": costResourceZero, "currentCost": json.Number("0"), "forecastedCost": json.Number("0")}
	topPriceFilled := map[string]any{"resource": costResourceFilled, "currentCost": json.Number("1"), "forecastedCost": json.Number("1")}
	costOverviewZero := map[string]any{"billingProfileCostInfo": ciZero, "projects": map[string]any{"p1": ciZero}, "currency": ""}
	costOverviewFilled := map[string]any{"billingProfileCostInfo": ciFilled, "projects": map[string]any{"p1": ciFilled}, "currency": "EUR"}

	for _, tc := range []struct {
		schema       string
		zero, filled any
	}{
		{"BillingContact", billing.Contact{}, billing.Contact{Name: "Ada", Email: "ada@example.org"}},
		{"BillingPricePlanConfiguration", billing.PricePlanConfiguration{}, billing.PricePlanConfiguration{PricePlanIDs: []string{"plan1"}, IncludePublicPricePlans: true, AssignedSince: map[string]time.Time{"plan1": now}, PublicSince: &now}},
		{"BillingActivationConstraint", billing.ActivationConstraintPassed{}, billing.ActivationConstraintPassed{Source: "EMAIL", PassedAt: &now}},
		{"BillingProfileRestricted", billing.Restricted{}, billing.Restricted{BillingProfileID: "bp1", Restricted: true, Reason: "You have outstanding bills"}},
		{"BillingIdentityValidation", billing.IdentityValidation{}, billing.IdentityValidation{ID: "v1", Sub: "sub1", BillingProfileID: "bp1", Country: "RO", Status: "APPROVED", CreatedAt: &now, UpdatedAt: &now}},
		{"BillingCountry", billing.Country{}, billing.Country{Name: "Romania", Alpha2: "RO", Alpha3: "ROU", Numeric: 642}},
		{"InvoiceGateway", billing.InvoiceGatewayDTO{}, billing.InvoiceGatewayDTO{ID: "gw1", Name: "Stripe", Metadata: map[string]any{}}},
		{"BillItem", billing.BillItemDto{}, billing.BillItemDto{Name: "vm", ResourceID: "r1", ResourceType: "instance", ProjectID: "p1", Currency: "EUR", NetAmount: json.Number("12.34")}},
		{"BillBillingCycle", pricing.BillBillingCycle{}, pricing.BillBillingCycle{StartDate: &now, EndDate: &now}},
		{"AppliedAccountCredit", pricing.AppliedAccountCredit{}, pricing.AppliedAccountCredit{Currency: "EUR", Amount: &dec, InvoiceCurrency: "EUR", GrossAmount: &dec, ExchangeRate: &dec, AccountCreditID: "ac1"}},
		{"AppliedPromotionalCredit", pricing.AppliedPromotionalCredit{}, pricing.AppliedPromotionalCredit{Currency: "EUR", Amount: &dec, InvoiceCurrency: "EUR", GrossAmount: &dec, ExchangeRate: &dec, PromotionalCreditID: "pc1"}},
		{"AppliedCollectedCredit", pricing.AppliedCollectedCredit{}, pricing.AppliedCollectedCredit{Currency: "EUR", Amount: &dec, InvoiceCurrency: "EUR", GrossAmount: &dec, ExchangeRate: &dec, CollectTransactionID: "tx1"}},
		{"BillAdjustment", pricing.BillAdjustment{}, pricing.BillAdjustment{Amount: &dec, Type: pricing.AdjustmentTypeSavingsContract, Description: "discount", ContractID: "c1", SavingsPlanName: "plan", StartDateContract: &now, EndDateContract: &now, PriceAdjustmentRuleID: "r1", PriceAdjustmentRuleName: "rule"}},
		{"Bill", billing.BillDto{}, bill},
		{"BillingCostResource", costResourceZero, costResourceFilled},
		{"BillingTopResourcePrice", topPriceZero, topPriceFilled},
		{"BillingCostInfo", ciZero, ciFilled},
		{"BillingCostOverview", costOverviewZero, costOverviewFilled},
	} {
		checkOpenAPISchemaShape(t, doc, tc.schema, tc.zero, tc.filled)
	}

	for _, tc := range []struct{ schema, field string }{
		{"BillingIdentityValidation", "document"},
		{"Bill", "taxRates"},
		{"Bill", "resizeRates"},
		{"Bill", "scopedRates"},
		{"Bill", "planRates"},
		{"BillItem", "metadata"},
		{"BillItem", "timeUnits"},
		{"BillItem", "appliedPricePlanRules"},
		{"BillingSummary", "sub"},
		{"BillingSummary", "affiliateId"},
		{"BillingSummary", "identityValidationId"},
		{"BillingSummary", "reseller"},
		{"BillingSummary", "taxConfiguration"},
		{"BillingSummary", "suspensionConfiguration"},
		{"BillingSummary", "projectProvisioningQuota"},
	} {
		props, _ := openAPISchemaAt(t, doc, tc.schema)["properties"].(map[string]any)
		if _, ok := props[tc.field]; ok {
			t.Errorf("%s must not document internal field %q", tc.schema, tc.field)
		}
	}
}

// TestOpenAPIBillingReadOperations: every previously generic billing-profile and bill GET names its
// typed answer, paging/cursor query parameters, content type, authentication and error responses.
func TestOpenAPIBillingReadOperations(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	for _, tc := range []struct {
		path        string
		dataRef     string
		list        bool
		pagingRef   string
		contentType string
		query       []string
	}{
		{"/api/v1/billing-profile", "#/components/schemas/BillingSummary", true, "#/components/schemas/OffsetPaging", "application/json", []string{"limit", "offset"}},
		{"/api/v1/billing-profile/countries", "#/components/schemas/BillingCountry", true, "#/components/schemas/OffsetPaging", "application/json", []string{"limit", "offset"}},
		{"/api/v1/billing-profile/{billingProfileId}", "#/components/schemas/BillingSummary", false, "", "application/json", nil},
		{"/api/v1/billing-profile/{billingProfileId}/restricted", "#/components/schemas/BillingProfileRestricted", false, "", "application/json", nil},
		{"/api/v1/billing-profile/{billingProfileId}/validation", "#/components/schemas/BillingIdentityValidation", false, "", "application/json", nil},
		{"/api/v1/bill/gateways", "#/components/schemas/InvoiceGateway", true, "#/components/schemas/OffsetPaging", "application/json", []string{"limit", "offset"}},
		{"/api/v1/bill/{billingProfileId}", "#/components/schemas/Bill", true, "#/components/schemas/Paging", "application/json", []string{"limit", "offset", "after", "before"}},
		{"/api/v1/bill/{billingProfileId}/cost-info", "#/components/schemas/BillingCostOverview", false, "", "application/json", nil},
		{"/api/v1/bill/{billingProfileId}/{billId}", "#/components/schemas/Bill", false, "", "application/json", nil},
		{"/api/v1/bill/{billingProfileId}/download/{billId}/statement", "", false, "", "application/pdf", nil},
	} {
		pathItem, ok := paths[tc.path].(map[string]any)
		if !ok {
			t.Errorf("GET %s: path is not documented", tc.path)
			continue
		}
		op, ok := pathItem["get"].(map[string]any)
		if !ok {
			t.Errorf("GET %s: operation is not documented", tc.path)
			continue
		}
		if _, ok := op["security"]; ok {
			t.Errorf("GET %s: must inherit the bearer security requirement", tc.path)
		}
		responses := op["responses"].(map[string]any)
		for _, status := range []string{"200", "401", "default"} {
			if _, ok := responses[status]; !ok {
				t.Errorf("GET %s: response %s is not documented", tc.path, status)
			}
		}
		if ref := responses["401"].(map[string]any)["$ref"]; ref != "#/components/responses/Unauthorized" {
			t.Errorf("GET %s: 401 = %v, want Unauthorized", tc.path, ref)
		}
		if ref := responses["default"].(map[string]any)["$ref"]; ref != "#/components/responses/Error" {
			t.Errorf("GET %s: default = %v, want Error", tc.path, ref)
		}
		resp := responses["200"].(map[string]any)
		if _, generic := resp["$ref"]; generic {
			t.Errorf("GET %s: 200 is still the generic Success envelope", tc.path)
		}
		headers, _ := resp["headers"].(map[string]any)
		if header, ok := headers["X-Proxcloud-Api-Level"].(map[string]any); !ok || header["$ref"] != "#/components/headers/ApiLevel" {
			t.Errorf("GET %s: 200 does not declare the X-Proxcloud-Api-Level header", tc.path)
		}
		content, _ := resp["content"].(map[string]any)
		media, ok := content[tc.contentType].(map[string]any)
		if !ok {
			t.Errorf("GET %s: 200 content type %q is not documented", tc.path, tc.contentType)
			continue
		}
		schema := media["schema"].(map[string]any)
		if tc.contentType == "application/pdf" {
			if schema["type"] != "string" || schema["format"] != "binary" {
				t.Errorf("GET %s: PDF schema = %v, want a binary string", tc.path, schema)
			}
		} else if tc.list {
			props, _ := schema["properties"].(map[string]any)
			data := props["data"].(map[string]any)
			items := data["items"].(map[string]any)
			if data["type"] != "array" || items["$ref"] != tc.dataRef {
				t.Errorf("GET %s: data schema = %v, want array of %s", tc.path, data, tc.dataRef)
			}
			if ref := props["paging"].(map[string]any)["$ref"]; ref != tc.pagingRef {
				t.Errorf("GET %s: paging schema = %v, want %s", tc.path, ref, tc.pagingRef)
			}
		} else {
			props, _ := schema["properties"].(map[string]any)
			if ref := props["data"].(map[string]any)["$ref"]; ref != tc.dataRef {
				t.Errorf("GET %s: data schema = %v, want %s", tc.path, ref, tc.dataRef)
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
			t.Errorf("GET %s: query parameters %v, want %v", tc.path, gotQuery, wantQuery)
		}
	}

	// All GETs under the two read families are typed; no generic Success reference remains.
	typed := 0
	for p, raw := range paths {
		if p != "/api/v1/bill" && !strings.HasPrefix(p, "/api/v1/bill/") &&
			p != "/api/v1/billing-profile" && !strings.HasPrefix(p, "/api/v1/billing-profile/") {
			continue
		}
		op, ok := raw.(map[string]any)["get"].(map[string]any)
		if !ok {
			continue
		}
		typed++
		if _, generic := op["responses"].(map[string]any)["200"].(map[string]any)["$ref"]; generic {
			t.Errorf("GET %s: still references the generic Success response", p)
		}
	}
	if typed != 10 {
		t.Errorf("typed billing-profile/bill read operations = %d, want 10", typed)
	}
}

// TestOpenAPIOrgAuditRoleSSOShapes: the documented audit, role, permission and organization SSO shapes are the
// ones the handlers and their lookup DTOs serialize.
func TestOpenAPIOrgAuditRoleSSOShapes(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	domainZero := map[string]any{"domain": "", "verified": false, "recordName": "", "recordValue": ""}
	domainFilled := map[string]any{"domain": "example.org", "verified": true, "verifiedAt": now, "recordName": "_proxcloud-challenge.example.org", "recordValue": "proxcloud-verify=abc"}
	providerZero := map[string]any{
		"configured": false, "alias": "", "redirectUri": "", "spMetadataUrl": "", "hasSecret": false,
		"groupRoleMap": map[string]string{}, "defaultProjectIds": []string{}, "guestAccess": "", "guestsPossible": false,
		"autoProvision": false, "trustEmail": false, "enabled": false, "enforceSso": false,
		"breakGlassSubs": []string{}, "operatorDisabled": false, "domains": []any{},
	}
	providerFilled := map[string]any{
		"configured": true, "alias": "org-abc", "redirectUri": "https://issuer/broker/org-abc/endpoint",
		"spMetadataUrl": "https://issuer/broker/org-abc/endpoint/descriptor", "hasSecret": true,
		"protocol": "oidc", "discoveryUrl": "https://idp.example.org/.well-known/openid-configuration",
		"clientId": "client1", "scopes": "openid email profile", "providerName": "Company SSO",
		"defaultRole": "MEMBER", "groupsClaim": "groups", "groupRoleMap": map[string]string{"admins": "MEMBER"},
		"defaultProjectIds": []string{"p1"}, "autoProvision": true, "trustEmail": true, "enabled": true,
		"enforceSso": true, "breakGlassSubs": []string{"owner1"}, "operatorDisabled": false,
		"guestAccess": "invited", "guestsPossible": true, "guestSignInPath": "/sso/org-abc", "domains": []any{domainFilled},
	}
	viewZero := map[string]any{"id": "", "email": "", "projectId": "", "expiresAt": now, "mailConfigured": false, "inviteUrl": ""}
	viewFilled := map[string]any{"id": "inv1", "email": "a@example.org", "projectId": "p1", "expiresAt": now, "mailConfigured": true, "inviteUrl": "https://console.example.org/join-project?invite-token=tok"}
	mineZero := map[string]any{"token": "", "projectId": ""}
	mineFilled := map[string]any{"token": "tok", "projectId": "p1", "expiresAt": now, "projectName": "prod"}
	recordZero := map[string]any{"id": "inv1", "_id": "inv1", "email": "a@example.org", "projectId": "p1", "token": "tok", "expiresAt": now}
	recordFilled := map[string]any{
		"id": "inv1", "_id": "inv1", "email": "a@example.org", "projectId": "p1", "token": "tok",
		"date": now, "expiresAt": now, "invitedBy": "sub1", "invitedByOperator": true,
		"deliveryMode": "project-invite-outbox/v1", "outboxIds": []string{"out1"},
	}

	for _, tc := range []struct {
		schema       string
		zero, filled any
	}{
		{"AuditActor", audit.AuditActor{}, audit.AuditActor{Credential: "bearer", Type: audit.ActorUser, ID: "sub1", DisplayName: "Ada", Role: "SUPPORT", IPAddress: "192.0.2.1", UserAgent: "test"}},
		{"AuditPropertyChange", audit.PropertyChange{}, audit.PropertyChange{Field: "name", OldValue: "a", NewValue: "b"}},
		{"AuditEvent", audit.AuditEvent{}, audit.AuditEvent{
			ID: "e1", Timestamp: &now, RequestInterface: audit.InterfaceClientArea, EventContext: audit.ContextOrganization,
			Action: audit.ActionUpdate, ResourceType: audit.ResourceOrganization, ResourceID: "org1", ResourceDisplayName: "Acme",
			ResourceMetadata: map[string]any{"k": "v"}, Changes: []audit.PropertyChange{{Field: "name", OldValue: "a", NewValue: "b"}},
			Actor:          &audit.AuditActor{Type: audit.ActorUser, ID: "sub1", DisplayName: "Ada", IPAddress: "192.0.2.1"},
			OrganizationID: "org1", ProjectID: "p1", Outcome: audit.OutcomeSuccess, ErrorMessage: "boom", InternalReason: "detail",
			Archived: true,
		}},
		{"OrganizationRole", org.RoleDto{}, org.RoleDto{
			ID: "role1", Name: "FINANCE", Description: "read only", Permissions: []string{"project:read"},
			ExpandedPermissions: []string{"project:read"}, CreatedAt: &now, UpdatedAt: &now, BuiltIn: true,
		}},
		{"OrganizationPermission", rbac.PermissionMeta{}, rbac.PermissionMeta{Key: "organization:read", Description: "Read the organization", ResourceType: "organization"}},
		{"SSODomain", domainZero, domainFilled},
		{"SSOProvider", providerZero, providerFilled},
		{"SSOOperatorProvider", sso.OperatorView{}, sso.OperatorView{OrganizationName: "Acme", GuestAccess: sso.GuestsInvited}},
		{"SSOTestResult", sso.TestResult{}, sso.TestResult{OK: true, Issuer: "https://idp.example.org", Error: "not configured"}},
		{"ProjectInviteView", viewZero, viewFilled},
		{"ProjectInviteList", map[string]any{"mailConfigured": false, "invites": []any{}}, map[string]any{"mailConfigured": true, "invites": []any{viewFilled}}},
		{"ProjectInviteMine", mineZero, mineFilled},
		{"ProjectInviteRecord", recordZero, recordFilled},
	} {
		checkOpenAPISchemaShape(t, doc, tc.schema, tc.zero, tc.filled)
	}

	auditProps := openAPISchemaAt(t, doc, "AuditEvent")["properties"].(map[string]any)
	outcomes, _ := auditProps["outcome"].(map[string]any)["enum"].([]any)
	if !slices.Contains(outcomes, "INTENT") {
		t.Errorf("AuditEvent.outcome: enum %v does not include INTENT", outcomes)
	}

	// SSOConfiguration mirrors the exported PutRequest fields; protocol and discoveryUrl are the required inputs.
	ssoConfigSchema := openAPISchemaAt(t, doc, "SSOConfiguration")
	configProps, _ := ssoConfigSchema["properties"].(map[string]any)
	defaultProjects := []string{"p1"}
	wantConfigProps := sortedJSONKeys(t, sso.PutRequest{
		Protocol: "oidc", DiscoveryURL: "https://idp.example.org/.well-known/openid-configuration",
		ClientID: "client1", ClientSecret: "secret", Scopes: "openid email profile", ProviderName: "Company SSO",
		DefaultRole: "MEMBER", GroupsClaim: "groups", GroupRoleMap: map[string]string{"admins": "MEMBER"},
		DefaultProjectIDs: &defaultProjects, AutoProvision: true, TrustEmail: true, Enabled: true, EnforceSSO: true,
		BreakGlassSubs: []string{"owner1"}, GuestAccess: new(sso.GuestsInvited),
	})
	if got := slices.Sorted(maps.Keys(configProps)); !slices.Equal(got, wantConfigProps) {
		t.Errorf("SSOConfiguration: documented properties %v, serialized %v", got, wantConfigProps)
	}
	var configRequired []string
	if raw, ok := ssoConfigSchema["required"].([]any); ok {
		for _, v := range raw {
			configRequired = append(configRequired, fmt.Sprint(v))
		}
	}
	slices.Sort(configRequired)
	if want := []string{"discoveryUrl", "protocol"}; !slices.Equal(configRequired, want) {
		t.Errorf("SSOConfiguration: documented required %v, want %v", configRequired, want)
	}
}

// TestOpenAPIOrgAndProjectInviteOperations: the audit, custom-role, organization-SSO and project-invite
// operations name their actual request/response shapes, statuses, content types and paging query parameters.
func TestOpenAPIOrgAndProjectInviteOperations(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal(openAPIJSON, &doc); err != nil {
		t.Fatal(err)
	}
	paths := doc["paths"].(map[string]any)
	type opCase struct {
		method, path string
		status       string
		kind         string
		dataRef      string
		pagingRef    string
		query        []string
		bodyProps    []string
		bodyRequired []string
		bodyRef      string
	}
	cases := []opCase{
		{method: "GET", path: "/api/v1/organizations/{id}/audit", status: "200", kind: "list", dataRef: "#/components/schemas/AuditEvent", pagingRef: "#/components/schemas/Paging", query: []string{"limit", "after", "before", "resourceType", "action", "outcome", "search", "from", "to"}},
		{method: "GET", path: "/api/v1/organizations/{id}/audit/export", status: "200", kind: "audit-export", query: []string{"resourceType", "action", "outcome", "search", "from", "to", "format"}},
		{method: "GET", path: "/api/v1/organizations/{id}/groups", status: "200", kind: "list", dataRef: "#/components/schemas/AccessGroup", pagingRef: "#/components/schemas/OffsetPaging", query: []string{"limit", "offset"}},
		{method: "POST", path: "/api/v1/organizations/{id}/groups", status: "200", kind: "data", dataRef: "#/components/schemas/AccessGroup", bodyProps: []string{"name", "idpGroup"}, bodyRequired: []string{"name"}},
		{method: "PATCH", path: "/api/v1/organizations/{id}/groups/{groupId}", status: "200", kind: "data", dataRef: "#/components/schemas/AccessGroup", bodyProps: []string{"name", "idpGroup"}},
		{method: "DELETE", path: "/api/v1/organizations/{id}/groups/{groupId}", status: "200", kind: "empty-envelope"},
		{method: "GET", path: "/api/v1/organizations/{id}/groups/{groupId}/members", status: "200", kind: "list", dataRef: "#/components/schemas/AccessGroupMember", pagingRef: "#/components/schemas/OffsetPaging", query: []string{"limit", "offset"}},
		{method: "POST", path: "/api/v1/organizations/{id}/groups/{groupId}/members", status: "200", kind: "data", dataRef: "#/components/schemas/AccessGroupMember", bodyProps: []string{"sub"}, bodyRequired: []string{"sub"}},
		{method: "DELETE", path: "/api/v1/organizations/{id}/groups/{groupId}/members/{sub}", status: "200", kind: "empty-envelope"},
		{method: "GET", path: "/api/v1/organizations/{id}/roles", status: "200", kind: "list", dataRef: "#/components/schemas/OrganizationRole", pagingRef: "#/components/schemas/OffsetPaging", query: []string{"limit", "offset"}},
		{method: "POST", path: "/api/v1/organizations/{id}/roles", status: "200", kind: "data", dataRef: "#/components/schemas/OrganizationRole", bodyProps: []string{"name", "description", "permissions"}, bodyRequired: []string{"name", "permissions"}},
		{method: "GET", path: "/api/v1/organizations/{id}/roles/permissions", status: "200", kind: "list", dataRef: "#/components/schemas/OrganizationPermission", pagingRef: "#/components/schemas/OffsetPaging", query: []string{"limit", "offset"}},
		{method: "GET", path: "/api/v1/organizations/{id}/roles/{roleId}", status: "200", kind: "data", dataRef: "#/components/schemas/OrganizationRole"},
		{method: "PUT", path: "/api/v1/organizations/{id}/roles/{roleId}", status: "200", kind: "data", dataRef: "#/components/schemas/OrganizationRole", bodyProps: []string{"description", "permissions"}},
		{method: "DELETE", path: "/api/v1/organizations/{id}/roles/{roleId}", status: "200", kind: "const", dataRef: "Successful operation"},
		{method: "GET", path: "/api/v1/organizations/{id}/sso", status: "200", kind: "data", dataRef: "#/components/schemas/SSOProvider"},
		{method: "PUT", path: "/api/v1/organizations/{id}/sso", status: "200", kind: "data", dataRef: "#/components/schemas/SSOProvider", bodyRef: "#/components/schemas/SSOConfiguration"},
		{method: "DELETE", path: "/api/v1/organizations/{id}/sso", status: "200", kind: "const", dataRef: "Successful operation"},
		{method: "POST", path: "/api/v1/organizations/{id}/sso/test", status: "200", kind: "data", dataRef: "#/components/schemas/SSOTestResult", bodyProps: []string{"protocol", "discoveryUrl"}},
		{method: "POST", path: "/api/v1/organizations/{id}/sso/domains", status: "200", kind: "data", dataRef: "#/components/schemas/SSODomain", bodyProps: []string{"domain"}, bodyRequired: []string{"domain"}},
		{method: "POST", path: "/api/v1/organizations/{id}/sso/domains/{domain}/verify", status: "200", kind: "data", dataRef: "#/components/schemas/SSODomain"},
		{method: "DELETE", path: "/api/v1/organizations/{id}/sso/domains/{domain}", status: "200", kind: "const", dataRef: "Successful operation"},
		{method: "POST", path: "/api/v1/project-invites/accept/{token}", status: "202", kind: "no-content"},
		{method: "POST", path: "/api/v1/project-invites/decline/{token}", status: "202", kind: "no-content"},
		{method: "POST", path: "/api/v1/project-invites/invite", status: "202", kind: "data", dataRef: "#/components/schemas/ProjectInviteView", bodyProps: []string{"email", "projectId"}, bodyRequired: []string{"email", "projectId"}},
		{method: "GET", path: "/api/v1/project-invites/mine", status: "200", kind: "list", dataRef: "#/components/schemas/ProjectInviteMine", pagingRef: "#/components/schemas/OffsetPaging", query: []string{"limit", "offset"}},
		{method: "GET", path: "/api/v1/project-invites/project/{projectId}", status: "200", kind: "data", dataRef: "#/components/schemas/ProjectInviteList"},
		{method: "DELETE", path: "/api/v1/project-invites/project/{projectId}/{inviteId}", status: "200", kind: "empty-envelope"},
		{method: "GET", path: "/api/v1/project-invites/{token}", status: "200", kind: "invite-lookup"},
	}
	if len(cases) != 29 {
		t.Fatalf("operation table = %d, want 29", len(cases))
	}
	for _, tc := range cases {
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
		if _, ok := op["security"]; ok {
			t.Errorf("%s %s: must inherit the bearer security requirement", tc.method, tc.path)
		}
		responses := op["responses"].(map[string]any)
		resp, ok := responses[tc.status].(map[string]any)
		if !ok {
			t.Errorf("%s %s: response %s is not documented", tc.method, tc.path, tc.status)
			continue
		}
		if _, generic := resp["$ref"]; generic {
			t.Errorf("%s %s: %s is still the generic Success envelope", tc.method, tc.path, tc.status)
		}
		if _, ok := responses["401"]; !ok {
			t.Errorf("%s %s: 401 is not documented", tc.method, tc.path)
		}
		if _, ok := responses["default"]; !ok {
			t.Errorf("%s %s: default error is not documented", tc.method, tc.path)
		}
		headers, _ := resp["headers"].(map[string]any)
		if header, ok := headers["X-Proxcloud-Api-Level"].(map[string]any); !ok || header["$ref"] != "#/components/headers/ApiLevel" {
			t.Errorf("%s %s: %s does not declare the X-Proxcloud-Api-Level header", tc.method, tc.path, tc.status)
		}
		content, _ := resp["content"].(map[string]any)
		switch tc.kind {
		case "no-content":
			if len(content) != 0 {
				t.Errorf("%s %s: %s must not document a response body", tc.method, tc.path, tc.status)
			}
		case "audit-export":
			csv, ok := content["text/csv"].(map[string]any)
			if !ok || csv["schema"].(map[string]any)["type"] != "string" {
				t.Errorf("%s %s: text/csv string response is not documented", tc.method, tc.path)
			}
			js, ok := content["application/json"].(map[string]any)
			if !ok {
				t.Errorf("%s %s: JSON export response is not documented", tc.method, tc.path)
			} else {
				jsSchema := js["schema"].(map[string]any)
				if jsSchema["type"] != "array" || jsSchema["items"].(map[string]any)["$ref"] != "#/components/schemas/AuditEvent" {
					t.Errorf("%s %s: JSON export must be a bare AuditEvent array, got %v", tc.method, tc.path, jsSchema)
				}
			}
		case "empty-envelope":
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			if schema["$ref"] != "#/components/schemas/EmptySuccess" {
				t.Errorf("%s %s: success schema = %v, want EmptySuccess", tc.method, tc.path, schema)
			}
		case "invite-lookup":
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			oneOf, _ := schema["oneOf"].([]any)
			if len(oneOf) != 2 {
				t.Errorf("%s %s: schema oneOf = %v, want data plus EmptySuccess", tc.method, tc.path, schema)
			} else {
				dataSchema := oneOf[0].(map[string]any)["properties"].(map[string]any)["data"].(map[string]any)
				if dataSchema["$ref"] != "#/components/schemas/ProjectInviteRecord" || oneOf[1].(map[string]any)["$ref"] != "#/components/schemas/EmptySuccess" {
					t.Errorf("%s %s: invite lookup oneOf = %v", tc.method, tc.path, oneOf)
				}
			}
		default:
			schema := content["application/json"].(map[string]any)["schema"].(map[string]any)
			switch tc.kind {
			case "list":
				props := schema["properties"].(map[string]any)
				if props["data"].(map[string]any)["items"].(map[string]any)["$ref"] != tc.dataRef {
					t.Errorf("%s %s: list data schema does not reference %s", tc.method, tc.path, tc.dataRef)
				}
				if props["paging"].(map[string]any)["$ref"] != tc.pagingRef {
					t.Errorf("%s %s: paging schema = %v, want %s", tc.method, tc.path, props["paging"], tc.pagingRef)
				}
			case "data":
				dataSchema := schema["properties"].(map[string]any)["data"].(map[string]any)
				if dataSchema["$ref"] != tc.dataRef {
					t.Errorf("%s %s: data schema = %v, want %s", tc.method, tc.path, dataSchema, tc.dataRef)
				}
			case "const":
				dataSchema := schema["properties"].(map[string]any)["data"].(map[string]any)
				if dataSchema["type"] != "string" || dataSchema["const"] != tc.dataRef {
					t.Errorf("%s %s: data schema = %v, want const %q", tc.method, tc.path, dataSchema, tc.dataRef)
				}
			}
		}
		if tc.bodyRef != "" || tc.bodyProps != nil {
			rb, ok := op["requestBody"].(map[string]any)
			if !ok {
				t.Errorf("%s %s: requestBody is not documented", tc.method, tc.path)
				continue
			}
			bodySchema := rb["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
			if tc.bodyRef != "" {
				if bodySchema["$ref"] != tc.bodyRef {
					t.Errorf("%s %s: request schema = %v, want %s", tc.method, tc.path, bodySchema, tc.bodyRef)
				}
			} else {
				gotProps := slices.Sorted(maps.Keys(bodySchema["properties"].(map[string]any)))
				wantProps := slices.Clone(tc.bodyProps)
				slices.Sort(wantProps)
				if !slices.Equal(gotProps, wantProps) {
					t.Errorf("%s %s: request properties %v, want %v", tc.method, tc.path, gotProps, wantProps)
				}
				var gotRequired []string
				if raw, ok := bodySchema["required"].([]any); ok {
					for _, v := range raw {
						gotRequired = append(gotRequired, fmt.Sprint(v))
					}
				}
				slices.Sort(gotRequired)
				wantRequired := slices.Clone(tc.bodyRequired)
				slices.Sort(wantRequired)
				if !slices.Equal(gotRequired, wantRequired) {
					t.Errorf("%s %s: required request properties %v, want %v", tc.method, tc.path, gotRequired, wantRequired)
				}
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
					if pm["name"] == "outcome" && strings.HasPrefix(tc.path, "/api/v1/organizations/{id}/audit") {
						outcomes, _ := pm["schema"].(map[string]any)["enum"].([]any)
						if !slices.Contains(outcomes, "INTENT") {
							t.Errorf("%s %s: outcome query enum %v does not include INTENT", tc.method, tc.path, outcomes)
						}
					}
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
	// No generic success reference remains under the covered organization and project-invite sub-families.
	for p, raw := range paths {
		if !(strings.HasPrefix(p, "/api/v1/organizations/{id}/audit") || strings.HasPrefix(p, "/api/v1/organizations/{id}/roles") ||
			strings.HasPrefix(p, "/api/v1/organizations/{id}/groups") ||
			strings.HasPrefix(p, "/api/v1/organizations/{id}/sso") || strings.HasPrefix(p, "/api/v1/project-invites/")) {
			continue
		}
		for method, opRaw := range raw.(map[string]any) {
			op, ok := opRaw.(map[string]any)
			if !ok {
				continue
			}
			for status, respRaw := range op["responses"].(map[string]any) {
				if resp, ok := respRaw.(map[string]any); ok && resp["$ref"] == "#/components/responses/Success" {
					t.Errorf("%s %s %s: still references the generic Success response", strings.ToUpper(method), p, status)
				}
			}
		}
	}
	// Runtime error outcomes worth naming explicitly.
	for _, tc := range []struct{ method, path, status string }{
		{"GET", "/api/v1/organizations/{id}/audit", "400"},
		{"PUT", "/api/v1/organizations/{id}/sso", "409"},
		{"POST", "/api/v1/project-invites/invite", "409"},
		{"POST", "/api/v1/project-invites/accept/{token}", "404"},
		{"POST", "/api/v1/project-invites/accept/{token}", "429"},
		{"GET", "/api/v1/project-invites/{token}", "429"},
	} {
		op := paths[tc.path].(map[string]any)[strings.ToLower(tc.method)].(map[string]any)
		if _, ok := op["responses"].(map[string]any)[tc.status]; !ok {
			t.Errorf("%s %s: response %s is not documented", tc.method, tc.path, tc.status)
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
