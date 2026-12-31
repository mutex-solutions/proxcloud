package platformlife

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
)

const restoreFixtureCase = "aa222222-2222-4222-a222-222222222222"

func restoreDispatchFixture(t *testing.T) (*FileVaultContinuity, VaultJournalHead, vaultRestoreDispatch) {
	t.Helper()
	c := anchorFixture(t)
	head := fixtureHead(1, "1")
	if err := c.prepareIndependentVaultAnchor(anchorFixtureID, testVaultCluster, anchorFixtureSeal); err != nil {
		t.Fatal(err)
	}
	if err := c.Advance(t.Context(), anchorFixtureID, testVaultCluster, anchorFixtureSeal, VaultJournalHead{}, head); err != nil {
		t.Fatal(err)
	}
	return c, head, vaultRestoreDispatch{TargetVolumeUID: "cc222222-2222-4222-a222-222222222222", SnapshotVersionSHA256: strings.Repeat("a", 64), SnapshotSHA256: strings.Repeat("b", 64)}
}

func TestVaultRestoreDispatchPersistsAndRejectsConcurrentReplay(t *testing.T) {
	c, head, dispatch := restoreDispatchFixture(t)
	ctx := t.Context()
	if _, err := c.FenceRecovery(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase); err != nil {
		t.Fatal(err)
	}
	reopenedRoot, err := os.OpenRoot(c.path)
	if err != nil {
		t.Fatal(err)
	}
	reopened := &FileVaultContinuity{root: reopenedRoot, domain: c.domain, path: c.path}
	defer reopened.Close()
	var workers sync.WaitGroup
	results := make(chan error, 2)
	for _, anchor := range []*FileVaultContinuity{c, reopened} {
		workers.Go(func() {
			results <- anchor.consumeRecoveryDispatch(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase, head, dispatch)
		})
	}
	workers.Wait()
	close(results)
	sent := 0
	for err := range results {
		if err == nil {
			sent++
		} else if err != ErrVaultContinuity {
			t.Fatal(err)
		}
	}
	if sent != 1 {
		t.Fatalf("independent dispatch permitted %d attempts, want 1", sent)
	}
	for _, change := range []func(*vaultRestoreDispatch){func(*vaultRestoreDispatch) {}, func(d *vaultRestoreDispatch) {
		d.TargetVolumeUID = "dd222222-2222-4222-a222-222222222222"
	}, func(d *vaultRestoreDispatch) { d.SnapshotVersionSHA256 = strings.Repeat("f", 64) }} {
		proposal := dispatch
		change(&proposal)
		if err := reopened.consumeRecoveryDispatch(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase, head, proposal); err != ErrVaultContinuity {
			t.Fatal("replayed or changed proposal could dispatch after portal rollback", err)
		}
	}
	if err := reopened.Check(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, head); err != ErrVaultContinuity {
		t.Fatal("dispatch removed recovery hold", err)
	}
}

func TestVaultRestoreDispatchRejectsLegacyCaseAndUnreadableAnchor(t *testing.T) {
	c, head, dispatch := restoreDispatchFixture(t)
	ctx := t.Context()
	name := "vault-" + anchorFixtureID + ".json"
	// Canonical case created before the independent dispatch protocol.
	old := vaultContinuityState{Version: 1, Domain: c.domain, Installation: anchorFixtureID, Cluster: testVaultCluster,
		Seal: anchorFixtureSeal, Head: head, RecoveryCase: restoreFixtureCase}
	if err := c.save(name, old); err != nil {
		t.Fatal(err)
	}
	if fenced, err := c.FenceRecovery(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase); err != nil || fenced != head {
		t.Fatal("legacy evidence no longer readable for review", err)
	}
	if err := c.consumeRecoveryDispatch(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase, head, dispatch); err != ErrVaultContinuity {
		t.Fatal("missing historic dispatch evidence treated as a fresh permit", err)
	}
	if err := c.root.Remove(name); err != nil { // Synthetic fixture only.
		t.Fatal(err)
	}
	if err := c.consumeRecoveryDispatch(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase, head, dispatch); err != ErrVaultContinuity {
		t.Fatal("missing independent record treated as available", err)
	}
}

func TestVaultRestoreDispatchWithholdsPostOnUnknownAcknowledgement(t *testing.T) {
	for _, mode := range []string{"lost portal before", "lost anchor before", "lost anchor after", "lost portal after"} {
		t.Run(mode, func(t *testing.T) {
			c, head, dispatch := restoreDispatchFixture(t)
			ctx := t.Context()
			if _, err := c.FenceRecovery(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase); err != nil {
				t.Fatal(err)
			}
			burn := func() error {
				return c.consumeRecoveryDispatch(ctx, anchorFixtureID, testVaultCluster, anchorFixtureSeal, restoreFixtureCase, head, dispatch)
			}
			checks := 0
			b, _, m, p := restoreFixture(t)
			target := &isolatedTarget{}
			err := b.restoreIsolated(ctx, m, p, target, "temporary", func(ctx context.Context) error {
				return guardVaultRestoreDispatch(ctx, func() bool {
					checks++
					return !(checks == 1 && mode == "lost portal before" || checks == 2 && mode == "lost portal after")
				}, func() error {
					if mode == "lost anchor before" {
						return ErrVaultContinuity
					}
					err := burn()
					if mode == "lost anchor after" {
						return ErrVaultContinuity
					}
					return err
				})
			})
			if err != ErrVaultRestoreUncertain || target.calls != 0 {
				t.Fatalf("uncertain permit dispatched: %v, calls %d", err, target.calls)
			}
			// An independently committed permit stays consumed across a
			// portal rollback despite the missing acknowledgement or lock.
			if strings.HasSuffix(mode, "after") && burn() != ErrVaultContinuity {
				t.Fatal("committed dispatch permit could be consumed again")
			}
		})
	}
}

func TestVaultRestoreDispatchRunsOnlyAfterSourceVerification(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		b, store, m, p := restoreFixture(t)
		if corrupt {
			store.mode = "different bytes"
		}
		target := &isolatedTarget{}
		permits := 0
		err := b.restoreIsolated(t.Context(), m, p, target, "temporary", func(context.Context) error {
			if target.calls != 0 {
				t.Fatal("POST ran before the dispatch permit")
			}
			permits++
			return nil
		})
		if corrupt && (err != ErrVaultRestore || permits != 0 || target.calls != 0) || !corrupt && (err != nil || permits != 1 || target.calls != 1) {
			t.Fatalf("corrupt %t: err %v, permits %d, POSTs %d", corrupt, err, permits, target.calls)
		}
	}
}
