package dbaas

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A removed PostgreSQL user.
//
// CloudNativePG manages the roles of spec.managed.roles and leaves every other one as it is: a role that is taken out of
// the list keeps its password, its login and its memberships. So a removed user stays in the list (userRemoved in the
// values, which every chart renders as a role without inRoles) and gets a password nobody has (lockUser). Once
// CloudNativePG says that the server has both, the user leaves the list (FinishUserRemovals). After that nothing manages
// the role, and the portal takes its login away and ends its connections with SQL, where it reaches the database.
// The role itself stays, with all it owns.

const (
	// userRemoved marks an entry of values.users whose user was removed and is still in the list of CloudNativePG.
	userRemoved = "removed"
	// lockedPrefix begins the password of a removed user. generatePassword has no "-", so no password of a user has it.
	lockedPrefix = "removed-"
	// annotationRemovedUsers on the Application: since when, then the users that left the list and may still have their
	// login and open connections.
	annotationRemovedUsers = "proxcloud.io/removed-users"
)

// removalTimes: CloudNativePG has seen a change of its Cluster seen after the sync that brought it, and the SQL of a
// removal is tried for as long as sql. After that an operator reads in the log what is left to do.
var removalTimes = struct{ seen, sql time.Duration }{30 * time.Second, 10 * time.Minute}

// userRoles is the SQL of the portal on the roles of a server.
type userRoles struct {
	// unmanaged are the roles that can sign in and are neither managed ones nor the server's own.
	unmanaged func(ctx context.Context, conn ConnInfo, roots *x509.CertPool, serverName string, managed []string) ([]string, error)
	// lock takes the login and the password of the roles away and ends their connections. What they own stays.
	lock func(ctx context.Context, conn ConnInfo, roots *x509.CertPool, serverName string, names []string) error
}

var pgUserRoles = userRoles{
	unmanaged: func(ctx context.Context, info ConnInfo, roots *x509.CertPool, serverName string, managed []string) ([]string, error) {
		conn, err := imageConnection(ctx, info, roots, serverName, "postgres", false)
		if err != nil {
			return nil, err
		}
		defer conn.Close(ctx)
		return unmanagedRoles(ctx, conn, managed)
	},
	lock: func(ctx context.Context, info ConnInfo, roots *x509.CertPool, serverName string, names []string) error {
		conn, err := imageConnection(ctx, info, roots, serverName, "postgres", true)
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		return lockRoles(ctx, conn, names)
	},
}

// postgres, app and streaming_replica are CloudNativePG's, as are the names in cnpg_; pg_ is PostgreSQL's.
const unmanagedRolesSQL = `SELECT rolname::text FROM pg_catalog.pg_roles
WHERE rolcanlogin AND rolname::text <> ALL ($1::text[]) AND rolname NOT IN ('postgres', 'app', 'streaming_replica')
  AND rolname !~ '^(pg|cnpg)_' AND (rolvaliduntil IS NULL OR rolvaliduntil > pg_catalog.now())
ORDER BY 1 LIMIT 1001`

func unmanagedRoles(ctx context.Context, conn *pgx.Conn, managed []string) ([]string, error) {
	rows, err := conn.Query(ctx, unmanagedRolesSQL, append([]string{}, managed...)) // nil would be NULL, which matches nothing
	if err != nil {
		return nil, err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err == nil && len(names) > 1000 {
		err = errors.New("too many roles")
	}
	return names, err
}

func lockRoles(ctx context.Context, conn *pgx.Conn, names []string) error {
	for _, name := range names {
		_, err := conn.Exec(ctx, "ALTER ROLE "+pgx.Identifier{name}.Sanitize()+" NOLOGIN PASSWORD NULL")
		if pg := (*pgconn.PgError)(nil); errors.As(err, &pg) && pg.Code == "42704" { // somebody dropped it
			continue
		}
		if err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "SELECT pg_catalog.pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE usename::text = $1", name); err != nil {
			return err
		}
	}
	return nil
}

