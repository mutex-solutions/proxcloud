package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"go.opentelemetry.io/otel/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

func enableTestTracing(t *testing.T, endpoint string, log *slog.Logger) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", endpoint)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "parentbased_always_on")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("OTEL_SDK_DISABLED", "false")
	if err := observability.InitTracing(t.Context(), "trace-test-version", log); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		observability.Shutdown(ctx)
	})
}

func TestAPITracesLocalRootsAndRedaction(t *testing.T) {
	const (
		foreignTrace = "0123456789abcdef0123456789abcdef"
		projectID    = "project-canary"
		userID       = "user-canary"
		resourceName = "resource-canary"
		bearer       = "bearer-canary"
		query        = "query-canary"
		upstreamErr  = "upstream-error-canary"
		adminPK      = "pkcccccccccccccccccccccccccccccccc"
		adminSK      = "skdddddddddddddddddddddddddddddddddddddddd"
	)
	batches := make(chan []byte, 10)
	otlp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		batches <- body
		w.WriteHeader(http.StatusOK)
	}))
	defer otlp.Close()
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))
	t.Setenv("OTEL_SERVICE_NAME", "trace-service")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "host.name=host-canary,project.id="+projectID)
	enableTestTracing(t, otlp.URL, log)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"traceparent", "tracestate", "baggage"} {
			if r.Header.Get(h) != "" {
				t.Errorf("sent upstream %s", h)
			}
		}
		http.Error(w, upstreamErr, http.StatusInternalServerError)
	}))
	defer upstream.Close()
	pveClient, err := pve.New(pve.Config{APIURL: upstream.URL, TokenID: "token-id", Secret: "provider-secret-canary"})
	if err != nil {
		t.Fatal(err)
	}
	keys := func(_ context.Context, id string) (string, bool) { return adminSK, id == adminPK }
	a := auth.New(log)
	a.SetHmacLookup(keys)
	router := appRouterWithLogger(log, a, mcp.New(log, keys, "", "", "https://api.example")).(chi.Router)
	router.Get("/mcp/items/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, err := pveClient.Raw(r.Context(), http.MethodGet, "/nodes/"+resourceName, url.Values{"filter": {query}})
		if err == nil {
			t.Error("fake Proxmox failure was not returned")
		}
		w.WriteHeader(http.StatusBadGateway)
	})
	router.Get("/admin-api/v1/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !auth.IsMCPDispatch(r.Context()) || chi.URLParam(r, "id") != projectID {
			t.Error("real MCP tool did not dispatch through the router")
		}
		w.WriteHeader(http.StatusOK)
	})
	router.Get("/mcp/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusEarlyHints)
		if !trace.SpanFromContext(r.Context()).IsRecording() {
			t.Error("interim response ended request span")
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		if trace.SpanFromContext(r.Context()).IsRecording() {
			t.Error("stream still records after headers")
		}
	})
	router.Get("/mcp/upgrade", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusSwitchingProtocols)
		if trace.SpanFromContext(r.Context()).IsRecording() {
			t.Error("upgrade still records after headers")
		}
	})
	router.Get("/mcp/hijack", func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if trace.SpanFromContext(r.Context()).IsRecording() {
			t.Error("hijacked upgrade still records")
		}
	})

	req := httptest.NewRequest("GET", "/mcp/items/"+projectID+"?q="+query, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("traceparent", "00-"+foreignTrace+"-0123456789abcdef-01")
	req.Header.Set("tracestate", "vendor="+userID)
	req.Header.Set("baggage", "user="+userID)
	req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: userID}))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusBadGateway {
		t.Fatal(w.Code)
	}
	// A scheduled sweep calls the same client with no recording parent.
	_, _ = pveClient.Raw(t.Context(), http.MethodGet, "/version", nil)

	tool := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_project","arguments":{"id":"`+projectID+`"}}}`))
	tool.Header.Set("Authorization", "Bearer "+adminPK+"."+adminSK)
	tool.Header.Set("Content-Type", "application/json")
	tool.Header.Set("Accept", "application/json, text/event-stream")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, tool)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"result"`) {
		t.Fatal("MCP tool call failed")
	}
	for _, path := range []string{"stream", "upgrade"} {
		router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/mcp/"+path, nil))
	}
	conn, peer := net.Pipe()
	defer conn.Close()
	defer peer.Close()
	router.ServeHTTP(hijackRecorder{httptest.NewRecorder(), conn}, httptest.NewRequest("GET", "/mcp/hijack", nil))

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	observability.Shutdown(ctx)
	spans := map[string]*tracepb.Span{}
	for len(batches) > 0 {
		body := <-batches
		for _, forbidden := range []string{projectID, userID, resourceName, bearer, query, upstreamErr, upstream.URL,
			strings.TrimPrefix(upstream.URL, "http://"), "provider-secret-canary", "host-canary", adminPK, adminSK} {
			if bytes.Contains(body, []byte(forbidden)) {
				t.Fatal("OTLP payload contained non-allowlisted data")
			}
		}
		var upload collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(body, &upload); err != nil {
			t.Fatal(err)
		}
		for _, rs := range upload.ResourceSpans {
			res := map[string]string{}
			for _, attr := range rs.Resource.Attributes {
				res[attr.Key] = attr.Value.GetStringValue()
			}
			if len(res) != 3 || res["service.name"] != "trace-service" || res["service.version"] != "trace-test-version" || res["service.instance.id"] == "" {
				t.Fatal("unexpected exported resource")
			}
			for _, scope := range rs.ScopeSpans {
				for _, span := range scope.Spans {
					if spans[span.Name] != nil {
						t.Fatalf("duplicate span %s", span.Name)
					}
					spans[span.Name] = span
				}
			}
		}
	}
	if len(spans) != 7 {
		t.Fatalf("got %d spans, want 7", len(spans))
	}
	server, client := spans["GET /mcp/items/{id}"], spans["pve GET"]
	checkSpan(t, server, tracepb.Span_SPAN_KIND_SERVER, nil, http.StatusBadGateway)
	checkSpan(t, client, tracepb.Span_SPAN_KIND_CLIENT, server, http.StatusInternalServerError)
	if hex.EncodeToString(server.TraceId) == foreignTrace {
		t.Fatal("inbound traceparent was honored")
	}
	if !strings.Contains(logs.String(), `"traceId":"`+hex.EncodeToString(server.TraceId)+`"`) {
		t.Fatal("access log did not include the trace ID")
	}
	mcpRoot := spans["POST /mcp"]
	checkSpan(t, mcpRoot, tracepb.Span_SPAN_KIND_SERVER, nil, http.StatusOK)
	checkSpan(t, spans["GET /admin-api/v1/projects/{id}"], tracepb.Span_SPAN_KIND_INTERNAL, mcpRoot, http.StatusOK)
	checkSpan(t, spans["GET /mcp/stream"], tracepb.Span_SPAN_KIND_SERVER, nil, http.StatusOK)
	checkSpan(t, spans["GET /mcp/upgrade"], tracepb.Span_SPAN_KIND_SERVER, nil, http.StatusSwitchingProtocols)
	checkSpan(t, spans["GET /mcp/hijack"], tracepb.Span_SPAN_KIND_SERVER, nil, http.StatusSwitchingProtocols)
}

type hijackRecorder struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func checkSpan(t *testing.T, s *tracepb.Span, kind tracepb.Span_SpanKind, parent *tracepb.Span, status int64) {
	t.Helper()
	if s == nil || s.Kind != kind || len(s.TraceId) != 16 || len(s.SpanId) != 8 {
		t.Fatalf("missing or invalid span of kind %s", kind)
	}
	if parent == nil && len(s.ParentSpanId) != 0 || parent != nil &&
		(!bytes.Equal(s.ParentSpanId, parent.SpanId) || !bytes.Equal(s.TraceId, parent.TraceId)) {
		t.Fatalf("%s: wrong parent", s.Name)
	}
	attrs := map[string]string{}
	var code int64
	for _, a := range s.Attributes {
		if a.Key == "http.response.status_code" {
			code = a.Value.GetIntValue()
		} else {
			attrs[a.Key] = a.Value.GetStringValue()
		}
	}
	method, route, _ := strings.Cut(s.Name, " ")
	key := "http.route"
	if kind == tracepb.Span_SPAN_KIND_CLIENT {
		method, route = route, method
		key = "proxcloud.system"
	}
	if code != status || len(attrs) != 2 || attrs["http.request.method"] != method || attrs[key] != route ||
		(s.Status.GetCode() == tracepb.Status_STATUS_CODE_ERROR) != (status >= 500) || s.Status.GetMessage() != "" || len(s.Events) != 0 {
		t.Fatalf("%s: unexpected attributes or status", s.Name)
	}
}

func TestHungOTLPExporterDoesNotBlockRequestsOrShutdown(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	defer close(release)
	log := slog.New(slog.DiscardHandler)
	router := appRouterWithLogger(log, auth.New(log), nil).(chi.Router)
	router.Get("/mcp/fill", func(w http.ResponseWriter, r *http.Request) {
		for range 3 {
			_, finish := observability.Upstream(r.Context(), "pve", "GET")
			finish(200, nil)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	run := func(n int) time.Duration {
		start := time.Now()
		for range n {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest("GET", "/mcp/fill", nil))
			if w.Code != http.StatusNoContent {
				t.Fatal(w.Code)
			}
		}
		return time.Since(start)
	}
	baseline := run(1000)
	m := observability.NewMetrics("test")
	defer observability.Use(observability.Current())
	observability.Use(m)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "60000")
	enableTestTracing(t, s.URL, log)
	run(128) // One batch of 512 spans.
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("collector did not receive the first batch")
	}
	// The collector is held open while more than a full queue of spans ends.
	if got := run(1000); got > 500*time.Millisecond+20*baseline {
		t.Fatalf("stalled collector delayed requests: %s, baseline %s", got, baseline)
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	observability.Shutdown(ctx)
	if time.Since(began) > time.Second {
		t.Fatal("shutdown exceeded the caller's deadline")
	}
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
		families, err := m.Registry().Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range families {
			if f.GetName() == "proxcloud_trace_export_failures_total" && f.Metric[0].Counter.GetValue() > 0 {
				return
			}
		}
	}
	t.Fatal("cancelled export did not increment the failure counter")
}
