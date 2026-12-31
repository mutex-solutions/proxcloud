package platformlife

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"
)

const anchorFixtureID, anchorFixtureSeal = "pi-abcd0123", "demo-generation"

func anchorFixture(t *testing.T) *FileVaultContinuity {
	t.Helper()
	// Test only the filesystem protocol; do not claim a temp directory has
	// the production mount/durability prerequisites.
	dir, domain := t.TempDir(), strings.Repeat("a", 64)
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, vaultContinuityMarker), []byte(domain+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFileVaultContinuity(dir, domain); err != ErrVaultContinuity {
		t.Fatal("temporary/shared filesystem accepted as a production anchor", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	c := &FileVaultContinuity{root: root, domain: domain, path: dir}
	t.Cleanup(func() { c.Close() })
	return c
}

func fixtureHead(n uint64, digit string) VaultJournalHead {
	return VaultJournalHead{Sequence: n, SHA256: strings.Repeat(digit, 64)}
}

func TestVaultContinuityCASAndRecoveryFence(t *testing.T) {
	c := anchorFixture(t)
	id, cluster, seal := anchorFixtureID, testVaultCluster, anchorFixtureSeal
	zero, first, second := VaultJournalHead{}, fixtureHead(1, "1"), fixtureHead(2, "2")
	ctx := t.Context()
	if c.Advance(ctx, id, cluster, seal, zero, first) != ErrVaultContinuity {
		t.Fatal("implicitly generated a missing anchor")
	}
	if err := c.prepareIndependentVaultAnchor(id, cluster, seal); err != nil {
		t.Fatal(err)
	}
	if c.Check(ctx, id, cluster, seal, first) != ErrVaultContinuity {
		t.Fatal("prepared scope masqueraded as a verified journal")
	}
	if err := c.Advance(ctx, id, cluster, seal, zero, first); err != nil {
		t.Fatal(err)
	}
	if err := c.Advance(ctx, id, cluster, seal, zero, first); err != nil {
		t.Fatal("identical ambiguous acknowledgement could not settle", err)
	}
	if err := c.Advance(ctx, id, cluster, seal, first, second); err != nil {
		t.Fatal(err)
	}
	if c.Advance(ctx, id, cluster, seal, fixtureHead(1, "8"), second) != ErrVaultContinuity ||
		c.Advance(ctx, id, cluster, seal, zero, first) != ErrVaultContinuity || c.Check(ctx, id, cluster, seal, first) != ErrVaultContinuity ||
		c.Check(ctx, id, cluster, "other-generation", second) != ErrVaultContinuity {
		t.Fatal("wrong predecessor, rolled-back head or different scope accepted")
	}
	// Reopen from disk, not an in-process cached receipt.
	root, err := os.OpenRoot(c.path)
	if err != nil {
		t.Fatal(err)
	}
	copy := &FileVaultContinuity{root: root, domain: c.domain, path: c.path}
	defer copy.Close()
	if err := copy.Check(ctx, id, cluster, seal, second); err != nil {
		t.Fatal("durable head lost across reopen", err)
	}
	caseID := "aa222222-2222-4222-a222-222222222222"
	if head, err := copy.FenceRecovery(ctx, id, cluster, seal, caseID); err != nil || head != second {
		t.Fatal("incorrect independently fenced head", err)
	}
	if c.Check(ctx, id, cluster, seal, second) != ErrVaultContinuity || c.Advance(ctx, id, cluster, seal, second, fixtureHead(3, "3")) != ErrVaultContinuity {
		t.Fatal("exact matching histories opened a case-fenced installation")
	}
	if head, err := c.RecoveryHead(ctx, id, cluster, seal, caseID); err != nil || head != second {
		t.Fatal("lost independent recovery state", err)
	}
}

func TestVaultContinuityNoImplicitGenesisAfterLossOrInterrupt(t *testing.T) {
	c := anchorFixture(t)
	id, cluster, seal := anchorFixtureID, testVaultCluster, anchorFixtureSeal
	lockName, stateName := "vault-"+id+".lock", "vault-"+id+".json"
	lock, err := c.open(lockName, os.O_RDWR|os.O_CREATE|os.O_EXCL)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if c.Advance(t.Context(), id, cluster, seal, VaultJournalHead{}, fixtureHead(1, "a")) != ErrVaultContinuity ||
		c.prepareIndependentVaultAnchor(id, cluster, seal) != ErrVaultContinuity {
		t.Fatal("an interrupted first setup was treated as fresh")
	}
	if err := c.root.Remove(lockName); err != nil {
		t.Fatal(err)
	} // Test fixture only.
	if err := c.prepareIndependentVaultAnchor(id, cluster, seal); err != nil {
		t.Fatal(err)
	}
	if err := c.Advance(t.Context(), id, cluster, seal, VaultJournalHead{}, fixtureHead(1, "a")); err != nil {
		t.Fatal(err)
	}
	if err := c.root.Remove(stateName); err != nil {
		t.Fatal(err)
	} // Test fixture only.
	if c.Advance(t.Context(), id, cluster, seal, VaultJournalHead{}, fixtureHead(1, "a")) != ErrVaultContinuity ||
		c.prepareIndependentVaultAnchor(id, cluster, seal) != ErrVaultContinuity {
		t.Fatal("missing state was replaced with genesis")
	}
}

func TestVaultContinuityLocksAndConcurrentCAS(t *testing.T) {
	c := anchorFixture(t)
	id, cluster, seal := anchorFixtureID, testVaultCluster, anchorFixtureSeal
	first := fixtureHead(1, "1")
	if err := c.prepareIndependentVaultAnchor(id, cluster, seal); err != nil {
		t.Fatal(err)
	}
	if err := c.Advance(t.Context(), id, cluster, seal, VaultJournalHead{}, first); err != nil {
		t.Fatal(err)
	}
	lock, err := c.open("vault-"+id+".lock", os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(t.Context(), id, cluster, seal, first); err != ErrVaultContinuity {
		t.Fatal("read ignored independent file lock", err)
	}
	lock.Close()
	var group sync.WaitGroup
	result := make(chan VaultJournalHead, 2)
	for _, head := range []VaultJournalHead{fixtureHead(2, "2"), fixtureHead(2, "3")} {
		group.Go(func() {
			if c.Advance(t.Context(), id, cluster, seal, first, head) == nil {
				result <- head
			}
		})
	}
	group.Wait()
	close(result)
	if len(result) != 1 || c.Check(t.Context(), id, cluster, seal, <-result) != nil {
		t.Fatal("concurrent incompatible CAS did not produce exactly one head")
	}
}

func TestVaultContinuityRollingHandover(t *testing.T) {
	c := anchorFixture(t)
	if err := os.WriteFile(filepath.Join(c.path, "vault-serving.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Bypass only the production filesystem check, not the serving lock.
	open := func() (*FileVaultContinuity, error) {
		root, err := os.OpenRoot(c.path)
		if err != nil {
			return nil, err
		}
		return (&FileVaultContinuity{root: root, path: c.path, domain: c.domain}).acquireServingLock()
	}
	old, err := open()
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		jobs := NewVaultJobs(nil, true, nil, nil)
		stop := jobs.startFileContinuity(open)
		defer stop()
		synctest.Wait()
		if jobs.anchor() != nil {
			t.Fatal("second process served before handover")
		}
		old.Close()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if _, ok := jobs.anchor().(vaultRecoveryDispatchAnchor); !ok {
			t.Fatal("serving lock or dispatch capability not acquired after handover")
		}
	})
	again, err := open()
	if err != nil {
		t.Fatal("shutdown leaked serving lock")
	}
	again.Close()
}

func TestVaultContinuityMissingMountStaysClosed(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	synctest.Test(t, func(t *testing.T) {
		j := NewVaultJobs(nil, true, nil, nil)
		stop := j.StartFileContinuity(missing, strings.Repeat("a", 64))
		defer stop()
		time.Sleep(21 * time.Second)
		if j.anchor() != nil || j.WithVaultAccess(t.Context(), anchorFixtureID, "provider", "location", "site", func(context.Context, *Installation, bool) error { return nil }) != ErrVaultAccessClosed {
			t.Fatal("missing mount admitted a request")
		}
	})
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("created a new witness")
	}
}
