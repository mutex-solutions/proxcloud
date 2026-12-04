package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/platform/account"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/affiliate"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/catalog"
	"github.com/mutex-solutions/proxcloud/internal/platform/feature"
	"github.com/mutex-solutions/proxcloud/internal/platform/job"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/order"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/platformconfig"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/projectinvite"
	"github.com/mutex-solutions/proxcloud/internal/platform/promotion"
	"github.com/mutex-solutions/proxcloud/internal/platform/sse"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
)

// TestMCPToolRoutesExist checks every MCP tool's method and path against the real app router: a
// tool whose route was renamed or removed would otherwise only fail when an agent calls it. The
// handlers are zero values; only route registration runs.
func TestMCPToolRoutesExist(t *testing.T) {
	mcpH := mcp.New(slog.Default(), nil, "", "", "")
	r := AppRouter(slog.Default(), nil, &auth.Authenticator{}, &account.Handler{}, &org.Handler{}, &org.RoleHandler{},
		&org.AuditHandler{}, &org.BillingHandler{}, &billing.ConfigHandler{}, &project.Handler{}, &platformconfig.Handler{},
		&feature.Handler{}, &promotion.Handler{}, &affiliate.Handler{}, &catalog.Handler{}, &order.Handler{},
		&projectinvite.Handler{}, &admin.Handler{}, &adminapi.Handler{}, &sse.Handler{}, &job.Handler{}, mcpH, &sso.Handler{})
	routes, ok := r.(chi.Routes)
	if !ok {
		t.Fatal("AppRouter is not a chi router")
	}
	// The matcher must be able to say no, or the loop below proves nothing.
	if routes.Match(chi.NewRouteContext(), "GET", "/api/v1/project/x1/no-such-route") ||
		routes.Match(chi.NewRouteContext(), "DELETE", "/api/v1/project/x1/service") {
		t.Fatal("router matched a route that does not exist")
	}
	placeholder := regexp.MustCompile(`\{[^}]+\}`)
	tools := mcp.ToolRoutes()
	if len(tools) < 179 {
		t.Fatalf("only %d tools listed", len(tools))
	}
	for _, tr := range tools {
		path, _, _ := strings.Cut(tr.Path, "?")
		path = placeholder.ReplaceAllString(path, "x1")
		if !routes.Match(chi.NewRouteContext(), tr.Method, path) {
			t.Errorf("%s: no route for %s %s", tr.Name, tr.Method, tr.Path)
		}
	}
}

