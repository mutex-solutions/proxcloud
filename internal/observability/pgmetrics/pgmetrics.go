// Package pgmetrics connects the operator registry to the primary PostgreSQL pool.
package pgmetrics

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// A Reading publishes a complete, immutable set of samples or removes it on error.
type Reading struct {
	Name    string
	Timeout time.Duration
	Read    func(context.Context) ([]prometheus.Metric, error)
}

type Collector struct {
	pool        *pgxpool.Pool
	connections *prometheus.Desc
	wait        *prometheus.Desc
	readings    []Reading
	mu          sync.RWMutex
	last        map[string][]prometheus.Metric
}

func New(pool *pgxpool.Pool, readings ...Reading) *Collector {
	up := prometheus.NewDesc("proxcloud_db_up", "Whether a fresh connection can query PostgreSQL.", nil, nil)
	probe := Reading{Name: "db_up", Timeout: 2 * time.Second, Read: func(ctx context.Context) ([]prometheus.Metric, error) {
		// Config returns a copy. Never borrow a pool slot: saturation is not an outage.
		conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
		if err == nil {
			_, err = conn.Exec(ctx, "SELECT 1")
			_ = conn.Close(ctx)
		}
		// A failed probe is itself a reading, unlike a failed inventory query.
		var value float64
		if err == nil {
			value = 1
		}
		return []prometheus.Metric{prometheus.MustNewConstMetric(up, prometheus.GaugeValue, value)}, nil
	}}
	return &Collector{
		pool:        pool,
		connections: prometheus.NewDesc("proxcloud_db_pool_connections", "Primary pool connections by state.", []string{"state"}, nil),
		wait:        prometheus.NewDesc("proxcloud_db_pool_acquire_wait_seconds_total", "Time spent waiting for successful acquisitions from an empty primary pool.", nil, nil),
		readings:    append([]Reading{probe}, readings...),
		last:        make(map[string][]prometheus.Metric),
	}
}

// Describe is empty because readings can add and remove whole metric families.
func (c *Collector) Describe(chan<- *prometheus.Desc) {}

func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	s := c.pool.Stat()
	ch <- prometheus.MustNewConstMetric(c.connections, prometheus.GaugeValue, float64(s.AcquiredConns()), "used")
	ch <- prometheus.MustNewConstMetric(c.connections, prometheus.GaugeValue, float64(s.IdleConns()), "idle")
	ch <- prometheus.MustNewConstMetric(c.connections, prometheus.GaugeValue, float64(s.MaxConns()), "max")
	ch <- prometheus.MustNewConstMetric(c.wait, prometheus.CounterValue, s.EmptyAcquireWaitTime().Seconds())
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, samples := range c.last {
		for _, sample := range samples {
			ch <- sample
		}
	}
}

// Refresh runs each query under its own deadline, never holding the scrape lock during I/O.
func (c *Collector) Refresh(ctx context.Context) {
	for _, r := range c.readings {
		if ctx.Err() != nil {
			return
		}
		readCtx, cancel := context.WithTimeout(ctx, r.Timeout)
		samples, err := r.Read(readCtx)
		cancel()
		if err != nil {
			samples = nil
		}
		c.mu.Lock()
		c.last[r.Name] = samples
		c.mu.Unlock()
	}
}

func (c *Collector) Run(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		c.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
