package server

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/health"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
)

func TestAppRequestMetrics(t *testing.T) {
	m := observability.NewMetrics("test")
	defer observability.Use(observability.Current())
	observability.Use(m)
	token := strings.Repeat("scrape-", 6)
	h := m.Handler(token)
	scrape := func() string {
		t.Helper()
		r := httptest.NewRequest("GET", "/metrics", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w.Body.String()
	}
	a := auth.New(slog.Default())
	router := appRouter(a, nil).(chi.Router)
	// Use the public MCP prefix to exercise the real middleware without a session.
	router.Route("/mcp", func(r chi.Router) {
		r.Get("/items/{id}", func(w http.ResponseWriter, r *http.Request) {
			want := "1"
			if auth.IsMCPDispatch(r.Context()) {
				want = "0" // only the outer HTTP request contributes
			}
			if !strings.Contains(scrape(), "proxcloud_http_requests_in_flight "+want+"\n") {
				t.Error("incorrect in-flight count")
			}
			// No explicit WriteHeader: net/http sends a 200.
		})
		r.Get("/panic", func(http.ResponseWriter, *http.Request) { panic("test recovery") })
		r.Get("/stream", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(200)
		})
		r.Get("/upgrade", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(101) })
	})
	for _, tc := range []struct {
		method, path string
		mcp          bool
		status       int
	}{
		{"GET", "/mcp/items/first-id?key=query-canary", false, 200},
		{"GET", "/mcp/items/second-id", false, 200},
		{"GET", "/mcp/items/first-id", true, 200},
		{"GET", "/mcp/missing-id", false, 404},
		{"GET", "/api/v1/project/third-id/resources/counts", false, 401},
		{"GET", "/mcp/panic", false, 500},
		{"GET", "/mcp/stream", false, 200},
		{"GET", "/mcp/upgrade", false, 101},
		{"CUSTOMMETHOD", "/livez", false, 405},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("Authorization", "Bearer header-canary")
		if tc.mcp {
			r = r.WithContext(auth.WithMCPDispatch(r.Context()))
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%s: status %d, want %d", tc.path, w.Code, tc.status)
		}
	}
	body := scrape()
	for _, want := range []string{
		`proxcloud_http_requests_in_flight 0`,
		`proxcloud_http_requests_total{method="GET",route="/mcp/items/{id}",status="2xx",via="http"} 2`,
		`proxcloud_http_requests_total{method="GET",route="/mcp/items/{id}",status="2xx",via="mcp"} 1`,
		`proxcloud_http_request_duration_seconds_count{method="GET",route="/mcp/items/{id}"} 3`,
		`proxcloud_http_requests_total{method="GET",route="none",status="4xx",via="http"} 2`,
		`proxcloud_http_requests_total{method="other",route="none",status="4xx",via="http"} 1`,
		`proxcloud_http_requests_total{method="GET",route="/mcp/panic",status="5xx",via="http"} 1`,
		`proxcloud_http_requests_total{method="GET",route="/mcp/stream",status="2xx",via="http"} 1`,
		`proxcloud_http_requests_total{method="GET",route="/mcp/upgrade",status="1xx",via="http"} 1`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	for _, forbidden := range []string{"first-id", "second-id", "third-id", "missing-id", "header-canary", "query-canary", token, "CUSTOMMETHOD",
		`duration_seconds_count{method="GET",route="/mcp/stream"`, `duration_seconds_count{method="GET",route="/mcp/upgrade"`} {
		if strings.Contains(body, forbidden) {
			t.Error("unexpected request data or stream duration in metrics")
		}
	}
	for _, other := range []http.Handler{router, MgmtRouter(health.New(), nil, nil, a, nil)} {
		r := httptest.NewRequest("GET", "/metrics", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		other.ServeHTTP(w, r)
		if w.Code != 404 {
			t.Error("metrics must not be mounted on app or management port")
		}
	}
}
