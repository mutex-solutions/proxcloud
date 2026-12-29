package dbaas

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// systemimage.go: UPDATE_SYSTEM_IMAGE moves a PostgreSQL database from the Debian 11 images to PostgresOSBase, same
// major, same data directory. ProxCloud looks into every logical database first and writes one change to the
// Application; ArgoCD and CloudNativePG do the rest, so nothing here has to survive a restart of the portal.
//
// Collation C, which every database of this platform is made with, sorts by byte on any Debian release. What is stored in
// an order or with a function that is not proven to be as independent (glibc, ICU, time zones, libm, libxml2, and whatever
// the customer wrote) is refused by name, not repaired: between the switch and the end of a REINDEX a query misses rows and
// a unique index takes duplicates, and a REINDEX repairs neither partitions nor a CHECK. The proven things are on lists
// (systemimage_objects.sql), so what nobody thought of is refused too: a wrong answer would come without an error.

// osBaseSinceAnnotation is the moment, on the database's own clock, from which its contents are known to be free of
// such things. A restore to a time before it needs the old image (restoreOSBase).
const osBaseSinceAnnotation = "proxcloud.io/os-base-since"

const (
	systemImageNotice   = "This database runs an older system image that gets no more fixes. Use Update system image on the database's page to get them; the major version of PostgreSQL stays the same."
	systemImageUpdating = "The system image is being updated. Do not create tables or indexes until this message is gone."
	notAppliedYet       = "An earlier change of this database is not applied yet. Wait until it is, then try again"
	unreadableDatabase  = "ProxCloud could not look into this database, so nothing was changed. Contact your operator."
	unreachableDatabase = "ProxCloud could not reach this database. Your operator can add the portal's address under Platform setup, Network, Platform addresses. You do not need to change Allowed CIDRs."
)

// goneZones are the names of time zones in the Debian 11 images that the Debian 13 images leave out (Debian's
// tzdata-legacy), each with its present name: the names in pg_timezone_names of the one and not of the other.
//
//go:embed systemimage_zones.txt
var goneZones string

// checkTimeout bounds the look into all logical databases of one database.
const checkTimeout = 30 * time.Second

// maxNamed is how many objects a refusal names.
const maxNamed = 20

//go:embed systemimage_databases.sql
var databasesSQL string

//go:embed systemimage_objects.sql
var objectsSQL string

// textOrderCheck names what a server stores that may depend on its operating system, first of all a text order, and the moment
// it looked, on the server's clock. An error means that it does not know.
type textOrderCheck func(ctx context.Context, conn ConnInfo, roots *x509.CertPool, serverName, version string) (found []string, at time.Time, err error)

// hasOldSystemImage reports a database UPDATE_SYSTEM_IMAGE is for, on a provider whose chart has the newer image.
func hasOldSystemImage(app map[string]any, providerChart string) bool {
	values := appValues(app)
	return digStr(values, "engine") == EnginePostgreSQL && !VersionRetired(EnginePostgreSQL, digStr(values, "engineVersion")) &&
		postgresOSBase(app) == "" && chartReadsOSBase(providerChart)
}

// UpdateSystemImage serves UPDATE_SYSTEM_IMAGE.
func (s *Service) UpdateSystemImage(ctx context.Context, projectID, dbID string) error {
	release, err := s.imageChange(ctx, dbID)
	if err != nil {
		return err
	}
	defer release()
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return err
	}
	if app == nil {
		return fmt.Errorf("dbaas: database %s not found", dbID)
	}
	if _, err := s.systemImageChart(ctx, app, dbID); err != nil {
		return err
	}
	seen := func(app map[string]any) any {
		return []any{digStr(app, "metadata", "uid"), plainJSON(dig(app, "spec", "source"))}
	}
	checked, values := seen(app), appValues(app)
	since, err := s.checkSystemImage(ctx, projectID, dbID, digStr(values, "engineVersion"))
	if err != nil {
		return err
	}
	if dig(values, "backup", "enabled") == true {
		if err := s.noBackupRuns(ctx, projectID, dbID); err != nil {
			return err
		}
	}
	return s.PatchDatabaseApp(ctx, dbID, func(app map[string]any) error {
		chart, err := s.systemImageChart(ctx, app, dbID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(seen(app), checked) {
			return conflict("This database was changed while ProxCloud looked into it. Try again")
		}
		values, meta := appValues(app), app["metadata"].(map[string]any)
		block, _ := values["postgresql"].(map[string]any)
		if block == nil {
			block = map[string]any{}
			values["postgresql"] = block
		}
		block["osBase"] = PostgresOSBase
		dig(app, "spec", "source").(map[string]any)["targetRevision"] = chart
		annotations, _ := meta["annotations"].(map[string]any)
		if annotations == nil {
			annotations = map[string]any{}
			meta["annotations"] = annotations
		}
		annotations[osBaseSinceAnnotation] = since.UTC().Format(time.RFC3339)
		return nil
	})
}

