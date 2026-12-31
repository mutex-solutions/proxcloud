//go:build integration

package integration

import (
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
