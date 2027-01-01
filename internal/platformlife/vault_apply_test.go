package platformlife

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// settleVault gives in, which has the store and a platform, a Vault as
// ContinueVaultInstall leaves it.
func settleVault(t *testing.T, in *Installation, sec *Secrets, keys *textcrypt.BlobKeys, c Component) {
	t.Helper()
	from := vaultSpecFixture(t)
	in.Spec.Vault, in.Spec.ObjectStore.AdminSources = from.Spec.Vault, from.Spec.ObjectStore.AdminSources
	if err := in.PrepareVaultSeal(keys, sec, true); err != nil {
		t.Fatal(err)
	}
	v, now := in.Spec.Vault, time.Now().UTC().Add(-time.Hour)
	in.Status.Vault.Onboarding = VaultOnboarding{Operation: diskOp, NamespaceUID: diskNS, ClassUID: diskClass, ClaimUID: diskPVC, ClaimVersion: "1", ClaimGiB: v.SizeGiB, Phase: vaultRunning}
	in.Status.Vault.Workload = VaultWorkload{Host: v.Host, Address: v.Address, SizeGiB: v.SizeGiB, ClusterID: installCluster, NamespaceUID: diskNS, ClaimUID: diskPVC, VolumeUID: installVolume,
		VolumeHandle: "lab/pve1/local-lvm/vm-9999-pvc-" + diskPVC, SealSecretUID: "30000000-0000-4000-8000-000000000001", ServerCASum: strings.Repeat("1", 64), ClientCertSum: strings.Repeat("2", 64)}
	in.Status.Components = append(in.Status.Components, ComponentStatus{Name: c.Name, Cluster: c.Cluster, Version: c.Chart.Version, Digest: c.Chart.Digest, AppliedAt: &now, Managed: true})
	if err := in.vaultHeld(); err != nil {
		t.Fatal("not settled", err)
	}
}

func vaultPV(in *Installation) map[string]any {
	w := in.Status.Vault.Workload
	return map[string]any{"metadata": map[string]any{"name": "pvc-" + w.ClaimUID, "uid": w.VolumeUID},
		"spec": map[string]any{"claimRef": map[string]any{"namespace": FeatureVault, "name": "raft-bao-" + in.ID + "-0", "uid": w.ClaimUID}, "csi": map[string]any{"driver": csiDriver, "volumeHandle": w.VolumeHandle}}}
}

// guardedState compares the Vault records on every write of a run, as Store.Mutate does.
type guardedState struct {
	RunState
	keys *textcrypt.BlobKeys
}

func (g guardedState) Mutate(ctx context.Context, id string, fn func(*Run, *Installation, *Secrets) error) error {
	return g.RunState.Mutate(ctx, id, func(run *Run, in *Installation, sec *Secrets) error {
		before := vaultCheckpoint(in, sec)
		if err := fn(run, in, sec); err != nil {
			return err
		}
		return before.check(g.keys, run, in, sec)
	})
}

