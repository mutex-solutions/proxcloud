package platformlife

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestVaultJobsHealth(t *testing.T) {
	_, _, m, head := vaultJournalFixture(t)
	r := vaultJobRecord{ID: m.InstallationID, ClusterID: m.ClusterID, SealID: m.SealID, Head: head, LastGood: m, LastGoodHead: head}
	if h := r.health(m.TakenAt.Add(vaultBackupInterval-vaultScanInterval-time.Second), true); h.Due || h.Warn || h.Critical {
		t.Fatalf("fresh: %+v", h)
	}
	if h := r.health(m.TakenAt.Add(vaultBackupInterval-vaultScanInterval), true); !h.Due || h.Warn || h.Critical || h.Reason != "" {
		t.Fatalf("scheduled before warning: %+v", h)
	}
	if h := r.health(m.TakenAt.Add(vaultBackupInterval), true); !h.Due || !h.Warn || h.Critical || h.Reason != "overdue" {
		t.Fatalf("due: %+v", h)
	}
	if h := r.health(m.TakenAt.Add(2*vaultBackupInterval), true); !h.Critical {
		t.Fatalf("critical: %+v", h)
	}
	if h := r.health(m.TakenAt.Add(-time.Second), true); !h.Critical {
		t.Fatalf("future receipt: %+v", h)
	}
	if h := r.health(m.TakenAt, false); !h.Warn || h.Reason != "maintenance_disabled" {
		t.Fatalf("disabled: %+v", h)
	}
	r.Failure = "space_unavailable"
	if h := r.health(m.TakenAt, true); !h.Warn || h.Critical || h.Reason != r.Failure {
		t.Fatalf("first failure: %+v", h)
	}
	r.Pending = &VaultFenceEntry{Action: "genesis"}
	if h := r.health(m.TakenAt, true); !h.Critical || h.Reason != "access_closed" {
		t.Fatalf("unsettled journal: %+v", h)
	}
	if _, id, err := pgdoc.Marshal(&r); err != nil || id != m.InstallationID {
		t.Fatalf("protected record not keyed by installation: %q, %v", id, err)
	}
}

func TestVaultJobsSnapshotKeepsLastGood(t *testing.T) {
	_, _, old, head := vaultJournalFixture(t)
	r := vaultJobRecord{ID: old.InstallationID, ClusterID: old.ClusterID, SealID: old.SealID, Head: head, LastGood: old, LastGoodHead: head}
	disk := r
	ctx := t.Context()
	save := func(_ context.Context, r *vaultJobRecord) error { disk = *r; return nil }
	now := time.Now().UTC()
	if err := r.runSnapshot(ctx, now, true, save, func(_ context.Context, _ *vaultJobRecord) (VaultSnapshot, error) {
		if !disk.Attempting || disk.LastGood != old || !disk.LastAttempt.Equal(now) {
			t.Fatal("capture ran before durable attempt marker")
		}
		return VaultSnapshot{}, ErrVaultSpace
	}); err != ErrVaultSpace || disk.Attempting || disk.LastGood != old || disk.Failure != "space_unavailable" {
		t.Fatalf("failed capture corrupted receipt: %v", err)
	}
	archive := snapshotArchive(t, 1024, true)
	capture := func(ctx context.Context, _ *vaultJobRecord) (VaultSnapshot, error) {
		b, _ := testVaultBackup(t, "")
		return b.Save(ctx, archive, "reader", r.ClusterID, 1<<20, roomForSnapshot)
	}
	if err := r.runSnapshot(ctx, time.Now().UTC(), true, save, capture); err != nil || !disk.LastGood.TakenAt.After(old.TakenAt) || disk.LastGoodHead != head || disk.Failure != "" || disk.Attempting {
		t.Fatalf("verified capture not committed: %v", err)
	}
	if len(disk.Captures) != 1 || disk.Captures[0] != (vaultCapture{old, true}) {
		t.Fatal("replaced last good copy not kept for the retention window")
	}
	last := disk.LastGood
	failedCommit := func(ctx context.Context, r *vaultJobRecord) error {
		if !r.Attempting {
			return ErrVaultJobsState
		}
		return save(ctx, r)
	}
	if err := r.runSnapshot(ctx, time.Now().UTC(), true, failedCommit, capture); err != ErrVaultJobsState || disk.LastGood != last || !disk.Attempting {
		t.Fatalf("failed commit published receipt: %v", err)
	}
	if err := disk.runSnapshot(ctx, time.Now().UTC(), true, save, func(context.Context, *vaultJobRecord) (VaultSnapshot, error) {
		t.Fatal("overlapping retry started")
		return VaultSnapshot{}, nil
	}); err != ErrVaultBusy {
		t.Fatalf("in-flight retry was not blocked: %v", err)
	}
}

