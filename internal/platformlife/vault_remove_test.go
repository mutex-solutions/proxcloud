package platformlife

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// removalRecords is the store as a Remove asks it, with the guard of Store.Mutate on every write.
type removalRecords struct {
	guardedState
	refuse   error
	archived int
}

func (r *removalRecords) vaultRemovable(_ context.Context, in *Installation) (string, error) {
	if in.Status.Vault.Onboarding.Phase == vaultAbandoning {
		return "", nil
	}
	return "", r.refuse
}
func (r *removalRecords) archiveVaultJob(context.Context, string) error { r.archived++; return nil }

type vaultRemoval struct {
	*platform
	records *removalRecords
	ended   []string // calls of VaultGone
	claim   string   // path of the claim
	volume  string
}

const (
	removalNS   = seedNS + "vault"
	removalApp  = appsPath + "pc-platform-vault"
	removalDisk = "vm-9999-pvc-" + diskPVC
)

// vaultRemoval is a platform with a published, exported Vault at the start of an approved Remove.
func newVaultRemoval(t *testing.T) *vaultRemoval {
	t.Helper()
	p := &vaultRemoval{platform: removal(t)}
	p.only(StageRemoveCluster)
	keys := testCertKeys(t)
	p.mutate(func(run *Run, in *Installation, sec *Secrets) {
		run.DeleteData = true
		in.Spec.ObjectStore = storeRunInstallation(t).Spec.ObjectStore
		settleVault(t, in, sec, keys, *vaultBOM(t).Feature(FeatureVault))
		in.Status.Providers.Vault = FeatureVault // the fake Disable answers the kinds it was asked for
		in.Status.Vault.Onboarding.Phase = vaultAwaitingCustody
	})
	p.records = &removalRecords{guardedState: guardedState{p.r.State, keys}}
	p.r.State = p.records
	p.r.VaultGone = func(_ context.Context, id, provider, actor string, at time.Time) error {
		if actor == "" || at.IsZero() {
			t.Error("the end has no actor or no time")
		}
		p.ended = append(p.ended, id+"/"+provider)
		return nil
	}
	_, in, _ := p.state.snapshot()
	p.claim, p.volume = removalNS+"/persistentvolumeclaims/raft-bao-"+in.ID+"-0", recoveryVolumes+"/pvc-"+diskPVC
	labels := map[string]any{"installation": in.ID, "app.kubernetes.io/managed-by": ManagedBy, "proxcloud.io/vault-operation": diskOp}
	app := meta("pc-platform-vault", map[string]any{"app.kubernetes.io/managed-by": ManagedBy, "proxcloud.io/platform-installation": in.ID, "proxcloud.io/component": FeatureVault})
	app["metadata"].(map[string]any)["uid"] = "app-uid"
	p.seed.put(removalApp, app)
	p.wl.put(removalNS, map[string]any{"metadata": map[string]any{"name": FeatureVault, "uid": diskNS, "labels": labels, "finalizers": []any{"kubernetes"}}})
	p.wl.put(p.claim, p.pvc("raft-bao-"+in.ID+"-0", diskPVC))
	pv := vaultPV(in)
	pv["apiVersion"], pv["kind"], pv["status"] = "v1", "PersistentVolume", map[string]any{"phase": "Bound"}
	pv["metadata"].(map[string]any)["resourceVersion"] = "1"
	p.wl.drop(recoveryVolumes)
	p.wl.drop(recoveryVolumes + "/pvc-etcd")
	p.wl.drop(recoveryVolumes + "/pvc-tenant")
	p.wl.put(p.volume, pv)
	p.wl.put(recoveryClass, stdStorageClass("fixture-rv"))
	p.wl.listEnvelopes = map[string]map[string]any{}
	for path, kind := range map[string]string{removalNS + "/persistentvolumeclaims": "PersistentVolumeClaimList", seedNS + "kube-system/persistentvolumeclaims": "PersistentVolumeClaimList", recoveryVolumes: "PersistentVolumeList"} {
		p.wl.listEnvelopes[path] = map[string]any{"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"resourceVersion": "fixture-rv"}}
	}
	p.pve.disks = append(p.pve.disks, removalDisk)
	return p
}

func (p *vaultRemoval) pvc(name, uid string) map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": name, "namespace": FeatureVault, "uid": uid, "resourceVersion": "1"},
		"spec": map[string]any{"volumeName": "pvc-" + uid}, "status": map[string]any{"phase": "Bound"}}
}

