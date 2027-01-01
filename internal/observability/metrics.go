// Package observability records operator metrics local to one API replica.
package observability

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

var active atomic.Pointer[Metrics]

// Use installs the replica's registry before any requests or jobs start. Nil disables recording.
func Use(m *Metrics) { active.Store(m) }

func Current() *Metrics { return active.Load() }

type Metrics struct {
	registry *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	inFlight prometheus.Gauge
	upstream *prometheus.HistogramVec

	taskRuns       *prometheus.CounterVec
	taskDuration   *prometheus.HistogramVec
	taskLastRun    *prometheus.GaugeVec
	chargeFailures *prometheus.CounterVec
}

func NewMetrics(version string) *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "proxcloud_http_requests_total", Help: "API requests by response class and dispatch path.",
		}, []string{"method", "route", "status", "via"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "proxcloud_http_request_duration_seconds", Help: "API request duration excluding streams and upgrades.",
			Buckets: []float64{0.025, 0.1, 0.25, 0.5, 1, 2.5, 10, 30},
		}, []string{"method", "route"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "proxcloud_http_requests_in_flight", Help: "API requests in progress, excluding internal MCP dispatches.",
		}),
		upstream: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "proxcloud_upstream_request_duration_seconds", Help: "Duration of each upstream attempt, including reading the response.",
			Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 10, 30},
		}, []string{"system", "outcome"}),
		taskRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "proxcloud_scheduled_task_runs_total", Help: "Runs of scheduled jobs on this replica by how they ended. Returned does not mean that the job succeeded.",
		}, []string{"task", "outcome"}),
		taskDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "proxcloud_scheduled_task_duration_seconds", Help: "Duration of scheduled job runs on this replica.",
			Buckets: []float64{0.1, 1, 5, 15, 60, 300, 900},
		}, []string{"task"}),
		taskLastRun: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "proxcloud_scheduled_task_last_run_timestamp_seconds", Help: "End of the last run on this replica that returned. 0 means none since the scheduler started.",
		}, []string{"task"}),
		chargeFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "proxcloud_charge_dispatch_failures_total", Help: "Charge runs on this replica that could not dispatch all their work.",
		}, []string{"unit"}),
	}
	build := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "proxcloud_build_info", Help: "Build of this API replica.",
		ConstLabels: prometheus.Labels{"version": version, "goversion": runtime.Version()},
	})
	build.Set(1)
	m.registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		build, m.requests, m.duration, m.inFlight, m.upstream, m.taskRuns, m.taskDuration, m.taskLastRun, m.chargeFailures)
	return m
}

func (m *Metrics) Registry() *prometheus.Registry {
	if m == nil {
		return nil
	}
	return m.registry
}

func (m *Metrics) Handler(token string) http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	want := sha256.Sum256([]byte("Bearer " + token))
	scrape := promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{MaxRequestsInFlight: 2, Timeout: 10 * time.Second})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet || r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		scrape.ServeHTTP(w, r)
	})
}

func (m *Metrics) InFlight(delta int) {
	if m != nil {
		m.inFlight.Add(float64(delta))
	}
}

// ObserveHTTP takes a route template, never the request path.
func (m *Metrics) ObserveHTTP(method, route string, status int, via string, d time.Duration, streaming bool) {
	if m == nil {
		return
	}
	method = HTTPMethod(method)
	if status == 0 {
		status = http.StatusOK
	}
	class := [...]string{"other", "1xx", "2xx", "3xx", "4xx", "5xx"}
	label := "other"
	if status >= 100 && status < 600 {
		label = class[status/100]
	}
	m.requests.WithLabelValues(method, route, label, via).Inc()
	if !streaming && status != http.StatusSwitchingProtocols {
		m.duration.WithLabelValues(method, route).Observe(d.Seconds())
	}
}

// ObserveTask records one run of a scheduled job that held its lock. Outcome is returned, panic, timeout or cancelled.
func (m *Metrics) ObserveTask(task, outcome string, d time.Duration) {
	if m == nil {
		return
	}
	m.taskRuns.WithLabelValues(task, outcome).Inc()
	m.taskDuration.WithLabelValues(task).Observe(d.Seconds())
	if outcome == "returned" {
		m.taskLastRun.WithLabelValues(task).SetToCurrentTime()
	}
}

// ExpectTask reports a last run of 0 until the job's first one, so that a job that never runs is visible.
func (m *Metrics) ExpectTask(task string) {
	if m != nil {
		m.taskLastRun.WithLabelValues(task).Set(0)
	}
}

// ChargeDispatchFailed adds n failures of a time unit; 0 creates its series.
func (m *Metrics) ChargeDispatchFailed(unit string, n int) {
	if m != nil {
		m.chargeFailures.WithLabelValues(unit).Add(float64(n))
	}
}

// HTTPMethod bounds labels and span names to known methods, not caller input.
func HTTPMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace, "QUERY":
		return method
	default:
		return "other"
	}
}

// Upstream times a single attempt, not the caller's retry loop. It creates a
// client span only under a recording parent; scheduled sweeps have no parent.
func Upstream(ctx context.Context, system, method string) (context.Context, func(status int, err error)) {
	m := Current()
	var span trace.Span
	if trace.SpanFromContext(ctx).IsRecording() {
		method = HTTPMethod(method)
		ctx, span = Start(ctx, system+" "+method, trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(attribute.String("http.request.method", method), attribute.String("proxcloud.system", system)))
	}
	if m == nil && span == nil {
		return ctx, func(int, error) {}
	}
	start := time.Now()
	return ctx, func(status int, err error) {
		if span != nil {
			if status != 0 {
				span.SetAttributes(attribute.Int("http.response.status_code", status))
			}
			if err != nil || status >= 400 {
				span.SetStatus(codes.Error, "")
			}
			span.End()
		}
		if m == nil {
			return
		}
		outcome := "ok"
		switch {
		case ctx.Err() == context.Canceled:
			outcome = "cancelled"
		case status == 0 && err != nil:
			outcome = "network"
		case status >= 500:
			outcome = "5xx"
		case status >= 400:
			outcome = "4xx"
		}
		m.upstream.WithLabelValues(system, outcome).Observe(time.Since(start).Seconds())
	}
}
