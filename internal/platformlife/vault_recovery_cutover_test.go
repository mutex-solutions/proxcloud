package platformlife

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func cutoverEntry(project, generation string) VaultFenceEntry {
	return VaultFenceEntry{Action: "cutover", ProjectID: strings.Repeat(project, 24), SubjectID: strings.Repeat(generation, 24)}
}

// restoredFixture is a case whose snapshot is on the new disk, on a site with a workload edge.
func restoredFixture(t *testing.T) *recoveryFixture {
	return restoredFixtureOf(t, newRecoveryFixture(t))
}

func restoredFixtureOf(t *testing.T, f *recoveryFixture) *recoveryFixture {
	t.Helper()
	in, sec := f.load()
	in.Status.Vault.Native.TLSSecretUID = diskOp
	in.Spec.Vault.Native = vaultNativeSpecFixture()
	in.Status.Providers = &ProviderIDs{ObjectStorage: "store", Vault: "vault-provider"}
	in.Status.BOM = &BOMRef{Release: "installed", SHA256: strings.Repeat("7", 64)}
	f.commit(in, sec)
	f.changes = []VaultFenceEntry{cutoverEntry("a", "1"), cutoverEntry("b", "2")}
	f.ready()
	if _, err := f.restore(); err != nil {
		t.Fatal(err)
	}
	return f
}

// continued sends the same requests as an operator until the case is over.
func (f *recoveryFixture) continued() (VaultInstallProgress, error) {
	var p VaultInstallProgress
	var err error
	for range 14 {
		if f.record().Recovery.Phase == "" {
			return VaultInstallProgress{Phase: VaultRecoveryFinished}, nil
		}
		if p, err = f.next(); err == nil && p.Phase == VaultRecoveryBackup {
			err = f.run().finish(f.t.Context(), func() error { return nil })
		}
	}
	return p, err
}

func (f *recoveryFixture) serves(t *testing.T) {
	t.Helper()
	in, _ := f.load()
	in.Status.BOM = &BOMRef{}
	r := f.record()
	if !r.ready(in, in.ServiceID, "az1", time.Now()) || !(&VaultJobs{continuity: f.anchor}).anchored(t.Context(), r) {
		t.Fatal("the site is not open", r.Recovery.Phase)
	}
}

func (f *recoveryFixture) closed(t *testing.T) {
	t.Helper()
	r := f.record()
	caseID, _, err := f.anchor.recoveryState(t.Context(), r.ID, r.ClusterID, r.SealID)
	if !r.closed() || err != nil || caseID != r.Recovery.CaseID {
		t.Fatal("a case that is not settled opened the site", r.Recovery.Phase, caseID, err)
	}
}