// TestMCPToolCallsPassTheWriteLimit calls every tool of both toolsets twice through POST /mcp with a bucket of one
// token. The chain is the one AppRouter builds (the gate, then the write limiter, then the MCP endpoint with the
// router as its dispatch root); a stub stands for the REST handlers, which need a database. A tool that runs a
// mutating request must take the token of the principal the REST API would count, so its second call answers 429;
// a tool that reads must never be limited. The MCP call itself takes no token, or nothing here would pass twice.
func TestMCPToolCallsPassTheWriteLimit(t *testing.T) {
	const mainIssuer, adminIssuer = "https://auth.example.com/realms/main", "https://auth.example.com/realms/admin"
	userPK, userSK := "pk"+strings.Repeat("a", 32), "sk"+strings.Repeat("b", 40)   // a customer's personal access token
	adminPK, adminSK := "pk"+strings.Repeat("c", 32), "sk"+strings.Repeat("d", 40) // an operator's admin key
	hmacKeys := func(_ context.Context, id string) (string, bool) { return adminSK, id == adminPK }
	authn := auth.New(slog.Default())
	authn.SetRealms([]auth.Realm{{Name: "main", IssuerURI: mainIssuer}})
	authn.SetHmacLookup(hmacKeys)
	authn.SetClientKeyLookup(func(_ *http.Request, id string) (auth.ClientKey, bool) {
		return auth.ClientKey{Sub: "user-1", SecretHash: auth.HashClientKeySecret(userSK)}, id == userPK
	})
	mcpH := mcp.New(slog.Default(), hmacKeys, mainIssuer, adminIssuer, "https://api.example.com")

	now := time.Unix(1764554400, 0)
	l := newWriteLimiter(60, 1) // one a second, one at once
	l.now = func() time.Time { return now }
	type hit struct{ method, path, principal string }
	var mu sync.Mutex
	var reached []hit // the REST requests that got past the gate and the limiter
	r := chi.NewRouter()
	r.Use(authn.Enforce)
	r.Use(writeRateLimit(l))
	r.HandleFunc("/*", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reached = append(reached, hit{r.Method, r.URL.Path, principalKey(r)})
	})
	mcpH.Routes(r)
	mcpH.SetRoot(r)

	// rpc sends one JSON-RPC request to /mcp and decodes the result out of the answer's event.
	rpc := func(t *testing.T, bearer, method string, params, result any) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		req := httptest.NewRequest("POST", "/mcp", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		_, data, _ := strings.Cut(w.Body.String(), "data: ")
		var msg struct{ Result json.RawMessage }
		if w.Code != 200 || json.Unmarshal([]byte(data), &msg) != nil || json.Unmarshal(msg.Result, result) != nil {
			t.Fatalf("POST /mcp %s: %d %s", method, w.Code, w.Body)
		}
	}
	listRoute := regexp.MustCompile(`^/api/v1/project/[^/]+/resource$`)
	sample := map[string]any{"string": "x1", "integer": 1, "boolean": true, "object": map[string]any{}, "array": []any{}}
	total := 0
	for _, c := range []struct{ name, bearer, principal string }{
		{"a customer's token", userPK + "." + userSK, "u:" + mainIssuer + "|user-1"},
		{"an admin key", adminPK + "." + adminSK, "k:" + adminPK},
	} {
		t.Run(c.name, func(t *testing.T) {
			var list struct {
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
			rpc(t, c.bearer, "tools/list", map[string]any{}, &list)
			total += len(list.Tools)
			reads, writes := 0, 0
			for _, tool := range list.Tools {
				args := map[string]any{}
				for _, name := range tool.InputSchema.Required {
					p := tool.InputSchema.Properties[name]
					if args[name] = sample[p.Type]; len(p.Enum) > 0 {
						args[name] = p.Enum[0]
					}
				}
				call := func() string {
					var res struct{ Content []struct{ Text string } }
					rpc(t, c.bearer, "tools/call", map[string]any{"name": tool.Name, "arguments": args}, &res)
					if len(res.Content) != 1 {
						t.Fatalf("%s: %d content items", tool.Name, len(res.Content))
					}
					return res.Content[0].Text
				}
				now = now.Add(time.Minute) // a full bucket again: one token
				reached = nil
				first := call()
				if len(reached) != 1 || reached[0].principal != c.principal {
					t.Errorf("%s: the first call did not reach the API once as %s: %v, %s", tool.Name, c.principal, reached, first)
					continue
				}
				req := reached[0]
				second := call()
				if req.method == "GET" || req.method == "POST" && listRoute.MatchString(req.path) {
					if reads++; len(reached) != 2 {
						t.Errorf("%s (%s %s): a read was limited: %s", tool.Name, req.method, req.path, second)
					}
				} else if writes++; len(reached) != 1 || !strings.Contains(second, "HTTP 429") || !strings.Contains(second, "try again in 1 s") {
					t.Errorf("%s (%s %s): a second write got past the limit: %v, %s", tool.Name, req.method, req.path, reached, second)
				}
			}
			if reads < 20 || writes < 20 {
				t.Errorf("%d tools that read and %d that write: the loop proves too little", reads, writes)
			}
		})
	}
	if want := len(mcp.ToolRoutes()); total != want {
		t.Errorf("%d tools called, %d registered", total, want)
	}
}
