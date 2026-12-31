//go:build integration

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/message"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// Different provider rows and project users, but the same physical endpoint.
func runSharedSection(ctx context.Context, db *pgdoc.DB, section, endpoint, id string) error {
	if section == "rustfs" {
		es := externalservice.ExternalService{ID: id, Config: map[string]any{"provider": "rustfs", "adminApiUrl": endpoint},
			Secret: map[string]any{"adminAccessKey": "test", "adminSecretKey": "test"}}
		c, err := es.ObjectClient(ctx, "", "", "", id, db)
		if err != nil {
			return err
		}
		_, _, err = c.EnsureProjectUser(ctx, id)
		return err
	}
	ps, err := pve.NewService(pve.Config{APIURL: endpoint, TokenID: "test", Secret: "test"}, id, "pc-")
	if err != nil {
		return err
	}
	ps.WorkLocks = db
	return (&project.Handler{}).ReconcileWorkerFirewalls(ctx, ps, nil)
}

const waitingForSection = `SELECT EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND NOT granted)`

// Losing the seed transaction must roll back its inserts and release its advisory lock together.
func loseSectionLock(t *testing.T, db *pgdoc.DB) {
	t.Helper()
	var terminated bool
	err := db.Pool.QueryRow(t.Context(), `SELECT pg_terminate_backend(pid, 5000) FROM pg_locks
		WHERE database=(SELECT oid FROM pg_database WHERE datname=current_database())
		AND locktype='advisory' AND granted`).Scan(&terminated)
	if err != nil || !terminated {
		t.Fatalf("terminate lock connection: %t %v", terminated, err)
	}
}

func TestSharedProviderSections(t *testing.T) {
	// A second test process has its own workerFirewallMu and rustfsPolicyMu.
	// Two goroutines in one process would pass even without the database lock.
	if section := os.Getenv("TEST_SHARED_SECTION"); section != "" {
		dsn, err := io.ReadAll(os.Stdin)
		if err != nil {
			t.Fatal(err)
		}
		db, err := pgdoc.Connect(t.Context(), string(dsn))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close(context.Background())
		if err := runSharedSection(t.Context(), db, section, os.Getenv("TEST_SECTION_ENDPOINT"), "second"); err != nil {
			t.Fatal(err)
		}
		return
	}
	db := timerDB(t)
	for _, section := range []string{"firewall", "rustfs"} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/lost=%t", section, lost), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				entered, resume := make(chan struct{}, 2), make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "GET" { // RustFS user and policy writes
						return
					}
					entered <- struct{}{}
					select {
					case <-resume:
					case <-r.Context().Done():
						return
					case <-ctx.Done():
					}
					switch section {
					case "rustfs":
						fmt.Fprint(w, `{"policy":{"Statement":[]}}`)
					case "firewall":
						fmt.Fprint(w, `{"data":[]}`)
					}
				}))
				defer srv.Close()
				defer cancel()
				done := make(chan error, 2)
				awaitEntry := func() {
					t.Helper()
					select {
					case <-entered:
					case err := <-done:
						t.Fatalf("request returned before entering: %v", err)
					case <-ctx.Done():
						t.Fatal(ctx.Err())
					}
				}
				go func() { done <- runSharedSection(ctx, db, section, srv.URL, "first") }()
				awaitEntry()
				if lost {
					// Simulate a takeover while the first holder is inside a provider call.
					tag, err := db.Pool.Exec(ctx, `UPDATE "shedLock" SET doc = doc || '{"lockedBy":"peer"}'::jsonb
						WHERE doc->>'lockedBy' <> 'peer' AND (doc->>'lockUntil')::timestamptz > clock_timestamp()`)
					if err != nil || tag.RowsAffected() != 1 {
						t.Fatalf("replace active lease: %v, %v", tag, err)
					}
					select {
					case err := <-done:
						if err == nil || ctx.Err() != nil {
							t.Fatalf("lost lock did not interrupt work: %v", err)
						}
					case <-ctx.Done():
						t.Fatal("provider request outlived the lock")
					}
					return
				}
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSharedProviderSections$")
				cmd.Env = append(os.Environ(), "TEST_SHARED_SECTION="+section, "TEST_SECTION_ENDPOINT="+srv.URL+"/")
				// A site's own time limits must not let the second replica in.
				dsn, err := url.Parse(db.Pool.Config().ConnString())
				if err != nil {
					t.Fatal(err)
				}
				params := dsn.Query()
				params.Set("application_name", "section-peer")
				for _, name := range []string{"lock_timeout", "statement_timeout", "transaction_timeout"} {
					params.Set(name, "250ms")
				}
				dsn.RawQuery = params.Encode()
				cmd.Stdin = strings.NewReader(dsn.String())
				go func() {
					out, err := cmd.CombinedOutput()
					if err != nil {
						err = fmt.Errorf("second replica: %w: %s", err, out)
					}
					done <- err
				}()
				waitInviteDB(t, db, `SELECT EXISTS (SELECT FROM pg_stat_activity
					WHERE application_name='section-peer' AND query LIKE 'INSERT INTO "shedLock"%')`)
				time.Sleep(600 * time.Millisecond) // past its lock_timeout
				if len(entered) != 0 {
					t.Fatal("second replica reached the provider while the first was inside")
				}
				close(resume)
				for range 2 {
					if err := <-done; err != nil {
						t.Error(err)
					}
				}
				if len(entered) != 1 {
					t.Fatal("second replica never reached the provider after release")
				}
			})
		}
	}
}

