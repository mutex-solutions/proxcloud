//go:build integration

package integration

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/observability/pgmetrics"
)

func TestOperatorMetricsDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cfg := freshPG(t).Pool.Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	held, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()

	// A separate reading that times out must lose only its own samples.
	blocked := false
	other := pgmetrics.Reading{Name: "other", Timeout: 20 * time.Millisecond, Read: func(ctx context.Context) ([]prometheus.Metric, error) {
		if blocked {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []prometheus.Metric{prometheus.NewGauge(prometheus.GaugeOpts{Name: "other_reading", Help: "test"})}, nil
	}}
	m := observability.NewMetrics("test")
	collector := pgmetrics.New(pool, other)
	m.Registry().MustRegister(collector)
	token := strings.Repeat("t", 32)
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
	if strings.Contains(scrape(), "proxcloud_db_up") {
		t.Fatal("probe reported before its first reading")
	}
	collector.Refresh(ctx)
	body := scrape()
	for _, want := range []string{
		"proxcloud_db_up 1", `proxcloud_db_pool_connections{state="used"} 1`,
		`proxcloud_db_pool_connections{state="max"} 1`, `proxcloud_db_pool_connections{state="idle"} 0`,
		"proxcloud_db_pool_acquire_wait_seconds_total ", "other_reading 0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %s with the only slot held", want)
		}
	}
	// Refuse new connections to just this test's database, leaving the held one alive.
	alter := "ALTER DATABASE " + pgx.Identifier{cfg.ConnConfig.Database}.Sanitize() + " ALLOW_CONNECTIONS "
	if _, err := testPG.Pool.Exec(ctx, alter+"false"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(scrape(), "proxcloud_db_up 1") {
		t.Fatal("scrape itself re-ran the probe")
	}
	collector.Refresh(ctx)
	if !strings.Contains(scrape(), "proxcloud_db_up 0") {
		t.Fatal("connection failure not reported")
	}
	if _, err := testPG.Pool.Exec(ctx, alter+"true"); err != nil {
		t.Fatal(err)
	}
	blocked = true
	collector.Refresh(ctx)
	if body := scrape(); !strings.Contains(body, "proxcloud_db_up 1") || strings.Contains(body, "other_reading") {
		t.Fatal("recovery lost or timed-out reading still present")
	}
	held.Release()
	if !strings.Contains(scrape(), `proxcloud_db_pool_connections{state="used"} 0`) {
		t.Fatal("pool statistics did not update at scrape time")
	}
}
