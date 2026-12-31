package platformlife

import (
	"context"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

func TestVaultFreshIntent(t *testing.T) {
	for _, what := range []string{"valid", "valid native", "native private edge Secret", "native seal Secret", "native HA voter Secret", "missing release", "three voters on two hosts", "retained seal", "orphan provider", "prior mount", "old request", "maintenance store missing", "foreign layout"} {
		t.Run(what, func(t *testing.T) {
			in := vaultSpecFixture(t)
			v := *in.Spec.Vault
			in.Spec.Vault = nil
			in.Status.Phase = PhaseReady
			in.Status.BOM = &BOMRef{Release: "fixture"}
			in.Status.StoreBootstrapDone = true
			in.Status.Providers = &ProviderIDs{ObjectStorage: "s3"}
			in.ProvisionedBy = ByPortal
			sec := &Secrets{ID: in.ID}
			b := vaultBOM(t)
			switch what {
			case "valid native":
				v.Native = vaultNativeSpecFixture()
				v.Native.TLSSecret = "bao-" + in.ID + "-native-tls"
			case "native private edge Secret":
				v.Native = vaultNativeSpecFixture()
				v.Native.TLSSecret = "bao-" + in.ID + "-edge-tls"
			case "native seal Secret":
				v.Native = vaultNativeSpecFixture()
				v.Native.TLSSecret = "bao-" + in.ID + "-seal-generation-1"
			case "native HA voter Secret":
				v.Native = vaultNativeSpecFixture()
				v.Native.TLSSecret = "bao-" + in.ID + "-peer-2-ha-tls"
			case "missing release":
				b = embedded(t)
			case "three voters on two hosts":
				v.Replicas = 3
			case "retained seal":
				sec.Vault = &VaultSeal{Generation: "old"}
			case "orphan provider":
				in.Status.Providers.Vault = "orphan"
			case "prior mount":
				in.Status.Volumes = []Volume{{PVC: "vault/old"}}
			case "old request":
				in.Spec.Vault = &v
			case "maintenance store missing":
				in.Status.StoreBootstrapDone = false
			case "foreign layout":
				in.ProvisionedBy = ByInstaller
			}
			err := vaultFreshSpec(in, sec, v, b)
			if (err == nil) != (what == "valid" || what == "valid native") {
				in.Spec.Vault = &v
				t.Fatalf("wrong admission: %v, spec: %v", err, in.Validate())
			}
		})
	}
}

func (*diskFixture) CheckVaultOnboardingSpace(context.Context, *Installation, *kamajik8s.Client) error {
	return nil
}

func TestVaultFreshDiskPreflight(t *testing.T) {
	seed := diskSeed(t, "pve1", "pve2")
	wl := diskSeed(t)
	wl.put(recoveryClass, stdStorageClass("fixture-rv"))
	wl.listEnvelopes = map[string]map[string]any{}
	for path, kind := range map[string]string{
		seedNS + "vault/persistentvolumeclaims":       "PersistentVolumeClaimList",
		seedNS + "kube-system/persistentvolumeclaims": "PersistentVolumeClaimList",
		recoveryVolumes: "PersistentVolumeList",
	} {
		wl.listEnvelopes[path] = map[string]any{"apiVersion": "v1", "kind": kind, "metadata": map[string]any{"resourceVersion": "fixture-rv"}}
	}
	wl.put("/api/v1/nodes/worker-a", diskWorker("worker-a", "pve1"))
	wl.put("/api/v1/nodes/worker-b", diskWorker("worker-b", "pve2"))
	se, work := tlsTestClient(t, seed), tlsTestClient(t, wl)
	f := newDiskFixture(t)
	f.in.Status.Vault = nil
	check := func(want error, calls int) {
		t.Helper()
		err := vaultFreshSpace(t.Context(), f.in, se, work, f, f, diskCap)
		if err != want || f.capCalls != calls || f.in.vaultRecorded() || seed.writeCount()+wl.writeCount() != 0 {
			t.Fatalf("namespace preflight: %v, capacity calls %d; want %v, %d", err, f.capCalls, want, calls)
		}
	}
	g := f.in.group(GroupSystem)
	g.Count, g.Nodes = 2, []string{"pve1", "pve3"}
	check(ErrVaultPreserved, 0) // saved hosts differ from the live deployment
	g.Nodes[1] = "pve2"
	wl.put("/api/v1/nodes/worker-b", diskWorker("worker-b", "pve3"))
	check(ErrVaultPreserved, 0) // a worker outlived its deployment
	wl.put("/api/v1/nodes/worker-b", diskWorker("worker-b", "pve2"))
	f.capErr = errVaultClaimCapacityShort
	check(ErrVaultSpace, 1)
	f.capErr = nil
	for key, value := range map[string]string{"storage": "other-lvm", "other": "x"} {
		class := stdStorageClass("fixture-rv")
		class["parameters"].(map[string]any)[key] = value
		wl.put(recoveryClass, class)
		check(ErrVaultUnavailable, 1) // the claim preparation refuses this class
	}
	wl.put(recoveryClass, stdStorageClass("fixture-rv"))
	check(nil, 2)
}

func TestVaultFreshPlacement(t *testing.T) {
	node := map[string]any{"metadata": map[string]any{"labels": map[string]any{GroupLabel: GroupSystem}}, "spec": map[string]any{}, "status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
	if freshSystemNode(nil) || !freshSystemNode([]map[string]any{node}) {
		t.Fatal("wrong ready system placement")
	}
	node["spec"] = map[string]any{"unschedulable": true}
	if freshSystemNode([]map[string]any{node}) {
		t.Fatal("cordoned node")
	}
	node["spec"] = map[string]any{"taints": []any{map[string]any{"effect": "NoSchedule"}}}
	if freshSystemNode([]map[string]any{node}) {
		t.Fatal("tainted node")
	}
}
