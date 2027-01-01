package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The inventory says METHOD[:minimum level][=tools]. No level means never. It is a test oracle, not a router input.
// Walk the actual router in both directions: a forgotten new operation (including another method) must fail this test.
func TestProjectTokenRoutesAndTools(t *testing.T) {
	data, err := os.ReadFile("testdata/project_token_routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	levels := map[string]int{"": 0, "read": 1, "manage": 2, "full": 3}
	routes, tools := map[string]int{}, map[string]int{}
	signature := func(method, path string) string {
		path, _, _ = strings.Cut(path, "?")
		return method + " " + openAPIPlaceholder.ReplaceAllString(path, "{}")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		row := strings.Fields(line)
		for _, op := range row[1:] {
			access, names, _ := strings.Cut(op, "=")
			method, level, _ := strings.Cut(access, ":")
			n, ok := levels[level]
			if !ok {
				t.Fatalf("unknown level: %s", op)
			}
			routes[method+" "+row[0]] = n
			if names != "" {
				for _, name := range strings.Split(names, ",") {
					tools[name+" "+signature(method, row[0])] = n
				}
			}
		}
	}
	type caller struct{ project, level, bearer, sub string }
	var callers []caller
	for _, sub := range []string{"owner", "machine"} {
		for _, tc := range [][2]string{{"other", "full"}, {"other", "read"}, {"x1", "read"}, {"x1", "manage"}, {"x1", "full"}, {"x1", "metrics"}, {"other", "metrics"}} {
			callers = append(callers, caller{tc[0], tc[1], "", sub})
		}
	}
	a := auth.New(slog.Default())
	a.SetRealms([]auth.Realm{{Name: "main", IssuerURI: "customer"}})
	keys := map[string]caller{}
	for i := range callers {
		callers[i].bearer = fmt.Sprintf("pct_%040x", i+1)
		keys[auth.HashClientKeySecret(callers[i].bearer)] = callers[i]
	}
	used := false
	a.SetProjectTokenLookup(func(_ context.Context, id string) (string, httpx.ProjectToken, func(), error) {
		c := keys[id]
		token := httpx.ProjectToken{ProjectID: c.project, Level: c.level, Credential: id}
		if c.sub == "machine" {
			token.ServiceAccount = &httpx.ServiceAccount{ID: c.sub, Level: "full"}
		}
		return c.sub, token, func() { used = true }, nil
	})
	// Stop exactly where a request would be passed to the handler, not at a validation error or a nil database.
	const passed = "passed_project_scope"
	a.SetGuard(func(ctx context.Context, rc *httpx.RequestContext) string {
		if rc.ProjectToken == nil || !rc.PAT || rc.Sub != keys[rc.ProjectToken.Credential].sub || rc.ProjectToken.IsServiceAccount() != (rc.Sub == "machine") {
			t.Error("lost project principal")
		}
		return passed
	})
	// Even a development site with one shared issuer must expose only customer tools.
	m := mcp.New(slog.Default(), nil, "customer", "customer", "")
	m.SetRequireAudience(true)
	router := appRouter(a, m, func(console *admin.Handler, api *adminapi.Handler) {
		api.SetMetal(metal.New(nil))
		api.SetMetalHosts(&metal.HostService{ReadOnly: true})
		console.SetMetalRoutes(api.MetalRoutes)
	})
	err = chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		label := method + " " + route
		min, known := routes[label]
		if !known {
			t.Errorf("classify %s", label)
		}
		delete(routes, label)
		path := openAPIPlaceholder.ReplaceAllString(strings.ReplaceAll(route, "*", "x1"), "x1")
		projectTarget := strings.HasPrefix(path, "/api/v1/project/x1") || path == "/api/v1/init/x1" || path == "/api/v1/search/x1" ||
			strings.HasPrefix(path, "/api/v1/pricing/x1/") || strings.HasPrefix(path, "/api/v1/project-invites/project/x1") ||
			strings.HasPrefix(path, "/api/v1/affiliate/project/x1/")
		for _, c := range callers {
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Authorization", "Bearer "+c.bearer)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if method == http.MethodOptions { // preflight is always answered before authentication
				if w.Code != http.StatusNoContent || w.Body.Len() != 0 {
					t.Errorf("%s: preflight returned %d %s", label, w.Code, w.Body)
				}
				continue
			}
			allow := min > 0 && levels[c.level] >= min && (c.project == "x1" || path == "/mcp")
			if c.level == "metrics" {
				// The transport may start, but none of its tools may pass the gate below.
				allow = label == "POST /mcp" || c.project == "x1" && label == "GET /api/v1/project/{id}/metrics"
			}
			hidden := projectTarget && (c.project != "x1" || min == 0 && c.level != "metrics")
			if hidden {
				stranger := httptest.NewRecorder()
				httpx.WriteError(stranger, httpx.NotFound("The project with id x1 was not found. "))
				if w.Code != 404 || w.Body.String() != stranger.Body.String() {
					t.Errorf("%s %s %s: want stranger's 404, got %d %s", c.project, c.level, label, w.Code, w.Body)
				}
			} else if w.Code != 403 || strings.Contains(w.Body.String(), passed) != allow {
				t.Errorf("%s %s %s: want past token gate=%t, got %d %s", c.project, c.level, label, allow, w.Code, w.Body)
			}
		}
		return nil
	})
	if err != nil || len(routes) != 0 {
		t.Fatalf("walk: %v, missing: %v", err, routes)
	}

	// Only the outer /mcp call can start without a project identity on its context.
	a.SetGuard(func(ctx context.Context, rc *httpx.RequestContext) string {
		if httpx.Token(ctx) != nil {
			return passed
		}
		return ""
	})
	rpc := func(c caller, method string, params any) []byte {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+c.bearer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", method, w.Code, w.Body)
		}
		return w.Body.Bytes()
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema struct {
					Required   []string
					Properties map[string]struct {
						Type string
						Enum []any
					}
				}
			}
		}
	}
	if err := json.Unmarshal(rpc(callers[2], "tools/list", map[string]any{}), &list); err != nil || len(list.Result.Tools) < 40 {
		t.Fatalf("client tools: %d %v", len(list.Result.Tools), err)
	}
	samples := map[string]any{"string": "x1", "integer": 1, "boolean": true, "object": map[string]any{}, "array": []any{}}
	arguments := map[string]map[string]any{}
	for _, tool := range list.Result.Tools {
		args := map[string]any{}
		for _, name := range tool.InputSchema.Required {
			p := tool.InputSchema.Properties[name]
			args[name] = samples[p.Type]
			if len(p.Enum) > 0 {
				args[name] = p.Enum[0]
			}
		}
		if tool.Name == "create_bucket" {
			args["bucketName"] = "test-bucket"
		}
		if tool.Name == "create_s3_key" {
			args["name"] = "test-key"
		}
		arguments[tool.Name] = args
	}
	clientTools := 0
	for _, tool := range mcp.ToolRoutes() {
		key := tool.Name + " " + signature(tool.Method, tool.Path)
		minimum, known := tools[key]
		if !known {
			t.Errorf("classify tool %s", key)
		}
		delete(tools, key)
		admin := strings.HasPrefix(tool.Path, "/admin-api/") || strings.HasPrefix(tool.Path, "/api/v1/admin/")
		args, client := arguments[tool.Name]
		if !admin {
			clientTools++
		}
		if !admin && !client {
			t.Errorf("missing customer tool %s", key)
		}
		// Some operator tools have a customer namesake. Calling it here must never reach an operator operation.
		for _, c := range callers {
			res := string(rpc(c, "tools/call", map[string]any{"name": tool.Name, "arguments": args}))
			if admin && !client {
				if !strings.Contains(res, "unknown tool") || !strings.Contains(res, tool.Name) {
					t.Errorf("operator tool %s: %s", key, res)
				}
				continue
			}
			allow := c.project == "x1" && minimum > 0 && levels[c.level] >= minimum
			if (!strings.Contains(res, "HTTP 403") && !strings.Contains(res, "HTTP 404")) || strings.Contains(res, passed) != allow {
				t.Errorf("%s %s %s: want past token gate=%t, got %s", c.project, c.level, key, allow, res)
			}
		}
	}
	if len(arguments) != clientTools {
		t.Fatalf("listed %d customer tools, tested %d", len(arguments), clientTools)
	}
	if len(tools) != 0 {
		t.Fatalf("tools not called: %v", tools)
	}
	if used {
		t.Error("a refused route or MCP transport counted as a successful project request")
	}
}
