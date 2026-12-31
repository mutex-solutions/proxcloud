package s3meter

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Ledger serves one managed gateway/provider. The caller must supply only the
// authenticated operator's export of this gateway's HAProxy container logs.
type Ledger struct {
	db              *pgdoc.DB
	serviceID, host string
}

var ErrNotManaged = errors.New("provider is not a managed RustFS gateway")

// ForProvider verifies the mapping without reading credentials or installing schema.
func ForProvider(ctx context.Context, db *pgdoc.DB, serviceID string) (*Ledger, error) {
	var endpoint string
	err := db.Pool.QueryRow(ctx, `SELECT COALESCE(doc #>> '{config,s3Endpoint}', '') FROM "externalService"
		WHERE id=$1 AND doc->>'type'='CLOUD' AND doc #>> '{config,provider}'='rustfs'
		AND COALESCE(doc #>> '{config,platformInstallationId}', '') <> ''`, serviceID).Scan(&endpoint)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotManaged
	}
	if err != nil {
		return nil, err
	}
	uri, err := url.Parse(endpoint)
	if err != nil || uri.Scheme != "https" || !strings.HasPrefix(uri.Hostname(), "s3.") ||
		(uri.Port() != "" && uri.Port() != "443") || uri.User != nil || uri.RawQuery != "" || uri.Fragment != "" ||
		(uri.Path != "" && uri.Path != "/") {
		return nil, errors.New("provider has an invalid managed S3 gateway endpoint")
	}
	return &Ledger{db: db, serviceID: serviceID, host: strings.ToLower(uri.Hostname())}, nil
}

// Open installs schema only for the operator-initiated meter, not on API reads.
func Open(ctx context.Context, db *pgdoc.DB, serviceID string) (*Ledger, error) {
	l, err := ForProvider(ctx, db, serviceID)
	if err != nil {
		return nil, err
	}
	if err := cloud.NewRepo(db).Ensure(ctx); err != nil {
		return nil, err
	}
	if err := Install(ctx, db); err != nil {
		return nil, err
	}
	return l, nil
}

