//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// Project metrics that are off make no table on a new site, and empty the one of a site that had them on.
func TestServerUseSwitch(t *testing.T) {
	ctx, log := t.Context(), slog.New(slog.DiscardHandler)
	db := timerDB(t)
	for _, table := range []string{"externalService", "project"} {
		if err := db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	repo := cloud.NewRepo(db)
	job := syncjob.New(project.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), nil), repo, log).
		WithNow(func() time.Time { return time.Unix(0, 0).UTC() }) // leave time for the save before the next tick
	wire := func(on bool) { wireServerUse(ctx, on, repo, job, log) }
	wire(false)
	var there bool
	if err := db.Pool.QueryRow(ctx, `SELECT to_regclass('server_use') IS NOT NULL`).Scan(&there); err != nil || there {
		t.Fatalf("a table on a site that never had them on: %v %v", there, err)
	}
	startup, cancel := context.WithCancel(ctx)
	cancel() // no database connection for the startup attempt
	wireServerUse(startup, true, repo, job, log)
	if _, err := job.RunPVEState(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveServerUse(ctx, []cloud.ServerUse{{ServiceID: "s", ExternalID: "1", UUID: "u", ProjectID: "p", At: time.Now(), VCPUs: 1, MaxMem: 1}}); err != nil {
		t.Fatal(err)
	}
	wire(true) // a restart keeps them
	if rows, err := repo.ServerUseOf(ctx, "p", []cloud.CloudResource{{Type: cloud.TypeServer, ServiceID: "s", ExternalID: "1"}}); err != nil || len(rows) != 1 {
		t.Fatalf("%d rows after a restart: %v", len(rows), err)
	}
	wire(false)
	if rows, err := repo.ServerUseOf(ctx, "p", []cloud.CloudResource{{Type: cloud.TypeServer, ServiceID: "s", ExternalID: "1"}}); err != nil || len(rows) != 0 {
		t.Fatalf("%d rows with the metrics off: %v", len(rows), err)
	}
}

// A relation of that name that the portal did not make keeps its rows, with the metrics off and on.
func TestServerUseLeavesOtherRelationsAlone(t *testing.T) {
	ctx, log := t.Context(), slog.New(slog.DiscardHandler)
	db := timerDB(t)
	repo := cloud.NewRepo(db)
	exec := func(sql string) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	const columns = `(service_id text, external_id text, uuid text NOT NULL, project_id text NOT NULL, at timestamptz NOT NULL,
		cpu double precision, vcpus double precision, mem bigint, maxmem bigint, uptime bigint`
	const row = `INSERT INTO server_use VALUES ('s', '1', 'u', 'p', now() - interval '1 day')`
	for name, sql := range map[string][2]string{
		"another table":     {`CREATE TABLE server_use (project_id text); INSERT INTO server_use VALUES ('p')`, `DROP TABLE server_use`},
		"an unlogged one":   {`CREATE UNLOGGED TABLE server_use (project_id text); INSERT INTO server_use VALUES ('p')`, `DROP TABLE server_use`},
		"a logged one":      {`CREATE TABLE server_use ` + columns + `, PRIMARY KEY (service_id, external_id)); ` + row, `DROP TABLE server_use`},
		"without its key":   {`CREATE UNLOGGED TABLE server_use ` + columns + `); ` + row, `DROP TABLE server_use`},
		"an updatable view": {`CREATE TABLE theirs (project_id text); INSERT INTO theirs VALUES ('p'); CREATE VIEW server_use AS SELECT * FROM theirs`, `DROP TABLE theirs CASCADE`},
	} {
		t.Run(name, func(t *testing.T) {
			exec(sql[0])
			defer exec(sql[1])
			for _, on := range []bool{false, true} {
				wireServerUse(ctx, on, repo, syncjob.New(nil, nil, nil, log), log)
				var n int
				if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM server_use`).Scan(&n); err != nil || n != 1 {
					t.Errorf("metrics on = %v: %d rows left: %v", on, n, err)
				}
			}
			if repo.EnsureServerUse(ctx) == nil {
				t.Error("taken for the portal's own table")
			}
		})
	}
}

// The name can go to another table while the portal runs, also while it waits for its lock. That table keeps its rows.
func TestServerUseReplaced(t *testing.T) {
	ctx := t.Context()
	db := timerDB(t)
	repo := cloud.NewRepo(db)
	sample := []cloud.ServerUse{{ServiceID: "s", ExternalID: "2", UUID: "u", ProjectID: "p", At: time.Now(), VCPUs: 1, MaxMem: 1}}
	for name, call := range map[string]struct {
		do      func() error
		refuses bool
	}{
		"clear":      {do: func() error { return repo.ClearServerUse(ctx) }},
		"ensure":     {do: func() error { return repo.EnsureServerUse(ctx) }, refuses: true},
		"save":       {do: func() error { return repo.SaveServerUse(ctx, sample) }, refuses: true},
		"empty save": {do: func() error { return repo.SaveServerUse(ctx, nil) }, refuses: true},
	} {
		for _, waits := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, waits %v", name, waits), func(t *testing.T) {
				if _, err := db.Pool.Exec(ctx, `DROP TABLE IF EXISTS server_use, server_use_old`); err != nil {
					t.Fatal(err)
				}
				if err := repo.EnsureServerUse(ctx); err != nil {
					t.Fatal(err)
				}
				tx, err := db.Pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(context.Background())
				// The same columns and key, but logged, and a row that the prune would take.
				if _, err := tx.Exec(ctx, `ALTER TABLE server_use RENAME TO server_use_old;
					CREATE TABLE server_use (LIKE server_use_old INCLUDING ALL);
					INSERT INTO server_use VALUES ('s', '1', 'u', 'p', now() - interval '1 day')`); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				if waits {
					go func() { done <- call.do() }()
					for waiting := false; !waiting; time.Sleep(5 * time.Millisecond) {
						if err := db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waiting); err != nil {
							t.Fatal(err)
						}
						select {
						case err := <-done:
							t.Fatalf("did not wait for the lock: %v", err)
						default:
						}
					}
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if !waits {
					done <- call.do()
				}
				if err := <-done; (err != nil) != call.refuses {
					t.Errorf("answer: %v", err)
				}
				var ids string
				if err := db.Pool.QueryRow(ctx, `SELECT string_agg(external_id, ',') FROM server_use`).Scan(&ids); err != nil || ids != "1" {
					t.Errorf("rows of the other table: %q %v", ids, err)
				}
			})
		}
	}
}
