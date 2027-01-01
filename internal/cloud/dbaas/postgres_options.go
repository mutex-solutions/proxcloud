package dbaas

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// postgres_options.go: the startup options of a PostgreSQL 18 database that runs. They change in one guarded step, and
// what is said of them comes from the instances and the writer, not from the values alone.

const (
	statisticsOption = "queryStatistics"
	auditOption      = "pgaudit"
	postgisOption    = "postgis"
	cronOption       = "pg_cron"

	pgauditVersion = "18.1" // the stock package of the PostgreSQL 18 image
)

// optionLabels has every option and its name for people.
var optionLabels = map[string]string{statisticsOption: "query statistics", auditOption: "pgAudit", postgisOption: "PostGIS", cronOption: "pg_cron"}

// PostgresOptions is one change. An option that it does not name stays as it is.
type PostgresOptions struct {
	Options      map[string]*bool `json:"options"`
	CronDatabase string           `json:"cronDatabase"`
	CronPaused   *bool            `json:"cronPaused"`
	JobsReviewed bool             `json:"jobsReviewed"` // the jobs of a paused scheduler may run
	Confirm      bool             `json:"confirm"`      // the instances may restart
}

// ParsePostgresOptions reads the data of SET_POSTGRESQL_OPTIONS.
func ParsePostgresOptions(data map[string]any) (want PostgresOptions, err error) {
	raw, err := json.Marshal(data)
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		err = dec.Decode(&want)
	}
	if err != nil || len(want.Options) == 0 && want.CronDatabase == "" && want.CronPaused == nil {
		return want, httpx.BadRequest("SET_POSTGRESQL_OPTIONS takes options (queryStatistics, pgaudit, postgis, pg_cron: true or false), cronDatabase, cronPaused, jobsReviewed and confirm, and needs at least one of the first three")
	}
	for name, on := range want.Options {
		if optionLabels[name] == "" || on == nil {
			return want, httpx.BadRequest("options must be queryStatistics, pgaudit, postgis or pg_cron, each true or false")
		}
	}
	if want.CronDatabase != "" && !ValidIdent(want.CronDatabase) {
		return want, httpx.BadRequest("cronDatabase must be the name of one logical database")
	}
	return want, nil
}

// optionsOf is postgresRuntime with the packages beside the other options.
func optionsOf(values map[string]any) map[string]any {
	options := postgresRuntime(values)
	packages, _ := options["extensions"].(map[string]any)
	delete(options, "extensions")
	maps.Copy(options, packages)
	return options
}

// cronDatabase and cronPaused are what the chart makes of the values of pg_cron (cnpgParameters in _helpers.tpl).
func cronDatabase(values map[string]any) string {
	if name := digStr(values, "postgresql", "extensions", cronOption, "database"); name != "" {
		return name
	}
	return "app"
}

func cronPaused(values map[string]any) bool {
	if paused, set := dig(values, "postgresql", "extensions", cronOption, "paused").(bool); set {
		return paused
	}
	return digStr(values, "restore", "sourceId") != ""
}

