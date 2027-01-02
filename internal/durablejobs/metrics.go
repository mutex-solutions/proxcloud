package durablejobs

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/mutex-solutions/proxcloud/internal/observability/pgmetrics"
)

// Readings are the operator metrics of the queue, read from the primary. They name only the states their partial indexes
// hold: succeeded jobs are the bulk of the table and are never read. nativeBilling says that this process charges.
func Readings(primary *pgxpool.Pool, nativeBilling bool) []pgmetrics.Reading {
	jobs := prometheus.NewDesc("proxcloud_durable_jobs", "Durable jobs that wait or run, by kind.", []string{"kind", "state"}, nil)
	due := prometheus.NewDesc("proxcloud_durable_job_oldest_due_seconds", "Seconds the oldest pending or reclaimable job of a kind has been due; 0 when none is.", []string{"kind"}, nil)
	dead := prometheus.NewDesc("proxcloud_billing_jobs_dead", "Charge jobs that gave up and wait for an operator.", nil, nil)
	// Age only where a worker of this process takes the jobs: others can lie due for ever by design.
	worked := []string{ServerCreate, LoadBalancerCreate, ImageCreate} // project.ServerJobRunner, always started
	if nativeBilling {
		worked = append(worked, Billing)
	}
	readings := []pgmetrics.Reading{{Name: "durable_jobs", Timeout: 5 * time.Second, Read: func(ctx context.Context) ([]prometheus.Metric, error) {
		rows, err := primary.Query(ctx, `SELECT kind,'pending',count(*),greatest(0,extract(epoch FROM clock_timestamp()-min(next_at)))::float8 FROM durable_job WHERE state='pending' GROUP BY kind
		 UNION ALL SELECT kind,'running',count(*),greatest(0,extract(epoch FROM clock_timestamp()-min(lease_until) FILTER (WHERE attempts<max_attempts)))::float8
		 FROM durable_job WHERE state='running' GROUP BY kind`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		counts, ages := map[[2]string]float64{}, map[string]float64{}
		for rows.Next() {
			var kind, state string
			var n int64
			var age float64
			if err := rows.Scan(&kind, &state, &n, &age); err != nil {
				return nil, err
			}
			if !known(kind) {
				kind = "other"
			}
			counts[[2]string{kind, state}] += float64(n)
			ages[kind] = max(ages[kind], age)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		var out []prometheus.Metric
		for k, n := range counts {
			out = append(out, prometheus.MustNewConstMetric(jobs, prometheus.GaugeValue, n, k[0], k[1]))
		}
		for _, kind := range worked {
			out = append(out, prometheus.MustNewConstMetric(due, prometheus.GaugeValue, ages[kind], kind))
		}
		return out, nil
	}}}
	if nativeBilling {
		readings = append(readings, pgmetrics.Reading{Name: "billing_jobs_dead", Timeout: 5 * time.Second, Read: func(ctx context.Context) ([]prometheus.Metric, error) {
			var n int64
			// The index durable_job_billing_backlog needs its own predicate here word for word.
			if err := primary.QueryRow(ctx, `SELECT count(*) FROM durable_job WHERE kind='billing.charge/v1' AND state IN ('pending','running','dead') AND state='dead'`).Scan(&n); err != nil {
				return nil, err
			}
			return []prometheus.Metric{prometheus.MustNewConstMetric(dead, prometheus.GaugeValue, float64(n))}, nil
		}})
	}
	return readings
}