// Install creates the tables. The records of a provider that is gone still need them.
func Install(ctx context.Context, db *pgdoc.DB) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, "s3-usage-schema"); err != nil {
			return err
		}
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS s3_gateway_usage (
			event_id uuid PRIMARY KEY,
			service_id text NOT NULL, host text NOT NULL, bucket text NOT NULL,
			started_at timestamptz NOT NULL, method text NOT NULL, scope text NOT NULL,
			status integer NOT NULL, bytes_sent bigint NOT NULL CHECK (bytes_sent >= 0),
			resource_id text, project_id text,
			CHECK ((resource_id IS NULL) = (project_id IS NULL))
		)`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `CREATE INDEX IF NOT EXISTS s3_gateway_usage_service_time ON s3_gateway_usage (service_id, started_at)`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS s3_gateway_cursor (
			service_id text NOT NULL, source text NOT NULL, seq bigint NOT NULL DEFAULT 0,
			digest text NOT NULL DEFAULT '', inserted bigint NOT NULL DEFAULT 0, duplicates bigint NOT NULL DEFAULT 0,
			unattributed bigint NOT NULL DEFAULT 0, skipped bigint NOT NULL DEFAULT 0, PRIMARY KEY(service_id,source))`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS s3_verified_period(service_id text NOT NULL,month text NOT NULL,evidence text NOT NULL,snapshot text NOT NULL,projection jsonb NOT NULL,sealed_at timestamptz NOT NULL DEFAULT now(),PRIMARY KEY(service_id,month))`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS s3_period_posting(service_id text NOT NULL,month text NOT NULL,payer text NOT NULL,plan text NOT NULL,bill text NOT NULL,posted_at timestamptz NOT NULL DEFAULT now(),PRIMARY KEY(service_id,month,payer),FOREIGN KEY(service_id,month) REFERENCES s3_verified_period(service_id,month))`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS s3_period_tariff(service_id text NOT NULL,month text NOT NULL,payer text NOT NULL,plan text NOT NULL,rule_digest text NOT NULL,currency text NOT NULL,authorized_at timestamptz NOT NULL DEFAULT now(),PRIMARY KEY(service_id,month,payer))`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `ALTER TABLE s3_period_tariff ADD COLUMN IF NOT EXISTS approved_evidence text, ADD COLUMN IF NOT EXISTS no_charge_reason text`)
		return err
	})
}

// Replay commits each eligible event separately; rerun the same export after
// an interruption. An identical replay may attach a previously unmatched event
// if inventory now has a unique interval at its original start time.
func (l *Ledger) Replay(ctx context.Context, input io.Reader) (ReplayResult, error) {
	return replay(ctx, input, l.host, l.save)
}

func (l *Ledger) save(ctx context.Context, e event) (outcome, error) {
	var out outcome
	err := pgx.BeginFunc(ctx, l.db.Pool, func(tx pgx.Tx) error {
		// Insert first. A contender with the same ID waits here; the next SQL
		// statement then sees and locks the committed record on conflict.
		tag, err := tx.Exec(ctx, `INSERT INTO s3_gateway_usage
			(event_id, service_id, host, bucket, started_at, method, scope, status, bytes_sent)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT (event_id) DO NOTHING`,
			e.ID, l.serviceID, e.Host, e.Bucket, e.Started, e.Method, e.Scope, e.Status, e.BytesSent)
		if err != nil {
			return err
		}
		out.inserted = tag.RowsAffected() == 1
		if !out.inserted {
			var same bool
			err = tx.QueryRow(ctx, `SELECT
				(service_id,host,bucket,started_at,method,scope,status,bytes_sent)=($2,$3,$4,$5,$6,$7,$8,$9),
				resource_id IS NOT NULL FROM s3_gateway_usage WHERE event_id=$1 FOR UPDATE`,
				e.ID, l.serviceID, e.Host, e.Bucket, e.Started, e.Method, e.Scope, e.Status, e.BytesSent).Scan(&same, &out.attributed)
			if err != nil {
				return err
			}
			if !same {
				return errors.New("S3 event ID was reused with different data")
			}
			if out.attributed {
				return nil
			}
		}

		// Both live and archive reads belong to one SQL snapshot. Name alone
		// would let a recreated bucket claim a previous owner's late events.
		// With no unique, time-bounded owner, keep the event unmatched. The
		// log time has second precision: an ownership change within that second
		// leaves the event unattributed, never assigned to a guessed owner.
		var resourceID, projectID string
		err = tx.QueryRow(ctx, `WITH owners AS (
			SELECT id AS resource_id, doc, true AS whole_second FROM "cloudResource"
			WHERE doc->>'serviceId'=$1 AND doc->>'type'=$2 AND doc->>'externalId'=$3
			UNION ALL
			SELECT doc->>'cloudResourceId', doc, pgdoc_ts(doc->>'deletedAt') >= $4::timestamptz + interval '1 second'
			FROM "cloudResourceHistory"
			WHERE doc->>'serviceId'=$1 AND doc->>'type'=$2 AND doc->>'externalId'=$3
			AND pgdoc_ts(doc->>'deletedAt') > $4
		) SELECT min(resource_id), min(doc->>'projectId') FROM owners
		WHERE (doc->>'createdAt' IS NULL OR pgdoc_ts(doc->>'createdAt') < $4 + interval '1 second')
		HAVING count(*) = 1 AND bool_and(whole_second AND doc->>'createdAt' IS NOT NULL AND pgdoc_ts(doc->>'createdAt') <= $4
			AND COALESCE(resource_id, '') <> '' AND COALESCE(doc->>'projectId', '') <> ''
			AND doc #>> '{data,storageBackend}' = 'RUSTFS')`, l.serviceID, cloud.TypeBucket, e.Bucket, e.Started).Scan(&resourceID, &projectID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE s3_gateway_usage SET resource_id=$2, project_id=$3 WHERE event_id=$1`, e.ID, resourceID, projectID)
		out.attributed = err == nil
		return err
	})
	return out, err
}

