package dbaas

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Extensions belong to the logical database, not the Application. An install
// made through SQL must show up here too, even if its package is now missing.
type Extensions struct {
	Database        string      `json:"database"`
	Databases       []string    `json:"databases"`
	Extensions      []Extension `json:"extensions"`
	QueryStatistics string      `json:"queryStatistics,omitempty"` // available, unavailable, or omitted if not configured
	// Options are the startup options of the cluster that are switched on, each with its state (optionStates).
	Options          map[string]string `json:"options,omitempty"`
	cronDatabase     string
	prewarmQualified bool
}

type Extension struct {
	Name             string   `json:"name"`
	DefaultVersion   string   `json:"defaultVersion"`
	InstalledVersion string   `json:"installedVersion"`
	Description      string   `json:"description"`
	Missing          []string `json:"missing"`
	Unavailable      string   `json:"unavailable,omitempty"`
	RuntimeNote      string   `json:"runtimeNote,omitempty"`
	StatisticsReady  bool     `json:"-"`
}

// These packages can appear through native SQL or in an image catalog without
// being qualified for portal changes. Apply this policy independently of the
// image's control files, the current login and observed install state.
func extensionHold(name string) string {
	switch name {
	case "pgaudit":
		return "Managed by CloudNativePG for the whole cluster. Requires a qualified audit log policy."
	}
	if strings.HasPrefix(name, "postgis_") || strings.HasPrefix(name, "address_standardizer") {
		return "Not qualified on this platform. Only PostGIS core is."
	}
	return ""
}

func (result *Extensions) changeHold(e Extension, enable bool) string {
	if reason := extensionHold(e.Name); reason != "" {
		return reason
	}
	// Keep the mutation guard even if the catalog projection is incomplete.
	if e.Name == "pg_stat_statements" && e.Unavailable == "" {
		return "Managed by CloudNativePG for the whole cluster."
	}
	if enable && e.Name == prewarmName && e.InstalledVersion == "" && e.Unavailable == "" && (!result.prewarmQualified || e.DefaultVersion != prewarmVersion) {
		return prewarmInstallHold
	}
	if enable && e.Unavailable == "" && postgresPackages[e.Name] != "" {
		return result.packageHold(e.Name)
	}
	return e.Unavailable
}

// SupportsQueryStatistics reports whether the chart pin has the opt-in on the
// approved standard-trixie PostgreSQL 18 image family. A restore additionally
// checks that its resolved OS base is trixie, not a legacy physical backup.
func SupportsQueryStatistics(engine, major, chart string) bool {
	return engine == EnginePostgreSQL && major == "18" && exactChart(chart) != "" && chartAtLeast(chart, []int{0, 7, 5})
}

func queryStatistics(values map[string]any) bool {
	return dig(values, "postgresql", "queryStatistics") == true
}

// PostgreSQL does not keep failed installs in its catalog. Share only the
// names refused with 55000, until the writer restarts and preloads can change.
type extensionSession struct {
	result               *Extensions
	store                *pgdoc.Store
	key                  string
	statisticsConfigured bool
	stockPrewarm         func(context.Context) bool
	values               map[string]any                        // of the Application
	optionsApplied       func(context.Context) map[string]bool // optionsApplied, read again at each call
	refused              struct {
		Started time.Time `json:"started"`
		Names   []string  `json:"names"`
	}
}