// setPostgresOptions writes the change into the values. An option that is on already keeps the image it has.
func (c Config) setPostgresOptions(values map[string]any, want PostgresOptions) error {
	pg, _ := values["postgresql"].(map[string]any)
	if pg == nil {
		pg = map[string]any{}
		values["postgresql"] = pg
	}
	packages, _ := pg["extensions"].(map[string]any)
	if packages == nil {
		packages = map[string]any{}
	}
	for name, on := range want.Options {
		offer, offered := c.PostgresRuntime[name]
		block := packages
		if name == statisticsOption || name == auditOption {
			block = pg
		}
		switch {
		case !*on:
			delete(block, name)
		case block[name] != nil && block[name] != false:
		case name == statisticsOption:
			pg[name] = true
		case !offered:
			return conflict("This location does not offer " + optionLabels[name])
		case name == auditOption:
			pg[name] = true
		default:
			packages[name] = map[string]any{"sqlVersion": offer.SQLVersion, "image": offer.Image}
		}
	}
	delete(pg, "extensions")
	if len(packages) > 0 {
		pg["extensions"] = packages
	}
	cron, _ := packages[cronOption].(map[string]any)
	if cron == nil {
		if want.CronDatabase != "" || want.CronPaused != nil {
			return conflict("pg_cron is not switched on for this database")
		}
		return nil
	}
	if want.CronDatabase != "" && want.CronDatabase != cronDatabase(values) {
		cron["database"] = want.CronDatabase
	}
	if want.CronPaused != nil && *want.CronPaused != cronPaused(values) {
		if !*want.CronPaused && !want.JobsReviewed {
			return httpx.BadRequest("Look at cron.job in the logical database of pg_cron first: a restored database has the jobs of its source, which may still run them. Then send jobsReviewed:true with cronPaused:false")
		}
		cron["paused"] = *want.CronPaused
	}
	return nil
}

var errOptionsUnchanged = errors.New("PostgreSQL options unchanged")

