//go:build integration

package integration

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/observability"
	"github.com/mutex-solutions/proxcloud/internal/observability/pgmetrics"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
)

// metricValues are the series of a registry by name and label values, in the order of the label names. A histogram gives
// its count.
func metricValues(t *testing.T, g prometheus.Gatherer) map[string]float64 {
	t.Helper()
	families, err := g.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range families {
		for _, m := range f.GetMetric() {
			key := strings.TrimPrefix(f.GetName(), "proxcloud_")
			for _, l := range m.GetLabel() {
				key += " " + l.GetValue()
			}
			out[key] = m.GetCounter().GetValue() + m.GetGauge().GetValue() + float64(m.GetHistogram().GetSampleCount())
		}
	}
	return out
}

func wantMetrics(t *testing.T, when string, got map[string]float64, prefix string, want map[string]float64) {
	t.Helper()
	for k, v := range got {
		if w, ok := want[k]; strings.HasPrefix(k, prefix) && (!ok || w != v) {
			t.Errorf("%s: unexpected %s = %v", when, k, v)
		}
	}
	for k, w := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("%s: missing %s = %v", when, k, w)
		}
	}
}

// Each run that held the lock counts once by how it ended; a run another process has is neither a run nor a failure.
func TestScheduledTaskMetrics(t *testing.T) {
	m := observability.NewMetrics("test")
	defer observability.Use(observability.Current())
	observability.Use(m)
	ctx := t.Context()
	l := lock.New(freshPG(t))
	s := scheduler.New(l)
	run := func(ctx context.Context, name string, atMostFor time.Duration, want bool, fn func(context.Context)) {
		t.Helper()
		if ran, err := s.RunLocked(ctx, name, atMostFor, 0, l.Now(t.Context()), fn); err != nil || ran != want {
			t.Fatalf("%s: ran=%v err=%v", name, ran, err)
		}
	}
	before := time.Now()
	run(ctx, "returns", time.Minute, true, func(context.Context) {})
	run(ctx, "returns", time.Minute, true, func(context.Context) { panic("once") })
	run(ctx, "panics", time.Minute, true, func(context.Context) { panic("job") })
	run(ctx, "hangs", time.Second, true, func(ctx context.Context) { <-ctx.Done() })
	stopping, stop := context.WithCancel(ctx)
	run(stopping, "stops", time.Minute, true, func(ctx context.Context) { stop(); <-ctx.Done() })
	if ok, err := l.Lock(ctx, "held", time.Minute, l.Now(ctx)); err != nil || !ok {
		t.Fatal(ok, err)
	}
	run(ctx, "held", time.Minute, false, func(context.Context) { t.Error("ran without the lock") })

	got := metricValues(t, m.Registry())
	wantMetrics(t, "runs", got, "scheduled_task_runs_total", map[string]float64{
		"scheduled_task_runs_total returned returns": 1, "scheduled_task_runs_total panic returns": 1,
		"scheduled_task_runs_total panic panics": 1, "scheduled_task_runs_total timeout hangs": 1, "scheduled_task_runs_total cancelled stops": 1})
	wantMetrics(t, "durations", got, "scheduled_task_duration_seconds", map[string]float64{
		"scheduled_task_duration_seconds returns": 2, "scheduled_task_duration_seconds panics": 1,
		"scheduled_task_duration_seconds hangs": 1, "scheduled_task_duration_seconds stops": 1})
	last := got["scheduled_task_last_run_timestamp_seconds returns"]
	wantMetrics(t, "last runs", got, "scheduled_task_last_run", map[string]float64{"scheduled_task_last_run_timestamp_seconds returns": last})
	if last < float64(before.Unix()) || last > float64(time.Now().Unix()+1) {
		t.Errorf("last run at %v", last)
	}
}

// queryLog keeps the statements on durable_job that a pool sent.
type queryLog struct {
	mu  sync.Mutex
	sql []string
}

func (q *queryLog) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	q.mu.Lock()
	defer q.mu.Unlock()
	if strings.Contains(d.SQL, "durable_job") {
		q.sql = append(q.sql, d.SQL)
	}
	return ctx
}
func (*queryLog) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func metricReadings(pool *pgxpool.Pool, readings ...pgmetrics.Reading) (*pgmetrics.Collector, *prometheus.Registry) {
	c, reg := pgmetrics.New(pool, readings...), prometheus.NewRegistry()
	reg.MustRegister(c)
	return c, reg
}