const extensionSQL = `
SELECT coalesce(a.name, e.extname), coalesce(a.default_version, ''), coalesce(e.extversion, ''),
       left(coalesce(a.comment, ''), 200),
       ARRAY(SELECT r::text FROM unnest(v.requires) r
             WHERE e.oid IS NULL AND NOT EXISTS (SELECT FROM pg_extension WHERE extname = r)),
       CASE WHEN coalesce(a.name, e.extname) = 'pg_stat_statements' THEN
              CASE WHEN NOT $2::boolean
                     THEN 'Not available yet on this cluster. Managed query statistics can be enabled when creating a supported PostgreSQL cluster.'
                   WHEN NOT EXISTS (SELECT FROM pg_catalog.pg_settings WHERE name = 'pg_stat_statements.track')
                     THEN 'Query statistics is configured but not loaded on this writer.'
                   WHEN e.oid IS NULL THEN 'Loaded, but not installed in this database yet. CloudNativePG manages this extension.'
                   ELSE 'Managed by CloudNativePG for the whole cluster.' END
            WHEN coalesce(a.name, e.extname)::text = ANY($1::text[]) THEN 'Not available yet.'
            WHEN v.name IS NULL THEN 'Not available in this PostgreSQL image.'
            WHEN (current_user <> 'postgres' OR current_setting('is_superuser') <> 'on') AND NOT v.trusted
              THEN 'Only trusted extensions are available with this login.'
            WHEN e.oid IS NOT NULL AND NOT pg_has_role(e.extowner, 'USAGE') THEN 'Another role owns this extension.'
            WHEN e.oid IS NULL AND NOT has_database_privilege(current_database(), 'CREATE') THEN 'This login cannot create extensions in this database.'
            ELSE '' END,
       CASE WHEN coalesce(a.name, e.extname) = 'pg_prewarm'
              THEN 'Manual cache warming does not require preload. Installing these SQL objects does not turn on automatic startup warming.'
             ELSE '' END,
       CASE WHEN $2::boolean AND e.extname = 'pg_stat_statements' THEN EXISTS (` + queryStatisticsSchemaSQL + `)
            ELSE false END
FROM pg_available_extensions a FULL JOIN pg_extension e ON e.extname = a.name
LEFT JOIN pg_available_extension_versions v ON v.name = a.name AND v.version = a.default_version
ORDER BY 1 LIMIT 1001`

func (session *extensionSession) read(ctx context.Context, conn *pgx.Conn) error {
	rows, err := conn.Query(ctx, extensionSQL, session.refused.Names, session.statisticsConfigured)
	if err != nil {
		return err
	}
	session.result.Extensions, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Extension])
	if err != nil {
		return err
	}
	if len(session.result.Extensions) > 1000 {
		return errors.New("too many extensions")
	}
	session.result.prewarmQualified = false
	session.result.QueryStatistics = queryStatisticsOffer(session.statisticsConfigured, session.result.Extensions)
	session.result.Options, session.result.cronDatabase = session.options(ctx, conn), cronDatabase(session.values)
	for i, e := range session.result.Extensions {
		if e.Name == prewarmName && e.InstalledVersion == "" && e.DefaultVersion == prewarmVersion && e.Unavailable == "" &&
			session.stockPrewarm != nil && session.stockPrewarm(ctx) && prewarmWriterQualified(ctx, conn) {
			session.result.prewarmQualified = true
		}
		session.result.Extensions[i].Unavailable = session.result.changeHold(e, e.InstalledVersion == "")
	}
	return nil
}

// options asks the instances and the writer, nil when the cluster has none switched on. Without an answer none is ready.
func (session *extensionSession) options(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) map[string]string {
	if len(optionsOf(session.values)) == 0 {
		return nil
	}
	var writer optionWriter
	if err := db.QueryRow(ctx, optionWriterSQL).Scan(&writer.Audit, &writer.PostGIS, &writer.Cron, &writer.CronDatabase, &writer.CronRuns); err != nil {
		writer = optionWriter{}
	}
	return optionStates(session.values, session.optionsApplied(ctx), writer, session.result.QueryStatistics, session.result.Extensions)
}

// Report metadata readiness, not a successful sample: recovery or permissions can still change before the next action.
func queryStatisticsOffer(configured bool, extensions []Extension) string {
	if !configured {
		return ""
	}
	for _, e := range extensions {
		if e.Name == "pg_stat_statements" && e.InstalledVersion != "" && e.StatisticsReady {
			return "available"
		}
	}
	return "unavailable"
}

