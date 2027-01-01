package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/jsonschema-go/jsonschema"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

// Routes that are not part of the E2B API: the document itself, and the context upload whose URL the files answer
// hands out (E2B's is a presigned bucket URL; ours authenticates by the token in it).
var e2bOpenAPIExcluded = map[string]bool{
	"GET /openapi.json": true,
	"PUT /templates/{templateID}/files/{hash}/upload": true,
}

// TestE2BOpenAPIParity: every routed E2B operation is documented and every documented one is
// routed; path parameters are declared; every $ref resolves.
func TestE2BOpenAPIParity(t *testing.T) {
	var doc struct {
		OpenAPI string                                `json:"openapi"`
		Paths   map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(e2bOpenAPI, &doc); err != nil || doc.OpenAPI != "3.1.0" {
		t.Fatalf("document: %v %q", err, doc.OpenAPI)
	}
	documented := map[string]bool{}
	for p, ops := range doc.Paths {
		for m, op := range ops {
			if m == "parameters" {
				continue
			}
			documented[strings.ToUpper(m)+" "+p] = true
			// Every {param} in the path is declared (on the operation or the path item).
			raw := string(op) + string(ops["parameters"])
			for _, pm := range regexp.MustCompile(`\{(\w+)\}`).FindAllStringSubmatch(p, -1) {
				if !strings.Contains(raw, `"name":"`+pm[1]+`"`) && !strings.Contains(raw, `"name": "`+pm[1]+`"`) && !refDeclares(raw, pm[1]) {
					t.Errorf("%s %s: path parameter %s not declared", m, p, pm[1])
				}
			}
		}
	}
	r := chi.NewRouter()
	(&Handler{}).E2BRoutes(r)
	routed := map[string]bool{}
	_ = chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		k := method + " " + strings.TrimSuffix(route, "/")
		if k == method+" " {
			k = method + " /"
		}
		routed[k] = true
		return nil
	})
	var missing, extra []string
	for k := range routed {
		if !documented[k] && !e2bOpenAPIExcluded[k] {
			missing = append(missing, k)
		}
	}
	for k := range documented {
		if !routed[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing)+len(extra) > 0 {
		t.Fatalf("routed but not documented: %v\ndocumented but not routed: %v", missing, extra)
	}

	// Every $ref resolves.
	var all map[string]any
	_ = json.Unmarshal(e2bOpenAPI, &all)
	for _, ref := range regexp.MustCompile(`"\$ref":\s*"#/([^"]+)"`).FindAllStringSubmatch(string(e2bOpenAPI), -1) {
		var cur any = all
		for _, part := range strings.Split(ref[1], "/") {
			m, _ := cur.(map[string]any)
			cur = m[part]
		}
		if cur == nil {
			t.Errorf("unresolved $ref #/%s", ref[1])
		}
	}
}

// refDeclares: the parameter comes from a $ref to components/parameters named like it
// (upstream's convention, e.g. #/components/parameters/sandboxID).
func refDeclares(raw, name string) bool {
	return strings.Contains(raw, `#/components/parameters/`+name+`"`)
}