// SetPostgresOptions changes the startup options of a database that runs, all of them in one rollout. It runs no SQL that
// changes anything: CloudNativePG creates and drops the extensions of the statistics and of pgAudit, and the customer
// those of a package. Pausing pg_cron and going on is a reload, not a rollout, so it waits only for an earlier change.
func (s *Service) SetPostgresOptions(ctx context.Context, projectID, dbID string, want PostgresOptions) (changed, restarts bool, err error) {
	_, release, err := s.imageChange(ctx, dbID)
	if err != nil {
		return false, false, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	err = s.patchDatabaseApp(ctx, dbID, true, func(app map[string]any) error {
		if !s.ownsDatabaseApp(app, projectID, dbID) {
			return httpx.NotFound("Database not found")
		}
		was, _ := plainJSON(app).(map[string]any)
		before, values := appValues(was), appValues(app)
		if digStr(values, "engine") != EnginePostgreSQL {
			return httpx.BadRequest("These options are only available for PostgreSQL")
		}
		if err := s.cfg.setPostgresOptions(values, want); err != nil {
			return err
		}
		had, next := optionsOf(before), optionsOf(values)
		restarts = !reflect.DeepEqual(had, next)
		if !restarts {
			if cronPaused(before) == cronPaused(values) {
				return errOptionsUnchanged
			}
			if !changeApplied(was) {
				return conflict(notAppliedYet)
			}
			return nil
		}
		if !want.Confirm {
			return httpx.BadRequest("This restarts all instances of the database, one after the other, and closes open connections. Send confirm:true to go on")
		}
		if !postgresRuntimeFits(postgresRuntime(values), digStr(values, "engineVersion"), digStr(values, "postgresql", "osBase"), chartOf(app)) {
			return conflict("These options need PostgreSQL 18 on the standard-trixie image and database chart 0.8.0 or later (0.7.5 for query statistics alone). Ask your platform operator to move the database to it")
		}
		packages := next[postgisOption] != nil || next[cronOption] != nil
		if arch := digStr(values, "scheduling", "nodeSelector", nodeArchLabel); packages && arch != "" && arch != "amd64" {
			return conflict("PostGIS and pg_cron need amd64 database nodes")
		}
		var gone []string
		moved := next[cronOption] != nil && cronDatabase(before) != cronDatabase(values) // without pg_cron the name falls back to "app"
		for name := range had {
			if next[name] == nil || name == cronOption && moved {
				gone = append(gone, name)
			}
		}
		slices.Sort(gone)
		scheduler := ""
		if next[cronOption] != nil && (had[cronOption] == nil || moved) {
			scheduler = cronDatabase(values)
		}
		if len(gone) > 0 && len(next)+len(gone) == len(had) && !moved { // options only go
			if taken, err := s.optionsCanGoBack(ctx, was, projectID, dbID, gone); taken || err != nil {
				return err
			}
		}
		return s.optionsCanChange(ctx, was, projectID, dbID, gone, scheduler)
	})
	if errors.Is(err, errOptionsUnchanged) {
		return false, false, nil
	}
	return err == nil, err == nil && restarts, err
}

// optionsCanGoBack lets options go that did not come up. Their failed rollout itself keeps the database from being whole, so
// the checks of optionsCanChange would never pass. It answers false when those checks are the right ones. The writer is
// asked for uses as always. While no instance has started PostgreSQL nobody can be asked, and only options go that no
// sync which succeeded has had. A restored database has no such sync at first, and its contents can need a package.
func (s *Service) optionsCanGoBack(ctx context.Context, app map[string]any, projectID, dbID string, gone []string) (bool, error) {
	ns, applied := NamespaceFor(projectID), lastApplied(app)
	before, _ := dig(applied, "helm", "valuesObject").(map[string]any)
	had := optionsOf(before)
	never := applied != nil && !slices.ContainsFunc(gone, func(name string) bool { return had[name] != nil })
	cluster, err := s.cnpgCluster(ctx, ns, EnginePostgreSQL, dbID)
	if err != nil {
		return false, err
	}
	pods, err := s.api.ListPods(ctx, ns, PodSelectorFor(EnginePostgreSQL, dbID))
	if err != nil || changeApplied(app) && instancesReady(app, cluster, pods) || !never && !syncFailed(app) && !instanceCannotStart(pods, dbID) {
		return false, err
	}
	if imageWaits(app, true) {
		return false, conflict(notAppliedYet)
	}
	if !slices.ContainsFunc(pods, func(pod map[string]any) bool {
		status := containerNamed(dig(pod, "status", "containerStatuses"), "postgres")
		return isInstance(pod, dbID) && status != nil && !postgresCannotStart(pod)
	}) {
		return never, nil
	}
	_, err = s.optionsUnused(ctx, projectID, dbID, gone)
	return err == nil, err
}

func isInstance(pod map[string]any, cluster string) bool {
	return digStr(pod, "metadata", "labels", "cnpg.io/cluster") == cluster && digStr(pod, "metadata", "labels", "cnpg.io/podRole") == "instance"
}

// optionsCanChange refuses the rollout while the database is not whole or has no backup to go back to, while something
// still uses an option that goes, and when the logical database of pg_cron is not there.
func (s *Service) optionsCanChange(ctx context.Context, app map[string]any, projectID, dbID string, gone []string, scheduler string) error {
	cluster, err := s.extensionReady(ctx, app, projectID, dbID)
	if err != nil {
		return err
	}
	ns, values := NamespaceFor(projectID), appValues(app)
	pods, err := s.api.ListPods(ctx, ns, PodSelectorFor(EnginePostgreSQL, dbID))
	if err != nil {
		return err
	}
	if !instancesReady(app, cluster, pods) {
		return conflict("All instances of this database must be ready on the same PostgreSQL image before its options change. Wait until they are, then try again")
	}
	if dig(values, "backup", "enabled") != true {
		if !s.cfg.BacksUp(EnginePostgreSQL) {
			return conflict("This location has no backup store, and the options change only on a database with a completed backup. Ask your platform operator")
		}
		return conflict("Turn backups on and wait until one is completed before you change the options of this database")
	}
	if err := s.noBackupRuns(ctx, projectID, dbID); err != nil {
		return err
	}
	plural, group, version := BackupCRFor(EnginePostgreSQL)
	backups, err := s.api.ListCRs(ctx, group, version, plural, ns, "")
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(backups, func(b map[string]any) bool {
		status, _ := b["status"].(map[string]any)
		major := intAt(status, "majorVersion") // 0 when the operator does not say
		return digStr(b, "spec", "cluster", "name") == dbID && backupPhase(b) == "completed" && dig(b, "metadata", "deletionTimestamp") == nil &&
			(major == 0 || strconv.Itoa(major) == digStr(values, "engineVersion"))
	}) {
		return conflict("This database has no completed backup of its PostgreSQL version. Take one and wait until it is completed, then try again")
	}
	if len(gone) == 0 && scheduler == "" {
		return nil
	}
	databases, err := s.optionsUnused(ctx, projectID, dbID, gone)
	if err != nil {
		return err
	}
	if scheduler != "" && !slices.Contains(databases, scheduler) {
		return conflict(fmt.Sprintf("pg_cron needs an existing logical database, and there is no %q that takes connections. Create it or choose another with cronDatabase", scheduler))
	}
	return nil
}

// optionsUnused refuses while a logical database uses one of the options, or cannot be read. It returns the databases that
// a customer can use.
func (s *Service) optionsUnused(ctx context.Context, projectID, dbID string, gone []string) ([]string, error) {
	conn, roots, err := s.imageAccess(ctx, projectID, dbID)
	var databases, uses []string
	message := unreadableDatabase
	if err == nil {
		databases, uses, err = s.optionUse(ctx, conn, roots, dbID+"-rw", gone)
		message = lookFailure(err)
	}
	if err != nil {
		slog.WarnContext(ctx, "dbaas: the PostgreSQL options were not changed, the look into the logical databases failed", "database", dbID, "error", serverError(err))
		return nil, conflict(message)
	}
	if len(uses) > 0 {
		list := strings.Join(uses[:min(len(uses), maxNamed)], "; ")
		if len(uses) > maxNamed {
			list += "; and more"
		}
		return nil, conflict("Nothing was changed. These still use an option that would go: " + list +
			". Remove the extension of a package in every logical database first, template1 included, and drop what depends on query statistics or pgAudit")
	}
	return databases, nil
}

func instancesReady(app, cluster map[string]any, pods []map[string]any) bool {
	status, _ := cluster["status"].(map[string]any)
	return intAt(status, "readyInstances") == intAt(appValues(app), "instances") &&
		postgresPodsReady(app, pods, func(map[string]any) bool { return true })
}

// optionUseCheck looks into every logical database of a server. It names those a customer can use, and what still uses the
// options in gone.
type optionUseCheck func(ctx context.Context, conn ConnInfo, roots *x509.CertPool, serverName string, gone []string) (databases, uses []string, err error)

const optionDatabasesSQL = `SELECT datname::text AS name, datallowconn AND datconnlimit <> -2 AS open, datistemplate AS template
FROM pg_database WHERE NOT (datname = 'template0' AND NOT datallowconn) ORDER BY 1 LIMIT 1001`

// optionUseSQL finds the extensions and functions of a package, without which their queries fail. CloudNativePG drops the
// extensions of the other two itself with RESTRICT, and an instance does not get further while something else depends on
// them. The view of an extension depends on its function through its own rule, which is no member of the extension.
const optionUseSQL = `SELECT o FROM unnest($1::text[]) o WHERE CASE o
WHEN 'postgis' THEN EXISTS (SELECT FROM pg_extension WHERE extname ~ '^(postgis|address_standardizer)')
  OR EXISTS (SELECT FROM pg_proc WHERE probin ~ '(postgis|address_standardizer)')
WHEN 'pg_cron' THEN EXISTS (SELECT FROM pg_extension WHERE extname = 'pg_cron') OR EXISTS (SELECT FROM pg_proc WHERE probin ~ 'pg_cron')
ELSE EXISTS (SELECT FROM pg_extension e
  JOIN pg_depend m ON m.refclassid = 'pg_extension'::regclass AND m.refobjid = e.oid AND m.deptype = 'e'
  JOIN pg_depend d ON d.refclassid = m.classid AND d.refobjid = m.objid AND d.deptype = 'n'
  LEFT JOIN pg_rewrite r ON d.classid = 'pg_rewrite'::regclass AND r.oid = d.objid
  WHERE e.extname = CASE o WHEN 'queryStatistics' THEN 'pg_stat_statements' ELSE o END
    AND NOT EXISTS (SELECT FROM pg_depend own WHERE own.refclassid = m.refclassid AND own.refobjid = e.oid AND own.deptype = 'e'
      AND own.classid = CASE WHEN r.oid IS NULL THEN d.classid ELSE 'pg_class'::regclass END AND own.objid = coalesce(r.ev_class, d.objid)))
END`

func pgOptionUse(ctx context.Context, info ConnInfo, roots *x509.CertPool, serverName string, gone []string) (databases, uses []string, err error) {
	query := func(database, sql string, args ...any) (pgx.Rows, func(), error) {
		conn, err := imageConnection(ctx, info, roots, serverName, database, false)
		if err != nil {
			return nil, nil, err
		}
		rows, err := conn.Query(ctx, sql, args...)
		return rows, func() { conn.Close(ctx) }, err
	}
	rows, done, err := query("postgres", optionDatabasesSQL)
	if done != nil {
		defer done()
	}
	if err != nil {
		return nil, nil, err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Name           string
		Open, Template bool
	}])
	if err == nil && len(all) > 1000 {
		err = errors.New("too many logical databases")
	}
	if err != nil {
		return nil, nil, err
	}
	for _, db := range all {
		if db.Open && !db.Template {
			databases = append(databases, db.Name)
		}
		if len(gone) == 0 || len(uses) > maxNamed {
			continue
		}
		if !db.Open {
			uses = append(uses, "the logical database "+printable(db.Name)+" (it takes no connections, so it cannot be checked)")
			continue
		}
		rows, done, err := query(db.Name, optionUseSQL, gone)
		var used []string
		if err == nil {
			used, err = pgx.CollectRows(rows, pgx.RowTo[string])
		}
		if done != nil {
			done()
		}
		if err != nil {
			return nil, nil, err
		}
		for _, name := range used {
			uses = append(uses, optionLabels[name]+" in "+printable(db.Name))
		}
	}
	return databases, uses, nil
}