// Extensions serves the three project actions. Never default the target of a
// write, or interpret a database name as part of a connection string.
func (s *Service) Extensions(ctx context.Context, projectID, dbID, action string, data map[string]any) (Extensions, error) {
	var result Extensions
	database, _ := data["database"].(string)
	name, _ := data["name"].(string)
	change := action != "LIST_EXTENSIONS"
	if change && (action != "ENABLE_EXTENSION" && action != "DISABLE_EXTENSION" || name == "" || database == "") {
		return result, httpx.BadRequest("An extension change needs a database and a name")
	}
	var dependencies []string
	for key, value := range data {
		switch {
		case key == "database" && database != "", key == "name" && change:
		case key == "dependencies" && action == "ENABLE_EXTENSION":
			items, ok := value.([]any)
			if !ok || len(items) > 1000 {
				return result, httpx.BadRequest("dependencies must list extension names")
			}
			for _, item := range items {
				dep, _ := item.(string)
				if dep == "" || slices.Contains(dependencies, dep) {
					return result, httpx.BadRequest("List each dependency by name once")
				}
				dependencies = append(dependencies, dep)
			}
		default:
			return result, httpx.BadRequest("Invalid extension action data")
		}
	}

	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if change {
		_, release, err := s.imageChange(ctx, dbID)
		if err != nil {
			return result, err
		}
		defer release()
	}
	app, err := s.extensionApp(ctx, projectID, dbID)
	if err != nil {
		return result, err
	}
	result.Database = database
	session := extensionSession{result: &result, statisticsConfigured: queryStatisticsConfigured(app), stockPrewarm: func(ctx context.Context) bool {
		if !prewarmProfile(app) {
			return false
		}
		pods, err := s.api.ListPods(ctx, NamespaceFor(projectID), PodSelectorFor(EnginePostgreSQL, dbID))
		return err == nil && prewarmPodsQualified(app, pods)
	}, values: appValues(app), optionsApplied: func(ctx context.Context) map[string]bool {
		cluster, err := s.cnpgCluster(ctx, NamespaceFor(projectID), EnginePostgreSQL, dbID)
		pods, perr := s.api.ListPods(ctx, NamespaceFor(projectID), PodSelectorFor(EnginePostgreSQL, dbID))
		if err != nil || perr != nil {
			return nil
		}
		return optionsApplied(app, cluster, pods)
	}}
	conn, err := s.extensionConnection(ctx, projectID, dbID, &session, change)
	if err == nil {
		defer conn.Close(ctx)
		err = session.read(ctx, conn)
		if err == nil && change {
			if err = session.change(ctx, conn, name, action == "ENABLE_EXTENSION", dependencies); err == nil {
				// The change is committed: an error now would leave it out of the audit log. No list says "read it again".
				if rerr := session.read(ctx, conn); rerr != nil {
					slog.WarnContext(ctx, "dbaas: an extension changed, its list could not be read again", "database", dbID, "error", serverError(rerr))
					result.Extensions = nil
					result.QueryStatistics, result.Options = "", nil
				}
			}
		}
	}
	var refusal *httpx.HTTPError
	if err != nil && !errors.As(err, &refusal) {
		slog.WarnContext(ctx, "dbaas: cannot read PostgreSQL extensions", "database", dbID, "error", serverError(err))
		err = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			"ProxCloud could not reach the database or confirm its extensions. Read the list again before you repeat a change. If this stays, your operator can check Platform addresses under Platform setup, Network.").WithDetails(map[string]string{"reason": "extensions_unreachable"})
	}
	return result, err
}

func (s *Service) extensionApp(ctx context.Context, projectID, dbID string) (map[string]any, error) {
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return nil, err
	}
	_, err = s.extensionReady(ctx, app, projectID, dbID)
	return app, err
}