func (p *vaultRemoval) waits(says string) {
	p.t.Helper()
	if end := p.once(); !strings.HasPrefix(end, "defer:") || !strings.Contains(p.stage(StageRemoveCluster).Message, says) {
		p.t.Fatalf("%s, want to wait for %q: %+v", end, says, p.stage(StageRemoveCluster))
	}
	_, in, sec := p.state.snapshot()
	if in.Status.Vault == nil || in.Status.Vault.Onboarding.Phase != vaultAbandoning || sec.Vault == nil || len(p.ended) != 0 {
		p.t.Fatal("the records went before the disk, or the deletion is not recorded")
	}
	if p.seed.obj(capiNS+"clusters/pc-platform") == nil || len(p.pve.writes) != 0 {
		p.t.Fatal("something else of the platform went before the Vault")
	}
}

func TestRemoveDeletesAnExportedVaultFirst(t *testing.T) {
	p := newVaultRemoval(t)
	p.waits("delete the namespace vault")
	if p.seed.obj(removalApp) != nil || dig(p.wl.obj(removalNS), "metadata", "deletionTimestamp") == nil || !slices.Equal(p.disabledOnly, []string{FeatureVault}) {
		t.Fatal("the provider, Argo CD and the namespace did not go in this order")
	}
	// The run is interrupted here: each later look starts from the records.
	p.records.refuse = ErrVaultPreserved
	p.wl.drop(removalNS)
	p.wl.drop(p.claim)
	p.waits("volume pvc-" + diskPVC)
	p.wl.drop(p.volume)
	p.waits("disk " + removalDisk)
	p.pve.disks = slices.DeleteFunc(p.pve.disks, func(d string) bool { return d == removalDisk })
	p.jobs.loseWhen = func() bool { _, in, _ := p.state.snapshot(); return in.Status.Vault != nil } // the lease is lost at the last commit
	p.once()
	if _, in, sec := p.state.snapshot(); in.Status.Vault == nil || sec.Vault == nil || p.records.archived != 0 {
		t.Fatal("a run without its lease cleared the records")
	}
	p.jobs.lost, p.jobs.loseWhen = false, nil

	_, was, _ := p.state.snapshot()
	for range 3 {
		if p.once(); len(p.ended) != 0 {
			break
		}
	}
	_, in, sec := p.state.snapshot()
	if in.vaultRecorded() || in.Spec.Vault != nil || sec.Vault != nil || in.Rev != was.Rev+1 || p.records.archived != 1 || !slices.Equal(p.ended, []string{in.ID + "/" + FeatureVault}) {
		t.Fatalf("records after the disk is gone: %+v, ended %v, archived %d", in.Status, p.ended, p.records.archived)
	}
	if len(in.Status.Clusters) == 0 || in.Status.Providers.Kubernetes == "" {
		t.Fatal("records of the platform went with those of the Vault")
	}
	p.seed.mu.Lock()
	for k := range p.seed.objs {
		if strings.HasPrefix(k, capiNS+"machines/") {
			delete(p.seed.objs, k)
		}
	}
	p.seed.mu.Unlock()
	if end := p.until(8); end != "complete" || len(p.ended) != 1 {
		t.Fatalf("the platform did not go after the Vault: %s %+v", end, p.stage(StageRemoveCluster))
	}
}

