package dbaas

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type serverRole struct {
	password string
	login    bool
	in       []string
	sessions int
}

// cnpgServer is a PostgreSQL server under CloudNativePG 1.29.1, as its role reconciler treats roles: one in the list of the
// Cluster gets the login, the password of its Secret and its memberships, in two rounds; one that is not in the list stays
// exactly as it was.
type cnpgServer struct {
	t       *testing.T
	api     *fakeAPI
	spec    DatabaseSpec
	roles   map[string]*serverRole
	applied map[string]string // by role, the revision of the Secret with its password
	away    bool              // the primary does not run
	refuses map[string]string // what the server says to a change of the memberships of a role
}

// sync is ArgoCD, just now: the Cluster gets the list that the chart renders from the values.
func (c *cnpgServer) sync() {
	c.t.Helper()
	markApplied(c.api, c.spec.ID)
	app := c.api.apps[key("argocd", c.spec.ID)]
	app["status"].(map[string]any)["operationState"] = map[string]any{"finishedAt": time.Now().UTC().Format(time.RFC3339)}
	list := []any{}
	users, _ := appValues(app)["users"].([]any)
	for _, raw := range users { // templates/postgresql/cluster.yaml: every entry, and of it the name and inRoles
		u := raw.(map[string]any)
		role := map[string]any{"name": u["name"], "ensure": "present", "login": true}
		if u["inRoles"] != nil {
			role["inRoles"] = plainJSON(u["inRoles"])
		}
		list = append(list, role)
	}
	c.cluster()["spec"].(map[string]any)["managed"] = map[string]any{"roles": list}
}

func (c *cnpgServer) cluster() map[string]any {
	return c.api.crs["clusters"][key(NamespaceFor(c.spec.ProjectID), c.spec.ID)]
}