func TestSharedTemplateSeed(t *testing.T) {
	db := timerDB(t)
	peer := invitePeer(t, db, true)
	if err := db.C("messageTemplate").Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost=%t", lost), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if _, err := db.Pool.Exec(ctx, `TRUNCATE "messageTemplate"`); err != nil {
				t.Fatal(err)
			}
			op := message.SystemTemplates()[0]
			op.MessageTitle, op.Disabled = "operator edit", true
			if err := message.NewRepo(db).Create(ctx, &op); err != nil {
				t.Fatal(err)
			}
			// Hold the first INSERT after its existence check, but let a second reader through.
			tx, err := db.Pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(ctx, `LOCK TABLE "messageTemplate" IN SHARE MODE`); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{}, 2)
			seed := func(d *pgdoc.DB) {
				message.SeedSystemTemplates(ctx, message.NewRepo(d), nil)
				done <- struct{}{}
			}
			const inserts = ` FROM pg_locks WHERE relation='"messageTemplate"'::regclass AND mode='RowExclusiveLock' AND NOT granted`
			go seed(db)
			waitInviteDB(t, db, `SELECT count(*)=1`+inserts)
			if lost {
				loseSectionLock(t, db)
			}
			go seed(peer)
			if lost {
				waitInviteDB(t, db, `SELECT count(*)=1`+inserts)
			} else {
				waitInviteDB(t, db, waitingForSection)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			<-done
			<-done
			var total, keys int
			if err := db.Pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT doc->>'key') FROM "messageTemplate"`).Scan(&total, &keys); err != nil {
				t.Fatal(err)
			}
			if keys != len(message.SystemTemplates()) || total != keys {
				t.Fatalf("%d templates, %d distinct keys, lost=%t", total, keys, lost)
			}
			if got, err := message.NewRepo(db).ByKey(ctx, op.Key); err != nil || got == nil || got.ID != op.ID || got.MessageTitle != op.MessageTitle || !got.Disabled {
				t.Fatalf("operator template changed: %+v, %v", got, err)
			}
		})
	}
}

// Template and customer uploads share one provider lease across API replicas.
func TestPGUploadLock(t *testing.T) {
	db := timerDB(t)
	customer := &pve.Service{ServiceID: "s", WorkLocks: db}
	template := &pve.Service{ServiceID: "s", FirewallLock: lock.New(invitePeer(t, db, false)).HoldWork}
	work, release, err := customer.LockImportUpload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, _, err := template.LockImportUpload(t.Context()); err == nil {
		t.Fatal("template acquired the customer's upload lock")
	}
	template.ServiceID = "other"
	_, other, err := template.LockImportUpload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	other()
	release()
	if work.Err() == nil {
		t.Fatal("released upload can still write")
	}
	template.ServiceID = "s"
	_, after, err := template.LockImportUpload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	after()
}

func TestSectionsLeaveAdvisorySlots(t *testing.T) {
	db := timerDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for i := range 4 {
		_, release, err := lock.New(db).HoldSection(ctx, fmt.Sprintf("section:%d", i))
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	for i := range 8 {
		release, ok, err := db.TryAdvisoryLock(ctx, fmt.Sprintf("ordinary:%d", i))
		if err != nil || !ok {
			t.Fatalf("ordinary slot %d: %v %v", i, ok, err)
		}
		defer release()
	}
}
