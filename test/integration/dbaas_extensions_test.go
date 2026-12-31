//go:build integration

package integration

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The standard image has both pgvector and the preload-only packages. Use
// the same TLS writer and Application as the system image check.
func TestDatabaseExtensions(t *testing.T) {
	const image = "ghcr.io/cloudnative-pg/postgresql:18.7-standard-trixie@sha256:098d55e73d851849dc7eb0cc4d7f2c93c33c57696bcccccedbde746641e21b54"
	const id = "pc-d-abc12345"
	ctx := budgetAfterPull(t, image, 2*time.Minute)
	ca, key := certificate(t, &x509.Certificate{IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	leaf, leafKey := certificate(t, &x509.Certificate{DNSNames: []string{id + "-rw"}}, ca, key)
	der, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: image,
			Env:   map[string]string{"CRT": certPEM(leaf), "KEY": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))},
			Entrypoint: []string{"bash", "-ec", `umask 077; echo "$CRT" >/tmp/tls.crt; echo "$KEY" >/tmp/tls.key
echo fixture >/tmp/pw; initdb -D /tmp/pg --no-sync -U postgres --auth-local=trust --auth-host=scram-sha-256 --pwfile=/tmp/pw
echo 'hostssl all all all scram-sha-256' >> /tmp/pg/pg_hba.conf
exec postgres -D /tmp/pg -c listen_addresses='*' -c unix_socket_directories=/tmp -c ssl=on -c ssl_cert_file=/tmp/tls.crt -c ssl_key_file=/tmp/tls.key`},
			WaitingFor: wait.ForLog("database system is ready to accept connections"),
		}, Started: true,
	})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	host, err := c.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dsn := "postgres://postgres:fixture@" + host + ":5432/"
	setup, err := pgx.Connect(ctx, dsn+"postgres?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	defer setup.Close(ctx)
	const other = `Another "database" <2>`
	for _, q := range []string{"CREATE ROLE app LOGIN PASSWORD 'fixture'", "CREATE DATABASE app OWNER app", "CREATE DATABASE " + pgx.Identifier{other}.Sanitize()} {
		if _, err := setup.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	app, err := pgx.Connect(ctx, dsn+"app?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close(ctx)
	exec := func(sql string) {
		t.Helper()
		if _, err := app.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	cfg := dbaas.Config{ArgoNamespace: "argocd", ChartVersion: "0.7.0"}
	spec := dbaas.DatabaseSpec{ID: id, ProjectID: "p1", Engine: dbaas.EnginePostgreSQL, Version: "18", Replicas: 1, CPU: 1, MemoryGiB: 1, StorageGiB: 1}
	application := dbaas.BuildApplication(cfg, spec, "svc", "", dbaas.BuildValues(cfg, spec))
	application["status"] = map[string]any{"health": map[string]any{"status": "Healthy"},
		"sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": application["spec"].(map[string]any)["source"]}}}
	api := &systemImageAPI{host: host, app: application, secrets: map[string]map[string][]byte{
		id + "-superuser": {"username": []byte("postgres"), "password": []byte("fixture")},
		id + "-app":       {"username": []byte("app"), "password": []byte("fixture"), "dbname": []byte("app")},
	}}
	svc := dbaas.NewWithAPI(api, cfg, "svc")
	locks := freshPG(t)
	svc.SetActionDB(locks)
	const list, on, off = "LIST_EXTENSIONS", "ENABLE_EXTENSION", "DISABLE_EXTENSION"
	call := func(action, database, name, wantError string, deps ...any) dbaas.Extensions {
		t.Helper()
		data := map[string]any{}
		if database != "" {
			data["database"] = database
		}
		if name != "" {
			data["name"] = name
		}
		if deps != nil {
			data["dependencies"] = deps
		}
		got, err := svc.Extensions(ctx, "p1", id, action, data)
		if wantError == "" {
			if err != nil || database != "" && got.Database != database {
				t.Fatalf("%s %q %q: database %q, error %v", action, database, name, got.Database, err)
			}
		} else {
			var refusal *httpx.HTTPError
			if !errors.As(err, &refusal) || !strings.Contains(err.Error(), wantError) {
				t.Fatalf("%s %q %q got %v, want %q", action, database, name, err, wantError)
			}
		}
		return got
	}
	get := func(state dbaas.Extensions, name string) dbaas.Extension {
		t.Helper()
		for _, e := range state.Extensions {
			if e.Name == name {
				return e
			}
		}
		t.Fatalf("%s not listed", name)
		return dbaas.Extension{}
	}
	call(list, "", "", "could not reach") // no CA, no unverified fallback
	api.secrets[id+"-ca"] = map[string][]byte{"ca.crt": []byte(certPEM(ca))}
	initial := call(list, "", "", "")
	if initial.Database != "app" || len(initial.Databases) != 3 || !slices.Contains(initial.Databases, other) || !slices.Contains(initial.Databases, "postgres") {
		t.Fatalf("logical databases: %q, selected %q", initial.Databases, initial.Database)
	}
	call(on, "template1", "vector", "not found")
	call(on, "app", "missing", "not found")
	for name, hold := range map[string]string{"pg_stat_statements": "Not available yet", "pgaudit": "Managed by CloudNativePG"} {
		if !strings.Contains(get(initial, name).Unavailable, hold) {
			t.Fatalf("%s offered without a preload", name)
		}
		call(on, "app", name, hold)
	}
	if !slices.Equal(get(initial, "earthdistance").Missing, []string{"cube"}) {
		t.Fatal("earthdistance did not name cube")
	}
	call(on, "app", "earthdistance", "cube")
	call(on, "app", "earthdistance", "do not match", "cube", "vector")
	if get(call(list, "app", "", ""), "cube").InstalledVersion != "" {
		t.Fatal("silent dependency install")
	}
	// A conflict on the second CREATE must roll back the first, too.
	exec(`CREATE DOMAIN earth AS integer`)
	call(on, "app", "earthdistance", "already exists", "cube")
	if get(call(list, "app", "", ""), "cube").InstalledVersion != "" {
		t.Fatal("dependency survived a failed install")
	}
	exec(`DROP DOMAIN earth`)
	state := call(on, "app", "earthdistance", "", "cube")
	for _, name := range []string{"earthdistance", "cube"} {
		if get(state, name).InstalledVersion == "" {
			t.Fatalf("missing %s after enable", name)
		}
	}
	for _, name := range []string{"vector", "pg_trgm", "uuid-ossp"} {
		e := get(call(on, "app", name, ""), name)
		if e.InstalledVersion == "" || e.InstalledVersion != e.DefaultVersion {
			t.Fatalf("after enable: %+v", e)
		}
	}
	exec(`CREATE TABLE sample (embedding vector(2)); INSERT INTO sample VALUES ('[1,2]')`)
	call(off, "app", "vector", "column embedding of table sample")
	var value string
	if err := app.QueryRow(ctx, `SELECT embedding::text FROM sample`).Scan(&value); err != nil || value != "[1,2]" {
		t.Fatalf("lost sample data: %q, %v", value, err)
	}
	if get(call(off, "app", "pg_trgm", ""), "pg_trgm").InstalledVersion != "" {
		t.Fatal("still enabled after disable")
	}
	if get(call(list, other, "", ""), "vector").InstalledVersion != "" || get(call(on, other, "pg_trgm", ""), "pg_trgm").InstalledVersion == "" ||
		get(call(list, "app", "", ""), "pg_trgm").InstalledVersion != "" {
		t.Fatal("catalogs were not independent")
	}

	release, ok, err := locks.TryAdvisoryLock(ctx, "database-image/svc/"+id)
	if err != nil || !ok {
		t.Fatalf("lock: %t, %v", ok, err)
	}
	defer release()
	call(on, "app", "pg_trgm", "in progress")
	for _, action := range []string{"UPGRADE", "RESTART"} {
		if err := svc.PatchDatabaseAction(ctx, id, action, nil); err == nil || !strings.Contains(err.Error(), "in progress") {
			t.Fatalf("%s: %v", action, err)
		}
	}
	release()
	exec(`BEGIN; LOCK pg_catalog.pg_extension IN SHARE MODE`)
	call(on, "app", "pg_trgm", "timed out")
	exec(`ROLLBACK`)
	exec(`CREATE FUNCTION pause_create() RETURNS event_trigger LANGUAGE plpgsql AS $$BEGIN PERFORM pg_sleep(15); END$$;
		CREATE EVENT TRIGGER pause ON ddl_command_start WHEN TAG IN ('CREATE EXTENSION') EXECUTE FUNCTION pause_create()`)
	call(on, "app", "pg_trgm", "timed out")
	exec(`CREATE OR REPLACE FUNCTION pause_create() RETURNS event_trigger LANGUAGE plpgsql AS $$BEGIN RAISE SQLSTATE '55000'; END$$`)
	call(on, "app", "pg_trgm", "Not available yet")
	exec(`DROP EVENT TRIGGER pause`)
	// Reopening the tab can hit another API replica.
	svc = dbaas.NewWithAPI(api, cfg, "svc")
	svc.SetActionDB(locks)
	if !strings.Contains(get(call(list, "", "", ""), "pg_trgm").Unavailable, "Not available yet") {
		t.Error("offered pg_trgm again after SQLSTATE 55000")
	}
	call(on, "app", "pg_trgm", "Not available yet")
	call(off, other, "pg_trgm", "")
	exec(`ALTER DATABASE ` + pgx.Identifier{other}.Sanitize() + ` OWNER TO app`)
	exec(`REVOKE CONNECT ON DATABASE postgres FROM PUBLIC`)
	delete(api.secrets, id+"-superuser")
	scoped := call(list, "app", "", "")
	if get(scoped, "pg_trgm").Unavailable != "" || get(scoped, "vector").Unavailable == "" || get(scoped, "uuid-ossp").Unavailable == "" {
		t.Fatal("wrong offers for app")
	}
	call(on, "app", "vector", "trusted")
	call(off, "app", "uuid-ossp", "owns")
	call(on, "app", "pg_trgm", "")
	call(off, "app", "pg_trgm", "")
	// Neither the bootstrap database nor postgres accepts this login.
	if _, err := setup.Exec(ctx, `ALTER DATABASE app ALLOW_CONNECTIONS false`); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(call(list, other, "", "").Databases, other) {
		t.Fatal("selected database not in its own catalog")
	}
	call(on, other, "pg_trgm", "")
	call(off, other, "pg_trgm", "")
	call(on, "template1", "pg_trgm", "not found")
	// The bootstrap database can be removed through SQL. A list still
	// works then, but a write must never silently move to another database.
	app.Close(ctx)
	api.secrets[id+"-superuser"] = map[string][]byte{"username": []byte("postgres"), "password": []byte("fixture")}
	if _, err := setup.Exec(ctx, `DROP DATABASE app`); err != nil {
		t.Fatal(err)
	}
	if got := call(list, "", "", ""); got.Database != "postgres" || slices.Contains(got.Databases, "app") {
		t.Fatalf("stale default database: %q, selected %q", got.Databases, got.Database)
	}
	call(on, "app", "pg_trgm", "not found")
	if api.applied != nil {
		t.Fatal("changed the Application")
	}
}

// The look into the logical databases before an option goes, and the state of one that is on, on a server that has the
// preloads of CloudNativePG.
func TestDatabaseStartupOptions(t *testing.T) {
	const image = "ghcr.io/cloudnative-pg/postgresql:18.7-standard-trixie@sha256:098d55e73d851849dc7eb0cc4d7f2c93c33c57696bcccccedbde746641e21b54"
	const id = "pc-d-abc12345"
	ctx := budgetAfterPull(t, image, 2*time.Minute)
	ca, key := certificate(t, &x509.Certificate{IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	leaf, leafKey := certificate(t, &x509.Certificate{DNSNames: []string{id + "-rw"}}, ca, key)
	der, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: image,
			Env:   map[string]string{"CRT": certPEM(leaf), "KEY": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))},
			Entrypoint: []string{"bash", "-ec", `umask 077; echo "$CRT" >/tmp/tls.crt; echo "$KEY" >/tmp/tls.key
echo fixture >/tmp/pw; initdb -D /tmp/pg --no-sync -U postgres --auth-local=trust --auth-host=scram-sha-256 --pwfile=/tmp/pw
echo 'hostssl all all all scram-sha-256' >> /tmp/pg/pg_hba.conf
exec postgres -D /tmp/pg -c listen_addresses='*' -c unix_socket_directories=/tmp -c ssl=on -c ssl_cert_file=/tmp/tls.crt -c ssl_key_file=/tmp/tls.key \
  -c shared_preload_libraries=pgaudit,pg_stat_statements -c 'extension_control_path=$system:/extensions/postgis/share' -c 'dynamic_library_path=$libdir:/extensions/postgis/lib'`},
			// A stand-in for the package: what the portal reads of it, not PostGIS.
			Files: []testcontainers.ContainerFile{
				{Reader: strings.NewReader("default_version = '3.7.1'\n"), ContainerFilePath: "/extensions/postgis/share/extension/postgis.control", FileMode: 0o644},
				{Reader: strings.NewReader("CREATE FUNCTION area() RETURNS int LANGUAGE sql AS 'SELECT 1';\n"), ContainerFilePath: "/extensions/postgis/share/extension/postgis--3.7.1.sql", FileMode: 0o644},
			},
			WaitingFor: wait.ForLog("database system is ready to accept connections"),
		}, Started: true,
	})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	host, err := c.ContainerIP(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dsn := "postgres://postgres:fixture@" + host + ":5432/"
	exec := func(database, sql string) {
		t.Helper()
		conn, err := pgx.Connect(ctx, dsn+database+"?sslmode=require")
		if err == nil {
			_, err = conn.Exec(ctx, sql)
			conn.Close(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("postgres", "CREATE DATABASE app")
	exec("app", "CREATE EXTENSION pg_stat_statements; CREATE EXTENSION pgaudit")

	cfg := dbaas.Config{ArgoNamespace: "argocd", ChartVersion: "0.8.0"}
	cfg.PostgresRuntime = map[string]dbaas.PostgresRuntimeOption{"pg_cron": {SQLVersion: "1.6", Image: "registry.example.org/cron@sha256:" + strings.Repeat("a", 64)}}
	spec := dbaas.DatabaseSpec{ID: id, ProjectID: "p1", Engine: dbaas.EnginePostgreSQL, Version: "18", Replicas: 1, CPU: 1, MemoryGiB: 1, StorageGiB: 1}
	values := dbaas.BuildValues(cfg, spec)
	values["backup"] = map[string]any{"enabled": true}
	pg := values["postgresql"].(map[string]any)
	pg["queryStatistics"], pg["pgaudit"] = true, true
	application := dbaas.BuildApplication(cfg, spec, "svc", "", values)
	application["status"] = map[string]any{"health": map[string]any{"status": "Healthy"},
		"sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": application["spec"].(map[string]any)["source"]}}}
	api := &startupOptionsAPI{systemImageAPI{host: host, app: application, secrets: map[string]map[string][]byte{
		id + "-superuser": {"username": []byte("postgres"), "password": []byte("fixture")},
		id + "-ca":        {"ca.crt": []byte(certPEM(ca))},
	}}}
	svc := dbaas.NewWithAPI(api, cfg, "svc")
	list, err := svc.Extensions(ctx, "p1", id, "LIST_EXTENSIONS", map[string]any{"database": "app"})
	if err != nil || list.Options["queryStatistics"] != "available" || list.Options["pgaudit"] != "available" {
		t.Fatalf("options %v, %v", list.Options, err)
	}
	set := func(data map[string]any, wantError string) {
		t.Helper()
		data["confirm"] = true
		want, err := dbaas.ParsePostgresOptions(data)
		if err != nil {
			t.Fatal(err)
		}
		api.applied = nil
		_, _, err = svc.SetPostgresOptions(ctx, "p1", id, want)
		if wantError == "" && (err != nil || api.applied == nil) || wantError != "" && (err == nil || !strings.Contains(err.Error(), wantError) || api.applied != nil) {
			t.Fatalf("%v: %v, want %q; wrote %v", data, err, wantError, api.applied != nil)
		}
	}
	off := func() map[string]any {
		return map[string]any{"options": map[string]any{"queryStatistics": false, "pgaudit": false}}
	}
	set(off(), "") // the views and event triggers of the extensions themselves do not count
	exec("app", "CREATE VIEW slow AS SELECT queryid FROM pg_stat_statements")
	set(off(), "query statistics in app")
	exec("app", "DROP VIEW slow; CREATE VIEW slow AS SELECT queryid FROM pg_stat_statements(false)")
	set(off(), "query statistics in app")
	exec("app", "DROP VIEW slow")
	exec("postgres", "ALTER DATABASE app ALLOW_CONNECTIONS false")
	set(off(), "cannot be checked")
	set(map[string]any{"options": map[string]any{"pg_cron": true}}, `there is no "app"`)
	exec("postgres", "ALTER DATABASE app ALLOW_CONNECTIONS true")
	set(map[string]any{"options": map[string]any{"pg_cron": true}, "cronDatabase": "template1"}, `there is no "template1"`)
	set(map[string]any{"options": map[string]any{"pg_cron": true}}, "")

	extension := func(action string) (dbaas.Extensions, error) {
		return svc.Extensions(ctx, "p1", id, action, map[string]any{"database": "app", "name": "postgis"})
	}
	if _, err := extension("ENABLE_EXTENSION"); err == nil || !strings.Contains(err.Error(), "not switched on") {
		t.Fatalf("enabled a package that the cluster does not ask for: %v", err)
	}
	gis := map[string]any{"sqlVersion": "3.7.1", "image": "registry.example.org/other@sha256:" + strings.Repeat("b", 64)}
	pg["extensions"] = map[string]any{"postgis": gis, "pg_cron": map[string]any{"sqlVersion": "1.6", "image": cfg.PostgresRuntime["pg_cron"].Image}}
	if _, err := extension("ENABLE_EXTENSION"); err == nil || !strings.Contains(err.Error(), "not on every instance") {
		t.Fatalf("enabled a package of another image: %v", err)
	}
	gis["image"] = gisImage
	list, err = extension("ENABLE_EXTENSION")
	if err != nil || list.Options["postgis"] != "available" || list.Options["pg_cron"] != "applying" ||
		!slices.ContainsFunc(list.Extensions, func(e dbaas.Extension) bool { return e.Name == "postgis" && e.InstalledVersion == "3.7.1" }) {
		t.Fatalf("options %v, %v", list.Options, err)
	}
	packages := func() map[string]any {
		return map[string]any{"options": map[string]any{"postgis": false, "pg_cron": false}}
	}
	set(packages(), "PostGIS in app")
	if _, err := extension("DISABLE_EXTENSION"); err != nil {
		t.Fatal(err)
	}
	set(packages(), "")
	exec("template1", `CREATE FUNCTION area() RETURNS trigger LANGUAGE c AS '$libdir/refint', 'check_primary_key'; UPDATE pg_proc SET probin = '$libdir/pg_cron' WHERE proname = 'area'`)
	set(packages(), "pg_cron in template1")
}

const gisImage = "registry.example.org/gis@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// startupOptionsAPI adds one ready instance and a completed backup.
type startupOptionsAPI struct{ systemImageAPI }

func (a *startupOptionsAPI) ListPods(context.Context, string, string) ([]map[string]any, error) {
	id := a.app["metadata"].(map[string]any)["name"].(string)
	return []map[string]any{{
		"metadata": map[string]any{"name": id + "-1", "labels": map[string]any{"cnpg.io/cluster": id, "cnpg.io/podRole": "instance", "cnpg.io/instanceRole": "primary"}},
		"spec": map[string]any{"volumes": []any{map[string]any{"name": "ext-postgis", "image": map[string]any{"reference": gisImage}}},
			"containers": []any{map[string]any{"name": "postgres", "image": "ghcr.io/cloudnative-pg/postgresql:18.7-standard-trixie",
				"volumeMounts": []any{map[string]any{"name": "ext-postgis", "mountPath": "/extensions/postgis"}}}}},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}},
			"containerStatuses": []any{map[string]any{"name": "postgres", "imageID": "sha256:1", "state": map[string]any{"running": map[string]any{}}}}},
	}}, nil
}

func (a *startupOptionsAPI) ListCRs(ctx context.Context, group, version, plural, ns, selector string) ([]map[string]any, error) {
	out, err := a.systemImageAPI.ListCRs(ctx, group, version, plural, ns, selector)
	if plural == "backups" {
		id := a.app["metadata"].(map[string]any)["name"].(string)
		return []map[string]any{{"metadata": map[string]any{"name": id + "-b"}, "spec": map[string]any{"cluster": map[string]any{"name": id}}, "status": map[string]any{"phase": "completed"}}}, nil
	}
	for _, c := range out {
		c["spec"] = map[string]any{"postgresql": map[string]any{"parameters": map[string]any{"pg_stat_statements.max": "5000", "pgaudit.log": "ddl,role"}}}
	}
	return out, err
}
