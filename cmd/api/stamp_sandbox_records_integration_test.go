//go:build integration

package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A start on the data of an older release writes the sandbox provider into its API keys and templates, also on a site whose
// job scheduler is off. One that cannot do it says so and goes on.
func TestStampSandboxRecordsAtTheStart(t *testing.T) {
	pg, err := tcpostgres.Run(t.Context(), "postgres:17-alpine", tcpostgres.WithDatabase("f"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pg) })
	dsn, err := pg.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	svc := project.NewService(project.NewRepo(db), org.NewRepo(db), billing.NewRepo(db), user.NewRepo(db), nil)
	h := project.NewHandler(svc, nil, nil, nil, nil, nil, nil, externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")), nil, nil, "")
	tables := []string{"sandbox_api_keys", "sandbox_templates"}
	h.SetSandboxKeys(db.C(tables[0]))
	h.SetSandboxTemplates(db.C(tables[1]))
	insert := func(table string, row pgdoc.M) {
		t.Helper()
		if _, err := db.C(table).InsertOne(t.Context(), row); err != nil {
			t.Fatal(err)
		}
	}
	insert("externalService", pgdoc.M{"_id": "sbx", "name": "sbx", "type": externalservice.TypeCloud, "config": pgdoc.M{"provider": "sandbox"}})
	insert("project", pgdoc.M{"_id": "p", "name": "p", "services": []any{pgdoc.M{"serviceId": "sbx"}}})
	for _, table := range tables {
		insert(table, pgdoc.M{"_id": "x", "projectId": "p"})
	}
	var said strings.Builder
	log := slog.New(slog.NewTextHandler(&said, nil))
	stampSandboxRecords(h.StampSandboxRecords, log)
	for _, table := range tables {
		var row struct{ ServiceID string }
		if _, err := db.C(table).Get(t.Context(), "x", &row); err != nil || row.ServiceID != "sbx" {
			t.Errorf("%s: %+v %v", table, row, err)
		}
	}
	if said.Len() > 0 {
		t.Errorf("a good start: %s", said.String())
	}
	if _, err := db.Pool.Exec(t.Context(), `CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'read only'; END $$;
		CREATE TRIGGER no BEFORE UPDATE ON sandbox_api_keys FOR EACH ROW EXECUTE FUNCTION no()`); err != nil {
		t.Fatal(err)
	}
	insert(tables[0], pgdoc.M{"_id": "y", "projectId": "p"})
	stampSandboxRecords(h.StampSandboxRecords, log)
	if !strings.Contains(said.String(), "read only") {
		t.Errorf("a failed one says nothing: %q", said.String())
	}
}
