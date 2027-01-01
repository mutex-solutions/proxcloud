package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"maps"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
)

func TestMetricsServer(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	c := &config.Config{}
	c.Metrics.Token = strings.Repeat("t", 32)
	s, m, err := metricsServer(c, log)
	if err != nil || s != nil || m != nil || observability.Current() != nil || logs.Len() != 0 {
		t.Fatal("no address must mean no server or registry")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c.Metrics.Addr = ln.Addr().String()
	s, m, err = metricsServer(c, log)
	if err != nil || m == nil || s.TLSConfig != nil || s.ReadHeaderTimeout != 5*time.Second || s.ReadTimeout != 10*time.Second || s.WriteTimeout != 15*time.Second || s.IdleTimeout != time.Minute {
		t.Fatal("incorrect listener settings")
	}
	if strings.Count(logs.String(), "level=WARN") != 1 || !strings.Contains(logs.String(), "clear text") || strings.Contains(logs.String(), c.Metrics.Token) {
		t.Fatal("expected one safe warning for plain HTTP")
	}
	dir := t.TempDir()
	c.Metrics.TLSCert, c.Metrics.TLSKey = dir+"/cert.pem", dir+"/key.pem"
	if _, _, err := metricsServer(c, log); err == nil || !strings.Contains(err.Error(), "PROXCLOUD_METRICS_TLS_CERT") || strings.Contains(err.Error(), dir) {
		t.Fatal("missing certificate not rejected safely")
	}
	if err := csigw.EnsureSelfSigned(c.Metrics.TLSCert, c.Metrics.TLSKey, "https://metrics.example.com"); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	s, _, err = metricsServer(c, log)
	if err != nil || s.TLSConfig == nil || s.TLSConfig.MinVersion != tls.VersionTLS12 || s.TLSConfig.GetCertificate == nil || logs.Len() != 0 {
		t.Fatal("expected reloadable TLS and no warning")
	}
	// A port collision must reach the same fatal channel as an app listener failure.
	errCh := make(chan error, 1)
	go serve(s, "metrics", log, errCh)
	defer s.Close()
	select {
	case err := <-errCh:
		if err == nil || !strings.Contains(err.Error(), "metrics") || strings.Contains(err.Error(), c.Metrics.Token) {
			t.Fatal("missing or unsafe listener error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing bind failure")
	}
}

// seriesOf are the values of one family by its only label.
func seriesOf(t *testing.T, m *observability.Metrics, name string) map[string]float64 {
	t.Helper()
	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		if f.GetName() == name {
			for _, s := range f.GetMetric() {
				out[s.GetLabel()[0].GetValue()] = s.GetCounter().GetValue() + s.GetGauge().GetValue()
			}
		}
	}
	return out
}

// The charge series stand at 0 once the jobs are registered, and a failed dispatch raises its own unit alone.
func TestChargeDispatchFailures(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	m := observability.NewMetrics("test")
	defer observability.Use(observability.Current())
	observability.Use(m)
	registerJobs(scheduler.New(nil), "native", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, log)
	const name = "proxcloud_charge_dispatch_failures_total"
	if got := seriesOf(t, m, name); !maps.Equal(got, map[string]float64{"minute": 0, "hour": 0, "month": 0}) {
		t.Fatalf("at start: %v", got)
	}
	dispatch := func(_ context.Context, unit string) error {
		if unit == "hour" {
			return errors.New("queue unavailable")
		}
		return nil
	}
	for _, unit := range []string{"minute", "hour", "month"} {
		chargeFn(dispatch, unit, log)(t.Context())
	}
	if got := seriesOf(t, m, name); !maps.Equal(got, map[string]float64{"minute": 0, "hour": 1, "month": 0}) {
		t.Fatalf("after one failed dispatch: %v", got)
	}
}

// A scheduler that never runs the charge is visible from its start; with the scheduler off there is no such series.
func TestExpectedChargeRun(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	defer observability.Use(observability.Current())
	for _, on := range []bool{false, true} {
		m := observability.NewMetrics("test")
		observability.Use(m)
		cfg := &config.Config{}
		cfg.Jobs.SchedulerEnabled = on
		sched, maintenance := scheduler.New(nil), scheduler.New(nil)
		startTimers(cfg, sched, maintenance, log)
		sched.Stop()
		maintenance.Stop()
		at, found := seriesOf(t, m, "proxcloud_scheduled_task_last_run_timestamp_seconds")["minutelyCharge"]
		if found != on || at != 0 {
			t.Errorf("scheduler %v: %v, %v", on, at, found)
		}
	}
}