// reconcile is the instance manager of the primary, a minute after the last sync. Without a list it does nothing, and its
// status stays as it was.
func (c *cnpgServer) reconcile() {
	if op, _ := dig(c.api.apps[key("argocd", c.spec.ID)], "status", "operationState").(map[string]any); op != nil {
		op["finishedAt"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	}
	list, _ := dig(c.cluster(), "spec", "managed", "roles").([]any)
	if c.away || len(list) == 0 {
		return
	}
	reconciled, passwords, problems := []any{}, map[string]any{}, map[string]any{}
	for _, raw := range list {
		role := raw.(map[string]any)
		name := role["name"].(string)
		at := key(NamespaceFor(c.spec.ProjectID), UserSecretName(c.spec.ID, name))
		revision := digStr(c.api.secrets[at], "metadata", "resourceVersion")
		has := c.roles[name]
		if has == nil {
			has = &serverRole{}
			c.roles[name] = has
		}
		if c.applied[name] != revision || !has.login {
			has.login, has.password, c.applied[name] = true, string(c.api.secretData[at]["password"]), revision
		}
		want := []string{}
		in, _ := role["inRoles"].([]any)
		for _, r := range in {
			want = append(want, r.(string))
		}
		if !slices.Equal(has.in, want) && c.refuses[name] != "" {
			problems[name] = []any{c.refuses[name]}
		} else {
			has.in = want
			reconciled = append(reconciled, name)
		}
	}
	for name, revision := range c.applied {
		passwords[name] = map[string]any{"resourceVersion": revision}
	}
	c.cluster()["status"].(map[string]any)["managedRolesStatus"] = map[string]any{
		"byStatus": map[string]any{"reconciled": reconciled}, "passwordStatus": passwords, "cannotReconcile": problems}
}

func (c *cnpgServer) signsIn(name, password string) bool {
	role := c.roles[name]
	return role != nil && role.login && password != "" && role.password == password
}

// sharedShop is a database on the first chart with users, with shop_rw, who owns shop, and shop_ex, who may use it.
func sharedShop(t *testing.T) (*Service, *cnpgServer, map[string]string) {
	t.Helper()
	s, api, _, spec := oldDatabase(t)
	c := &cnpgServer{t: t, api: api, spec: spec, roles: map[string]*serverRole{"postgres": {login: true}, "app": {login: true}}, applied: map[string]string{}, refuses: map[string]string{}}
	s.roles = userRoles{
		unmanaged: func(_ context.Context, info ConnInfo, _ *x509.CertPool, _ string, managed []string) ([]string, error) {
			if c.away || info.Password != superuserSecret {
				return nil, errors.New("no route to the database")
			}
			names := []string{}
			for _, name := range slices.Sorted(maps.Keys(c.roles)) {
				if c.roles[name].login && name != "postgres" && name != "app" && !slices.Contains(managed, name) {
					names = append(names, name)
				}
			}
			return names, nil
		},
		lock: func(_ context.Context, _ ConnInfo, _ *x509.CertPool, _ string, names []string) error {
			if c.away {
				return errors.New("no route to the database")
			}
			for _, name := range names {
				if role := c.roles[name]; role != nil {
					role.login, role.password, role.sessions = false, "", 0
				}
			}
			return nil
		},
	}
	created, err := s.SetAccess(t.Context(), spec.ProjectID, spec.ID, EnginePostgreSQL, shopDatabases, shopUsers("shop_rw", "shop_ex"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.sync()
	c.reconcile()
	for name, password := range created {
		if !c.signsIn(name, password) {
			t.Fatalf("%s cannot sign in", name)
		}
		c.roles[name].sessions = 1
	}
	if !slices.Equal(c.roles["shop_ex"].in, []string{"shop_rw"}) {
		t.Fatalf("shop_ex is in %v", c.roles["shop_ex"].in)
	}
	return s, c, created
}

var shopDatabases = []DBDatabase{{Name: "shop", Owner: "shop_rw"}}

func shopUsers(names ...string) (users []DBUser) {
	for _, name := range names {
		users = append(users, DBUser{Name: name, Databases: []string{"shop"}})
	}
	return users
}

func (c *cnpgServer) row(s *Service) map[string]any {
	c.t.Helper()
	rows, err := s.SyncProvider("r", c.spec.ProjectID).List(c.t.Context())
	if err != nil || len(rows) != 1 {
		c.t.Fatal(rows, err)
	}
	return rows[0].Data["database"].(map[string]any)
}

func (c *cnpgServer) finish(s *Service) {
	c.t.Helper()
	if err := s.FinishUserRemovals(c.t.Context()); err != nil {
		c.t.Fatal(err)
	}
}

func rowNames(raw any) (names []string) {
	list, _ := raw.([]any)
	for _, item := range list {
		names = append(names, item.(map[string]any)["name"].(string))
	}
	return names
}

func TestRemovedPostgresUserCannotSignIn(t *testing.T) {
	s, c, created := sharedShop(t)
	id, ex := c.spec.ID, key(NamespaceFor(c.spec.ProjectID), UserSecretName(c.spec.ID, "shop_ex"))
	delete(c.api.secrets[ex]["metadata"].(map[string]any)["labels"].(map[string]any), labelCNPGReload) // one from before the label
	if _, err := s.SetAccess(t.Context(), c.spec.ProjectID, id, EnginePostgreSQL, shopDatabases, shopUsers("shop_rw"), nil,
		&AccessList{Databases: shopDatabases, Users: shopUsers("shop_rw", "shop_ex")}); err != nil {
		t.Fatal(err)
	}
	// CloudNativePG follows the Secret at once, before ArgoCD brings the new list.
	if digStr(c.api.secrets[ex], "metadata", "labels", labelCNPGReload) != "true" {
		t.Error("CloudNativePG does not follow the Secret")
	}
	c.reconcile()
	if c.signsIn("shop_ex", created["shop_ex"]) || !c.signsIn("shop_rw", created["shop_rw"]) {
		t.Fatal("the removed user signs in, or the other one does not")
	}
	// The row says so, and a client that sends the lists of the row as expected is not refused.
	row := c.row(s)
	if got := rowNames(row["users"]); !slices.Equal(got, []string{"shop_rw"}) || !slices.Equal(rowNames(row["removing_users"]), []string{"shop_ex"}) {
		t.Fatalf("the row has the users %v, on their way out %v", got, row["removing_users"])
	}
	if _, err := s.SetAccess(t.Context(), c.spec.ProjectID, id, EnginePostgreSQL, shopDatabases, shopUsers("shop_rw"), nil,
		&AccessList{Databases: shopDatabases, Users: shopUsers("shop_rw")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResetUserPassword(t.Context(), c.spec.ProjectID, id, "shop_ex"); err == nil {
		t.Error("a removed user got a new password")
	}
	// The memberships are still there: out of the list now, they would stay for good.
	c.finish(s)
	if got := valueUsers(appValues(c.api.apps[key("argocd", id)]), true); !slices.Equal(got, []string{"shop_ex"}) {
		t.Fatalf("%v left the list with its memberships", got)
	}
	c.sync()
	c.finish(s)
	if c.api.secrets[ex] == nil {
		t.Fatal("the user left the list before CloudNativePG had seen it without memberships")
	}
	c.reconcile()
	c.finish(s)
	app := c.api.apps[key("argocd", id)]
	if got := valueUsers(appValues(app), true); len(got) > 0 || c.api.secrets[ex] != nil || c.row(s)["removing_users"] != nil {
		t.Fatalf("%v is still in the list, or the Secret is there", got)
	}
	c.finish(s) // the Cluster still has the user: CloudNativePG would give the login back
	if !c.roles["shop_ex"].login {
		t.Fatal("the login was taken away while CloudNativePG managed the role")
	}
	c.sync()
	c.reconcile()
	c.finish(s)
	if role := c.roles["shop_ex"]; role == nil || role.login || role.sessions != 0 || len(role.in) > 0 {
		t.Fatalf("the role is %+v", role)
	}
	if _, left := removedNote(app); len(left) > 0 || c.roles["shop_rw"].sessions != 1 || !c.signsIn("shop_rw", created["shop_rw"]) {
		t.Fatalf("%v is left to do, or the other user was touched", left)
	}
	c.api.ops = nil
	if c.finish(s); len(c.api.ops) > 0 {
		t.Errorf("nothing to do, and still %v", c.api.ops)
	}
}

// The API stops after the values were written, and the database is away at first.
func TestInterruptedPostgresUserRemovalGoesOn(t *testing.T) {
	s, c, created := sharedShop(t)
	c.away = true
	values := appValues(c.api.apps[key("argocd", c.spec.ID)])
	values["users"] = append(usersValues(shopDatabases, shopUsers("shop_rw")), removedUsers(values, map[string]bool{"shop_rw": true})...)
	c.sync()
	for range 3 {
		c.reconcile()
		c.finish(s)
	}
	if got := rowNames(c.row(s)["removing_users"]); !slices.Equal(got, []string{"shop_ex"}) || !c.signsIn("shop_ex", created["shop_ex"]) {
		t.Fatalf("on their way out: %v", got)
	}
	c.away, c.refuses["shop_ex"] = false, "dependent privileges exist"
	c.reconcile()
	c.finish(s)
	if got := c.row(s)["removing_users"]; !reflect.DeepEqual(got, []any{map[string]any{"name": "shop_ex", "message": "dependent privileges exist"}}) || c.signsIn("shop_ex", created["shop_ex"]) {
		t.Fatalf("on their way out: %v", got)
	}
	delete(c.refuses, "shop_ex")
	for range 3 {
		c.reconcile()
		c.finish(s)
		c.sync()
	}
	if role := c.roles["shop_ex"]; role.login || role.sessions != 0 || c.row(s)["removing_users"] != nil {
		t.Fatalf("the role is %+v", role)
	}
}

// Whenever the user is added again, the new password works and nothing of the removal hits it later.
func TestPostgresUserAddedAgain(t *testing.T) {
	for rounds := range 4 {
		s, c, created := sharedShop(t)
		set := func(names ...string) map[string]string {
			t.Helper()
			created, err := s.SetAccess(t.Context(), c.spec.ProjectID, c.spec.ID, EnginePostgreSQL, shopDatabases, shopUsers(names...), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			return created
		}
		set("shop_rw")
		for range rounds {
			c.sync()
			c.reconcile()
			c.finish(s)
		}
		again := set("shop_rw", "shop_ex")
		if again["shop_ex"] == "" || again["shop_ex"] == created["shop_ex"] || again["shop_rw"] != "" {
			t.Fatalf("%d rounds: passwords for %v", rounds, slices.Sorted(maps.Keys(again)))
		}
		for range 3 {
			c.sync()
			c.reconcile()
			c.finish(s)
			if !c.signsIn("shop_ex", again["shop_ex"]) || !slices.Equal(c.roles["shop_ex"].in, []string{"shop_rw"}) {
				t.Fatalf("%d rounds: the role is %+v", rounds, c.roles["shop_ex"])
			}
		}
	}
}

// swapOnRead adds the user again between the read of the Application and that of the Secret.
type swapOnRead struct {
	*fakeAPI
	swap func()
}

func (f *swapOnRead) GetCore(ctx context.Context, plural, ns, name string) (map[string]any, error) {
	if swap := f.swap; swap != nil {
		f.swap = nil
		swap()
	}
	return f.fakeAPI.GetCore(ctx, plural, ns, name)
}

func TestRemovalDoesNotLockAUserWhoWasAddedMeanwhile(t *testing.T) {
	s, c, _ := sharedShop(t)
	if _, err := s.SetAccess(t.Context(), c.spec.ProjectID, c.spec.ID, EnginePostgreSQL, shopDatabases, shopUsers("shop_rw"), nil, nil); err != nil {
		t.Fatal(err)
	}
	app := plainJSON(c.api.apps[key("argocd", c.spec.ID)]).(map[string]any) // as the job listed it
	var again map[string]string
	s.api = &swapOnRead{c.api, func() {
		var err error
		if again, err = s.SetAccess(t.Context(), c.spec.ProjectID, c.spec.ID, EnginePostgreSQL, shopDatabases, shopUsers("shop_rw", "shop_ex"), nil, nil); err != nil {
			t.Error(err)
		}
	}}
	if err := s.finishUserRemovals(t.Context(), c.spec.ProjectID, c.spec.ID, app); err != nil {
		t.Fatal(err)
	}
	c.sync()
	c.reconcile()
	if !c.signsIn("shop_ex", again["shop_ex"]) {
		t.Fatal("the new password was replaced")
	}
}

func TestRemovalGivesUpItsSQLOnly(t *testing.T) {
	s, c, created := sharedShop(t)
	if _, err := s.SetAccess(t.Context(), c.spec.ProjectID, c.spec.ID, EnginePostgreSQL, shopDatabases, shopUsers("shop_rw"), nil, nil); err != nil {
		t.Fatal(err)
	}
	c.sync()
	c.reconcile()
	c.finish(s)
	c.sync()
	c.away = true // for the portal
	c.finish(s)
	app := c.api.apps[key("argocd", c.spec.ID)]
	if _, left := removedNote(app); !slices.Equal(left, []string{"shop_ex"}) || c.signsIn("shop_ex", created["shop_ex"]) {
		t.Fatalf("left to do: %v", left)
	}
	app["metadata"].(map[string]any)["annotations"].(map[string]any)[annotationRemovedUsers] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339) + " shop_ex"
	c.finish(s)
	if _, left := removedNote(app); len(left) > 0 {
		t.Fatalf("still tried for %v", left)
	}
}

func TestUnmanagedPostgresUsers(t *testing.T) {
	s, c, _ := sharedShop(t)
	c.roles["old_ex"] = &serverRole{password: "old", login: true, sessions: 2} // removed before the portal locked users out
	c.roles["reports"] = &serverRole{}
	names, err := s.UnmanagedUsers(t.Context(), c.spec.ProjectID, c.spec.ID)
	if err != nil || !slices.Equal(names, []string{"old_ex"}) {
		t.Fatal(names, err)
	}
	for _, name := range []string{"shop_ex", "postgres", "app", "reports", "nobody", "", "a\x00b"} {
		var refused *httpx.HTTPError
		if err := s.RemoveUnmanagedUser(t.Context(), c.spec.ProjectID, c.spec.ID, name); !errors.As(err, &refused) || refused.Status/100 != 4 {
			t.Errorf("%q: %v", name, err)
		}
	}
	if !c.roles["old_ex"].login || !c.roles["shop_ex"].login {
		t.Fatal("the portal locked a role by itself")
	}
	if err := s.RemoveUnmanagedUser(t.Context(), c.spec.ProjectID, c.spec.ID, "old_ex"); err != nil || c.roles["old_ex"].login || c.roles["old_ex"].sessions != 0 {
		t.Fatal(err, c.roles["old_ex"])
	}
	if names, err := s.UnmanagedUsers(t.Context(), c.spec.ProjectID, c.spec.ID); err != nil || len(names) != 0 {
		t.Fatal(names, err)
	}
	if _, err := s.UnmanagedUsers(t.Context(), "another", c.spec.ID); err == nil {
		t.Error("another project reads the roles")
	}
	c.away = true
	var refused *httpx.HTTPError
	if _, err := s.UnmanagedUsers(t.Context(), c.spec.ProjectID, c.spec.ID); !errors.As(err, &refused) || refused.Status != 503 {
		t.Error(err)
	}
}

// Every chart with users renders one on the way out as a role without memberships.
func TestChartRendersARemovedUser(t *testing.T) {
	values := BuildValues(testConfig(), chartSpec(EnginePostgreSQL, 1))
	values["users"] = []any{map[string]any{"name": "shop_ex", userRemoved: true}}
	for _, obj := range renderChart(t, values) {
		if obj["kind"] == "Cluster" {
			role := managedRole(obj, "shop_ex")
			if role == nil || role["inRoles"] != nil || !strings.HasSuffix(digStr(role, "passwordSecret", "name"), "-u-shop-ex") {
				t.Fatalf("the role is %v", role)
			}
			return
		}
	}
	t.Fatal("no Cluster")
}

// The SQL on a real PostgreSQL (TEMPLATEUPDATES_TEST_POSTGRES, which the unit test job of CI sets).
func TestPostgresUserSQL(t *testing.T) {
	dsn := os.Getenv("TEMPLATEUPDATES_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set TEMPLATEUPDATES_TEST_POSTGRES to a disposable loopback PostgreSQL DSN")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatal("TEMPLATEUPDATES_TEST_POSTGRES must be an explicit loopback PostgreSQL URL")
	}
	admin, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())
	run := fmt.Sprintf("u%d_", time.Now().UnixNano())
	exec := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(context.Background(), sql); err != nil {
			t.Fatal(sql, err)
		}
	}
	odd, table := run+`Odd "name"`, run+"kept"
	for name, options := range map[string]string{run + "ex": "LOGIN PASSWORD 'x'", odd: "LOGIN", run + "kept": "LOGIN", run + "group": "NOLOGIN", run + "over": "LOGIN VALID UNTIL '2020-01-01'", "cnpg_" + run: "LOGIN"} {
		exec("CREATE ROLE " + pgx.Identifier{name}.Sanitize() + " " + options)
		t.Cleanup(func() {
			conn, err := pgx.Connect(context.Background(), dsn)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close(context.Background())
			if _, err := conn.Exec(context.Background(), "DROP OWNED BY "+pgx.Identifier{name}.Sanitize()+"; DROP ROLE "+pgx.Identifier{name}.Sanitize()); err != nil {
				t.Error(err)
			}
		})
	}
	exec("CREATE TABLE " + table + " AS SELECT 1 AS a; ALTER TABLE " + table + " OWNER TO " + run + "ex")
	u.User = url.UserPassword(run+"ex", "x")
	session, err := pgx.Connect(t.Context(), u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close(context.Background())

	mine := func(managed ...string) (names []string) {
		t.Helper()
		all, err := unmanagedRoles(t.Context(), admin, managed)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range all {
			if strings.Contains(name, run) {
				names = append(names, name)
			}
			if name == "postgres" {
				t.Error("the server's own role is listed")
			}
		}
		slices.Sort(names)
		return names
	}
	want := []string{odd, run + "ex", run + "kept"}
	if slices.Sort(want); !slices.Equal(mine(), want) {
		t.Fatalf("%v", mine())
	}
	if err := lockRoles(t.Context(), admin, []string{run + "ex", run + "gone", odd}); err != nil {
		t.Fatal(err)
	}
	if got := mine(); !slices.Equal(got, []string{run + "kept"}) || len(mine(run+"kept")) > 0 {
		t.Fatalf("%v", got)
	}
	if _, err := session.Exec(t.Context(), "SELECT 1"); err == nil {
		t.Error("the open connection goes on")
	}
	if _, err := pgx.Connect(t.Context(), u.String()); err == nil {
		t.Error("the user signs in")
	}
	var owner string
	if err := admin.QueryRow(t.Context(), "SELECT tableowner FROM pg_tables WHERE tablename = $1", table).Scan(&owner); err != nil || owner != run+"ex" {
		t.Error("the table is gone or has another owner", owner, err)
	}
}