func TestVaultJobsPendingFenceAndVerifiedPrefix(t *testing.T) {
	b, _, m, head := vaultJournalFixture(t)
	e := deletionEntry()
	r := vaultJobRecord{ID: m.InstallationID, ClusterID: m.ClusterID, SealID: m.SealID, Head: head, Pending: &e}
	ctx := t.Context()
	appendEntry := func() (VaultJournalHead, error) { return b.AppendFence(ctx, m.ClusterID, r.Head, e) }
	for _, applyFails := range []bool{true, false} {
		err := r.finishFence(ctx, e, appendEntry, func() error {
			if applyFails {
				return errors.New("private diagnostic")
			}
			return nil
		}, func(context.Context, *vaultJobRecord) error { return ErrVaultJobsState })
		if err == nil || r.Head != head || !r.closed() {
			t.Fatal("unsettled decision opened access or advanced the head", err)
		}
	}
	if err := r.finishFence(ctx, e, appendEntry, func() error { return nil }, func(context.Context, *vaultJobRecord) error { return nil }); err != nil || r.closed() || r.Head.Sequence != head.Sequence+1 {
		t.Fatal("identical pending decision did not settle", err)
	}
	if err := b.walkFence(ctx, m.ClusterID, r.Head, head, ignoreVaultFence); err != nil {
		t.Fatal("suffix did not extend protected prefix", err)
	}
	head.SHA256 = strings.Repeat("0", 64)
	if err := b.walkFence(ctx, m.ClusterID, r.Head, head, ignoreVaultFence); err != ErrVaultJournal {
		t.Fatal("accepted a different history under the higher head", err)
	}
}

func TestVaultJobsRestoreNeverReopensOrRetries(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		post        error
		action      VaultRecoveryAction
		saveFinal   bool
	}{
		{"doubt", vaultRecoveryUncertain, ErrVaultRestoreUncertain, "", true},
		{"refused", vaultRecoveryStopped, ErrVaultRestore, "", true},
		{"both rolled back", string(VaultOwnerReview), nil, VaultOwnerReview, true},
		{"replay needed", string(VaultReplayJournal), nil, VaultReplayJournal, true},
		{"grants need rebuild", string(VaultRebuildGrants), nil, VaultRebuildGrants, true},
		{"lost database session", vaultRecoveryPosting, nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, m, head := vaultJournalFixture(t)
			r := vaultJobRecord{Head: head, LastGood: m, Recovery: vaultRecovery{Phase: VaultRecoveryReady, Source: m}}
			var disk vaultJobRecord
			save := func(_ context.Context, s *vaultJobRecord) error {
				if s.Recovery.Phase != vaultRecoveryPosting && !tc.saveFinal {
					return ErrVaultJobsState
				}
				disk = *s
				return nil
			}
			calls := 0
			post := func() error {
				calls++
				if disk.Recovery.Phase != vaultRecoveryPosting || !disk.closed() || disk.Recovery.SnapshotVersion != m.Version {
					t.Fatal("POST without a durable fence")
				}
				return tc.post
			}
			next := func() VaultRecoveryAction {
				if !tc.saveFinal {
					return VaultRebuildGrants
				}
				return tc.action
			}
			action, err := r.restore(t.Context(), save, post, next)
			want := tc.post
			if !tc.saveFinal {
				want = ErrVaultRestoreUncertain
			}
			if err != want || action != tc.action || disk.Recovery.Phase != tc.phase || !disk.closed() {
				t.Fatalf("action: %s, phase: %s, error: %v", action, disk.Recovery.Phase, err)
			}
			if _, err := disk.restore(t.Context(), save, post, next); err != ErrVaultAccessClosed || calls != 1 {
				t.Fatal("terminal fence retried target", err, calls)
			}
		})
	}
}

func TestVaultAdmissionDuringApply(t *testing.T) {
	in, _, _, _ := vaultWorkloadFixture(t)
	in.Status.Phase, in.LastRunID = PhaseApplying, "apply"
	in.Status.BOM = &BOMRef{Release: "installed", SHA256: strings.Repeat("a", 64)}
	run := Run{ID: in.LastRunID, InstallationID: in.ID, Kind: RunApply, FromPhase: PhaseReady, BOM: *in.Status.BOM}
	if !in.vaultRunAllowsAccess(&run) || in.vaultRunAllowsAccess(nil) {
		t.Fatal("only an identified same-release apply should allow admission")
	}
	for _, change := range []func(*Run){
		func(r *Run) { r.Kind = RunRemove }, func(r *Run) { r.ID = "other" }, func(r *Run) { r.DeleteData = true },
		func(r *Run) { r.BOM.SHA256 = "changed" }, func(r *Run) { r.FromBOM = in.Status.BOM }, func(r *Run) { r.FromPhase = PhaseFailed },
	} {
		unsafe := run
		change(&unsafe)
		if in.vaultRunAllowsAccess(&unsafe) {
			t.Fatalf("unsafe run admitted: %+v", unsafe)
		}
	}
	in.Status.TargetBOM = in.Status.BOM
	if in.vaultRunAllowsAccess(&run) {
		t.Fatal("upgrade admitted")
	}
}