// optionsApplied are the options that every instance has: ArgoCD brought the change, CloudNativePG has nothing left to
// roll, all instances are ready, and each has the image of the package mounted in PostgreSQL's container.
func optionsApplied(app, cluster map[string]any, pods []map[string]any) map[string]bool {
	values, applied := appValues(app), map[string]bool{}
	if !changeApplied(app) || digStr(cluster, "status", "phase") != phaseHealthy || !instancesReady(app, cluster, pods) {
		return applied
	}
	parameter := func(name string) string { return digStr(cluster, "spec", "postgresql", "parameters", name) }
	for name, option := range optionsOf(values) {
		switch name {
		case statisticsOption:
			applied[name] = parameter("pg_stat_statements.max") != ""
		case auditOption:
			applied[name] = parameter("pgaudit.log") != ""
		default:
			pkg, _ := option.(map[string]any)
			image := digStr(pkg, "image")
			applied[name] = postgresPodsReady(app, pods, func(pod map[string]any) bool { return mountsPackage(pod, name, image) })
		}
	}
	if applied[cronOption] {
		launch := map[bool]string{true: "off", false: "on"}[cronPaused(values)]
		applied[cronOption] = parameter("cron.database_name") == cronDatabase(values) && parameter("cron.launch_active_jobs") == launch
	}
	return applied
}