// After a restore the first disk stays next to the one in use: both are the Vault's, and both have to go.
func TestRemoveTakesTheDisksThatRecoveriesLeft(t *testing.T) {
	p := newVaultRemoval(t)
	p.state.retained = []VaultWorkload{{ClaimUID: diskClass}}
	p.wl.put(removalNS+"/persistentvolumeclaims/raft-r2-bao-pi-0123abcd-0", p.pvc("raft-r2-bao-pi-0123abcd-0", diskClass))
	p.pve.disks = append(p.pve.disks, vaultDiskName(diskClass))
	p.waits("delete the namespace vault")
	p.wl.drop(removalNS)
	p.wl.drop(p.volume)
	p.pve.disks = slices.DeleteFunc(p.pve.disks, func(d string) bool { return d == removalDisk })
	p.waits("disk " + vaultDiskName(diskClass))
}

func TestRemoveKeepsAVaultItCannotProve(t *testing.T) {
	for name, tc := range map[string]struct {
		says   string
		change func(*vaultRemoval)
	}{
		"not exported": {"vault/export", func(p *vaultRemoval) {
			p.records.refuse = &VaultRemoveRefused{Reason: "Send vault/export.", Projects: []string{"shop"}}
		}},
		"unrecorded raft claim": {"raft-r2-bao-pi-0123abcd-0", func(p *vaultRemoval) {
			p.wl.put(removalNS+"/persistentvolumeclaims/raft-r2-bao-pi-0123abcd-0", p.pvc("raft-r2-bao-pi-0123abcd-0", diskClass))
		}},
		"unrecorded raft disk": {"not the disk of a claim", func(p *vaultRemoval) {
			p.wl.put(recoveryVolumes+"/pvc-old", map[string]any{"apiVersion": "v1", "kind": "PersistentVolume", "metadata": map[string]any{"name": "pvc-old", "uid": diskClass, "resourceVersion": "1"}, "status": map[string]any{"phase": "Released"},
				"spec": map[string]any{"claimRef": map[string]any{"namespace": FeatureVault, "name": "raft-r2-bao-pi-0123abcd-0", "uid": diskOp}, "csi": map[string]any{"driver": csiDriver, "volumeHandle": "lab/pve1/local-lvm/vm-9999-pvc-old"}}})
		}},
		"incomplete inventory": {"could not be read completely", func(p *vaultRemoval) {
			p.wl.listEnvelopes[recoveryVolumes]["metadata"].(map[string]any)["remainingItemCount"] = 1
		}},
		"another provider": {"not the one", func(p *vaultRemoval) {
			p.r.Disable = func(context.Context, *Installation, *Secrets, ...string) (map[string]string, error) { return nil, nil }
		}},
		"seed gone": {"does not answer", func(p *vaultRemoval) {
			delete(p.pve.vms, 120)
			p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.Confirmed = true })
		}},
		"cluster gone": {"does not answer", func(p *vaultRemoval) { p.seed.drop(capiNS + "clusters/pc-platform") }},
		"no approval": {"approval (deleteData)", func(p *vaultRemoval) {
			p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.DeleteData = false })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newVaultRemoval(t)
			tc.change(p)
			_, was, sealed := p.state.snapshot()
			end := p.until(4)
			run, in, sec := p.state.snapshot()
			if end != "fail:"+CodeVaultPreserved || !strings.Contains(run.Message, tc.says) {
				t.Fatalf("%s: %s", end, run.Message)
			}
			if !reflect.DeepEqual(in.Status.Vault, was.Status.Vault) || !reflect.DeepEqual(sec.Vault, sealed.Vault) || p.k8sWrites() != 0 || len(p.pve.writes) != 0 || len(p.ended) != 0 {
				t.Fatal("something was deleted or forgotten", p.seed.writes, p.wl.writes, p.pve.writes)
			}
		})
	}
}