func TestVaultRecoveryCutover(t *testing.T) {
	lost := 0
	for fail := 0; fail <= lost+1; fail++ { // each commit after the restore is lost once
		f := restoredFixture(t)
		before, _ := f.load()
		f.saves, f.failSave = 0, fail
		if p, err := f.continued(); err != nil || p.Phase != VaultRecoveryFinished {
			t.Fatal("lost commit", fail, p, err)
		}
		if fail == 0 {
			if lost = f.saves; lost < 8 {
				t.Fatal("too few commits for this test", lost)
			}
		}
		f.serves(t)
		in, sec := f.load()
		r, w := f.record(), in.Status.Vault.Workload
		if w.DataSlot != 1 || w.ClaimUID == before.Status.Vault.Workload.ClaimUID || w.ClusterID != f.original || r.Recovery != (vaultRecovery{}) || !slices.Equal(r.RetainedDisks, []VaultWorkload{before.Status.Vault.Workload}) {
			t.Fatalf("wrong records after lost commit %d: %+v %+v", fail, w, r)
		}
		var login vaultAppRole
		var identity vaultTLSIdentity
		if in.openVaultCredential(f.keys, vaultLoginPurpose, sec.Vault.Provisioner, &login) != nil || login != f.rotated.Provisioner || in.openVaultCredential(f.keys, vaultTLSPurpose, sec.Vault.RuntimeTLS, &identity) != nil {
			t.Fatal("a credential does not open for the new disk")
		}
		if m, err := r.openMaterial(f.keys); err != nil || m.SnapshotSecretID != f.rotated.Snapshot.SecretID {
			t.Fatal("the backup logins do not open for the new disk", err)
		}
		if r.LastGoodHead != r.Head || !r.LastGood.TakenAt.After(r.LastRecovery.ClosedAt) || r.LastRecovery.Abandoned || r.LastRecovery.CaseID != restoreFixtureCase {
			t.Fatal("no backup after the last change of the journal")
		}
		var journal []VaultFenceEntry
		if err := f.backup().WalkFence(t.Context(), r.ClusterID, r.Head, func(_ uint64, e VaultFenceEntry) error { journal = append(journal, e); return nil }); err != nil || !slices.Equal(journal[1:], f.changes) {
			t.Fatal("wrong journal", journal, err)
		}
		if !f.cutovers[0].Proven || len(f.cutovers[0].Journal) != 1 {
			t.Fatal("an untouched portal with the same head is proven", f.cutovers[0])
		}
		values := dig(f.app, "spec", "source", "helm", "valuesObject")
		if f.core["secrets/bao-"+in.ID+"-bootstrap"] != nil || mountsBootstrap(f.core["pods/bao-"+in.ID+"-0"]) || dig(values, "bootstrap") != false || dig(values, "native", "tlsSecret") != "vault-edge-tls-1" {
			t.Fatal("first-start file left, or no workload edge", values)
		}
		// The next Apply renders the same and accepts the disk that stays.
		if v := in.recordedVault(); v == nil || v.DataSlot != 1 || v.Native == nil {
			t.Fatal("an Apply would change the voter", v)
		}
		if f.core["persistentvolumeclaims/"+slotClaim(in.ID, 0)] == nil {
			t.Fatal("the old disk's claim is gone")
		}
	}
}

func TestVaultRecoveryCutoverStaysClosed(t *testing.T) {
	for mode, tc := range map[string]struct {
		set   func(*recoveryFixture)
		phase string
	}{
		"another cluster": {func(f *recoveryFixture) {
			f.voters[slotClaim(f.disk.in.ID, 1)] = emptyVoterCluster
			f.original = emptyVoterCluster
		}, string(VaultRebuildGrants)},
		"replaced disk": {func(f *recoveryFixture) {
			f.core["persistentvolumeclaims/"+slotClaim(f.disk.in.ID, 1)]["metadata"].(map[string]any)["uid"] = diskOp
		}, string(VaultRebuildGrants)},
		"journal gone": {func(f *recoveryFixture) { clear(f.store) }, vaultRecoverySettling},
	} {
		t.Run(mode, func(t *testing.T) {
			f := restoredFixture(t)
			tc.set(f)
			if p, err := f.continued(); err == nil || p.Phase != tc.phase {
				t.Fatal("went on", p, err)
			}
			f.closed(t)
		})
	}
}

// What the portal knew when the case opened decides who may open without a
// review; the journal is complete afterwards in every case.
func TestVaultRecoveryCutoverHistory(t *testing.T) {
	change := VaultFenceEntry{Action: "revoke_login", ProjectID: strings.Repeat("a", 24), SubjectID: strings.Repeat("c", 24)}
	for mode, proven := range map[string]bool{"pending": false, "pending in the bucket": false, "pending at the anchor": false, "portal put back": false, "portal said to be put back": false, "journal put back": true} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			ctx, r, b := t.Context(), f.record(), f.backup()
			// The case of the fixture has no history yet: start over with one.
			if err := f.anchor.endRecovery(ctx, r.ID, r.ClusterID, r.SealID, restoreFixtureCase, r.Head); err != nil {
				t.Fatal(err)
			}
			r.Recovery = vaultRecovery{}
			if strings.HasPrefix(mode, "pending") {
				r.Pending = &change
			}
			if mode == "pending in the bucket" || mode == "pending at the anchor" || mode == "portal put back" {
				next, err := b.AppendFence(ctx, r.ClusterID, r.Head, change)
				if err != nil {
					t.Fatal(err)
				}
				if mode != "pending in the bucket" {
					if err := f.anchor.Advance(ctx, r.ID, r.ClusterID, r.SealID, r.Head, next); err != nil {
						t.Fatal(err)
					}
				}
			}
			f.job = must(json.Marshal(r))
			f.open(secondCase)
			r = f.record()
			r.Recovery.PortalUntouched, r.Recovery.JournalUntouched = !strings.HasPrefix(mode, "portal"), !strings.HasPrefix(mode, "journal")
			f.job = must(json.Marshal(r))
			f.changes = []VaultFenceEntry{cutoverEntry("a", "1")}
			f.ready()
			if _, err := f.restore(); err != nil {
				t.Fatal(err)
			}
			if p, err := f.continued(); err != nil || p.Phase != VaultRecoveryFinished {
				t.Fatal(p, err)
			}
			f.serves(t)
			q := f.cutovers[0]
			if has := slices.Contains(q.Journal, change); q.Proven != proven || has != (strings.HasPrefix(mode, "pending") || mode == "portal put back") {
				t.Fatalf("wrong evidence for the projects: %+v", q)
			}
		})
	}
}

