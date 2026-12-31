//go:build integration

package platformlife

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestVaultAdmissionDuringSnapshotAndRecovery(t *testing.T) {
	ctx := t.Context()
	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("vault"), tcpostgres.WithUsername("fixture"), tcpostgres.WithPassword("fixture"), tcpostgres.BasicWaitStrategies(),
		testcontainers.CustomizeRequest(testcontainers.GenericContainerRequest{ContainerRequest: testcontainers.ContainerRequest{Name: "vault-admission-" + pgdoc.NewID()}}))
	if err != nil {
		t.Fatal(err)
	}
	defer testcontainers.TerminateContainer(pg)
	dsn, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	s := NewStore(db, nil)
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	in, r := vaultAdmissionFixture(t)
	if _, err := s.installations().InsertOne(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := s.vaultJobs().InsertOne(ctx, r); err != nil {
		t.Fatal(err)
	}
	anchor := anchorFixture(t)
	if err := anchor.prepareIndependentVaultAnchor(in.ID, r.ClusterID, r.SealID); err != nil {
		t.Fatal(err)
	}
	if err := anchor.Advance(ctx, in.ID, r.ClusterID, r.SealID, VaultJournalHead{}, r.Head); err != nil {
		t.Fatal(err)
	}
	jobs := NewVaultJobs(s, true, nil, anchor)
	waitForLocks := func(t *testing.T, want int) {
		t.Helper()
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for {
			var waiting int
			if err := db.Pool.QueryRow(wait, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted`).Scan(&waiting); err != nil {
				t.Fatalf("waiting for %d advisory lock waiters: %v", want, err)
			}
			if waiting >= want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Run("project waiters leave ordinary locks and snapshots available", func(t *testing.T) {
		const key = "vault:project-0"
		var group sync.WaitGroup
		defer group.Wait()
		// Hold the key on the primary pool so all eight waiting sessions queue.
		err := db.WithTx(ctx, func(tx context.Context) error {
			if err := db.LockXact(tx, key); err != nil {
				return err
			}
			for range 12 {
				group.Go(func() {
					if err := db.WithAdvisoryLockWait(ctx, key, false, 5*time.Second, func(context.Context) error { return nil }); err != nil {
						t.Error("project lock", err)
					}
				})
			}
			waitForLocks(t, 8)
			taken := false
			err := db.WithTryAdvisoryLock(ctx, "runner-vm:unrelated", func(context.Context) error {
				taken = true
				return nil
			})
			if err != nil || !taken {
				t.Error("unrelated lock unavailable", err)
			}
			// The current receipt is fresh: take the job lock, but skip transfer.
			return jobs.RunSnapshot(ctx, in.ID, false)
		})
		if err != nil {
			t.Fatal("snapshot lock unavailable", err)
		}
	})
	read := func(ctx context.Context, use func(string, string) error) error {
		return jobs.WithVaultMetadata(ctx, in.ID, in.Status.Providers.Vault, in.ServiceID, r.Site.Region, use)
	}
	// Exercise the actual job marker, nested project and shared regional
	// locks and both witness checks without a live Bao server or bucket.
	err = s.withVaultJob(ctx, in.ID, vaultTransfer, func(transfer context.Context, _ *Installation, job *vaultJobRecord) error {
		return job.runSnapshot(transfer, time.Now().UTC(), true, s.saveVaultJob, func(context.Context, *vaultJobRecord) (VaultSnapshot, error) {
			var group sync.WaitGroup
			entered, release := make(chan struct{}, 20), make(chan struct{})
			start := func(project int) {
				group.Go(func() {
					err := db.WithAdvisoryLockWait(ctx, fmt.Sprintf("vault:project-%d", project), false, 5*time.Second, func(locked context.Context) error {
						return read(locked, func(cluster, seal string) error {
							entered <- struct{}{}
							<-release
							if cluster != r.ClusterID || seal != r.SealID {
								return ErrVaultAccessClosed
							}
							return nil
						})
					})
					if err != nil {
						t.Errorf("read during transfer: %v", err)
					}
				})
			}
			for i := range 2 {
				start(i)
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					close(release)
					group.Wait()
					t.Fatal("projects could not read concurrently")
				}
			}
			for i := range 18 {
				start(i % 2)
			}
			close(release)
			group.Wait()
			return VaultSnapshot{}, ErrVaultSpace
		})
	})
	if err != ErrVaultSpace {
		t.Fatal("expected simulated transfer failure", err)
	}

	// Admission during an unrelated Apply is tied to its exact run and BOM.
	in.Status.Phase, in.LastRunID = PhaseApplying, "apply"
	in.Status.BOM = &BOMRef{Release: "installed", SHA256: r.Head.SHA256}
	run := &Run{ID: in.LastRunID, InstallationID: in.ID, Kind: RunApply, State: RunRunning, FromPhase: PhaseReady, BOM: *in.Status.BOM}
	if err := s.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := s.installations().Upsert(ctx, in.ID, in); err != nil {
		t.Fatal(err)
	}
	if err := read(ctx, func(string, string) error { return nil }); err != nil {
		t.Fatal("read during unrelated apply", err)
	}
	run.State, in.Status.Phase = RunSucceeded, PhaseReady
	if err := s.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := s.installations().Upsert(ctx, in.ID, in); err != nil {
		t.Fatal(err)
	}

	// A recovery writer must wait for the read. An external fence set during
	// that read must still suppress the result before the portal enters recovery.
	var recovery chan error
	err = read(ctx, func(cluster, seal string) error {
		if _, err := anchor.FenceRecovery(ctx, in.ID, cluster, seal, restoreFixtureCase); err != nil {
			t.Fatal(err)
		}
		recovery = make(chan error, 1)
		go func() { recovery <- jobs.BeginVaultRecovery(ctx, in.ID, restoreFixtureCase) }()
		waitForLocks(t, 1)
		return nil
	})
	if recovery == nil || err != ErrVaultAccessClosed {
		t.Fatal("read did not reach the request-end fence", err)
	}
	if err := <-recovery; err != nil {
		t.Fatal(err)
	}
	if err := read(ctx, func(string, string) error { t.Fatal("read during recovery"); return nil }); err != ErrVaultAccessClosed {
		t.Fatal("case did not close access", err)
	}
}
