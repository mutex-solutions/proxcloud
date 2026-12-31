package platformlife

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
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

// The deletion of a namespace takes the same way, and only for one generation.
func TestVaultNamespaceDeletionIsAGrantChange(t *testing.T) {
	e := VaultFenceEntry{Action: "delete_namespace", ProjectID: strings.Repeat("a", 24), SubjectID: strings.Repeat("b", 24)}
	resumed := false
	j := VaultJobs{BlockGrant: func(_ context.Context, _ *Installation, _ string, got VaultFenceEntry) error {
		resumed = got == e
		return nil
	}}
	if effect := j.pendingEffect(e); !e.loginChange() || effect == nil || effect(t.Context(), nil, "", e) != nil || !resumed {
		t.Fatal("a removal cannot reach the journal, or its entry cannot be resumed")
	}
	e.SubjectID += strings.Repeat("b", 8)
	if e.loginChange() || (VaultFenceEntry{Action: "remove_grant", ProjectID: e.ProjectID, SubjectID: strings.Repeat("b", 24)}).loginChange() {
		t.Fatal("another entry admitted")
	}
}

func TestVaultRecoveryCaseDoesNotReopenOnPaperEvidence(t *testing.T) {
	old, fresh := fixtureHead(1, "a"), fixtureHead(2, "b")
	r := vaultJobRecord{Head: old, Recovery: vaultRecovery{Phase: VaultRecoveryReady, CaseID: restoreFixtureCase, IndependentlyFenced: old, PortalUntouched: true}}
	ahead := r
	ahead.Head = fresh
	if ahead.recoveryAction(func(_, _ VaultJournalHead) bool { t.Fatal("rolled-back prefix accepted"); return true }) != VaultOwnerReview {
		t.Fatal("a claimed untouched copy overrode independent head")
	}
	r.Recovery.IndependentlyFenced = fresh
	if r.recoveryAction(func(_, _ VaultJournalHead) bool { return false }) != VaultOwnerReview {
		t.Fatal("unverified independent prefix accepted")
	}
	unknown := r
	unknown.Recovery.PortalUntouched = false
	if unknown.recoveryAction(func(_, _ VaultJournalHead) bool { return true }) != VaultOwnerReview {
		t.Fatal("history accepted without a source that was not put back")
	}
	var persisted vaultRecovery
	action, err := r.restore(t.Context(), func(_ context.Context, after *vaultJobRecord) error {
		persisted = after.Recovery
		return nil
	}, func() error {
		if persisted.CaseID != restoreFixtureCase || persisted.Phase != vaultRecoveryPosting || persisted.IndependentlyFenced != fresh {
			t.Fatal("restore dispatched without independently fenced case")
		}
		return nil
	}, func() VaultRecoveryAction {
		return r.recoveryAction(func(best, prev VaultJournalHead) bool { return best == fresh && prev == old })
	})
	if err != nil || action != VaultReplayJournal || !r.closed() || persisted.Phase != string(VaultReplayJournal) {
		t.Fatalf("successful restore incorrectly reopened: %q, %v", action, err)
	}
}

func TestVaultGrantResumeAtEveryCheckpoint(t *testing.T) {
	for _, stop := range []string{"pending", "journal", "block", "wrong anchor", "wrong journal", "missing suffix", "forget after journal", "forget after delete"} {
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
			forget := strings.HasPrefix(stop, "forget")
			if forget {
				var err error
				e, err = ForgetReceipt(e.ProjectID, "shop/db", e.SubjectID, "2026-12-30T01:02:03.456Z")
				if err != nil {
					t.Fatal(err)
				}
			}
			var saved vaultJobRecord
			save := func(_ context.Context, next *vaultJobRecord) error { saved = *next; return nil }
			if err := r.runGrantChange(ctx, e, func() error { return nil }, save, func() error { return ErrVaultBusy }); err != ErrVaultBusy || !saved.closed() || saved.Pending == nil || *saved.Pending != e {
				t.Fatal("missing durable intent")
			}
			advance := func() (VaultJournalHead, error) { return advanceVaultFence(ctx, j.anchor(), &r, b, e) }
			applied := false
			j.BlockGrant = func(context.Context, *Installation, string, VaultFenceEntry) error {
				if forget {
					t.Fatal("forget used the login hook")
				}
				applied = true
				return nil
			}
			j.ForgetItem = func(_ context.Context, _ *Installation, _ string, entry VaultFenceEntry) error {
				if !forget || entry != e {
					t.Fatal("forget hook got the wrong receipt")
				}
				applied = true
				return nil
			}
			apply := func() error {
				effect := j.pendingEffect(*r.Pending)
				if effect == nil {
					t.Fatal("no regional retry hook for the saved intent")
				}
				return effect(ctx, nil, "", *r.Pending)
			}
			switch stop {
			case "journal", "missing suffix", "forget after journal":
				if _, err := advance(); err != nil {
					t.Fatal(err)
				}
				if stop == "missing suffix" {
					delete(bucket.rows, fmt.Sprintf("%020d.json", 2))
				}
			case "block", "forget after delete":
				if err := r.finishFence(ctx, e, advance, apply, func(context.Context, *vaultJobRecord) error { return ErrVaultBusy }); err != ErrVaultBusy || !applied || !saved.closed() {
					t.Fatal("effect did not precede the failed final save")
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
			applied = false
			err := r.finishFence(ctx, *r.Pending, advance, apply, save)
			if stop != "pending" && !maps.EqualFunc(bucket.rows, before, bytes.Equal) {
				t.Fatal("journal written without the exact independent head")
			}
			if strings.HasPrefix(stop, "wrong") || stop == "missing suffix" {
				if err == nil || applied || !saved.closed() || saved.Head != head {
					t.Fatal("mismatched evidence admitted")
				}
				return
			}
			if err != nil || !applied || saved.closed() || saved.Head.Sequence != 2 || len(bucket.rows) != 2 || anchor.Check(ctx, r.ID, r.ClusterID, r.SealID, saved.Head) != nil {
				t.Fatal("failed to settle exactly once", err)
			}
			if r.finishFence(ctx, e, advance, apply, save) == nil || len(bucket.rows) != 2 {
				t.Fatal("completed intent replayed")
			}
		})
	}
}