func TestApplyWithARunningVault(t *testing.T) {
	b := storeRunFixture(t)
	for name, wave := range map[string]int{objectStoreTenant: 2, objectStoreInternal: 2, servicesGateway: 3} {
		comp(t, b, ClusterWorkload, name).Wave = wave // as in the release's BOM: Vault needs them before it
	}
	slices.SortStableFunc(b.Components, func(x, y Component) int { return cmp.Or(cmp.Compare(x.Cluster, y.Cluster), x.Wave-y.Wave) })
	b.Components = append(b.Components, *vaultBOM(t).Feature(FeatureVault))
	chart := &b.Components[len(b.Components)-1].Chart
	targetChart := *chart
	candidate, ok := Lookup(previousSHA256["0.20.0-rc.1"])
	if !ok {
		t.Fatal("missing 0.20.0-rc.1 BOM")
	}
	*chart = candidate.Feature(FeatureVault).Chart
	p := storeTLSPlatform(t, b, &StoreTLS{Mode: StoreTLSInternal}, nil, "")
	p.upTo(stageWorkloadPlatform)
	if end := p.until(30); end != "complete" {
		t.Fatalf("the platform: %s: %+v", end, p.stage(stageWorkloadPlatform))
	}
	if p.seed.obj(appsPath+"pc-platform-vault") != nil {
		t.Fatal("Vault rendered while it is off")
	}
	keys := testCertKeys(t)
	p.mutate(func(_ *Run, in *Installation, sec *Secrets) {
		settleVault(t, in, sec, keys, *b.Feature(FeatureVault))
		in.Status.Providers.Vault = "svc-vault"
	})
	p.r.State = guardedState{p.r.State, keys}
	_, was, sealed := p.state.snapshot()
	disk := "/api/v1/persistentvolumes/pvc-" + diskPVC
	p.wl.drop("/api/v1/persistentvolumes") // the fixed empty list: from here on the volumes that there are
	p.wl.put(disk, vaultPV(was))

	// apply runs one from the check of the platform to the end; phase is the one it starts from.
	apply := func(phase, want string) *Installation {
		t.Helper()
		p.start(t, "", "")
		p.mutate(func(run *Run, _ *Installation, _ *Secrets) {
			run.FromPhase = phase
			for i := range run.Stages {
				if run.Stages[i].ID == StageValidate {
					run.Stages[i] = Stage{ID: StageValidate, State: StagePending}
				}
			}
		})
		if end := p.until(60); end != want {
			run, _, _ := p.state.snapshot()
			t.Fatalf("apply: %s, want %s: %s %s", end, want, run.Code, run.Message)
		}
		_, in, sec := p.state.snapshot()
		if !reflect.DeepEqual(in.Status.Vault, was.Status.Vault) || !reflect.DeepEqual(in.Spec.Vault, was.Spec.Vault) || !reflect.DeepEqual(sec.Vault, sealed.Vault) || in.Status.Providers.Vault != "svc-vault" || slices.ContainsFunc(in.Status.Volumes, vaultVolume) {
			t.Fatalf("the run changed a Vault record: %+v %+v", in.Status.Vault, in.Status.Providers)
		}
		return in
	}
	row := func(in *Installation) ComponentStatus {
		return in.Status.Components[slices.IndexFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault })]
	}

	// The second one is the Retry of an Apply that failed.
	for _, phase := range []string{PhaseReady, PhaseFailed} {
		in := apply(phase, "complete")
		if got := row(in); got.Version != "0.5.0" || !got.AppliedAt.After(*row(was).AppliedAt) || in.Status.Phase != PhaseReady || !in.vaultRuntimeMatches() {
			t.Fatalf("after an apply from %s: %+v, %s", phase, got, in.Status.Phase)
		}
	}
	values := dig(p.seed.obj(appsPath+"pc-platform-vault"), "spec", "source", "helm", "valuesObject")
	if dig(values, "bootstrap") != false || dig(values, "sealID") != was.Status.Vault.SealID || dig(values, "dataSlot") != nil {
		t.Fatalf("the Vault application: %v", values)
	}

	// From 0.5.0, the synced chart changes the voter template but not the running pod.
	*chart = targetChart
	name := "bao-" + was.ID
	set := map[string]any{"metadata": map[string]any{"generation": 2}, "status": map[string]any{"observedGeneration": 2, "updateRevision": "new"}}
	pod := func(revision string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": name + "-0", "labels": map[string]any{"controller-revision-hash": revision}},
			"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
	}
	p.wl.put("/apis/apps/v1/namespaces/vault/statefulsets/"+name, set)
	p.wl.put("/api/v1/namespaces/vault/pods/"+name+"-0", pod("old"))
	if in := apply(PhaseReady, "complete"); row(in).Version != "0.5.0" || in.vaultRuntimeMatches() || !strings.Contains(p.stage(stageDone).Message, "still runs chart 0.5.0") {
		t.Fatalf("a sync counted as a rollout: %+v %q", row(in), p.stage(stageDone).Message)
	}
	p.wl.put("/api/v1/namespaces/vault/pods/"+name+"-0", pod("new"))
	if in := apply(PhaseReady, "complete"); row(in).Version != "0.5.2" || !in.vaultRuntimeMatches() {
		t.Fatalf("the rollout is not recorded: %+v", row(in))
	}

	// From 0.5.1 the pod still matches the voter template; no restart is needed.
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		for i := range in.Status.Components {
			if c := &in.Status.Components[i]; c.Name == FeatureVault {
				c.Version, c.Digest = "0.5.1", vaultChart051Digest
			}
		}
	})
	if in := apply(PhaseReady, "complete"); row(in).Version != "0.5.2" || !in.vaultRuntimeMatches() {
		t.Fatalf("a current voter needs no restart: %+v", row(in))
	}

	// Another disk in the namespace, or the recorded one replaced or gone, stops the run before it writes.
	second := vaultPV(was)
	second["metadata"].(map[string]any)["name"], second["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = "pvc-other", "raft-r1-bao-"+was.ID+"-0"
	replaced := vaultPV(was)
	replaced["metadata"].(map[string]any)["uid"] = "replaced"
	for what, change := range map[string]func(){
		"second":   func() { p.wl.put("/api/v1/persistentvolumes/pvc-other", second) },
		"replaced": func() { p.wl.put(disk, replaced) },
		"gone":     func() { p.wl.drop(disk) },
	} {
		p.wl.put(disk, vaultPV(was))
		p.wl.drop("/api/v1/persistentvolumes/pvc-other")
		change()
		if in := apply(PhaseReady, "fail:"+CodeVaultPreserved); in.Status.Phase != PhaseReady || len(p.appliedRevisions()) != 0 {
			t.Errorf("%s disk: phase %s, applied %v", what, in.Status.Phase, p.appliedRevisions())
		}
	}
	// The disk of a replaced recovery case stays on purpose, and only that one.
	p.wl.put(disk, vaultPV(was))
	p.wl.put("/api/v1/persistentvolumes/pvc-other", second)
	second["spec"].(map[string]any)["claimRef"].(map[string]any)["uid"] = "other"
	target := was.Status.Vault.Workload
	target.DataSlot, target.ClaimUID, target.VolumeUID, target.VolumeHandle = 1, "other", "", "" // its volume was not seen yet
	p.state.retained = []VaultWorkload{target}
	apply(PhaseReady, "complete")
	target.DataSlot = 2
	p.state.retained = []VaultWorkload{target}
	apply(PhaseReady, "fail:"+CodeVaultPreserved)
	p.state.retained = nil
	p.start(t, "", "")
	if end := p.until(30); end != "fail:"+CodeVaultPreserved { // the disk came after the first look
		t.Errorf("stage workload-platform went on: %s", end)
	}

	// A release without the chart must not take over the platform.
	p.wl.drop("/api/v1/persistentvolumes/pvc-other")
	b.Components = b.Components[:len(b.Components)-1]
	in := apply(PhaseReady, "fail:"+CodeVaultPreserved)
	if run, _, _ := p.state.snapshot(); in.Status.Phase != PhaseReady || !strings.Contains(run.Message, "no supported Vault chart") {
		t.Errorf("phase %s: %s", in.Status.Phase, run.Message)
	}
}

