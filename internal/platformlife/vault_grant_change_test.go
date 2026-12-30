package platformlife

import (
	"context"
	"errors"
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
