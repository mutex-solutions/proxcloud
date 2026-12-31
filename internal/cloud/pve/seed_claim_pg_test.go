//go:build integration

package pve

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A backup and a restore can take hours. The seeds of the provider's other servers go on meanwhile, the pin that keeps this
// server's old CDs is there before Proxmox is asked, and a claim that another process left stops neither.
func TestBackupAndRestoreLeaveTheProvidersSeedsFree(t *testing.T) {
	db := holderPG(t)
	repo := NewSeedArtifactRepo(db)
	for _, action := range []string{"backup", "restore"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			b := newBackupCluster(t)
			b.s.SeedArtifacts = repo
			asked := false
			b.requestHook = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || r.URL.Path != "/api2/json/nodes/pve1/vzdump" && r.URL.Path != "/api2/json/nodes/pve1/qemu" {
					return false
				}
				asked = true
				if pinned, err := repo.recoveryPinned(ctx, "svc", "101"); err != nil || !pinned {
					t.Errorf("Proxmox was asked without the recovery pin: %v", err)
				}
				other, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if err := repo.Locked(other, "svc", func(context.Context) error { return nil }); err != nil {
					t.Errorf("another server's seed waits for the %s: %v", action, err)
				}
				return false
			}
			run := func() error {
				if action == "restore" {
					return restoreOld(b)
				}
				return b.s.CreateServerBackup(ctx, "p1", "101", "nas-backup", goodStore, 10)
			}
			if err := run(); err != nil || !asked {
				t.Fatalf("%s: %v, asked %v", action, err, asked)
			}
			b.requestHook = nil
			if err := repo.operations.Upsert(ctx, "svc", pgdoc.M{"claim": "left", "serviceId": "svc", "startedAt": time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if err := run(); err != nil {
				t.Fatalf("%s beside a claim that was left: %v", action, err)
			}
			if _, err := repo.operations.DeleteByID(ctx, "svc"); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.pins.DeleteByID(ctx, "svc:101"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The sync ends a claim whose process is gone, as an earlier version left it during a backup, and no other one.
func TestSyncEndsADeadSeedClaim(t *testing.T) {
	db := holderPG(t)
	repo := NewSeedArtifactRepo(db)
	s := &Service{ServiceID: "svc", SeedArtifacts: repo}
	old := time.Now().UTC().Add(-time.Hour)
	for _, tc := range []struct {
		name  string
		row   pgdoc.M
		write pgdoc.M // a write to a CD without a known end
		held  bool
		ends  bool
	}{
		{name: "left by an earlier version", row: pgdoc.M{"startedAt": old}, ends: true},
		{name: "left by this version", row: pgdoc.M{"startedAt": old, "owner": ""}, ends: true},
		{name: "beside another claim's open write", row: pgdoc.M{"startedAt": old, "owner": ""}, write: pgdoc.M{"claim": "other"}, ends: true},
		{name: "with an open write", row: pgdoc.M{"startedAt": old, "owner": ""}, write: pgdoc.M{"claim": "left"}},
		{name: "just begun", row: pgdoc.M{"startedAt": time.Now().UTC(), "owner": ""}},
		{name: "of a rebuild", row: pgdoc.M{"startedAt": old, "owner": "rebuild:1"}},
		{name: "its process holds the lock", row: pgdoc.M{"startedAt": old, "owner": ""}, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tc.row["claim"], tc.row["serviceId"] = "left", "svc"
			if err := repo.operations.Upsert(ctx, "svc", tc.row); err != nil {
				t.Fatal(err)
			}
			if err := repo.col.Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if tc.write != nil {
				tc.write["serviceId"], tc.write["mutationPending"], tc.write["state"] = "svc", true, "prepared"
				if err := repo.col.Upsert(ctx, "a", tc.write); err != nil {
					t.Fatal(err)
				}
				defer func() { _, _ = repo.col.DeleteByID(context.Background(), "a") }()
			}
			sync := func() error { return s.ReconcileSeedUploads(ctx) }
			if tc.held {
				if _, err := db.WithAdvisoryLock(ctx, "pve-seed:svc", false, sync); err != nil {
					t.Fatal(err)
				}
			} else if err := sync(); err != nil {
				t.Fatal(err)
			}
			if left, err := repo.operations.Exists(ctx, pgdoc.M{"serviceId": "svc"}); err != nil || left == tc.ends {
				t.Fatalf("the claim is left: %v, want %v, %v", left, !tc.ends, err)
			}
		})
	}
}