// extensionReady refuses while the database of the Application is not the project's or not ready. It returns its Cluster.
func (s *Service) extensionReady(ctx context.Context, app map[string]any, projectID, dbID string) (map[string]any, error) {
	if !s.ownsDatabaseApp(app, projectID, dbID) {
		return nil, httpx.NotFound("Database not found")
	}
	if digStr(appValues(app), "engine") != EnginePostgreSQL {
		return nil, httpx.BadRequest("Extensions are only available for PostgreSQL")
	}
	if !changeApplied(app) || digStr(app, "status", "health", "status") != "Healthy" || digStr(app, "status", "sync", "status") == "OutOfSync" {
		return nil, conflict("Wait until the database is ready, then try again")
	}
	cluster, err := s.cnpgCluster(ctx, NamespaceFor(projectID), EnginePostgreSQL, dbID)
	if err != nil {
		return nil, err
	}
	status, _ := cluster["status"].(map[string]any)
	if digStr(status, "phase") != phaseHealthy || intAt(status, "readyInstances") < 1 {
		return nil, conflict("Wait until the database is ready, then try again")
	}

	if updating, err := s.systemImageUpdates(ctx, app); err != nil {
		return nil, err
	} else if updating {
		return nil, conflict("Wait until the system image update has finished, then try again")
	}
	return cluster, nil
}

const extensionDatabasesSQL = `SELECT oid, pg_postmaster_start_time(),
	ARRAY(SELECT datname::text FROM pg_database WHERE NOT datistemplate AND datallowconn AND datconnlimit <> -2
	      AND has_database_privilege(oid, 'CONNECT') ORDER BY datname LIMIT 1001)
	FROM pg_database WHERE datname = current_database() AND datname::text = $1 AND NOT datistemplate`

// A scoped login may only have CONNECT on the selected database. Fall back
// to postgres only for a list without an explicit selection.
func (s *Service) extensionConnection(ctx context.Context, projectID, dbID string, session *extensionSession, write bool) (*pgx.Conn, error) {
	info, roots, err := s.imageAccess(ctx, projectID, dbID)
	if err != nil {
		return nil, err
	}
	if info.Engine != EnginePostgreSQL {
		return nil, conflict("The database changed. Refresh and try again")
	}
	result := session.result
	database := cmp.Or(result.Database, info.DBName, "postgres")
	if len(database) > 63 || strings.ContainsRune(database, 0) {
		return nil, httpx.NotFound("Logical database not found")
	}
	conn, err := imageConnection(ctx, info, roots, dbID+"-rw", database, write)
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		if result.Database == "" && database != "postgres" && (pg.Code == "3D000" || pg.Code == "42501" || pg.Code == "55000") {
			database = "postgres"
			conn, err = imageConnection(ctx, info, roots, dbID+"-rw", database, write)
		} else if pg.Code == "3D000" || pg.Code == "55000" {
			return nil, httpx.NotFound("Logical database not found")
		} else if pg.Code == "42501" {
			return nil, conflict("This login cannot connect to the selected logical database")
		}
	}
	if err != nil {
		return nil, err
	}
	result.Database = database
	var oid uint32
	var started time.Time
	if _, err = conn.Exec(ctx, `SET lock_timeout = '2s'; SET statement_timeout = '8s'`); err == nil {
		err = conn.QueryRow(ctx, extensionDatabasesSQL, database).Scan(&oid, &started, &result.Databases)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		err = httpx.NotFound("Logical database not found")
	case err == nil && len(result.Databases) > 1000:
		err = conflict("There are too many logical databases to list")
	case err == nil && s.actionDB != nil:
		session.store = s.actionDB.C("dbaas_extension_refusals")
		session.key = fmt.Sprintf("%s/%s/%s/%d/%s", s.serviceID, projectID, dbID, oid, info.Username)
		_, err = session.store.Get(ctx, session.key, &session.refused)
		if !started.Equal(session.refused.Started) {
			session.refused.Started, session.refused.Names = started, nil
		}
	}
	if err != nil {
		conn.Close(ctx)
		return nil, err
	}
	return conn, nil
}