// valueUsers are the names in values.users: the users of the database, or with removed the ones on their way out.
func valueUsers(values map[string]any, removed bool) []string {
	var names []string
	list, _ := values["users"].([]any)
	for _, raw := range list {
		if u, _ := raw.(map[string]any); u != nil && (u[userRemoved] == true) == removed && digStr(u, "name") != "" {
			names = append(names, digStr(u, "name"))
		}
	}
	return names
}

// removedUsers are the entries that keep the users of values who are not wanted in the list until they are locked out.
func removedUsers(values map[string]any, wanted map[string]bool) []any {
	var out []any
	for _, name := range append(valueUsers(values, false), valueUsers(values, true)...) {
		if !wanted[name] {
			out = append(out, map[string]any{"name": name, userRemoved: true})
		}
	}
	return out
}

func removedNote(app map[string]any) (since time.Time, names []string) {
	fields := strings.Fields(digStr(app, "metadata", "annotations", annotationRemovedUsers))
	if len(fields) == 0 {
		return since, nil
	}
	since, _ = time.Parse(time.RFC3339, fields[0]) // one that cannot be read is over
	return since, fields[1:]
}

// setRemovedNote writes the names of removedNote; the time stays when there was one and nobody joined.
func setRemovedNote(app map[string]any, names []string) {
	since, had := removedNote(app)
	if len(names) == 0 && len(had) == 0 {
		return
	}
	meta := app["metadata"].(map[string]any)
	notes, _ := meta["annotations"].(map[string]any)
	if notes == nil {
		notes = map[string]any{}
		meta["annotations"] = notes
	}
	if len(names) == 0 {
		delete(notes, annotationRemovedUsers)
		return
	}
	if slices.ContainsFunc(names, func(name string) bool { return !slices.Contains(had, name) }) {
		since = time.Now()
	}
	notes[annotationRemovedUsers] = since.UTC().Format(time.RFC3339) + " " + strings.Join(names, " ")
}

// lockUser gives a removed user a password nobody has, in the Secret that CloudNativePG reads it from. It answers the
// revision of a Secret that had one already, and "" when it wrote one now.
func (s *Service) lockUser(ctx context.Context, projectID, dbID, user string) (revision string, err error) {
	ns, name := NamespaceFor(projectID), UserSecretName(dbID, user)
	// The revision before the password: with a write in between, the patch is refused and the revision proves nothing.
	secret, err := s.api.GetCore(ctx, "secrets", ns, name)
	if err != nil {
		return "", err
	}
	data, err := s.api.GetSecretData(ctx, ns, name)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(string(data["password"]), lockedPrefix) {
		return digStr(secret, "metadata", "resourceVersion"), nil
	}
	password, err := generatePassword()
	if err != nil {
		return "", err
	}
	// Read after the Secret: whoever adds the user again writes the Application first, and then a newer revision of the Secret.
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil || !slices.Contains(valueUsers(appValues(app), true), user) {
		return "", err
	}
	if secret == nil {
		return "", s.api.ApplySecret(ctx, ns, name, map[string]string{"username": user, "password": lockedPrefix + password}, s.passwordLabels(projectID, EnginePostgreSQL), nil)
	}
	return "", s.api.MergePatchCore(ctx, "secrets", ns, name, map[string]any{
		"metadata":   map[string]any{"resourceVersion": digStr(secret, "metadata", "resourceVersion"), "labels": map[string]any{labelCNPGReload: "true"}},
		"stringData": map[string]any{"password": lockedPrefix + password}})
}

// managedRole is a role in the list of a Cluster, nil when it is not there.
func managedRole(cluster map[string]any, name string) map[string]any {
	return containerNamed(dig(cluster, "spec", "managed", "roles"), name)
}

// userLocked reports that the server has the password of this revision of the user's Secret, and no memberships of the user.
//
// Read in CloudNativePG 1.29.1 (internal/management/controller/roles): passwordStatus names the revision of the Secret whose
// password the primary wrote. byStatus is of the list the primary knew last, so the list must have been there for a while.
func userLocked(app, cluster map[string]any, name, revision string) bool {
	role := managedRole(cluster, name)
	in, _ := role["inRoles"].([]any)
	synced, err := time.Parse(time.RFC3339, digStr(app, "status", "operationState", "finishedAt"))
	if role == nil || len(in) > 0 || !changeApplied(app) || err == nil && time.Since(synced) < removalTimes.seen {
		return false
	}
	roles, _ := dig(cluster, "status", "managedRolesStatus").(map[string]any)
	reconciled, _ := dig(roles, "byStatus", "reconciled").([]any)
	return revision != "" && digStr(roles, "passwordStatus", name, "resourceVersion") == revision &&
		roleProblem(cluster, name) == "" && slices.Contains(reconciled, any(name))
}