// systemImageChart is the chart the database takes with the newer image, or why it does not take the image now. The
// provider's chart comes along when it is newer: the database restarts anyway, and 0.6.2 has the shorter restart. Not
// with a store the operator configured, as in SetInstances, and not when it brings parameters that CloudNativePG refuses
// together with an image (parametersArrive).
//
// ArgoCD compares the database now and then, so whether it is ready is asked of its Cluster too: one that restores,
// scales, restarts or upgrades is in another phase, and one that waits with a full disk could not write its first log on
// the new image.
func (s *Service) systemImageChart(ctx context.Context, app map[string]any, dbID string) (string, error) {
	if postgresOSBase(app) != "" {
		return "", conflict("This database already has the newer system image, or is moving to it")
	}
	if !hasOldSystemImage(app, s.cfg.ChartVersion) {
		return "", conflict(cmp.Or(postgresNotice(app, s.cfg.ChartVersion), "Your platform operator has no newer system image for this database yet"))
	}
	c, err := s.cnpgCluster(ctx, digStr(app, "spec", "destination", "namespace"), EnginePostgreSQL, dbID)
	if err != nil {
		return "", err
	}
	ready, _ := dig(c, "status", "readyInstances").(float64)
	switch {
	case diskFull(c):
		return "", conflict("The disk of this database is full, so its system image is not updated. Grow the storage first, and update the image when the database is ready")
	case !changeApplied(app):
		return "", conflict(notAppliedYet)
	case digStr(app, "status", "health", "status") != "Healthy" || digStr(c, "status", "phase") != phaseHealthy || int(ready) < intAt(appValues(app), "instances"):
		return "", conflict("The system image is updated only while the database is ready. Wait until it is, then try again")
	}
	chart := digStr(app, "spec", "source", "targetRevision")
	if next := s.cfg.ChartVersion; !s.ownStore(app, dbID) && ValidateUpgradePath(chart, next) == nil && !parametersArrive(app, c, next) {
		chart = next
	}
	if !chartReadsOSBase(chart) {
		return "", conflict("This database is on a database chart that has no newer system image. Ask your platform operator to move it to the current chart first")
	}
	return chart, nil
}

func (s *Service) imageAccess(ctx context.Context, projectID, dbID string) (ConnInfo, *x509.CertPool, error) {
	conn, err := s.ConnectionInfo(ctx, projectID, dbID)
	roots := x509.NewCertPool()
	if err == nil {
		var ca map[string][]byte
		// CloudNativePG's CA of this database. Its server certificate names the writer Service, not the load balancer.
		if ca, err = s.api.GetSecretData(ctx, NamespaceFor(projectID), dbID+"-ca"); err == nil && !roots.AppendCertsFromPEM(ca["ca.crt"]) {
			err = errors.New("the secret with the database's CA has no certificate")
		}
	}
	return conn, roots, err
}

