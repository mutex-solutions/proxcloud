package observability

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"
)

const (
	otlpEndpoint   = "OTEL_EXPORTER_OTLP_ENDPOINT"
	tracesEndpoint = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	exportTimeout  = 10 * time.Second
)

var tracing atomic.Pointer[traceRuntime]

type traceRuntime struct {
	provider *sdktrace.TracerProvider
	cancel   context.CancelFunc
}

// InitTracing enables replica-local tracing only for an explicitly configured collector.
// Call once at startup, after installing the optional operator metrics registry.
func InitTracing(ctx context.Context, version string, log *slog.Logger) error {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_TRACES_EXPORTER")), "none") {
		return nil
	}
	key, value := tracesEndpoint, strings.TrimSpace(os.Getenv(tracesEndpoint))
	if value == "" {
		key, value = otlpEndpoint, strings.TrimSpace(os.Getenv(otlpEndpoint))
	}
	if value == "" {
		return nil
	}
	u, err := url.Parse(value)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(value, "#") {
		return fmt.Errorf("%s must be an absolute HTTP or HTTPS URL without user information, query or fragment", key)
	}
	if key == otlpEndpoint {
		escaped := strings.TrimRight(u.EscapedPath(), "/") + "/v1/traces"
		u.Path, _ = url.PathUnescape(escaped) // EscapedPath always returns valid escapes.
		u.RawPath = escaped
	}
	protocolKey := "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	protocol := strings.TrimSpace(os.Getenv(protocolKey))
	if protocol == "" {
		protocolKey = "OTEL_EXPORTER_OTLP_PROTOCOL"
		protocol = strings.TrimSpace(os.Getenv(protocolKey))
	}
	if protocol != "" && protocol != "http/protobuf" {
		return fmt.Errorf("%s must be http/protobuf", protocolKey)
	}
	if err := validateSampler(); err != nil {
		return err
	}

	// The SDK has only global diagnostic hooks. Some diagnostics include file
	// paths or raw resource attributes. Do not forward their text or fields.
	diagnostics := rate.Sometimes{First: 1, Interval: 10 * time.Minute}
	warn := func() { diagnostics.Do(func() { log.Warn("OpenTelemetry SDK reported a diagnostic") }) }
	otel.SetLogger(funcr.New(func(_, _ string) { warn() }, funcr.Options{}))
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(error) { warn() }))

	// The exporter reads the standard headers, TLS and timeout settings. Pass
	// the selected endpoint and wire encoding explicitly, never its defaults.
	exporter, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(u.String()),
		otlptracehttp.WithEncoding(otlptracehttp.EncodingProtobuf),
		otlptracehttp.WithProxy(func(r *http.Request) (*url.URL, error) {
			// The SDK's client follows redirects, including with custom auth
			// headers. Do not send to another host or downgrade TLS.
			if r.URL.Scheme != u.Scheme || r.URL.Host != u.Host {
				return nil, errors.New("OTLP redirect changed origin")
			}
			return http.ProxyFromEnvironment(r)
		}),
		otlptracehttp.WithRetry(otlptracehttp.RetryConfig{
			Enabled: true, InitialInterval: 250 * time.Millisecond, MaxInterval: time.Second, MaxElapsedTime: 3 * time.Second,
		}))
	if err != nil {
		return fmt.Errorf("cannot initialize the OTLP/HTTP exporter for %s", key)
	}
	ip, _ := netip.ParseAddr(u.Hostname())
	if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") && !ip.Unmap().IsLoopback() {
		log.Warn("OTLP traces use unencrypted HTTP to a non-loopback address")
	}

	service := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if service == "" {
		service = "proxcloud-api"
	}
	res := resource.NewSchemaless(attribute.String("service.name", service), attribute.String("service.version", version),
		attribute.String("service.instance.id", uuid.NewString()))
	exports, cancel := context.WithCancel(context.Background())
	e := &traceExporter{SpanExporter: exporter, lifetime: exports, resource: res, log: log,
		warning: rate.Sometimes{First: 1, Interval: 10 * time.Minute}}
	if m := Current(); m != nil {
		e.failures = prometheus.NewCounter(prometheus.CounterOpts{
			Name: "proxcloud_trace_export_failures_total", Help: "OTLP trace batches whose export failed after retries.",
		})
		m.Registry().MustRegister(e.failures)
	}
	p := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithoutPanicRecording(),
		sdktrace.WithBatcher(e, sdktrace.WithMaxQueueSize(2048), sdktrace.WithMaxExportBatchSize(512),
			sdktrace.WithBatchTimeout(5*time.Second), sdktrace.WithExportTimeout(exportTimeout)))
	tracing.Store(&traceRuntime{provider: p, cancel: cancel})
	return nil
}

// validateSampler catches settings for which the SDK would silently fall back.
// The provider itself reads the validated sampler and ratio from the environment.
func validateSampler() error {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER"))) {
	case "", "always_on", "always_off", "parentbased_always_on", "parentbased_always_off":
	case "traceidratio", "parentbased_traceidratio":
		if arg := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG")); arg != "" {
			v, err := strconv.ParseFloat(arg, 64)
			if err != nil || math.IsNaN(v) || v < 0 || v > 1 {
				return errors.New("OTEL_TRACES_SAMPLER_ARG must be a ratio between 0 and 1")
			}
		}
	default:
		return errors.New("OTEL_TRACES_SAMPLER is not supported")
	}
	return nil
}

// Start uses only this binary's private provider, not the global OpenTelemetry API.
// When off it leaves the context untouched and returns a non-recording span.
func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	if t := tracing.Load(); t != nil {
		return t.provider.Tracer("proxcloud").Start(ctx, name, opts...)
	}
	return ctx, trace.SpanFromContext(context.Background())
}

// Shutdown gives the processor the caller's deadline to drain and then cancels
// any remaining export, including SDK drains that use a background context.
func Shutdown(ctx context.Context) {
	if t := tracing.Swap(nil); t != nil {
		defer t.cancel()
		_ = t.provider.Shutdown(ctx)
	}
}

type traceExporter struct {
	sdktrace.SpanExporter
	lifetime context.Context
	resource *resource.Resource
	log      *slog.Logger
	failures prometheus.Counter
	warning  rate.Sometimes
}

type exportSpan struct {
	sdktrace.ReadOnlySpan
	resource *resource.Resource
}

func (s exportSpan) Resource() *resource.Resource { return s.resource }

func (e *traceExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if e.lifetime.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(e.lifetime, cancel)
	defer stop()
	defer cancel()

	// WithResource merges OTEL_RESOURCE_ATTRIBUTES. Export only the allowlist,
	// even if the environment contributed other attributes to the SDK resource.
	clean := make([]sdktrace.ReadOnlySpan, len(spans))
	for i, span := range spans {
		clean[i] = exportSpan{span, e.resource}
	}
	if err := e.SpanExporter.ExportSpans(ctx, clean); err != nil {
		if e.failures != nil {
			e.failures.Inc()
		}
		e.warning.Do(func() { e.log.Warn("OTLP trace export failed") })
	}
	return nil // Errors are handled here, not passed on to the SDK's diagnostics.
}