// The portal can also be put back while the case is open. The journal then has a
// change that the portal did not start, and no commit lost afterwards hides that.
func TestVaultRecoveryCutoverPortalPutBackLater(t *testing.T) {
	change := VaultFenceEntry{Action: "revoke_login", ProjectID: strings.Repeat("a", 24), SubjectID: strings.Repeat("c", 24)}
	for fail := range 9 {
		f := restoredFixture(t)
		r := f.record()
		next, err := f.backup().AppendFence(t.Context(), r.ClusterID, r.Head, change)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.anchor.advanceCase(t.Context(), r.ID, r.ClusterID, r.SealID, restoreFixtureCase, r.Head, next); err != nil {
			t.Fatal(err)
		}
		f.saves, f.failSave = 0, fail
		if p, err := f.continued(); err != nil || p.Phase != VaultRecoveryFinished {
			t.Fatal(fail, p, err)
		}
		for _, q := range f.cutovers {
			if q.Proven || !slices.Contains(q.Journal, change) {
				t.Fatalf("lost commit %d: a portal that was put back is proven: %+v", fail, q)
			}
		}
	}
}

// mountCopy gives the portal the export of the last snapshot with the journal up to head.
func (f *recoveryFixture) mountCopy(t *testing.T, head VaultJournalHead) {
	t.Helper()
	r := f.record()
	var data bytes.Buffer
	receipt, err := f.backup().export(t.Context(), r.LastGood, head, r.LastGoodHead, 1<<20, &data)
	if err != nil {
		t.Fatal(err)
	}
	f.copyDir = t.TempDir()
	for name, raw := range map[string][]byte{"receipt.json": must(json.Marshal(receipt)), "export.tar": data.Bytes()} {
		if err := os.WriteFile(filepath.Join(f.copyDir, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// lostStoreFixture is a restored case with one deletion in the exported copy and, with later, one login that was revoked
// after the export. Then the object store is lost.
func lostStoreFixture(t *testing.T, later, pending bool) *recoveryFixture {
	t.Helper()
	f := newRecoveryFixture(t)
	ctx, r, b := t.Context(), f.record(), f.backup()
	if err := f.anchor.endRecovery(ctx, r.ID, r.ClusterID, r.SealID, restoreFixtureCase, r.Head); err != nil {
		t.Fatal(err)
	}
	r.Recovery = vaultRecovery{}
	add := func(e VaultFenceEntry) {
		next, err := b.AppendFence(ctx, r.ClusterID, r.Head, e)
		if err == nil {
			err = f.anchor.Advance(ctx, r.ID, r.ClusterID, r.SealID, r.Head, next)
		}
		if err != nil {
			t.Fatal(err)
		}
		r.Head = next
	}
	add(deletionEntry())
	f.mountCopy(t, r.Head)
	if later {
		add(revokedLater)
	}
	if pending {
		r.Pending = &pendingLater
	}
	f.job = must(json.Marshal(r))
	f.open(secondCase)
	f.changes = []VaultFenceEntry{cutoverEntry("a", "1")}
	f.ready()
	if _, err := f.restore(); err != nil {
		t.Fatal(err)
	}
	f.lostRows, f.noBucket = maps.Clone(f.store), true
	clear(f.store)
	return f
}

var (
	revokedLater = VaultFenceEntry{Action: "revoke_login", ProjectID: strings.Repeat("a", 24), SubjectID: strings.Repeat("c", 24)}
	pendingLater = VaultFenceEntry{Action: "revoke_login", ProjectID: strings.Repeat("b", 24), SubjectID: strings.Repeat("d", 24)}
)

// The object store came back empty: the exported copy fills the bucket again, and the case ends.
func TestVaultRecoveryWithoutTheOldStore(t *testing.T) {
	gone := VaultFenceEntry{Action: vaultFenceLost}
	for mode, tc := range map[string]struct {
		later, pending, proven bool
		journal                []VaultFenceEntry // between the first entry and the changes of the projects
	}{
		"all in the copy":      {proven: true, journal: []VaultFenceEntry{deletionEntry()}},
		"entry after the copy": {later: true, journal: []VaultFenceEntry{deletionEntry(), gone, gone}},
		"change cut off":       {later: true, pending: true, journal: []VaultFenceEntry{deletionEntry(), gone, pendingLater}},
	} {
		t.Run(mode, func(t *testing.T) {
			lost := 0
			for fail := 0; fail <= lost+1; fail++ { // each commit after the restore is lost once
				f := lostStoreFixture(t, tc.later, tc.pending)
				f.saves, f.failSave = 0, fail
				if p, err := f.continued(); err != nil || p.Phase != VaultRecoveryFinished {
					t.Fatal("lost commit", fail, p, err)
				}
				if fail == 0 {
					lost = f.saves
				}
				f.serves(t)
				r := f.record()
				var journal []VaultFenceEntry
				if err := f.backup().WalkFence(t.Context(), r.ClusterID, r.Head, func(_ uint64, e VaultFenceEntry) error { journal = append(journal, e); return nil }); err != nil || !slices.Equal(journal[1:], append(slices.Clone(tc.journal), f.changes...)) {
					t.Fatal("wrong journal after lost commit", fail, journal, err)
				}
				for _, q := range f.cutovers {
					if q.Proven != tc.proven || !slices.Contains(q.Journal, deletionEntry()) {
						t.Fatalf("lost commit %d: wrong evidence for the projects: %+v", fail, q)
					}
				}
			}
		})
	}
}

// Only a bucket that lost its end is filled again. Whatever else is wrong with it stays as it is, and the case stays open.
func TestVaultRecoveryKeepsAStrangeJournal(t *testing.T) {
	key := func(f *recoveryFixture, n uint64) string {
		r := f.record()
		return "/" + vaultBucket(r.ID) + "/" + f.backup().journalKey(r.ClusterID, n)
	}
	for mode, set := range map[string]func(*testing.T, *recoveryFixture){
		"no mounted copy": func(t *testing.T, f *recoveryFixture) { f.copyDir = filepath.Join(t.TempDir(), "none") },
		"hole": func(_ *testing.T, f *recoveryFixture) {
			maps.Copy(f.store, f.lostRows)
			delete(f.store, key(f, 2))
		},
		"another last entry": func(_ *testing.T, f *recoveryFixture) {
			maps.Copy(f.store, f.lostRows)
			f.store[key(f, 3)] = bytes.Replace(f.lostRows[key(f, 3)], []byte(revokedLater.SubjectID), []byte(pendingLater.SubjectID), 1)
		},
		"copy of another snapshot": func(t *testing.T, f *recoveryFixture) {
			if err := os.WriteFile(filepath.Join(f.copyDir, "receipt.json"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(mode, func(t *testing.T) {
			f := lostStoreFixture(t, true, false)
			f.noBucket = false
			set(t, f)
			before := maps.Clone(f.store)
			if p, err := f.continued(); err == nil || p.Phase != vaultRecoverySettling {
				t.Fatal("went on", p, err)
			}
			if f.closed(t); !maps.EqualFunc(before, f.store, bytes.Equal) {
				t.Fatal("something was written to the bucket")
			}
		})
	}
}

func TestVaultRecoveryAbandon(t *testing.T) {
	name := func(f *recoveryFixture) string { return "bao-" + f.disk.in.ID }
	for mode, tc := range map[string]struct {
		set  func(*testing.T, *recoveryFixture)
		open bool
	}{
		"nothing changed":     {func(*testing.T, *recoveryFixture) {}, true},
		"application deleted": {func(_ *testing.T, f *recoveryFixture) { f.app = nil }, true},
		"voter stopped": {func(t *testing.T, f *recoveryFixture) {
			if p, err := f.next(); err != nil && p.Phase == vaultRecoveryFenced {
				t.Fatal(p, err)
			}
		}, false},
		"voter gone":    {func(_ *testing.T, f *recoveryFixture) { delete(f.core, "pods/"+name(f)+"-0") }, false},
		"other voter":   {func(_ *testing.T, f *recoveryFixture) { f.voters[slotClaim(f.disk.in.ID, 0)] = emptyVoterCluster }, false},
		"older journal": {func(_ *testing.T, f *recoveryFixture) { clear(f.store) }, false},
	} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			in, sec := f.load()
			tc.set(t, f)
			for _, lose := range []string{"", vaultRecoveryReleasing, "none"} {
				if f.lose = lose; lose == "" {
					f.failSave = f.saves + 2 // after the independent storage has opened
				}
				if r := f.run(); r.r.Recovery.Phase != "" {
					waiting, err := r.abandon(t.Context())
					if err == nil && waiting != "" || err != nil && lose == "none" && tc.open {
						t.Fatal(waiting, err)
					}
				}
			}
			if !tc.open {
				f.closed(t)
				return
			}
			f.serves(t)
			after, still := f.load()
			r := f.record()
			if !reflect.DeepEqual(after.Status.Vault, in.Status.Vault) || *still.Vault != *sec.Vault || !r.LastRecovery.Abandoned || len(r.RetainedDisks) != 0 || len(f.posts)+len(f.deleted) != 0 || f.app == nil {
				t.Fatal("an abandoned case changed something", r)
			}
		})
	}
}

func TestVaultContinuityEndsOneCase(t *testing.T) {
	c, ctx := anchorFixture(t), t.Context()
	id, cluster, seal := anchorFixtureID, testVaultCluster, anchorFixtureSeal
	first, second := fixtureHead(1, "1"), fixtureHead(2, "2")
	if c.prepareIndependentVaultAnchor(id, cluster, seal) != nil || c.Advance(ctx, id, cluster, seal, VaultJournalHead{}, first) != nil {
		t.Fatal("fixture")
	}
	if _, err := c.FenceRecovery(ctx, id, cluster, seal, restoreFixtureCase); err != nil {
		t.Fatal(err)
	}
	if c.advanceCase(ctx, id, cluster, seal, restoreFixtureCase, first, second) == nil {
		t.Fatal("cutover before the restore was permitted")
	}
	dispatch := vaultRestoreDispatch{TargetVolumeUID: diskPVC, SnapshotVersionSHA256: strings.Repeat("a", 64), SnapshotSHA256: strings.Repeat("b", 64)}
	if err := c.consumeRecoveryDispatch(ctx, id, cluster, seal, restoreFixtureCase, first, dispatch); err != nil {
		t.Fatal(err)
	}
	if c.advanceCase(ctx, id, cluster, seal, secondCase, first, second) == nil || c.Advance(ctx, id, cluster, seal, first, second) == nil {
		t.Fatal("advanced without the open case")
	}
	for range 2 {
		if err := c.advanceCase(ctx, id, cluster, seal, restoreFixtureCase, first, second); err != nil {
			t.Fatal(err)
		}
	}
	if c.endRecovery(ctx, id, cluster, seal, secondCase, second) == nil || c.endRecovery(ctx, id, cluster, seal, restoreFixtureCase, first) == nil || c.Check(ctx, id, cluster, seal, second) == nil {
		t.Fatal("opened for another case or an older head")
	}
	for range 2 {
		if err := c.endRecovery(ctx, id, cluster, seal, restoreFixtureCase, second); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Check(ctx, id, cluster, seal, second); err != nil {
		t.Fatal(fmt.Errorf("closed after the case: %w", err))
	}
	if _, spent, err := c.recoveryState(ctx, id, cluster, seal); err != nil || spent {
		t.Fatal("the next case has no restore", err)
	}
}