// lostPlatform is an approved Remove with the phrase of a lost platform: no seed VM, and nothing answers at the cluster's
// address. One machine of it is left, next to VMs and disks of others.
func lostPlatform(t *testing.T) *vaultRemoval {
	p := newVaultRemoval(t)
	delete(p.pve.vms, 120)
	for id, tags := range map[int]string{201: "proxcloud;pc-platform;pc-platform-" + inID, 202: "proxcloud;pc-platform;pc-platform-pi-ffffffff"} {
		p.pve.vms[id] = &fakeVM{system: true, running: true, cfg: map[string]any{"name": "vm", "tags": tags}}
	}
	p.state.retained = []VaultWorkload{{ClaimUID: diskClass}} // of a recovery case; its volume was never recorded
	p.pve.disks = append(p.pve.disks, vaultDiskName(diskClass), "vm-9999-pvc-old")
	p.records.refuse = ErrVaultPreserved // nobody can export this Vault
	p.r.Dial = func(context.Context, string) error { return errors.New("no route to host") }
	p.mutate(func(run *Run, in *Installation, _ *Secrets) {
		run.Confirmed, run.LostPlatform = true, true
		run.FromPhase, in.Status.Phase = PhaseReady, PhaseRemoving // what StartRun records
	})
	return p
}

func TestRemoveOfALostPlatformWithAVault(t *testing.T) {
	for _, loseCommit := range []bool{false, true} {
		p := lostPlatform(t)
		if loseCommit { // the lease is lost at the last commit of the Vault
			p.jobs.loseWhen = func() bool { return !slices.Contains(p.pve.disks, vaultDiskName(diskClass)) }
			p.once()
			if _, in, sec := p.state.snapshot(); in.Status.Vault == nil || sec.Vault == nil || p.records.archived != 0 {
				t.Fatal("a run without its lease cleared the records")
			}
			p.jobs.lost, p.jobs.loseWhen = false, nil
		}
		if end := p.until(12); end != "complete" {
			t.Fatalf("%s: %+v", end, p.stage(StageRemoveCluster))
		}
		_, in, sec := p.state.snapshot()
		if in.vaultRecorded() || in.Spec.Vault != nil || sec.Vault != nil || p.records.archived != 1 || !slices.Equal(p.ended, []string{in.ID + "/" + FeatureVault}) {
			t.Fatalf("records left: %+v, ended %v, archived %d", in.Status, p.ended, p.records.archived)
		}
		if p.pve.vms[201] != nil || p.pve.vms[202] == nil || !slices.Equal(p.pve.disks, []string{"vm-9999-pvc-etcd", "vm-9999-pvc-tenant"}) || p.k8sWrites() != 0 {
			t.Fatal("wrong VMs or disks left", p.pve.vms, p.pve.disks)
		}
	}
}

// A Proxmox host that is lost too does not keep the platform for ever: the run lists what it could not see there.
func TestRemoveOfALostPlatformListsAnOfflineHost(t *testing.T) {
	p := lostPlatform(t)
	p.pve.nodesFirst = []map[string]any{{"node": "pve9", "status": "offline"}}
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		in.Status.Volumes = append(in.Status.Volumes, Volume{Handle: "lab/pve9/local-lvm/vm-9999-pvc-away", Component: "kamaji-etcd", PVC: "kamaji-system/away"})
	})
	if end := p.until(12); end != "complete" {
		t.Fatalf("%s: %+v", end, p.stage(StageRemoveCluster))
	}
	if it := item(p.stage(StageRemoveCluster), "volume-vm-9999-pvc-away"); it == nil || it.State != "not checked" {
		t.Fatalf("%+v", p.stage(StageRemoveCluster).Items)
	}
}

