package platformlife

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const (
	diskOp    = "00000000-0000-4000-8000-000000000001"
	diskNS    = "00000000-0000-4000-8000-000000000002"
	diskClass = "00000000-0000-4000-8000-000000000003"
	diskPVC   = "00000000-0000-4000-8000-000000000004"
)

// diskCap stands for the installation's already loaded stored CAPI credential.
var diskCap = &TokenCredential{TokenID: "capmox@pve!capi", Secret: "disk-test"}

type diskFixture struct {
	in             *Installation
	class, ns, pvc map[string]any
	nodes          []map[string]any
	mode           string
	posts          int
	capErr         error
	capCalls       int
}

func (f *diskFixture) GetNamespace(context.Context, string) (map[string]any, error) {
	if f.mode == "replace namespace" && f.posts != 0 {
		return nil, nil
	}
	return f.ns, nil
}
func (f *diskFixture) GetCore(context.Context, string, string, string) (map[string]any, error) {
	return f.pvc, nil
}
func (f *diskFixture) GetClusterScoped(context.Context, string, string, string, string) (map[string]any, error) {
	return f.class, nil
}
func (f *diskFixture) ListNodes(context.Context) ([]map[string]any, error) {
	if f.mode == "incomplete node list" {
		return f.nodes, errors.New("node list interrupted")
	}
	return f.nodes, nil
}
func (f *diskFixture) ListPods(context.Context, string, string) ([]map[string]any, error) {
	if f.mode == "consumer" {
		return []map[string]any{{}}, nil
	}
	return nil, nil
}
func (f *diskFixture) ReadVolumeInventory(context.Context, [2]string) (*kamajik8s.VolumeInventory, error) {
	i := &kamajik8s.VolumeInventory{Class: f.class, Claims: []map[string]any{}, PVs: []map[string]any{}}
	if f.mode == "existing claim" {
		i.Claims = append(i.Claims, f.pvc)
	}
	if f.mode == "orphan pv" {
		i.PVs = append(i.PVs, map[string]any{})
	}
	return i, nil
}
func (f *diskFixture) CreateVaultClaim(_ context.Context, r kamajik8s.VaultClaimRequest) (kamajik8s.StoreClaimCreated, error) {
	f.posts++
	if f.in.Status.Vault.Onboarding.Phase != vaultClaimIntent || f.mode == "lost create" {
		return kamajik8s.StoreClaimCreated{}, ErrVaultPreserved
	}
	return kamajik8s.StoreClaimCreated{UID: diskPVC, ResourceVersion: "created-rv"}, nil
}

func (f *diskFixture) CheckVaultClaimCapacity(_ context.Context, in *Installation, capi *TokenCredential) error {
	if in != f.in || capi != diskCap || in.Status.Vault != nil && in.Status.Vault.Onboarding.Phase != vaultNamespaceReady {
		return errors.New("capacity check did not receive the original installation and credential before intent")
	}
	f.capCalls++
	return f.capErr
}

func diskWorker(name, host string) map[string]any {
	n := meta(name, map[string]any{GroupLabel: GroupSystem, storeZoneKey: host})
	n["status"] = map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
	return n
}

func diskSeed(t *testing.T, hosts ...string) *fakeSeed {
	se := newFakeSeed(t, staticCA(t), func() string { return "" })
	se.sa = wlAdmin
	for _, host := range hosts {
		name := ClusterName + "-" + GroupSystem + "-" + host
		se.put(capiNS+"machinedeployments/"+name, settledDeployment(name, GroupSystem))
	}
	return se
}

func newDiskFixture(t *testing.T) *diskFixture {
	in := vaultSpecFixture(t)
	in.Status.Vault = &VaultStatus{SealID: "seal-1", Onboarding: VaultOnboarding{Operation: diskOp, NamespaceUID: diskNS, Phase: vaultNamespaceReady}}
	nodes := []map[string]any{diskWorker("worker-a", "pve1"), meta("other", map[string]any{GroupLabel: GroupDBaaS, storeZoneKey: "pve3"})}
	return &diskFixture{in: in, nodes: nodes, class: map[string]any{"kind": "StorageClass", "apiVersion": "storage.k8s.io/v1", "metadata": map[string]any{"name": "std", "uid": diskClass}, "provisioner": csiDriver, "volumeBindingMode": "WaitForFirstConsumer", "reclaimPolicy": "Delete", "allowVolumeExpansion": true, "parameters": map[string]any{"storage": in.Spec.Storage.Boot, "csi.storage.k8s.io/fstype": "ext4"}},
		ns:  map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]any{"name": "vault", "uid": diskNS, "labels": map[string]any{"installation": in.ID, "app.kubernetes.io/managed-by": ManagedBy, "proxcloud.io/vault-operation": diskOp}}, "status": map[string]any{"phase": "Active"}},
		pvc: map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "raft-bao-" + in.ID + "-0", "namespace": "vault", "uid": diskPVC, "resourceVersion": "created-rv", "labels": map[string]any{"app": "proxcloud-vault", "installation": in.ID}, "annotations": map[string]any{"helm.sh/resource-policy": "keep", "argocd.argoproj.io/sync-options": "Prune=false", "proxcloud.io/vault-operation": diskOp, "proxcloud.io/namespace-uid": diskNS}, "finalizers": []any{"kubernetes.io/pvc-protection"}}, "spec": map[string]any{"storageClassName": "std", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "16Gi"}}}, "status": map[string]any{"phase": "Pending"}}}
}