// Usage reports HAProxy's response-byte counter for successful GETs alongside
// request classes. It is not the HTTP payload size or a TLS wire count. GB is decimal.
type Usage struct {
	RequestsA   int64           `json:"requests_a"`
	RequestsB   int64           `json:"requests_b"`
	EgressBytes int64           `json:"egress_bytes"`
	EgressGB    decimal.Decimal `json:"egress_gb"`
}

// Both operator reports and the portal preview use exactly these units.
const classAExpr = `(method IN ('PUT','POST') OR (method='GET' AND scope='bucket'))`
const responseBytesExpr = `(CASE WHEN method='GET' THEN bytes_sent ELSE 0 END)`

func (u *Usage) setGB() { u.EgressGB = decimal.New(u.EgressBytes, -9) }

type BucketUsage struct {
	ResourceID string `json:"resource_id"`
	Bucket     string `json:"bucket"`
	Usage
}

type ProjectUsage struct {
	ProjectID string        `json:"project_id"`
	Buckets   []BucketUsage `json:"buckets"`
	Usage
}

type Report struct {
	ServiceID string         `json:"service_id"`
	Month     string         `json:"month"`
	Projects  []ProjectUsage `json:"projects"`
	// Report unmatched usage separately: it can never affect a project total.
	Unattributed Usage `json:"unattributed"`
}

// Monthly reports by request-start UTC month, not ingest time. A single SQL
// snapshot gives consistent bucket/project totals while replays are running.
func (l *Ledger) Monthly(ctx context.Context, start time.Time) (Report, error) {
	start = start.UTC()
	if start.Year() < 1970 || start.Year() >= 10000 || !start.Equal(time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC)) {
		return Report{}, errors.New("month start must be midnight on the first day in UTC")
	}
	rows, err := l.db.Pool.Query(ctx, `SELECT COALESCE(project_id,''), COALESCE(resource_id,''),
			CASE WHEN GROUPING(bucket)=0 THEN bucket ELSE '' END,
			count(*) FILTER (WHERE `+classAExpr+`),
			count(*) FILTER (WHERE NOT `+classAExpr+`),
			COALESCE(sum(`+responseBytesExpr+`),0)::bigint,
			GROUPING(resource_id)
		FROM s3_gateway_usage WHERE service_id=$1 AND started_at >= $2 AND started_at < $3
		GROUP BY GROUPING SETS ((project_id), (project_id, resource_id, bucket))
		HAVING GROUPING(resource_id)=1 OR project_id IS NOT NULL
		ORDER BY COALESCE(project_id,''), GROUPING(resource_id) DESC, bucket, resource_id`,
		l.serviceID, start, start.AddDate(0, 1, 0))
	if err != nil {
		return Report{}, err
	}
	defer rows.Close()
	report := Report{ServiceID: l.serviceID, Month: start.Format("2006-01"), Projects: []ProjectUsage{}}
	for rows.Next() {
		var projectID string
		var total int
		var b BucketUsage
		if err := rows.Scan(&projectID, &b.ResourceID, &b.Bucket, &b.RequestsA, &b.RequestsB, &b.EgressBytes, &total); err != nil {
			return Report{}, err
		}
		b.setGB()
		if projectID == "" {
			report.Unattributed = b.Usage
		} else if total == 1 {
			report.Projects = append(report.Projects, ProjectUsage{ProjectID: projectID, Usage: b.Usage})
		} else {
			p := &report.Projects[len(report.Projects)-1]
			p.Buckets = append(p.Buckets, b)
		}
	}
	return report, rows.Err()
}
