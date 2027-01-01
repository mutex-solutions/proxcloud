package observability

import (
	"bytes"
	"context"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

func traceTestCleanup(t *testing.T) {
	t.Helper()
	for _, k := range []string{otlpEndpoint, tracesEndpoint, "OTEL_EXPORTER_OTLP_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_SDK_DISABLED", "OTEL_TRACES_EXPORTER", "OTEL_TRACES_SAMPLER", "OTEL_TRACES_SAMPLER_ARG",
		"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", "OTEL_EXPORTER_OTLP_TIMEOUT", "OTEL_EXPORTER_OTLP_TRACES_TIMEOUT"} {
		t.Setenv(k, "")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		Shutdown(ctx)
	})
}

func TestTracingOff(t *testing.T) {
	var uploads atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { uploads.Add(1) }))
	defer s.Close()
	for _, tc := range []struct{ name, key, value string }{
		{"unset", "", ""}, {"empty", otlpEndpoint, " "},
		{"disabled SDK", "OTEL_SDK_DISABLED", "true"}, {"no trace exporter", "OTEL_TRACES_EXPORTER", "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traceTestCleanup(t)
			if tc.key != "" {
				if tc.key != otlpEndpoint {
					t.Setenv(otlpEndpoint, s.URL)
				}
				t.Setenv(tc.key, tc.value)
			}
			if err := InitTracing(t.Context(), "test", slog.Default()); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			got, span := Start(ctx, "off")
			span.End()
			// No SDK/exporter exists, so it cannot dial even the SDK's port 4318 default.
			if got != ctx || span.IsRecording() || tracing.Load() != nil || uploads.Load() != 0 {
				t.Fatal("off initialized tracing")
			}
		})
	}
}

func TestTracingRejectsUnsafeSettings(t *testing.T) {
	for _, tc := range []struct{ name, key, value string }{
		{"relative", otlpEndpoint, "relative-canary"},
		{"scheme", otlpEndpoint, "ftp://invalid.example"},
		{"userinfo", otlpEndpoint, "https://user:password-canary@invalid.example"},
		{"query", otlpEndpoint, "https://invalid.example?query-canary"},
		{"empty query", otlpEndpoint, "https://invalid.example?"},
		{"fragment", tracesEndpoint, "https://invalid.example#fragment-canary"},
		{"empty fragment", tracesEndpoint, "https://invalid.example#"},
		{"malformed", tracesEndpoint, "https://%zz-canary"},
		{"missing host", tracesEndpoint, "https:///path-canary"},
		{"grpc", "OTEL_EXPORTER_OTLP_PROTOCOL", "grpc"},
		{"json", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "http/json"},
		{"sampler", "OTEL_TRACES_SAMPLER", "sampler-canary"},
		{"ratio argument", "OTEL_TRACES_SAMPLER_ARG", "ratio-canary"},
		{"NaN ratio", "OTEL_TRACES_SAMPLER_ARG", "NaN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traceTestCleanup(t)
			t.Setenv(otlpEndpoint, "https://collector.example")
			t.Setenv("OTEL_TRACES_SAMPLER", "parentbased_traceidratio")
			t.Setenv(tc.key, tc.value)
			err := InitTracing(t.Context(), "test", slog.Default())
			if err == nil || !strings.Contains(err.Error(), tc.key) || strings.Contains(err.Error(), tc.value) ||
				strings.Contains(err.Error(), "invalid.example") || strings.Contains(err.Error(), "canary") {
				t.Fatal("startup did not reject the setting with a redacted, variable-specific error")
			}
		})
	}
}