func TestRemoveOfALostPlatformNeedsProof(t *testing.T) {
	for name, tc := range map[string]struct {
		says   string
		phase  string // the installation was ready before the run
		change func(*vaultRemoval)
	}{
		"cluster answers": {"still answers", PhaseReady, func(p *vaultRemoval) {
			looks := 0
			p.r.Dial = func(context.Context, string) error {
				if looks++; looks < 3 {
					return errors.New("timeout")
				}
				return nil
			}
		}},
		"seed VM exists": {"still exists", PhaseReady, func(p *vaultRemoval) {
			p.pve.vms[120] = newVaultRemoval(p.t).pve.vms[120]
		}},
		"without the phrase": {LostPlatformConfirm("lab"), PhaseFailed, func(p *vaultRemoval) {
			p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.LostPlatform = false })
		}},
		"after a failed run": {"still exists", PhaseFailed, func(p *vaultRemoval) {
			p.pve.vms[120] = newVaultRemoval(p.t).pve.vms[120]
			p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.FromPhase = PhaseFailed })
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := lostPlatform(t)
			tc.change(p)
			_, was, sealed := p.state.snapshot()
			end := p.until(4)
			run, in, sec := p.state.snapshot()
			if end != "fail:"+CodeVaultPreserved || !strings.Contains(run.Message, tc.says) {
				t.Fatalf("%s: %s", end, run.Message)
			}
			if !reflect.DeepEqual(in.Status.Vault, was.Status.Vault) || !reflect.DeepEqual(sec.Vault, sealed.Vault) || p.k8sWrites() != 0 || len(p.pve.writes) != 0 || p.disabled != 0 || len(p.ended) != 0 {
				t.Fatal("something was deleted or forgotten", p.pve.writes)
			}
			if in.Status.Phase != tc.phase { // any phase but ready closes the Vault for every project
				t.Fatalf("phase %s, want %s", in.Status.Phase, tc.phase)
			}
		})
	}
}

// A cancel before the loss is proven leaves the platform in service; after it, the provider and the Vault are closed.
func TestCancelOfALostPlatformRemove(t *testing.T) {
	for _, proven := range []bool{false, true} {
		p, want := lostPlatform(t), PhaseReady
		if proven {
			want = PhaseFailed
			p.r.Disable = func(context.Context, *Installation, *Secrets, ...string) (map[string]string, error) {
				p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.CancelRequested = true })
				return map[string]string{FeatureVault: "private"}, nil
			}
		} else {
			p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.CancelRequested = true })
		}
		p.until(4)
		run, in, _ := p.state.snapshot()
		if run.State != RunCancelled || in.Status.Phase != want || len(p.pve.writes) != 0 {
			t.Fatalf("proven %v: run %s, phase %s, want %s, writes %v", proven, run.State, in.Status.Phase, want, p.pve.writes)
		}
	}
}

// Three voters: the disk of each is recorded, and each has to be gone.
func TestVaultRemovalCountsEveryVoter(t *testing.T) {
	in := vaultSpecFixture(t)
	in.Status.Vault = &VaultStatus{SealID: "seal-1", Onboarding: VaultOnboarding{Operation: diskOp, NamespaceUID: diskNS, ClaimUID: "a", Peers: [2]VaultClaimReceipt{{ClaimUID: "b"}, {ClaimUID: "c"}}, Replicas: 3}}
	in.Status.Vault.Workload = VaultWorkload{ClaimUID: "a", HAStage: vaultStageThree, Peers: [2]VaultMember{{ClaimUID: "b"}, {ClaimUID: "moved"}}}
	a := &vaultAbandon{in: in}
	if got := a.claims(); !slices.Equal(got, []string{"a", "b", "c", "moved"}) {
		t.Fatal(got)
	}
	for uid, want := range map[string]bool{"a": true, "c": true, "moved": true, "d": false, "": false} {
		if a.ourClaim(t.Context(), "raft", uid, "") != want || a.ourClaim(t.Context(), "raft", uid, "other-disk") {
			t.Error(uid)
		}
	}
}