// The queue's counts and ages come off the partial indexes, whatever the table holds of finished work.
func TestDurableJobMetrics(t *testing.T) {
	ctx := t.Context()
	db, q := queueFixture(t)
	add := func(kind, state, nextAt string, n int) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, `INSERT INTO durable_job(id,kind,key,payload,state,max_attempts,next_at,owner,lease_until,finished_at)
		 SELECT gen_random_uuid(),$1,$2||$3||i,'{"profileId":"p"}',$2,3,clock_timestamp()+$3::interval,
		 CASE WHEN $2='running' THEN gen_random_uuid() END,CASE WHEN $2='running' THEN clock_timestamp()+interval '1 minute' END,
		 CASE WHEN $2 IN ('succeeded','dead') THEN clock_timestamp() END FROM generate_series(1,$4::int) i`, kind, state, nextAt, n); err != nil {
			t.Fatal(err)
		}
	}
	add(durablejobs.Billing, "succeeded", "-1 day", 20000)
	add(durablejobs.Billing, "pending", "-100 seconds", 2)
	add(durablejobs.Billing, "pending", "1 hour", 1)
	add(durablejobs.Billing, "running", "-1 day", 1)
	add(durablejobs.Billing, "dead", "-1 day", 1)
	add(durablejobs.ServerCreate, "pending", "1 hour", 1)
	add(durablejobs.ServerCreate, "dead", "-1 day", 1)
	add(durablejobs.ImageCreate, "running", "-1 day", 2)
	add(durablejobs.ImageCreate, "running", "-2 days", 1)
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job
		SET lease_until=clock_timestamp()-CASE WHEN key='running-2 days1' THEN interval '1 day' ELSE interval '16 minutes' END,
			attempts=CASE WHEN key='running-2 days1' THEN max_attempts ELSE attempts END
		WHERE kind=$1 AND key IN ('running-1 day1','running-2 days1')`, durablejobs.ImageCreate); err != nil {
		t.Fatal(err)
	}
	add(durablejobs.ServerPower, "pending", "-1 hour", 1) // counted, but no age
	add("later.one/v1", "pending", "-1 hour", 1)
	add("later.two/v1", "pending", "-1 hour", 2)
	if _, err := db.Pool.Exec(ctx, "ANALYZE durable_job"); err != nil {
		t.Fatal(err)
	}

	cfg, log := db.Pool.Config(), &queryLog{}
	cfg.ConnConfig.Tracer = log
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	c, reg := metricReadings(pool, durablejobs.Readings(pool, true)...)
	c.Refresh(ctx)
	const due, age = "durable_job_oldest_due_seconds ", "durable_job_oldest_due_seconds " + durablejobs.Billing
	counts := map[string]float64{
		"durable_jobs billing.charge/v1 pending": 3, "durable_jobs billing.charge/v1 running": 1, "durable_jobs pve.server.create/v1 pending": 1,
		"durable_jobs pve.image.create/v1 running": 3, "durable_jobs pve.server.power/v1 pending": 1, "durable_jobs other pending": 3}
	got := metricValues(t, reg)
	wantMetrics(t, "native", got, "durable_jobs", counts)
	if got[age] < 100 || got[age] > 1000 {
		t.Errorf("the oldest due charge is %v s old, want 100", got[age])
	}
	imageAge := got[due+durablejobs.ImageCreate]
	if imageAge < 960 || imageAge > 1000 {
		t.Errorf("the oldest due image create is %v s old, want 960", imageAge)
	}
	wantMetrics(t, "ages", got, due, map[string]float64{age: got[age], due + durablejobs.ServerCreate: 0, due + durablejobs.LoadBalancerCreate: 0, due + durablejobs.ImageCreate: imageAge})
	wantMetrics(t, "dead", got, "billing_jobs_dead", map[string]float64{"billing_jobs_dead": 1})

	// The statements that were sent, explained with sequential scans off: only what has an index for it stays off them.
	if len(log.sql) != 2 {
		t.Fatalf("statements: %q", log.sql)
	}
	conn, err := db.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SET enable_seqscan=off"); err != nil {
		t.Fatal(err)
	}
	for i, indexes := range [][]string{{"durable_job_pending", "durable_job_expired"}, {"durable_job_billing_backlog"}} {
		rows, err := conn.Query(ctx, "EXPLAIN "+log.sql[i])
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(lines, "\n")
		for _, index := range indexes {
			if !strings.Contains(plan, index) || strings.Contains(plan, "Seq Scan") {
				t.Errorf("the plan does not use %s:\n%s", index, plan)
			}
		}
	}
	if _, err := conn.Exec(ctx, "RESET enable_seqscan"); err != nil {
		t.Fatal(err)
	}

	// An operator's replay takes the dead charge back into the queue.
	var id string
	if err := db.Pool.QueryRow(ctx, `SELECT id::text FROM durable_job WHERE state='dead' AND kind=$1`, durablejobs.Billing).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := q.Replay(ctx, id, "operator", "repair validated", func(*durablejobs.Job) error { return nil }); err != nil {
		t.Fatal(err)
	}
	c.Refresh(ctx)
	counts["durable_jobs billing.charge/v1 pending"]++
	got = metricValues(t, reg)
	wantMetrics(t, "replayed", got, "durable_jobs", counts)
	wantMetrics(t, "replayed", got, "billing_jobs_dead", map[string]float64{"billing_jobs_dead": 0})

	// With an external rating service nobody here works on charges.
	c, reg = metricReadings(pool, durablejobs.Readings(pool, false)...)
	c.Refresh(ctx)
	got = metricValues(t, reg)
	wantMetrics(t, "external", got, "billing_jobs_dead", nil)
	if got[due+durablejobs.ImageCreate] < imageAge {
		t.Error("expired image lease stopped counting")
	}
	wantMetrics(t, "external", got, due, map[string]float64{due + durablejobs.ServerCreate: 0, due + durablejobs.LoadBalancerCreate: 0, due + durablejobs.ImageCreate: got[due+durablejobs.ImageCreate]})
}

// A provider's clocks are what the sampler stored, and only projects it samples now can hold the oldest one back.
func TestProviderMeteringMetrics(t *testing.T) {
	ctx := t.Context()
	waits, fine := &meterVM{id: 101, node: "n1", status: "running"}, &meterVM{id: 102, node: "n1", status: "running"}
	s := newMeterSite(t, oct(10, 10, 0), waits, fine)
	if err := durablejobs.New(s.db).Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, s.db, "externalService", pgdoc.M{"_id": "svc-s3", "type": "CLOUD", "name": "store", "status": "PUBLIC", "config": pgdoc.M{"provider": "ceph"}})
	readings := slices.Concat(durablejobs.Readings(s.db.Pool, true), s.job.Readings(true))
	for i := range readings {
		if readings[i].Timeout != 5*time.Second {
			t.Errorf("%s may take %s", readings[i].Name, readings[i].Timeout)
		}
		readings[i].Timeout = time.Second
	}
	c, reg := metricReadings(s.db.Pool, readings...)
	const info, clock, oldest = "provider_info dev svc-x r", "provider_metering_clock_timestamp_seconds svc-x", "provider_unproved_oldest_timestamp_seconds svc-x"
	at := func(h, m int) float64 { return float64(oct(10, h, m).Unix()) }
	check := func(when string, want map[string]float64) map[string]float64 {
		t.Helper()
		c.Refresh(ctx)
		got := metricValues(t, reg)
		wantMetrics(t, when, got, "provider_", want)
		return got
	}
	check("never sampled", map[string]float64{info: 1})
	s.sample(oct(10, 10, 0))
	check("sampled", map[string]float64{info: 1, clock: at(10, 0)})
	waits.lock = "migrate"
	s.sample(oct(10, 10, 10))
	waiting := map[string]float64{info: 1, clock: at(10, 10), oldest: at(10, 0)}
	check("one project waits", waiting)

	proved := map[string]float64{info: 1, clock: at(10, 10)}
	s.set("project", waits.project, pgdoc.M{"status": project.StatusDisabled})
	check("suspended", proved)
	s.sample(oct(10, 10, 20)) // the sampler keeps the wait of a project that left
	if st, err := s.cloud.MeterState(ctx, "svc-x"); err != nil || len(st.Unproved) != 1 {
		t.Fatalf("state: %v %+v", err, st)
	}
	proved[clock], waiting[clock] = at(10, 20), at(10, 20)
	check("suspended and sampled", proved)
	s.set("project", waits.project, pgdoc.M{"status": project.StatusEnabled})
	check("enabled again", waiting)
	s.set("project", waits.project, pgdoc.M{"services": []any{}})
	check("detached", proved)
	s.set("project", waits.project, pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc-x"}}})
	check("attached again", waiting)

	// A table that is locked costs its own reading and no other.
	tx, err := s.db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, `LOCK TABLE "meterState" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got := check("meterState locked", map[string]float64{info: 1})
	if took := time.Since(start); took > 4*time.Second || got["db_up"] != 1 {
		t.Errorf("the refresh took %s, db_up %v", took, got["db_up"])
	}
	wantMetrics(t, "meterState locked", got, "billing_jobs_dead", map[string]float64{"billing_jobs_dead": 0})
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	check("unlocked", waiting)

	// Without the scheduler nothing moves the clocks, so this replica does not report them.
	offC, offReg := metricReadings(s.db.Pool, s.job.Readings(false)...)
	offC.Refresh(ctx)
	wantMetrics(t, "scheduler off", metricValues(t, offReg), "provider_", map[string]float64{info: 1})

	if _, err := s.db.Pool.Exec(ctx, `DELETE FROM "project" WHERE id=$1`, waits.project); err != nil {
		t.Fatal(err)
	}
	check("deleted", proved)
	s.set("externalService", "svc-x", pgdoc.M{"config.services": pgdoc.M{"compute": pgdoc.M{"r": false}}})
	check("without compute", nil)
	s.set("externalService", "svc-x", pgdoc.M{"config.services": pgdoc.M{"compute": pgdoc.M{"r": true}}})
	check("with compute", proved)
	s.set("externalService", "svc-x", pgdoc.M{"status": "DISABLED"})
	check("disabled", nil)
}
