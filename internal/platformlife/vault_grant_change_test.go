package platformlife

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"
)

func TestVaultGrantChangeDoesNotPoisonOnPreparationFailure(t *testing.T) {
	e := VaultFenceEntry{Action: "create_login", ProjectID: strings.Repeat("a", 24), SubjectID: strings.Repeat("b", 24)}
	if !e.valid() {
		t.Fatal("scoped login ID refused")
	}
	for _, subject := range []string{strings.Repeat("b", 25), strings.Repeat("B", 24), "customer-visible-name"} {
		bad := e
		bad.SubjectID = subject
		if bad.valid() {
			t.Fatal("unbounded login subject accepted")
		}
	}
	r := vaultJobRecord{Head: fixtureHead(1, "a")}
	inert := errors.New("prepare refused")
	if err := r.runGrantChange(t.Context(), e, func() error { return inert }, func(context.Context, *vaultJobRecord) error {
		t.Fatal("fence saved before successful preparation")
		return nil
	}, func() error { t.Fatal("unexpected application"); return nil }); err != inert || r.closed() {
		t.Fatal("failed preparation poisoned the regional journal", err)
	}
	var persisted vaultJobRecord
	if err := r.runGrantChange(t.Context(), e, func() error { return nil }, func(_ context.Context, s *vaultJobRecord) error {
		persisted = *s
		return nil
	}, func() error {
		if persisted.Pending == nil || *persisted.Pending != e || !persisted.closed() {
			t.Fatal("application without durable closed pending intent")
		}
		return ErrVaultJournal
	}); err != ErrVaultJournal || !r.closed() || !persisted.closed() {
		t.Fatal("ambiguous grant mutation did not remain fenced", err)
	}
}

func TestVaultRecoveryCaseDoesNotReopenOnPaperEvidence(t *testing.T) {
	old, fresh := fixtureHead(1, "a"), fixtureHead(2, "b")
	r := vaultJobRecord{Head: old, Recovery: vaultRecovery{Phase: vaultRecoveryFenced,
		CaseID: "aa222222-2222-4222-a222-222222222222", IndependentlyFenced: fresh}}
	claimed := VaultRecoveryEvidence{CaseID: r.Recovery.CaseID, PortalUntouched: true, JournalHead: old}
	if r.recoveryAction(claimed, fresh, func(_, _ VaultJournalHead) bool { t.Fatal("rolled-back prefix accepted"); return true }) != VaultOwnerReview {
		t.Fatal("a claimed untouched copy overrode independent head")
	}
	claimed.JournalHead = fresh
	if r.recoveryAction(claimed, fresh, func(_, _ VaultJournalHead) bool { return false }) != VaultOwnerReview {
		t.Fatal("unverified independent prefix accepted")
	}
	var persisted vaultRecovery
	action, err := r.restore(t.Context(), time.Now(), "isolated-target", func(_ context.Context, after *vaultJobRecord) error {
		persisted = after.Recovery
		return nil
	}, func() error {
		if persisted.CaseID != claimed.CaseID || persisted.Phase != vaultRecoveryPosting || persisted.IndependentlyFenced != fresh {
			t.Fatal("restore dispatched without independently fenced case")
		}
		return nil
	}, func() VaultRecoveryAction {
		return r.recoveryAction(claimed, fresh, func(best, prev VaultJournalHead) bool { return best == fresh && prev == old })
	})
	if err != nil || action != VaultReplayJournal || !r.closed() || persisted.Phase != string(VaultReplayJournal) {
		t.Fatalf("successful restore incorrectly reopened: %q, %v", action, err)
	}
}

func TestVaultGrantResumeAtEveryCheckpoint(t *testing.T) {
	for _, stop := range []string{"pending", "journal", "block", "wrong anchor", "wrong journal", "missing suffix"} {
		t.Run(stop, func(t *testing.T) {
			ctx := t.Context()
			b, bucket, m, head := vaultJournalFixture(t)
			anchor := anchorFixture(t)
			if anchor.prepareIndependentVaultAnchor(m.InstallationID, m.ClusterID, m.SealID) != nil || anchor.Advance(ctx, m.InstallationID, m.ClusterID, m.SealID, VaultJournalHead{}, head) != nil {
				t.Fatal("anchor fixture")
			}
			j := VaultJobs{continuity: anchor}
			r := vaultJobRecord{ID: m.InstallationID, ClusterID: m.ClusterID, SealID: m.SealID, Head: head, Site: &vaultSiteRecord{}}
			e := VaultFenceEntry{Action: "revoke_login", ProjectID: strings.Repeat("a", 24), SubjectID: strings.Repeat("b", 24)}
			var saved vaultJobRecord
			save := func(_ context.Context, next *vaultJobRecord) error { saved = *next; return nil }
			if err := r.runGrantChange(ctx, e, func() error { return nil }, save, func() error { return ErrVaultBusy }); err != ErrVaultBusy || !saved.closed() || !saved.Pending.loginChange() {
				t.Fatal("missing durable login intent")
			}
			advance := func() (VaultJournalHead, error) { return j.advanceFence(ctx, &r, b, e) }
			blocked := false
			block := func() error { blocked = true; return nil }
			switch stop {
			case "journal", "missing suffix":
				if _, err := advance(); err != nil {
					t.Fatal(err)
				}
				if stop == "missing suffix" {
					delete(bucket.rows, fmt.Sprintf("%020d.json", 2))
				}
			case "block":
				if err := r.finishFence(ctx, e, advance, block, func(context.Context, *vaultJobRecord) error { return ErrVaultBusy }); err != ErrVaultBusy || !blocked || !saved.closed() {
					t.Fatal("block not durable before save")
				}
			case "wrong anchor":
				if err := anchor.Advance(ctx, r.ID, r.ClusterID, r.SealID, head, fixtureHead(2, "f")); err != nil {
					t.Fatal(err)
				}
			case "wrong journal":
				if _, err := b.AppendFence(ctx, r.ClusterID, head, deletionEntry()); err != nil {
					t.Fatal(err)
				}
			}
			r = saved
			before := maps.Clone(bucket.rows)
			err := r.finishFence(ctx, *r.Pending, advance, block, save)
			if stop != "pending" && !maps.EqualFunc(bucket.rows, before, bytes.Equal) {
				t.Fatal("journal written without the exact independent head")
			}
			if strings.HasPrefix(stop, "wrong") || stop == "missing suffix" {
				if err == nil || blocked || !saved.closed() || saved.Head != head {
					t.Fatal("mismatched evidence admitted")
				}
				return
			}
			if err != nil || !blocked || saved.closed() || saved.Head.Sequence != 2 || len(bucket.rows) != 2 || anchor.Check(ctx, r.ID, r.ClusterID, r.SealID, saved.Head) != nil {
				t.Fatal("failed to settle exactly once", err)
			}
			if r.finishFence(ctx, e, advance, block, save) == nil || len(bucket.rows) != 2 {
				t.Fatal("completed intent replayed")
			}
		})
	}
}
