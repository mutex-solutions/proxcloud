package platformlife

import (
	"context"
	"errors"
	"strings"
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

func (f *diskFixture) CheckVaultClaimCapacity(_ context.Context, _ *Installation, capi *TokenCredential) error {
	if capi == nil {
		return errors.New("the stored CAPI credential did not reach the gate")
	}
	f.capCalls++
	return f.capErr
}

func newDiskFixture(t *testing.T) *diskFixture {
	in := vaultSpecFixture(t)
	in.Status.Vault = &VaultStatus{SealID: "seal-1", Onboarding: VaultOnboarding{Operation: diskOp, NamespaceUID: diskNS, Phase: vaultNamespaceReady}}
	return &diskFixture{in: in, class: map[string]any{"kind": "StorageClass", "apiVersion": "storage.k8s.io/v1", "metadata": map[string]any{"name": "std", "uid": diskClass}, "provisioner": csiDriver, "volumeBindingMode": "WaitForFirstConsumer", "reclaimPolicy": "Delete", "allowVolumeExpansion": true, "parameters": map[string]any{"storage": in.Spec.Storage.Boot, "csi.storage.k8s.io/fstype": "ext4"}},
		ns:  map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]any{"name": "vault", "uid": diskNS, "labels": map[string]any{"installation": in.ID, "app.kubernetes.io/managed-by": ManagedBy, "proxcloud.io/vault-operation": diskOp}}, "status": map[string]any{"phase": "Active"}},
		pvc: map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": "raft-bao-" + in.ID + "-0", "namespace": "vault", "uid": diskPVC, "resourceVersion": "created-rv", "labels": map[string]any{"app": "proxcloud-vault", "installation": in.ID}, "annotations": map[string]any{"helm.sh/resource-policy": "keep", "argocd.argoproj.io/sync-options": "Prune=false", "proxcloud.io/vault-operation": diskOp, "proxcloud.io/namespace-uid": diskNS}, "finalizers": []any{"kubernetes.io/pvc-protection"}}, "spec": map[string]any{"storageClassName": "std", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": "16Gi"}}}, "status": map[string]any{"phase": "Pending"}}}
}

func TestVaultDiskPendingJournal(t *testing.T) {
	for _, mode := range []string{"success", "existing claim", "orphan pv", "consumer", "unknown class", "lost create", "replace namespace", "readback UID", "admitted clone", "admitted owner", "not pending", "first checkpoint lost", "final checkpoint lost", "ambiguous intent", "capacity short", "capacity unknown"} {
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
			got, err := prepareVaultClaim(t.Context(), f.in, f, f, diskCap, save)
			if mode == "success" {
				if err != nil || got.Phase != vaultClaimPending || got.ClaimUID != diskPVC || got.ClassUID != diskClass || got.ClaimGiB != 16 || got.ClaimVersion != "created-rv" || f.posts != 1 {
					t.Fatal("missing pending proof", err)
				}
			} else if err == nil || f.in.Status.Vault.Onboarding.Phase == vaultClaimPending {
				t.Fatal("accepted uncertain claim")
			}
			phase := f.in.Status.Vault.Onboarding.Phase
			if phase == vaultNamespaceReady && f.posts != 0 || phase == vaultClaimIntent && mode != "ambiguous intent" && f.posts != 1 {
				t.Fatal("unexpected dispatch", f.posts, phase)
			}
			if strings.HasPrefix(mode, "capacity ") && (f.capCalls != 1 || phase != vaultNamespaceReady) {
				t.Fatal("capacity refusal did not leave the receipt untouched", f.capCalls, phase)
			}
			if phase != vaultNamespaceReady {
				posts := f.posts
				if _, err := prepareVaultClaim(t.Context(), f.in, f, f, diskCap, save); err == nil || f.posts != posts {
					t.Fatal("replayed a create")
				}
			}
			if f.in.Status.Vault.Workload != (VaultWorkload{}) {
				t.Fatal("claim authorized a workload")
			}
		})
	}
}

func TestVaultClaimNilCapacityRefuses(t *testing.T) {
	f := newDiskFixture(t)
	save := func(VaultOnboarding, VaultOnboarding) error { t.Fatal("nil capacity reached a checkpoint"); return nil }
	if _, err := prepareVaultClaim(t.Context(), f.in, f, nil, diskCap, save); err == nil || f.posts != 0 || f.in.Status.Vault.Onboarding.Phase != vaultNamespaceReady {
		t.Fatal("accepted a claim without a capacity check", err)
	}
	if _, err := prepareVaultClaim(t.Context(), f.in, f, f, nil, save); err == nil || f.posts != 0 || f.in.Status.Vault.Onboarding.Phase != vaultNamespaceReady {
		t.Fatal("accepted a claim without a stored CAPI credential", err)
	}
}