// wantDocumented fails unless body is the answer that an OpenAPI document gives for the operation.
func wantDocumented(t *testing.T, raw []byte, method, path, status, body string) {
	t.Helper()
	type operation struct {
		Responses map[string]struct {
			Content map[string]struct {
				Schema any `json:"schema"`
			} `json:"content"`
		} `json:"responses"`
	}
	var doc struct {
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	var op operation
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(doc.Paths[path][method], &op); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	leaf := op.Responses[status].Content["application/json"].Schema
	if leaf == nil {
		t.Errorf("%s %s: no schema for %s", method, path, status)
		return
	}
	b, err := json.Marshal(map[string]any{"$defs": doc.Components.Schemas, "allOf": []any{leaf}})
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal([]byte(strings.ReplaceAll(string(b), "#/components/schemas/", "#/$defs/")), &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	if err := resolved.Validate(v); err != nil {
		t.Errorf("%s %s %s answers what the document does not allow: %v\n%s", method, path, status, err, body)
	}
	// The validator does not check formats: no time is empty.
	if strings.Contains(body, `At":""`) {
		t.Errorf("%s %s: an empty time in %s", method, path, body)
	}
}

// The templates and logs that the API answers are the ones the served document describes.
func TestE2BAnswersMatchTheDocument(t *testing.T) {
	now := time.Now()
	base := sandbox.Template{Image: "alpine:3"} // no size: a sandbox of it gets the defaults
	h := &Handler{}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	params := chi.NewRouteContext()
	params.URLParams.Add("templateID", "base")
	params.URLParams.Add("sandboxID", "sbx-0123456789abcdef")
	ctx := context.WithValue(r.Context(), e2bCtxKey{}, &e2bCaller{proj: &Project{ID: "p1"},
		ss: sandbox.NewWithAPI(&logsCluster{}, sandbox.Config{Templates: map[string]sandbox.Template{"base": base}}, "svc")})
	r = r.WithContext(context.WithValue(ctx, chi.RouteCtxKey, params))

	view := e2bTemplate("base", base)
	if spec := (sandbox.Spec{Template: "base"}); spec.Validate(e2bFrom(r).ss.Config()) != nil || view["cpuCount"] != spec.CPU || view["memoryMB"] != spec.MemoryGiB*1024 {
		t.Errorf("the template says %v vCPU and %v MB, its sandbox gets %d and %d GiB", view["cpuCount"], view["memoryMB"], spec.CPU, spec.MemoryGiB)
	}
	list, err := json.Marshal([]any{
		view,
		(&sandboxTemplateDoc{ID: "old", Name: "old", CPU: 1, MemoryGiB: 1}).e2bView(), // a record without times or builds
		(&sandboxTemplateDoc{ID: "app", Name: "app", CPU: 1, MemoryGiB: 1, CreatedAt: &now, UpdatedAt: &now,
			Builds: []templateBuild{{BuildID: "b", Status: sandbox.BuildReady}}}).e2bView(),
	})
	if err != nil {
		t.Fatal(err)
	}
	wantDocumented(t, e2bOpenAPI, "get", "/templates", "200", string(list))

	for path, handler := range map[string]http.HandlerFunc{
		"/templates/{templateID}":        h.e2bTemplateGet,
		"/sandboxes/{sandboxID}/logs":    h.e2bLogs,
		"/v2/sandboxes/{sandboxID}/logs": h.e2bLogs,
	} {
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
			continue
		}
		wantDocumented(t, e2bOpenAPI, "get", path, "200", w.Body.String())
	}
}

// Every operation checks the key and its project, so each names those refusals, with E2B's body.
func TestE2BDocumentNamesTheRefusals(t *testing.T) {
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(e2bOpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	more := map[string][]string{
		"post /sandboxes":                                  {"409"},
		"post /v2/sandboxes":                               {"409"},
		"post /sandboxes/{sandboxID}/timeout":              {"409"},
		"post /sandboxes/{sandboxID}/refreshes":            {"409"},
		"delete /templates/{templateID}":                   {"200", "204", "404", "409"},
		"post /v2/templates/{templateID}/builds/{buildID}": {"404", "409"},
		"post /templates/import":                           {"202", "409", "429"},
	}
	for path, item := range doc.Paths {
		for method, raw := range item {
			if method == "parameters" || path == "/health" {
				continue
			}
			var op struct {
				Responses map[string]struct {
					Ref     string         `json:"$ref"`
					Content map[string]any `json:"content"`
				} `json:"responses"`
			}
			if err := json.Unmarshal(raw, &op); err != nil {
				t.Fatal(err)
			}
			for _, status := range append([]string{"401", "403", "500", "503"}, more[method+" "+path]...) {
				answer, ok := op.Responses[status]
				if !ok || status >= "400" && answer.Ref != "#/components/responses/"+status && answer.Content["application/json"] == nil {
					t.Errorf("%s %s: %s is missing or has no body: %+v", method, path, status, answer)
				}
			}
			delete(more, method+" "+path)
		}
	}
	if len(more) != 0 {
		t.Errorf("not in the document: %v", more)
	}
}

// The document promises neither a replay of a create nor a resume: the API has neither.
func TestE2BDocumentPromisesOnlyWhatIsServed(t *testing.T) {
	for _, absent := range []string{"dempotency-Key\"", "Should-Retry\"", "error_code", "cold boot", "cold-boots", "nvdUnresponsiveAtPause"} {
		if strings.Contains(string(e2bOpenAPI), absent) {
			t.Errorf("the document still names %q", absent)
		}
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Description string `json:"description"`
			Responses   map[string]struct {
				Description string `json:"description"`
			} `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(e2bOpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	older, create := doc.Paths["/sandboxes"]["post"], doc.Paths["/v2/sandboxes"]["post"]
	if !strings.Contains(older.Description, "second sandbox") || !reflect.DeepEqual(older.Responses, create.Responses) ||
		!strings.Contains(create.Responses["409"].Description, "room") {
		t.Errorf("the creates: %+v, %+v", older, create)
	}
	for path, reason := range map[string]string{
		"/sandboxes/{sandboxID}/timeout":              "still starting",
		"/sandboxes/{sandboxID}/refreshes":            "still starting",
		"/v2/templates/{templateID}/builds/{buildID}": "parent template changed",
	} {
		if got := doc.Paths[path]["post"].Responses["409"].Description; !strings.Contains(got, reason) {
			t.Errorf("%s: 409 description %q does not explain %q", path, got, reason)
		}
	}
	if sandbox.SavedLifecycleAvailable(sandbox.Config{}) {
		t.Fatal("pause, resume and fork are available: describe them again in e2b_openapi_gen.py")
	}
	for _, path := range []string{"/sandboxes/{sandboxID}/pause", "/sandboxes/{sandboxID}/resume", "/sandboxes/{sandboxID}/fork",
		"/sandboxes/{sandboxID}/connect", "/v2/sandboxes/{sandboxID}/connect"} {
		op := doc.Paths[path]["post"]
		if !strings.Contains(op.Description, "the answer is 403 and nothing changes") || !strings.Contains(op.Responses["403"].Description, "not available now") {
			t.Errorf("%s does not say that it is refused: %+v", path, op)
		}
	}
}