// Plan the entire change before opening a write transaction. A held package
// cannot be changed even when requested as a prerequisite of a different one.
func (result *Extensions) changeOrder(name string, enable bool, dependencies []string) ([]string, error) {
	byName := make(map[string]Extension, len(result.Extensions))
	for _, e := range result.Extensions {
		byName[e.Name] = e
	}
	target, ok := byName[name]
	if !ok {
		return nil, httpx.NotFound("Extension not found in this database")
	}
	if reason := result.changeHold(target, enable); reason != "" {
		return nil, conflict(printable(name) + ": " + reason)
	}
	if enable {
		for _, dep := range target.Missing {
			if !slices.Contains(dependencies, dep) {
				return nil, conflict("Enable the required extension " + printable(dep) + " first, or select it as a dependency")
			}
		}
		if len(dependencies) != len(target.Missing) {
			return nil, conflict("The dependencies do not match. Refresh and try again")
		}
	}
	// Use the catalog's order, not the request's. A failed install also
	// rolls back any explicitly approved prerequisites of this request.
	order := []string{name}
	if enable {
		order = append(slices.Clone(target.Missing), name)
	}
	for _, n := range order {
		e, ok := byName[n]
		if !ok || strings.ContainsRune(n, 0) {
			return nil, conflict("Required extension not found in this database")
		}
		if reason := result.changeHold(e, enable); reason != "" {
			return nil, conflict(printable(n) + ": " + reason)
		}
	}
	return order, nil
}

func (session *extensionSession) change(ctx context.Context, conn *pgx.Conn, name string, enable bool, dependencies []string) error {
	order, err := session.result.changeOrder(name, enable, dependencies)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// Check the writer again immediately before DDL; no extension startup
		// settings or operator-managed SQL objects are changed here.
		if enable && slices.Contains(order, prewarmName) && session.result.prewarmQualified &&
			(!session.stockPrewarm(ctx) || !prewarmWriterQualified(ctx, tx)) {
			return conflict(prewarmInstallHold)
		}
		for _, n := range order {
			if enable && postgresPackages[n] != "" {
				session.result.Options = session.options(ctx, tx)
				if reason := session.result.packageHold(n); reason != "" {
					return conflict(printable(n) + ": " + reason)
				}
			}
		}
		// The image check clears the search path. Restore the PostgreSQL
		// default only for DDL, never for reading the catalog.
		if _, err := tx.Exec(ctx, `SET LOCAL search_path = "$user", public`); err != nil {
			return err
		}
		for _, n := range order {
			id := pgx.Identifier{n}.Sanitize()
			stmt := "DROP EXTENSION " + id + " RESTRICT"
			if enable {
				stmt = "CREATE EXTENSION IF NOT EXISTS " + id
				if version := postgresPackages[n]; version != "" {
					stmt += " VERSION '" + version + "'"
				} else if n == prewarmName && session.result.prewarmQualified {
					stmt += " VERSION '" + prewarmVersion + "'"
				} else if n == prewarmName {
					// An already installed native extension was listed outside the
					// approved cell. Do not let CREATE recreate it if it was removed.
					continue
				}
			}
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return session.refusal(ctx, n, err)
			}
		}
		return nil
	})
}

func (session *extensionSession) refusal(ctx context.Context, name string, err error) error {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return err
	}
	switch pg.Code {
	case "55000":
		if session.store != nil {
			session.refused.Names = append(session.refused.Names, name)
			if err := session.store.Upsert(ctx, session.key, session.refused); err != nil {
				return err
			}
		}
		return httpx.NewError(http.StatusConflict, http.StatusConflict, printable(name)+": Not available yet.").
			WithDetails(map[string]string{"reason": "extension_unavailable", "name": name})
	case "55P03", "57014":
		return conflict("PostgreSQL timed out. Wait for other work to finish, then try again")
	case "2BP01":
		lines := strings.SplitN(pg.Detail, "\n", maxNamed+1)
		if len(lines) > maxNamed {
			lines[maxNamed] = "and more"
		}
		for i, line := range lines {
			lines[i] = printable(line)
		}
		return conflict(printable(pg.Message) + ": " + strings.Join(lines, "; "))
	}
	return conflict("PostgreSQL: " + printable(pg.Message))
}