func TestTracingExporterEnvironment(t *testing.T) {
	type upload struct{ path, authorization, contentType string }
	seen := make(chan upload, 2)
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- upload{r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("Content-Type")}
		w.WriteHeader(http.StatusOK)
	}))
	defer s.Close()
	ca := filepath.Join(t.TempDir(), "collector.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, endpoint, path, header, cert string }{
		{"base", "", "/collector/v1/traces", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_CERTIFICATE"},
		{"trace override", s.URL + "/different%2Fpath/", "/different%2Fpath/", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traceTestCleanup(t)
			t.Setenv(otlpEndpoint, s.URL+"/collector/")
			t.Setenv(tracesEndpoint, tc.endpoint)
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer%20base-canary")
			t.Setenv(tc.header, "Authorization=Bearer%20header-canary")
			t.Setenv(tc.cert, ca)
			global, propagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
			if err := InitTracing(t.Context(), "test", slog.Default()); err != nil {
				t.Fatal(err)
			}
			_, outside := otel.Tracer("other-library").Start(t.Context(), "not exported")
			defer outside.End()
			if outside.IsRecording() || otel.GetTracerProvider() != global || otel.GetTextMapPropagator() != propagator {
				t.Fatal("tracing changed global instrumentation")
			}
			_, span := Start(t.Context(), "local root", trace.WithNewRoot())
			if !span.IsRecording() {
				t.Fatal("default sampler dropped a span")
			}
			span.End()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			Shutdown(ctx)
			select {
			case got := <-seen:
				if got != (upload{tc.path, "Bearer header-canary", "application/x-protobuf"}) {
					t.Fatal("exporter did not honor path, headers or wire format")
				}
			default:
				t.Fatal("no upload over TLS with the configured CA")
			}
		})
	}
}

func TestTracingHonorsSDKSampler(t *testing.T) {
	traceTestCleanup(t)
	t.Setenv(otlpEndpoint, "https://collector.example")
	t.Setenv("OTEL_TRACES_SAMPLER", "parentbased_traceidratio")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0")
	if err := InitTracing(t.Context(), "test", slog.Default()); err != nil {
		t.Fatal(err)
	}
	_, span := Start(t.Context(), "sampled out", trace.WithNewRoot())
	defer span.End()
	if span.IsRecording() || span.SpanContext().IsSampled() {
		t.Fatal("SDK ignored the configured zero ratio")
	}
}

func TestTracingExportStaysOnConfiguredOrigin(t *testing.T) {
	traceTestCleanup(t)
	var forwarded atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
	}))
	defer other.Close()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Collector-Token") != "header-canary" {
			t.Error("configured collector did not receive its auth header")
		}
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer s.Close()
	t.Setenv(otlpEndpoint, s.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "X-Collector-Token=header-canary")
	if err := InitTracing(t.Context(), "test", slog.Default()); err != nil {
		t.Fatal(err)
	}
	_, span := Start(t.Context(), "redirect test")
	span.End()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := tracing.Load().provider.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	if forwarded.Load() != 0 {
		t.Fatal("exporter sent OTLP data to an unconfigured endpoint")
	}
}

func TestTracingExporterTimeout(t *testing.T) {
	traceTestCleanup(t)
	ended := make(chan struct{}, 1)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		select {
		case ended <- struct{}{}:
		default:
		}
	}))
	defer s.Close()
	t.Setenv(otlpEndpoint, s.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "30000")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_TIMEOUT", "100")
	if err := InitTracing(t.Context(), "test", slog.Default()); err != nil {
		t.Fatal(err)
	}
	_, span := Start(t.Context(), "timeout test")
	span.End()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := tracing.Load().provider.ForceFlush(ctx); err != nil {
		// Cancel the export before closing the in-process server.
		Shutdown(ctx)
		t.Fatal("exporter did not honor the trace-specific timeout")
	}
	select {
	case <-ended:
	case <-ctx.Done():
		t.Fatal("timed-out export did not close the connection")
	}
}

func TestFailedExportMetricAndRedactedWarning(t *testing.T) {
	traceTestCleanup(t)
	m := NewMetrics("test")
	defer Use(Current())
	Use(m)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "collector-error-canary", http.StatusForbidden)
	}))
	defer s.Close()
	t.Setenv(otlpEndpoint, s.URL)
	var log bytes.Buffer
	if err := InitTracing(t.Context(), "test", slog.New(slog.NewTextHandler(&log, nil))); err != nil {
		t.Fatal(err)
	}
	p := tracing.Load().provider
	for range 2 {
		_, span := Start(t.Context(), "failed export")
		span.End()
		if err := p.ForceFlush(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	token := strings.Repeat("a", 32)
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	m.Handler(token).ServeHTTP(w, r)
	if !strings.Contains(w.Body.String(), "proxcloud_trace_export_failures_total 2\n") {
		t.Fatal("failed batches were not counted")
	}
	if strings.Count(log.String(), "OTLP trace export failed") != 1 || strings.Contains(log.String(), s.URL) ||
		strings.Contains(log.String(), "collector-error-canary") {
		t.Fatal("collector failure warning was not rate-limited and redacted")
	}
}