func TestVaultRemoveNeedsTheWholeExport(t *testing.T) {
	in, sec := vaultSealFixture(t)
	settleVault(t, in, sec, testCertKeys(t), *vaultBOM(t).Feature(FeatureVault))
	in.ServiceID = "loc-fixed"
	now := time.Now().UTC()
	withdrawn := now.Add(-time.Hour)
	head := VaultJournalHead{Sequence: 3, SHA256: strings.Repeat("a", 64)}
	good := func() *vaultJobRecord {
		r := &vaultJobRecord{ID: in.ID, ClusterID: installCluster, SealID: in.Status.Vault.SealID, Head: head, LastGoodHead: head,
			Site: &vaultSiteRecord{Location: in.ServiceID, Region: "lab", WorkloadDigest: vaultWorkloadDigest(in),
				Custody: &VaultCustodyReceipt{InstallationID: in.ID, SealID: in.Status.Vault.SealID, Recipient: strings.Repeat("b", 40), KitSHA256: strings.Repeat("c", 64), ConfirmedAt: now.Add(-24 * time.Hour)}}}
		at := now.Add(-30 * time.Minute)
		r.LastGood = VaultSnapshot{InstallationID: in.ID, SealID: r.SealID, ClusterID: installCluster, ServerVersion: "2.7.4", Voter: "bao-" + in.ID + "-0", TakenAt: at, Version: "v7", SHA256: strings.Repeat("d", 64), Size: 10,
			Object: "snapshots/" + installCluster + "/" + r.SealID + "/" + at.Format("20060102T150405Z") + "-" + strings.Repeat("e", 32) + ".snap"}
		r.LastExport = VaultExportReceipt{CompletedAt: now.Add(-time.Minute), SnapshotVersion: "v7", Journal: head}
		return r
	}
	if missing := good().removeNeeds(in, withdrawn, now); missing != "" {
		t.Fatal(missing)
	}
	for name, tc := range map[string]struct {
		says   string
		at     time.Time
		change func(*vaultJobRecord)
	}{
		"in service":               {"vault/withdraw", time.Time{}, func(*vaultJobRecord) {}},
		"no kit":                   {"vault/custody", withdrawn, func(r *vaultJobRecord) { r.Site.Custody = nil }},
		"snapshot from before":     {"vault/snapshot", now.Add(-time.Minute), func(*vaultJobRecord) {}},
		"no export":                {"not exported", withdrawn, func(r *vaultJobRecord) { r.LastExport = VaultExportReceipt{} }},
		"export of another copy":   {"not exported", withdrawn, func(r *vaultJobRecord) { r.LastExport.SnapshotVersion = "v6" }},
		"journal moved since":      {"not exported", withdrawn, func(r *vaultJobRecord) { r.Head.Sequence++ }},
		"open recovery":            {"recovery case", withdrawn, func(r *vaultJobRecord) { r.Recovery.Phase = vaultRecoveryFenced }},
		"open journal change":      {"journal", withdrawn, func(r *vaultJobRecord) { r.Pending = &VaultFenceEntry{} }},
		"record of another volume": {"another voter", withdrawn, func(r *vaultJobRecord) { r.Site.WorkloadDigest = "" }},
	} {
		r := good()
		tc.change(r)
		if missing := r.removeNeeds(in, tc.at, now); !strings.Contains(missing, tc.says) {
			t.Errorf("%s: %q", name, missing)
		}
	}
	if missing := (*vaultJobRecord)(nil).removeNeeds(in, withdrawn, now); missing == "" {
		t.Error("removed without a record")
	}
}