// checkSystemImage looks into the database, and refuses when something in it is stored in a way the new image
// changes, or when it cannot tell. The password goes into the connection and nowhere else.
func (s *Service) checkSystemImage(ctx context.Context, projectID, dbID, version string) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	conn, roots, err := s.imageAccess(ctx, projectID, dbID)
	var found []string
	var at time.Time
	message := unreadableDatabase
	if err == nil {
		found, at, err = s.textOrder(ctx, conn, roots, dbID+"-rw", version)
		var network *net.OpError
		if errors.Is(err, errConnectTimeout) || errors.As(err, &network) && network.Op == "dial" {
			message = unreachableDatabase
		}
	}
	if errors.Is(err, errOtherMajor) {
		return time.Time{}, conflict(notAppliedYet)
	}
	if err != nil {
		slog.WarnContext(ctx, "dbaas: the system image was not updated, the check of the text order failed", "database", dbID, "error", serverError(err))
		return time.Time{}, conflict(message)
	}
	if len(found) > 0 {
		list := strings.Join(found[:min(len(found), maxNamed)], "; ")
		if len(found) > maxNamed {
			list += "; and more"
		}
		return time.Time{}, conflict("Nothing was changed. The new image sorts text by other rules, has other time zone data and rounds some mathematical functions differently. These depend on that, or ProxCloud cannot judge them: " + list +
			". Drop the indexes, constraints and generated columns among them, update the system image, and create them again when the page no longer says that the update runs. " +
			"Stop your application's writes while a unique index or a constraint is missing. " +
			"Take a table out of a publication that filters its rows, and let every subscriber copy it again when you put it back. " +
			"Where a time zone has a new name, use that name. " +
			"A partitioned table, a type that a column uses, or a logical database with a collation of its own, must be copied into a new database that uses collation C")
	}
	return at, nil
}

// noBackupRuns refuses while a backup runs: the restart would end it. One left behind for a day does not count.
func (s *Service) noBackupRuns(ctx context.Context, projectID, dbID string) error {
	backups, err := s.ListBackups(ctx, projectID, dbID, EnginePostgreSQL)
	if err != nil {
		return err
	}
	for _, b := range backups {
		created, err := time.Parse(time.RFC3339, digStr(b, "createdAt"))
		if phase := digStr(b, "phase"); phase != "completed" && phase != "failed" && (err != nil || time.Since(created) < 24*time.Hour) {
			return conflict(fmt.Sprintf("The backup %s is not complete. Wait until it is: the restart would end it", digStr(b, "name")))
		}
	}
	return nil
}

// systemImageState says how far UPDATE_SYSTEM_IMAGE is, from the pods of the database's namespace: whether an instance
// still runs the old image, and whether the primary has started the new one. The Application says neither: it is Synced
// as soon as CloudNativePG has its order.
func systemImageState(app map[string]any, pods []map[string]any) (old, started bool) {
	id, base := digStr(app, "metadata", "name"), "-"+postgresOSBase(app)
	for _, pod := range pods {
		labels, _ := dig(pod, "metadata", "labels").(map[string]any)
		if labels["cnpg.io/cluster"] != id || labels["cnpg.io/podRole"] != "instance" {
			continue
		}
		containers, _ := dig(pod, "spec", "containers").([]any)
		for _, c := range containers {
			if c, _ := c.(map[string]any); c["name"] == "postgres" && !strings.Contains(digStr(c, "image"), base) {
				old = true
			}
		}
		statuses, _ := dig(pod, "status", "containerStatuses").([]any)
		for _, c := range statuses {
			// The kubelet knows the image's id once it has pulled it.
			if c, _ := c.(map[string]any); c["name"] == "postgres" && digStr(c, "imageID") != "" && labels["cnpg.io/instanceRole"] == "primary" {
				started = true
			}
		}
	}
	return old, started
}

// movedSystemImage reports a database that took UPDATE_SYSTEM_IMAGE, whether or not the instances have followed.
func movedSystemImage(app map[string]any) bool {
	return postgresOSBase(app) != "" && digStr(app, "metadata", "annotations", osBaseSinceAnnotation) != ""
}

// systemImageShown reports that the page of a database that took the update says that it runs. A primary that is away long
// after the update is down for another reason, unless its machine cannot download the image.
func systemImageShown(app map[string]any, pods []map[string]any) bool {
	old, started := systemImageState(app, pods)
	if old || started {
		return old
	}
	since, err := time.Parse(time.RFC3339, digStr(app, "metadata", "annotations", osBaseSinceAnnotation))
	if err != nil || time.Since(since) < time.Hour {
		return true
	}
	for _, pod := range pods {
		statuses, _ := dig(pod, "status", "containerStatuses").([]any)
		for _, c := range statuses {
			c, _ := c.(map[string]any)
			if reason := digStr(c, "state", "waiting", "reason"); c["name"] == "postgres" && (reason == "ImagePullBackOff" || reason == "ErrImagePull") &&
				digStr(pod, "metadata", "labels", "cnpg.io/cluster") == digStr(app, "metadata", "name") {
				return true
			}
		}
	}
	return false
}