func mountsPackage(pod map[string]any, name, image string) bool {
	mounts, _ := containerNamed(dig(pod, "spec", "containers"), "postgres")["volumeMounts"].([]any)
	return slices.ContainsFunc(mounts, func(m any) bool {
		mount, _ := m.(map[string]any)
		return digStr(mount, "mountPath") == "/extensions/"+name && image != "" &&
			digStr(containerNamed(dig(pod, "spec", "volumes"), digStr(mount, "name")), "image", "reference") == image
	})
}

// optionRow is what the resource says of each option: APPLYING until every instance has it, FAILED when ArgoCD could not
// bring it or an instance cannot start, PAUSED for a scheduler that starts no job, else APPLIED. Only the list of
// extensions asks the writer whether a library is loaded.
func optionRow(app, cluster map[string]any, pods []map[string]any) map[string]any {
	values, applied, row := appValues(app), optionsApplied(app, cluster, pods), map[string]any{}
	for name, option := range optionsOf(values) {
		status := "APPLYING"
		switch {
		case applied[name] && name == cronOption && cronPaused(values):
			status = "PAUSED"
		case applied[name]:
			status = "APPLIED"
		case syncFailed(app) || instanceCannotStart(pods, digStr(app, "metadata", "name")):
			status = "FAILED"
		}
		entry := map[string]any{"status": status}
		if pkg, ok := option.(map[string]any); ok {
			entry["sql_version"] = pkg["sqlVersion"]
		}
		if name == cronOption {
			entry["database"], entry["paused"] = cronDatabase(values), cronPaused(values)
		}
		row[name] = entry
	}
	return row
}