// Only an approved Remove takes the records away, in its two steps.
func TestVaultCheckpointOfARemove(t *testing.T) {
	in, sec := vaultSealFixture(t)
	keys := testCertKeys(t)
	settleVault(t, in, sec, keys, *vaultBOM(t).Feature(FeatureVault))
	in.Status.Providers = &ProviderIDs{Vault: "p", ObjectStorage: "s3"}
	allowed := &Run{InstallationID: in.ID, Kind: RunRemove, DeleteData: true}
	refused := []*Run{{InstallationID: in.ID, Kind: RunRemove}, {InstallationID: in.ID, Kind: RunApply, DeleteData: true}, {InstallationID: "pi-ffffffff", Kind: RunRemove, DeleteData: true}}
	step := func(change func(*Installation, *Secrets)) {
		t.Helper()
		before := vaultCheckpoint(in, sec)
		change(in, sec)
		for _, run := range refused {
			if before.check(keys, run, in, sec) == nil {
				t.Errorf("%s of %s with deleteData %v", run.Kind, run.InstallationID, run.DeleteData)
			}
		}
		if err := before.check(keys, allowed, in, sec); err != nil {
			t.Fatal(err)
		}
	}
	before := vaultCheckpoint(in, sec)
	closed, kept := *in, *sec
	closed.Status.Providers = &ProviderIDs{Vault: "p"}
	closed.dropVaultRecords()
	kept.Vault = nil
	if before.check(keys, allowed, &closed, &kept) == nil {
		t.Fatal("cleared before the deletion was recorded")
	}
	in.Spec.Vault = before.spec
	settled := in.Status.Vault.Onboarding.Phase
	step(func(in *Installation, _ *Secrets) { in.Status.Vault.Onboarding.Phase = vaultAbandoning })
	half := vaultCheckpoint(in, sec)
	if in.Status.Vault.Onboarding.Phase = settled; half.check(keys, allowed, in, sec) == nil {
		t.Fatal("a deletion that began was taken back")
	}
	in.Status.Vault.Onboarding.Phase = vaultAbandoning
	step(func(in *Installation, sec *Secrets) { in.dropVaultRecords(); sec.Vault = nil })
	if in.vaultRecorded() || in.Status.Providers.ObjectStorage != "s3" {
		t.Fatal("wrong records left")
	}
}

func TestVaultProviderIsRecognized(t *testing.T) {
	in, sec := vaultSealFixture(t)
	settleVault(t, in, sec, testCertKeys(t), *vaultBOM(t).Feature(FeatureVault))
	in.Status.Providers = &ProviderIDs{Vault: "p"}
	row := func() *externalservice.ExternalService {
		es, err := in.StagedVaultProvider("lab")
		if err != nil {
			t.Fatal(err)
		}
		es.ID = "p"
		return es
	}
	if !in.GaveConnection(row(), &Secrets{}) {
		t.Fatal("the published provider is not recognized")
	}
	for name, change := range map[string]func(*externalservice.ExternalService){
		"ID": func(es *externalservice.ExternalService) { es.ID = "other" },
		"host": func(es *externalservice.ExternalService) {
			es.Config["vault"] = map[string]any{"host": "other.example.invalid"}
		},
		"secret": func(es *externalservice.ExternalService) { es.Secret = map[string]any{"token": "x"} },
	} {
		es := row()
		if change(es); in.GaveConnection(es, &Secrets{}) {
			t.Error("another", name)
		}
	}
	// Publishing again gives back exactly the row that was published.
	want, es := row(), row()
	want.Status, es.Status = externalservice.StatusPrivate, externalservice.StatusPrivate
	if ReturnVaultProvider(es) {
		t.Fatal("a provider in service was returned")
	}
	doc := map[string]any{"status": es.Status, "config": es.Config}
	DisableProvider(doc)
	es.Status, es.Config[vaultWithdrawnKey] = str(doc, "status"), time.Now().Format(time.RFC3339Nano)
	if !ReturnVaultProvider(es) || !reflect.DeepEqual(es, want) {
		t.Fatalf("%+v", es)
	}
}

func TestVaultRemoveRefusalNamesProjects(t *testing.T) {
	err := &VaultRemoveRefused{Reason: "Export it.", Projects: slices.Repeat([]string{"shop"}, 23)}
	if !errors.Is(err, ErrVaultPreserved) || strings.Count(err.Error(), "shop") != 20 || !strings.Contains(err.Error(), "and 3 more") {
		t.Fatal(err)
	}
}