func TestVaultDiskPendingJournal(t *testing.T) {
	seed := tlsTestClient(t, diskSeed(t, "pve1"))
	for _, mode := range []string{"success", "existing claim", "orphan pv", "consumer", "unknown class", "lost create", "replace namespace", "readback UID", "admitted clone", "admitted owner", "not pending", "first checkpoint lost", "final checkpoint lost", "ambiguous intent", "incomplete node list", "no ready worker", "capacity short", "capacity unknown"} {
		t.Run(mode, func(t *testing.T) {
			f := newDiskFixture(t)
			f.mode = mode
			switch mode {
			case "readback UID":
				f.pvc["metadata"].(map[string]any)["uid"] = diskOp
			case "admitted clone":
				f.pvc["spec"].(map[string]any)["dataSource"] = map[string]any{}
			case "admitted owner":
				f.pvc["metadata"].(map[string]any)["ownerReferences"] = []any{}
			case "not pending":
				f.pvc["status"].(map[string]any)["phase"] = "Bound"
			case "unknown class":
				f.class["parameters"].(map[string]any)["other"] = "x"
			case "ambiguous intent":
				f.in.Status.Vault.Onboarding.Phase = vaultClaimIntent
			case "no ready worker":
				delete(f.nodes[0], "status")
			case "capacity short":
				f.capErr = errVaultClaimCapacityShort
			case "capacity unknown":
				f.capErr = errVaultClaimCapacityUnknown
			}
			save := func(old, next VaultOnboarding) error {
				if old != f.in.Status.Vault.Onboarding || mode == "first checkpoint lost" || mode == "final checkpoint lost" && next.Phase == vaultClaimPending {
					return ErrVaultPreserved
				}
				f.in.Status.Vault.Onboarding = next
				return nil
			}
			got, err := prepareVaultClaim(t.Context(), f.in, seed, f, f, diskCap, save)
			if mode == "success" {
				if err != nil || got.Phase != vaultClaimPending || got.ClaimUID != diskPVC || got.ClassUID != diskClass || got.ClaimGiB != 16 || got.ClaimVersion != "created-rv" || f.capCalls != 1 || f.posts != 1 {
					t.Fatal("missing pending proof", err)
				}
			} else if err == nil || f.in.Status.Vault.Onboarding.Phase == vaultClaimPending {
				t.Fatal("accepted uncertain claim")
			}
			phase := f.in.Status.Vault.Onboarding.Phase
			if phase == vaultNamespaceReady && f.posts != 0 || phase == vaultClaimIntent && mode != "ambiguous intent" && f.posts != 1 {
				t.Fatal("unexpected dispatch", f.posts, phase)
			}
			if f.capErr != nil && (err != ErrVaultSpace || f.capCalls != 1 || phase != vaultNamespaceReady) {
				t.Fatal("capacity refusal did not leave the receipt untouched", f.capCalls, phase)
			}
			if phase != vaultNamespaceReady {
				posts := f.posts
				if _, err := prepareVaultClaim(t.Context(), f.in, seed, f, f, diskCap, save); err == nil || f.posts != posts {
					t.Fatal("replayed a create")
				}
			}
			if f.in.Status.Vault.Workload != (VaultWorkload{}) {
				t.Fatal("claim authorized a workload")
			}
		})
	}
}

func TestVaultClaimLivePlacement(t *testing.T) {
	seed := tlsTestClient(t, diskSeed(t, "pve1", "pve3"))
	for name, worker := range map[string]map[string]any{
		"applied":               diskWorker("worker-b", "pve3"),
		"saved but not applied": diskWorker("worker-b", "pve2"),
		"unready on old host":   meta("worker-b", map[string]any{GroupLabel: GroupSystem, storeZoneKey: "pve2"}),
		"unknown host":          diskWorker("worker-b", ""),
	} {
		t.Run(name, func(t *testing.T) {
			f := newDiskFixture(t)
			// The saved hosts have room. The second worker may still be on
			// the old host, which the capacity check would never read.
			g := f.in.group(GroupSystem)
			g.Nodes, g.Count = []string{"pve1", "pve3"}, 2
			f.nodes = append(f.nodes, worker)
			before := f.in.Status.Vault.Onboarding
			_, err := prepareVaultClaim(t.Context(), f.in, seed, f, f, diskCap, func(_, next VaultOnboarding) error {
				f.in.Status.Vault.Onboarding = next
				return nil
			})
			if name == "applied" {
				if err != nil || f.posts != 1 {
					t.Fatal("refused matching live placement", err)
				}
			} else if err != ErrVaultPreserved || f.in.Status.Vault.Onboarding != before || f.posts != 0 {
				t.Fatal("unverified live placement reached the claim journal or PVC POST", err)
			}
		})
	}
}