// roleProblem is what CloudNativePG says about a role that it cannot bring in line, "" for the others.
func roleProblem(cluster map[string]any, name string) string {
	problems, _ := dig(cluster, "status", "managedRolesStatus", "cannotReconcile", name).([]any)
	if len(problems) == 0 {
		return ""
	}
	return printable(fmt.Sprint(problems[0]))
}

// removingUsers is what the row of a database says of the users on their way out.
func removingUsers(values, cluster map[string]any) []any {
	out := []any{}
	for _, name := range valueUsers(values, true) {
		entry := map[string]any{"name": name}
		if msg := roleProblem(cluster, name); msg != "" {
			entry["message"] = msg
		}
		out = append(out, entry)
	}
	return out
}

// FinishUserRemovals goes on with the removed users of every PostgreSQL database of the provider, also after a request that
// was interrupted. A maintenance job runs it every minute.
//
// ponytail: one database after the other, each for as long as a connection may take. Side by side when many databases that
// the portal does not reach remove users at a time.
func (s *Service) FinishUserRemovals(ctx context.Context) error {
	if err := s.checkTarget(ctx); err != nil {
		return err
	}
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return err
	}
	var errs []error
	for _, app := range apps {
		id, projectID := digStr(app, "metadata", "name"), digStr(app, "metadata", "labels", LabelProject)
		_, left := removedNote(app)
		if digStr(appValues(app), "engine") != EnginePostgreSQL || !s.ownsDatabaseApp(app, projectID, id) || len(left)+len(valueUsers(appValues(app), true)) == 0 {
			continue
		}
		if err := s.finishUserRemovals(ctx, projectID, id, app); err != nil {
			errs = append(errs, fmt.Errorf("database %s: removed users: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Service) finishUserRemovals(ctx context.Context, projectID, dbID string, app map[string]any) error {
	cluster, err := s.cnpgCluster(ctx, NamespaceFor(projectID), EnginePostgreSQL, dbID)
	if err != nil {
		return err
	}
	errs := []error{s.takeLoginAway(ctx, projectID, dbID, app, cluster)}
	locked := map[string]string{} // by user, the revision of the Secret
	for _, name := range valueUsers(appValues(app), true) {
		revision, err := s.lockUser(ctx, projectID, dbID, name)
		if err != nil {
			errs = append(errs, err)
		} else if userLocked(app, cluster, name, revision) {
			locked[name] = revision
		}
	}
	if len(locked) == 0 {
		return errors.Join(errs...)
	}
	spec := plainJSON(app["spec"])
	err = s.PatchDatabaseApp(ctx, dbID, func(now map[string]any) error {
		// Another change since: the user may be wanted again.
		if !reflect.DeepEqual(plainJSON(now["spec"]), spec) {
			return ErrBackupConflict
		}
		values := appValues(now)
		list, _ := values["users"].([]any)
		_, left := removedNote(now)
		values["users"] = slices.DeleteFunc(slices.Clone(list), func(raw any) bool {
			u, _ := raw.(map[string]any)
			_, out := locked[digStr(u, "name")]
			return out && u[userRemoved] == true
		})
		for name := range locked {
			if !slices.Contains(left, name) {
				left = append(left, name)
			}
		}
		slices.Sort(left)
		setRemovedNote(now, left)
		return nil
	})
	if errors.Is(err, ErrBackupConflict) {
		return errors.Join(errs...) // the next run reads what is there then
	}
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	for name, revision := range locked {
		// Only as it was read: a user who was added again has a new password in it. One that stays behind opens nothing.
		if err := s.api.DeleteCoreRevision(ctx, "secrets", NamespaceFor(projectID), UserSecretName(dbID, name), revision); err != nil {
			slog.WarnContext(ctx, "dbaas: the secret of a removed user stays until the database is deleted", "database", dbID, "error", err)
		}
	}
	return errors.Join(errs...)
}

// takeLoginAway ends what CloudNativePG leaves of the users that left its list: the login of the role and its connections.
// Before that it would give the login back.
func (s *Service) takeLoginAway(ctx context.Context, projectID, dbID string, app, cluster map[string]any) error {
	if _, names := removedNote(app); len(names) == 0 || cluster == nil {
		return nil
	}
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID) // now: a user may have been added again
	if err != nil {
		return err
	}
	since, names := removedNote(app)
	if len(names) == 0 || slices.ContainsFunc(names, func(name string) bool { return managedRole(cluster, name) != nil }) {
		return nil
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, roots, err := s.imageAccess(short, projectID, dbID)
	if err == nil {
		err = s.roles.lock(short, info, roots, dbID+"-rw", names)
	}
	if err != nil {
		if time.Since(since) < removalTimes.sql {
			return nil // tried again
		}
		slog.WarnContext(ctx, "dbaas: the passwords of removed users no longer work, but the portal could not end their open connections and take the login of their roles away with SQL",
			"database", dbID, "users", names, "error", serverError(err))
	}
	return s.PatchDatabaseApp(ctx, dbID, func(now map[string]any) error {
		_, left := removedNote(now)
		setRemovedNote(now, slices.DeleteFunc(left, func(name string) bool { return slices.Contains(names, name) }))
		return nil
	})
}

// UnmanagedUsers are the roles of a PostgreSQL database that can sign in and that the portal does not manage: users that
// were removed before the portal locked them out, those that a restore brought back, and roles somebody made with SQL.
func (s *Service) UnmanagedUsers(ctx context.Context, projectID, dbID string) ([]string, error) {
	return s.unmanagedUsers(ctx, projectID, dbID, "")
}

// RemoveUnmanagedUser locks one of them out and ends its connections. The role stays, with what it owns.
func (s *Service) RemoveUnmanagedUser(ctx context.Context, projectID, dbID, name string) error {
	if name == "" || len(name) > 63 || strings.ContainsRune(name, 0) {
		return httpx.BadRequest("username must be the name of one user")
	}
	_, err := s.unmanagedUsers(ctx, projectID, dbID, name)
	return err
}

// unmanagedUsers lists them, or locks the one named remove, which must be on that list.
func (s *Service) unmanagedUsers(ctx context.Context, projectID, dbID, remove string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, dbID)
	if err != nil {
		return nil, err
	}
	if !s.ownsDatabaseApp(app, projectID, dbID) {
		return nil, httpx.NotFound("Database not found")
	}
	values := appValues(app)
	if digStr(values, "engine") != EnginePostgreSQL {
		return nil, httpx.BadRequest("Only for PostgreSQL")
	}
	_, managed := removedNote(app)
	managed = append(append(managed, valueUsers(values, false)...), valueUsers(values, true)...)
	info, roots, err := s.imageAccess(ctx, projectID, dbID)
	var names []string
	if err == nil {
		names, err = s.roles.unmanaged(ctx, info, roots, dbID+"-rw", managed)
	}
	if err == nil && remove != "" {
		if !slices.Contains(names, remove) {
			return nil, httpx.NotFound("There is no such user that can sign in and is not managed here. Read the list again")
		}
		err = s.roles.lock(ctx, info, roots, dbID+"-rw", []string{remove})
	}
	if pg := (*pgconn.PgError)(nil); errors.As(err, &pg) && pg.Code == "42501" {
		return nil, conflict("The login of the platform may not change this user. Take its login away with SQL as a role that may: ALTER ROLE ... NOLOGIN")
	}
	if err != nil {
		slog.WarnContext(ctx, "dbaas: cannot read or change the roles of a PostgreSQL database", "database", dbID, "error", serverError(err))
		return nil, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			"ProxCloud could not reach the database, so it does not know which other users can sign in. Try again. If this stays, your operator can check Platform addresses under Platform setup, Network.").
			WithDetails(map[string]string{"reason": "users_unreachable"})
	}
	return names, nil
}