func TestVaultSettledGate(t *testing.T) {
	in, sec := vaultSealFixture(t)
	keys, c := testCertKeys(t), *vaultBOM(t).Feature(FeatureVault)
	settleVault(t, in, sec, keys, c)
	for _, phase := range []string{PhaseReady, PhaseApplying, PhaseFailed} {
		in.Status.Phase = phase
		if in.dataRefusal(RunApply, false) != nil || len(in.VaultProblems()) != 0 {
			t.Error("closed in phase", phase)
		}
	}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	if in.dataRefusal(RunRemove, true) != nil || dataRefusalCode(in.dataRefusal(RunRemove, false)) != CodeVaultPreserved || !errors.Is(in.dataRefusal(RunApply, true), ErrVaultPreserved) {
		t.Error("a Remove needs deleteData, an Apply refuses it")
	}
	// The disk is on pve1 and cannot follow the group to another node.
	system := &in.Spec.Clusters[0].NodeGroups[0]
	system.Nodes = []string{"pve2"}
	if err := in.Validate(); err == nil || !strings.Contains(err.Error(), "the Vault disk is on node pve1") {
		t.Error("the group may leave the disk:", err)
	}
	system.Nodes = []string{"pve1"}

	// What an Apply may write, and nothing else.
	run := &Run{InstallationID: in.ID, Kind: RunApply}
	at := slices.IndexFunc(in.Status.Components, func(c ComponentStatus) bool { return c.Name == FeatureVault })
	for name, tc := range map[string]struct {
		change func()
		ok     bool
	}{
		"chart":    {func() { now := time.Now(); r := &in.Status.Components[at]; r.Version, r.AppliedAt = "0.2.0", &now }, true},
		"volume":   {func() { in.Status.Volumes = append(in.Status.Volumes, Volume{Component: FeatureVault}) }, false},
		"provider": {func() { in.Status.Providers = &ProviderIDs{Vault: "other"} }, false},
		"disk":     {func() { in.Status.Vault.Workload.VolumeUID = diskOp }, false},
		"phase":    {func() { in.Status.Vault.Onboarding.Phase = vaultStarting }, false},
		"no row":   {func() { in.Status.Components = slices.Delete(in.Status.Components, at, at+1) }, false},
		"seal":     {func() { sec.Vault.KeyID = "other" }, false},
		"spec":     {func() { in.Spec.Vault.SnapshotBudgetGiB++ }, false},
	} {
		vault, seal, spec, status := *in.Status.Vault, *sec.Vault, *in.Spec.Vault, in.Status
		status.Components = slices.Clone(status.Components)
		before := vaultCheckpoint(in, sec)
		tc.change()
		if err := before.check(keys, run, in, sec); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if name == "chart" {
			remove := &Run{InstallationID: in.ID, Kind: RunRemove}
			if before.check(keys, remove, in, sec) == nil {
				t.Error("another kind of run changed the row")
			}
		}
		in.Status, in.Status.Vault, *sec.Vault, *in.Spec.Vault = status, &vault, seal, spec
	}

	for _, phase := range []string{vaultRunning, vaultEnrolling, vaultAwaitingCustody} {
		if in.Status.Vault.Onboarding.Phase = phase; in.vaultHeld() != nil {
			t.Errorf("%s holds the platform: %v", phase, in.vaultHeld())
		}
	}
	// Until the voter runs, each refusal names the step that goes on.
	for phase, step := range map[string]string{vaultNSIntent: "answer to a create was lost", vaultNamespaceReady: "vault/prepare-claim", vaultClaimIntent: "answer to a create was lost",
		vaultJoining: "vault/continue", vaultClaimPending: "vault/continue", vaultStarting: "vault/continue", vaultVerifying: "vault/continue", vaultRemovingBootstrap: "vault/continue"} {
		in.Status.Vault.Onboarding.Phase = phase
		err := in.dataRefusal(RunApply, false)
		if err == nil || !errors.Is(err, ErrVaultPreserved) || dataRefusalCode(err) != CodeVaultPreserved || !strings.Contains(err.Error(), step) || !slices.Equal(in.VaultProblems(), []string{err.Error()}) {
			t.Errorf("%s: %v", phase, err)
		}
	}
}