func TestVaultClaimNilCapacityRefuses(t *testing.T) {
	seed := tlsTestClient(t, diskSeed(t, "pve1"))
	f := newDiskFixture(t)
	save := func(VaultOnboarding, VaultOnboarding) error { t.Fatal("nil capacity reached a checkpoint"); return nil }
	if _, err := prepareVaultClaim(t.Context(), f.in, seed, f, nil, diskCap, save); err == nil || f.posts != 0 || f.in.Status.Vault.Onboarding.Phase != vaultNamespaceReady {
		t.Fatal("accepted a claim without a capacity check", err)
	}
	if _, err := prepareVaultClaim(t.Context(), f.in, seed, f, f, nil, save); err == nil || f.posts != 0 || f.in.Status.Vault.Onboarding.Phase != vaultNamespaceReady {
		t.Fatal("accepted a claim without a stored CAPI credential", err)
	}
}

func TestVaultClaimSeedPlacement(t *testing.T) {
	for _, mode := range []string{"unregistered replacement", "missing deployment", "missing replica count", "seed read failed"} {
		t.Run(mode, func(t *testing.T) {
			f := newDiskFixture(t)
			seed := diskSeed(t, "pve1")
			path := capiNS + "machinedeployments/" + ClusterName + "-system-pve1"
			switch mode {
			case "unregistered replacement":
				// Only the checked worker has registered. The old deployment
				// still wants a worker, which can appear without a portal run.
				(&platform{}).size(seed, ClusterName, GroupSystem, "pve2", 1, 0)
			case "missing deployment":
				seed.drop(path)
			case "missing replica count":
				delete(seed.obj(path), "spec")
			case "seed read failed":
				seed.deny = []denial{{status: 500}}
			}
			_, err := prepareVaultClaim(t.Context(), f.in, tlsTestClient(t, seed), f, f, diskCap, func(_, _ VaultOnboarding) error {
				t.Fatal("recorded intent for an unverified deployment")
				return nil
			})
			if err != ErrVaultPreserved || f.posts != 0 || f.capCalls != 0 {
				t.Fatal("unverified deployment reached disk preparation", err)
			}
		})
	}
}

func TestVaultPreparedPlacementRepair(t *testing.T) {
	seed := diskSeed(t, "pve1", "pve2")
	store := &Store{Keys: testCertKeys(t)}
	base := vaultSpecFixture(t)
	base.Rev, base.Status.Phase, base.Status.BOM = 2, PhaseReady, &BOMRef{Release: "fixture"}
	base.Status.StoreBootstrapDone = true
	base.Status.Providers = &ProviderIDs{ObjectStorage: "s3"}
	base.Status.Seed = &SeedStatus{APIServer: seed.url, CACert: seed.caPEM()}
	sec := &Secrets{ID: base.ID, SeedKubeconfig: &SeedKubeconfig{Token: seed.sa}}
	if err := base.PrepareVaultSeal(store.Keys, sec, true); err != nil {
		t.Fatal(err)
	}
	base.Status.Vault.Onboarding = VaultOnboarding{Operation: diskOp, NamespaceUID: diskNS, Phase: vaultNamespaceReady}
	for _, mode := range []string{"restore", "restore autoscale", "change autoscale", "unrelated edit", "replace seal", "claim started"} {
		t.Run(mode, func(t *testing.T) {
			old := *base
			if mode == "claim started" {
				v := *old.Status.Vault
				v.Onboarding.Phase = vaultClaimIntent
				old.Status.Vault = &v
			}
			if mode == "restore autoscale" || mode == "change autoscale" {
				old.Status.Clusters = []ClusterStatus{{Autoscale: map[string]AutoscaleStatus{GroupSystem: {Nodes: "pve1,pve2", Min: 2, Max: 4}}}}
			}
			var next Installation
			data, err := json.Marshal(old)
			if err != nil || json.Unmarshal(data, &next) != nil {
				t.Fatal("fixture copy failed")
			}
			g := next.group(GroupSystem)
			g.Nodes, g.Count = []string{"pve1", "pve2"}, 2
			switch mode {
			case "restore autoscale", "change autoscale":
				g.Count, g.Autoscale = 1, scale(2, 4)
				if mode == "change autoscale" {
					g.Autoscale.Max++
				}
			case "unrelated edit":
				next.group(GroupDBaaS).Cores++
			case "replace seal":
				next.Status.Vault.SealID = "other"
			}
			if store.vaultPlacementRepair(t.Context(), &old, &next, sec) != (mode == "restore" || mode == "restore autoscale") {
				t.Fatal("wrong placement recovery decision")
			}
			if !errors.Is(next.dataRefusal(RunApply, false), ErrVaultPreserved) || !errors.Is(next.dataRefusal(RunRemove, false), ErrVaultPreserved) || seed.writeCount() != 0 {
				t.Fatal("placement repair opened the lifecycle or wrote the seed")
			}
		})
	}
}