// systemImageUpdates holds UPGRADE: true until no instance runs the old image and the primary runs the new one.
func (s *Service) systemImageUpdates(ctx context.Context, app map[string]any) (bool, error) {
	if !movedSystemImage(app) {
		return false, nil
	}
	pods, err := s.api.ListPods(ctx, digStr(app, "spec", "destination", "namespace"), "")
	old, started := systemImageState(app, pods)
	return old || !started, err
}

var errConnectTimeout = errors.New("database connection timed out")
var errOtherMajor = errors.New("the server runs another major version than the database asks for")

func imageConnection(ctx context.Context, info ConnInfo, roots *x509.CertPool, serverName, database string, write bool) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig("host=database port=5432 user=postgres dbname=postgres sslmode=require connect_timeout=5")
	if err != nil {
		return nil, err
	}
	cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Database = info.Host, uint16(info.Port), info.Username, info.Password, database
	cfg.TLSConfig = &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS12}
	cfg.Fallbacks, cfg.ValidateConnect, cfg.SSLNegotiation, cfg.SSLCertMode, cfg.RequireAuth = nil, nil, "postgres", "disable", ""
	cfg.MaxProtocolMessageBodyLen = 1 << 20
	cfg.RuntimeParams = map[string]string{"application_name": "proxcloud", "search_path": "", "standard_conforming_strings": "on",
		"default_transaction_read_only": "on", "statement_timeout": "25s", "jit": "off"} // compiling takes ten times as long as the query
	if write {
		cfg.RuntimeParams["default_transaction_read_only"] = "off"
	}
	return pgx.ConnectConfig(ctx, cfg)
}

// pgTextOrder is the textOrderCheck of a live server. The server is the customer's: its certificate is verified, its
// answers are bounded, and nothing of the portal's own environment (PG* variables) reaches it.
func pgTextOrder(ctx context.Context, info ConnInfo, roots *x509.CertPool, serverName, version string) (found []string, at time.Time, err error) {
	query := func(database, sql string, row func(pgx.Rows) error, args ...any) error {
		conn, err := imageConnection(ctx, info, roots, serverName, database, false)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
				return errors.Join(errConnectTimeout, err)
			}
			return err
		}
		defer conn.Close(ctx)
		rows, err := conn.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for n := 0; rows.Next(); n++ {
			if n > 1000 {
				return errors.New("too many rows")
			}
			if err := row(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	var databases []string
	major := 0
	err = query("postgres", databasesSQL, func(rows pgx.Rows) error {
		var name string
		var open, byteOrder bool
		var setting *string
		if err := rows.Scan(&name, &open, &byteOrder, &major, &setting); err != nil {
			return err
		}
		switch {
		case setting != nil:
			found = append(found, printable(*setting))
		case !byteOrder:
			found = append(found, "the logical database "+printable(name))
		case !open:
			found = append(found, "the logical database "+printable(name)+" (it takes no connections, so it cannot be checked)")
		default:
			databases = append(databases, name)
		}
		return nil
	}, goneZones)
	if err != nil {
		return nil, at, err
	}
	if strconv.Itoa(major) != version {
		return nil, at, errOtherMajor
	}
	for _, database := range databases {
		looked := false
		if err := query(database, objectsSQL, func(rows pgx.Rows) error {
			var object *string // null in the row that brings the time
			looked = true
			if err := rows.Scan(&object, &at); err != nil {
				return err
			}
			if object != nil {
				found = append(found, printable(*object)+" in "+printable(database))
			}
			return nil
		}); err != nil {
			return nil, at, err
		}
		if !looked {
			return nil, at, errors.New("the check gave no answer")
		}
		if len(found) > maxNamed {
			break
		}
	}
	return found, at, nil
}

// printable bounds a name or a message the customer's server chose.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// serverError is an error as the log may have it: of an answer of the customer's server only the code.
func serverError(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return "the server refused, SQLSTATE " + printable(pg.Code)
	}
	return printable(err.Error())
}