func instanceCannotStart(pods []map[string]any, cluster string) bool {
	return slices.ContainsFunc(pods, func(pod map[string]any) bool {
		return digStr(pod, "metadata", "labels", "cnpg.io/cluster") == cluster && postgresCannotStart(pod)
	})
}

// The bootstrap controller mounts package images before postgres starts. A failed pull there leaves postgres
// waiting with PodInitializing. Other init containers, such as the backup sidecar, do not load the packages.
func postgresCannotStart(pod map[string]any) bool {
	return cannotStart(containerNamed(dig(pod, "status", "containerStatuses"), "postgres")) ||
		cannotStart(containerNamed(dig(pod, "status", "initContainerStatuses"), "bootstrap-controller"))
}

// cannotStart reports a container whose machine cannot get an image, its own or one of a package, or cannot mount it, and
// one that stops each time it starts.
func cannotStart(status map[string]any) bool {
	return slices.Contains([]string{"ErrImagePull", "ImagePullBackOff", "ImageVolumeMountFailed",
		"CreateContainerError", "CreateContainerConfigError", "CrashLoopBackOff"}, digStr(status, "state", "waiting", "reason"))
}

// ReplaceStuckInstances deletes the pod of an instance that cannot start and mounts a package which the Cluster no longer
// asks for. CloudNativePG 1.30.2 rolls no pod while another is not active, and replaces only one that finds no machine: a
// package that a machine cannot get would hold its own removal. The volumes stay, and the operator makes the pod anew.
func (s *Service) ReplaceStuckInstances(ctx context.Context, projectID string) error {
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace,
		LabelProject+"="+projectID+","+LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return err
	}
	apps = slices.DeleteFunc(slices.Clone(apps), func(app map[string]any) bool {
		return digStr(appValues(app), "engine") != EnginePostgreSQL || !s.ownsDatabaseApp(app, projectID, digStr(app, "metadata", "name"))
	})
	if len(apps) == 0 {
		return nil
	}
	ns := NamespaceFor(projectID)
	pods, err := s.api.ListPods(ctx, ns, "")
	if err != nil {
		return err
	}
	pods = slices.DeleteFunc(slices.Clone(pods), func(pod map[string]any) bool {
		return dig(pod, "metadata", "deletionTimestamp") != nil || !postgresCannotStart(pod)
	})
	if len(pods) == 0 {
		return nil
	}
	clusters := s.crsByName(ctx, "postgresql.cnpg.io", "v1", "clusters", ns)
	var errs []error
	for _, app := range apps {
		id := digStr(app, "metadata", "name")
		for _, pod := range pods {
			if name := digStr(pod, "metadata", "name"); clusters[id] != nil && isInstance(pod, id) && mountsGonePackage(pod, clusters[id]) {
				slog.InfoContext(ctx, "dbaas: an instance that cannot start is made anew without the package that was taken out", "database", id, "instance", name)
				errs = append(errs, s.api.DeleteCoreUID(ctx, "pods", ns, name, digStr(pod, "metadata", "uid")))
			}
		}
	}
	return errors.Join(errs...)
}

