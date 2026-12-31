package platformlife

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type isolatedTarget struct {
	calls int
	mode  string
	data  bytes.Buffer
}

func (t *isolatedTarget) RestoreSnapshot(_ context.Context, token string, r io.Reader, size int64) error {
	t.calls++
	if token != "temporary" {
		return errors.New("wrong authority")
	}
	if t.mode == "accepted early" {
		return nil
	}
	buf := make([]byte, 31)
	n, err := io.CopyBuffer(struct{ io.Writer }{&t.data}, r, buf)
	if n != size || err != nil || t.mode == "lost response" {
		return errors.New("private diagnostic")
	}
	return nil
}

func restoreFixture(t *testing.T) (*VaultBackup, *snapshotStoreFake, VaultSnapshot, VaultRestoreProof) {
	t.Helper()
	b, store := testVaultBackup(t, "")
	archive := snapshotArchive(t, 4000, true)
	m, err := b.Save(t.Context(), archive, "reader", testVaultCluster, 1<<20, roomForSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	return b, store, m, VaultRestoreProof{ClusterID: testVaultCluster, SealID: m.SealID, ServerVersion: m.ServerVersion,
		OldVolumeUID: "00000000-0000-4000-a000-123456789abc", TargetVolumeUID: "00000000-0000-4000-a000-123456789abd",
		RecoveryKitChecked: true, SourceFenced: true, TargetIsolated: true, ChangesFrozen: true, MaxBytes: 1 << 20}
}

func TestVaultRestoreIsolated(t *testing.T) {
	b, store, m, p := restoreFixture(t)
	target := &isolatedTarget{}
	if err := b.restoreIsolated(t.Context(), m, p, target, "temporary", nil); err != ErrVaultRestore || target.calls != 0 {
		t.Fatal("restored without independent dispatch guard", err)
	}
	if err := b.restoreIsolated(t.Context(), m, p, target, "temporary", fixtureRestorePermit); err != nil {
		t.Fatal(err)
	}
	if target.calls != 1 || !bytes.Equal(target.data.Bytes(), store.buf.Bytes()) || store.reads != 3 {
		t.Error("restore did not stream exactly the verified object version once")
	}
}

func fixtureRestorePermit(context.Context) error { return nil }

func TestVaultRestoreChecksBeforeTarget(t *testing.T) {
	for name, mutate := range map[string]func(*VaultSnapshot, *VaultRestoreProof){
		"wrong installation":   func(m *VaultSnapshot, _ *VaultRestoreProof) { m.InstallationID = "pi-00000000" },
		"other region":         func(_ *VaultSnapshot, p *VaultRestoreProof) { p.ClusterID = p.OldVolumeUID },
		"different generation": func(_ *VaultSnapshot, p *VaultRestoreProof) { p.SealID = "generation-2" },
		"wrong pin":            func(m *VaultSnapshot, _ *VaultRestoreProof) { m.ServerVersion = "other" },
		"wrong member":         func(m *VaultSnapshot, _ *VaultRestoreProof) { m.Voter = "other" },
		"same disk":            func(_ *VaultSnapshot, p *VaultRestoreProof) { p.TargetVolumeUID = p.OldVolumeUID },
		"unverified kit":       func(_ *VaultSnapshot, p *VaultRestoreProof) { p.RecoveryKitChecked = false },
		"old cluster live":     func(_ *VaultSnapshot, p *VaultRestoreProof) { p.SourceFenced = false },
		"target exposed":       func(_ *VaultSnapshot, p *VaultRestoreProof) { p.TargetIsolated = false },
		"writes enabled":       func(_ *VaultSnapshot, p *VaultRestoreProof) { p.ChangesFrozen = false },
		"oversize":             func(m *VaultSnapshot, p *VaultRestoreProof) { p.MaxBytes = m.Size - 1 },
		"unversioned":          func(m *VaultSnapshot, _ *VaultRestoreProof) { m.Version = "null" },
		"other object":         func(m *VaultSnapshot, _ *VaultRestoreProof) { m.Object = "../unrelated" },
		"checksum":             func(m *VaultSnapshot, _ *VaultRestoreProof) { m.SHA256 = strings.Repeat("a", 64) },
	} {
		t.Run(name, func(t *testing.T) {
			b, store, m, p := restoreFixture(t)
			mutate(&m, &p)
			target := &isolatedTarget{}
			if err := b.restoreIsolated(t.Context(), m, p, target, "temporary", fixtureRestorePermit); err != ErrVaultRestore || target.calls != 0 {
				t.Error("restore touched target before proof")
			}
			if name != "checksum" && store.reads != 1 {
				t.Error("read object before validating manifest and custody")
			}
		})
	}
}

func TestVaultRestoreNeverRetriesAmbiguousCompletion(t *testing.T) {
	for _, mode := range []string{"accepted early", "lost response", "changed on restore"} {
		t.Run(mode, func(t *testing.T) {
			b, store, m, p := restoreFixture(t)
			store.mode = mode
			target := &isolatedTarget{mode: mode}
			if err := b.restoreIsolated(t.Context(), m, p, target, "temporary", fixtureRestorePermit); err != ErrVaultRestoreUncertain || target.calls != 1 {
				t.Error("unexpected restore retry or success")
			}
			if mode == "changed on restore" && int64(target.data.Len()) >= m.Size {
				t.Error("sent complete changed snapshot")
			}
		})
	}
}

func TestVaultRestoreRollbackDecision(t *testing.T) {
	for _, tc := range []struct {
		state VaultFenceState
		next  VaultRecoveryAction
	}{
		{VaultFenceState{}, VaultOwnerReview},
		{VaultFenceState{JournalVerified: true, PortalSequence: 3, JournalSequence: 3}, VaultOwnerReview},
		{VaultFenceState{PortalUntouched: true, JournalVerified: true, PortalSequence: 4, JournalSequence: 3}, VaultOwnerReview},
		{VaultFenceState{JournalUntouched: true, PortalSequence: 1, JournalSequence: 5}, VaultOwnerReview},
		{VaultFenceState{JournalUntouched: true, JournalVerified: true, PortalSequence: 3, JournalSequence: 5}, VaultReplayJournal},
		{VaultFenceState{PortalUntouched: true, JournalVerified: true, PortalSequence: 5, JournalSequence: 5}, VaultRebuildGrants},
	} {
		if tc.state.Next() != tc.next {
			t.Error("incorrect rollback fence decision")
		}
	}
}
