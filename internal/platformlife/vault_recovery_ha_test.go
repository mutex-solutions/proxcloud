package platformlife

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func newHARecoveryFixture(t *testing.T) *recoveryFixture {
	return recoveryFixtureOf(t, newHAInstallFixture(t, ""))
}

// oldKept: the claims of the old voters are there with their disks, and no pod uses one.
func (f *recoveryFixture) oldKept(t *testing.T, slot int) {
	t.Helper()
	for i := range vaultHAVoters {
		claim := f.names(slot).claim(i).Name()
		if f.core["persistentvolumeclaims/"+claim] == nil {
			t.Fatal("the claim of an old voter is gone", claim)
		}
		pods, _ := f.ListPods(t.Context(), "", "")
		for _, pod := range pods {
			if slices.Contains(podClaims(pod), claim) {
				t.Fatal("an old claim is mounted", claim)
			}
		}
	}
}

func TestVaultRecoveryRestoresThreeVoters(t *testing.T) {
	lost := 0
	for fail := 0; fail <= lost+1; fail++ { // each commit after the restore is lost once
		f := newHARecoveryFixture(t)
		before, _ := f.load()
		f.ready()
		target := f.record().Recovery.Target
		if target.HAStage != vaultStageSeed || target.Peers != [2]VaultMember{} || target.DataSlot != 1 || len(f.deleted) != 4 {
			t.Fatalf("wrong target %+v %v", target, f.deleted)
		}
		for i := range vaultHAVoters {
			if f.core["persistentvolumeclaims/"+f.names(1).claim(i).Name()] == nil || (f.core["pods/"+f.names(1).pod(i)] != nil) != (i == 0) {
				t.Fatal("before the restore only the first voter runs, and each has a new claim", i)
			}
		}
		f = restoredFixtureOf(t, f)
		if !slices.Equal(f.posts, []string{f.names(1).claim(0).Name()}) || f.core["pods/"+f.names(1).pod(1)] != nil {
			t.Fatal("not one restore into the first voter alone", f.posts)
		}
		f.saves, f.failSave = 0, fail
		if p, err := f.continued(); err != nil || p.Phase != VaultRecoveryFinished {
			t.Fatal("lost commit", fail, p, err)
		}
		if fail == 0 {
			if lost = f.saves; lost < 10 {
				t.Fatal("too few commits for this test", lost)
			}
		}
		f.serves(t)
		f.oldKept(t, 0)
		in, _ := f.load()
		r, w := f.record(), in.Status.Vault.Workload
		if w.HAStage != vaultStageThree || w.DataSlot != 1 || w.ClusterID != f.original || !slices.Equal(r.RetainedDisks, []VaultWorkload{before.Status.Vault.Workload}) || !f.cutovers[0].Proven || len(f.posts) != 1 {
			t.Fatalf("wrong records after lost commit %d: %+v %+v", fail, w, r)
		}
		for i, m := range w.members() {
			claim := f.names(1).claim(i).Name()
			if m.ClaimUID != str(f.core["persistentvolumeclaims/"+claim], "metadata", "uid") || !strings.HasPrefix(m.VolumeHandle, fmt.Sprintf("az1/pve%d/", i+1)) || !slices.Equal(podClaims(f.core["pods/"+f.names(1).pod(i)]), []string{claim}) {
				t.Fatal("wrong disk of voter", i, m)
			}
		}
		if values := dig(f.app, "spec", "source", "helm", "valuesObject"); dig(values, "haStage") != vaultStageThree || dig(values, "native", "tlsSecret") != "vault-edge-tls-1" {
			t.Fatal("no workload edge with three voters", values)
		}
	}
}

