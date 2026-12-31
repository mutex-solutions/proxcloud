package dbaas

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const queryStatisticsLimit = 10

type QueryStatistics struct {
	Database   string               `json:"database"`
	SampledAt  time.Time            `json:"sampledAt"`
	Statements []StatementStatistic `json:"statements"`
}

// QueryID and Calls travel as decimal strings: PostgreSQL's bigint need not fit JavaScript's Number.
type StatementStatistic struct {
	QueryID     string  `json:"queryId"`
	Calls       string  `json:"calls"`
	TotalExecMS float64 `json:"totalExecMs"`
	MeanExecMS  float64 `json:"meanExecMs"`
}

// Use the actual extension member and native PG18 function. Don't resolve a name using the login's search path,
// and don't call the view: it invokes pg_stat_statements(true), which would collect query text unnecessarily.
const queryStatisticsSchemaSQL = `
SELECT n.nspname::text
FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_depend d ON d.refobjid = e.oid AND d.deptype = 'e'
JOIN pg_catalog.pg_proc p ON p.oid = d.objid AND p.pronamespace = e.extnamespace
JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
JOIN pg_catalog.pg_language l ON l.oid = p.prolang
WHERE d.classid = 'pg_catalog.pg_proc'::pg_catalog.regclass
  AND d.refclassid = 'pg_catalog.pg_extension'::pg_catalog.regclass
  AND e.extname = 'pg_stat_statements' AND p.proname = 'pg_stat_statements'
  AND p.pronargs = 1 AND p.proargtypes[0] = 'pg_catalog.bool'::pg_catalog.regtype
  AND l.lanname = 'c' AND p.probin = '$libdir/pg_stat_statements' AND p.prosrc = 'pg_stat_statements_1_12'
  AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
  AND pg_catalog.has_function_privilege(p.oid, 'EXECUTE')
  AND EXISTS (SELECT FROM pg_catalog.pg_settings WHERE name = 'pg_stat_statements.track')
  AND NOT pg_catalog.pg_is_in_recovery()`

func queryStatisticsConfigured(app map[string]any) bool {
	values := appValues(app)
	return queryStatistics(values) && digStr(values, "postgresql", "osBase") == PostgresOSBase &&
		SupportsQueryStatistics(digStr(values, "engine"), digStr(values, "engineVersion"), chartOf(app))
}

func queryStatisticsSQL(schema string) string {
	return `SELECT s.queryid::text, pg_catalog.sum(s.calls)::text,
       pg_catalog.sum(s.total_exec_time), pg_catalog.sum(s.total_exec_time) / pg_catalog.sum(s.calls)::float8
FROM ` + pgx.Identifier{schema, "pg_stat_statements"}.Sanitize() + `(false) s
JOIN pg_catalog.pg_database db ON db.oid = s.dbid AND db.datname = pg_catalog.current_database()
WHERE s.queryid IS NOT NULL AND s.calls > 0
GROUP BY s.queryid
ORDER BY pg_catalog.sum(s.total_exec_time) DESC, s.queryid LIMIT $1`
}

// ReadQueryStatistics is an on-demand, read-only writer sample. Nothing is collected in the background,
// kept in the portal or copied from another database's counters. The same login as Extensions is used.
func (s *Service) ReadQueryStatistics(ctx context.Context, projectID, dbID string, data map[string]any) (QueryStatistics, error) {
	database, ok := data["database"].(string)
	if !ok || len(data) != 1 || database == "" || len(database) > 63 || !utf8.ValidString(database) || strings.ContainsRune(database, 0) {
		return QueryStatistics{}, httpx.BadRequest("Query statistics requires only the selected logical database name")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	app, err := s.extensionApp(ctx, projectID, dbID)
	if err != nil {
		return QueryStatistics{}, err
	}
	if !queryStatisticsConfigured(app) {
		return QueryStatistics{}, conflict("Query statistics was not enabled for this cluster")
	}
	info, roots, err := s.imageAccess(ctx, projectID, dbID)
	if err != nil {
		return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, err)
	}
	if info.Engine != EnginePostgreSQL {
		return QueryStatistics{}, conflict("The database changed. Refresh and try again")
	}
	conn, err := imageConnection(ctx, info, roots, dbID+"-rw", database, false)
	if err != nil {
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "3D000" {
			return QueryStatistics{}, httpx.NotFound("Logical database not found")
		}
		return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `SET statement_timeout = '4s'; SET lock_timeout = '1s'`); err != nil {
		return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, err)
	}
	var schema string
	if err := conn.QueryRow(ctx, queryStatisticsSchemaSQL+`
  AND EXISTS (SELECT FROM pg_catalog.pg_database WHERE datname::text = $1 AND datname = pg_catalog.current_database() AND NOT datistemplate)`, database).Scan(&schema); err != nil {
		return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, err)
	}
	rows, err := conn.Query(ctx, queryStatisticsSQL(schema), queryStatisticsLimit)
	if err != nil {
		return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, err)
	}
	stats := make([]StatementStatistic, 0, queryStatisticsLimit)
	defer rows.Close()
	for rows.Next() {
		if len(stats) == queryStatisticsLimit {
			return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, errors.New("query statistics sample exceeded its bound"))
		}
		row, err := pgx.RowToStructByPos[StatementStatistic](rows)
		if err != nil {
			return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, err)
		}
		if math.IsNaN(row.TotalExecMS) || math.IsInf(row.TotalExecMS, 0) || math.IsNaN(row.MeanExecMS) || math.IsInf(row.MeanExecMS, 0) {
			return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, errors.New("query statistics returned a non-finite timing"))
		}
		stats = append(stats, row)
	}
	if err := rows.Err(); err != nil {
		return QueryStatistics{}, queryStatisticsFailure(ctx, dbID, err)
	}
	return QueryStatistics{Database: database, SampledAt: time.Now().UTC(), Statements: stats}, nil
}

func queryStatisticsFailure(ctx context.Context, dbID string, err error) error {
	var pg *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) {
		return conflict("Query statistics is not ready or accessible for this logical database")
	}
	code := ""
	if errors.As(err, &pg) {
		if pg.Code == "55000" || pg.Code == "42883" || pg.Code == "42501" {
			return conflict("Query statistics is not ready or accessible for this logical database")
		}
		code = pg.Code
	}
	slog.WarnContext(ctx, "dbaas: PostgreSQL query statistics unavailable", "database", dbID, "sqlstate", code)
	return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Could not read query statistics from the writer. Try again or ask your operator to check Platform addresses.")
}