func mountsGonePackage(pod, cluster map[string]any) bool {
	mounts, _ := containerNamed(dig(pod, "spec", "containers"), "postgres")["volumeMounts"].([]any)
	return slices.ContainsFunc(mounts, func(m any) bool {
		mount, _ := m.(map[string]any)
		name, isPackage := strings.CutPrefix(digStr(mount, "mountPath"), "/extensions/")
		return isPackage && !mountsPackage(pod, name, digStr(containerNamed(dig(cluster, "spec", "postgresql", "extensions"), name), "image", "reference"))
	})
}

// optionWriter is what the writer has loaded. The settings of pg_cron and the paths are for superusers: another login does
// not see them. It cannot create pg_cron, and for PostGIS the package on every instance has to do.
type optionWriter struct {
	Audit, PostGIS, Cron bool
	CronDatabase         string
	CronRuns             bool
}

// A setting that nobody writes in the configuration is there only when its library is loaded.
const optionWriterSQL = `SELECT
  NOT pg_is_in_recovery() AND EXISTS (SELECT FROM pg_settings WHERE name = 'pgaudit.log_catalog'),
  NOT pg_is_in_recovery() AND NOT EXISTS (SELECT FROM pg_settings WHERE name = 'dynamic_library_path' AND '/extensions/postgis/lib' <> ALL (string_to_array(setting, ':'))
    OR name = 'extension_control_path' AND '/extensions/postgis/share' <> ALL (string_to_array(setting, ':'))),
  NOT pg_is_in_recovery() AND EXISTS (SELECT FROM pg_settings WHERE name = 'cron.log_run'),
  coalesce((SELECT setting FROM pg_settings WHERE name = 'cron.database_name'), ''),
  coalesce((SELECT setting = 'on' FROM pg_settings WHERE name = 'cron.launch_active_jobs'), false)`

// optionStates says of each option whether the selected logical database can use it: "applying" until every instance has
// it, "available", "paused" for a scheduler that starts no job, and "unavailable" when the writer does not have what the
// values ask for.
func optionStates(values map[string]any, applied map[string]bool, writer optionWriter, statistics string, extensions []Extension) map[string]string {
	states := map[string]string{}
	for name := range optionsOf(values) {
		var e Extension
		if i := slices.IndexFunc(extensions, func(e Extension) bool { return e.Name == name }); i >= 0 {
			e = extensions[i]
		}
		version, packaged := postgresPackages[name]
		state := "unavailable"
		switch {
		case !applied[name]:
			state = "applying"
		case packaged && (e.DefaultVersion != version || e.InstalledVersion != "" && e.InstalledVersion != version):
		case name == statisticsOption && statistics == "available",
			name == auditOption && writer.Audit && e.InstalledVersion == pgauditVersion,
			name == postgisOption && writer.PostGIS:
			state = "available"
		case name == cronOption && writer.Cron && writer.CronDatabase == cronDatabase(values):
			state = "available"
			if writer.CronRuns == cronPaused(values) {
				state = "applying" // the reload is on its way
			} else if !writer.CronRuns {
				state = "paused"
			}
		}
		states[name] = state
	}
	return states
}

// packageHold is why the extension of a package cannot be created in the selected logical database now.
func (result *Extensions) packageHold(name string) string {
	label := optionLabels[name]
	switch result.Options[name] {
	case "available":
		if name == cronOption && result.Database != result.cronDatabase {
			return "pg_cron works only in the logical database " + result.cronDatabase + " of this cluster."
		}
		return ""
	case "paused":
		return "The jobs of pg_cron are paused. Review them and resume pg_cron first."
	case "applying":
		return label + " is not on every instance yet. Wait until the change is applied."
	case "unavailable":
		return "The writer does not have " + label + " as configured. Ask your platform operator."
	}
	return label + " is not switched on for this cluster."
}