func TestVaultRecoveryStaysClosedWithTwoVoters(t *testing.T) {
	f := restoredFixtureOf(t, newHARecoveryFixture(t))
	before, _ := f.load()
	f.mode = "third voter behind"
	p, err := f.continued()
	if err != nil || p.Phase != vaultRecoveryJoining || !strings.Contains(p.Waiting, f.names(1).pod(2)) || !strings.Contains(p.Waiting, "has not caught up") {
		t.Fatal("does not wait for the third voter", p, err)
	}
	f.closed(t)
	in, _ := f.load()
	if r := f.record(); in.Status.Vault.Workload != before.Status.Vault.Workload || r.Recovery.Target.HAStage != vaultStageJoin || r.Recovery.Action != VaultRebuildGrants || len(f.cutovers) != 0 {
		t.Fatalf("two voters were taken for the restored Vault: %+v", r.Recovery)
	}

	// A new case after that uses other disks and remembers all of these: the third has a disk that no record of a voter names.
	first := f.record()
	if err := f.anchor.ReplaceRecovery(t.Context(), in.ID, first.ClusterID, first.SealID, restoreFixtureCase, secondCase); err != nil {
		t.Fatal(err)
	}
	f.mode = ""
	f.open(secondCase)
	var pvs []map[string]any
	for key, o := range f.core {
		if strings.HasPrefix(key, "persistentvolumes/") {
			o["spec"].(map[string]any)["claimRef"].(map[string]any)["namespace"] = FeatureVault
			pvs = append(pvs, o)
		}
	}
	if err := in.vaultVolumes(pvs, f.record().RetainedDisks); err != nil || len(pvs) != 6 {
		t.Fatal("an Apply would not know a disk of the replaced case", len(pvs), err)
	}
	f.ready()
	f.oldKept(t, 0)
	f.oldKept(t, 1)
	if _, err := f.restore(); err != nil {
		t.Fatal(err)
	}
	if p, err := f.continued(); err != nil || p.Phase != VaultRecoveryFinished {
		t.Fatal(p, err)
	}
	f.serves(t)
	if in, _ := f.load(); in.Status.Vault.Workload.DataSlot != 2 || in.completeVault() == nil {
		t.Fatalf("%+v", in.Status.Vault.Workload)
	}
}

func TestVaultRecoveryStopsThreeVotersTogether(t *testing.T) {
	// One set that would take its claims with it stops the step before any voter goes.
	f := newHARecoveryFixture(t)
	dig(f.core["statefulsets/"+f.names(0).set(2)], "spec", "persistentVolumeClaimRetentionPolicy").(map[string]any)["whenDeleted"] = "Delete"
	p, err := f.next()
	var stop VaultInstallStop
	if !errors.As(err, &stop) || p.Phase != vaultRecoveryFenced || !slices.Equal(f.deleted, []string{"application"}) {
		t.Fatal(p, err, f.deleted)
	}

	// A pod of a peer that still runs keeps the new disks away.
	f = newHARecoveryFixture(t)
	f.keepPod = true
	for range 3 {
		p, err = f.next()
	}
	if err != nil || p.Phase != vaultRecoveryFenced || p.Waiting == "" || f.core["persistentvolumeclaims/"+f.names(1).claim(0).Name()] != nil {
		t.Fatal(p, err)
	}

	// A claim of someone else for one voter: the slot is passed over for all three.
	f = newHARecoveryFixture(t)
	f.core["persistentvolumeclaims/"+f.names(1).claim(2).Name()] = map[string]any{"metadata": map[string]any{"uid": diskClass}}
	f.ready()
	if rec := f.record().Recovery; rec.Target.DataSlot != 2 || rec.Claim.Peers[1].ClaimUID != str(f.core["persistentvolumeclaims/"+f.names(2).claim(2).Name()], "metadata", "uid") {
		t.Fatalf("%+v", rec)
	}
}

func TestVaultRecoveryAbandonThreeVoters(t *testing.T) {
	for mode, set := range map[string]func(*recoveryFixture){
		"":                nil,
		"peer stopped":    func(f *recoveryFixture) { delete(f.core, "statefulsets/"+f.names(0).set(1)) },
		"peer moved":      func(f *recoveryFixture) { f.set(2, 1); f.pod(2) },
		"app was deleted": func(f *recoveryFixture) { f.app = nil },
	} {
		t.Run(mode, func(t *testing.T) {
			f := newHARecoveryFixture(t)
			if set != nil {
				set(f)
			}
			waiting, err := f.run().abandon(t.Context())
			if strings.HasPrefix(mode, "peer") {
				if err == nil {
					t.Fatal("abandoned", waiting)
				}
				f.closed(t)
				return
			}
			if err != nil || waiting != "" || f.app == nil {
				t.Fatal(waiting, err)
			}
			f.serves(t)
		})
	}
}
