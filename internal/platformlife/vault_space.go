package platformlife

import (
	"context"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const (
	vaultGiB = 1 << 30
	// Separate from the 15% floor. Fixed minimum plus a site-scaled margin;
	// this is a reserve, not a physical reservation against another writer.
	vaultWALMinimum = 4 * vaultGiB
)

type vaultSpaceCluster interface {
	GetCore(context.Context, string, string, string) (map[string]any, error)
	GetClusterScoped(context.Context, string, string, string, string) (map[string]any, error)
	ListPods(context.Context, string, string) ([]map[string]any, error)
	NodeClaims(context.Context, string) ([]kamajik8s.ClaimUse, error)
}

type vaultMountIdentity struct {
	namespace, claim, handle string
	claimUID, pvUID          string
	sizeGiB                  int
}

// CheckVaultOnboardingSpace is a read-only gate for the trusted installer
// before it allocates Vault storage. wl is derived from the installation,
// not from HTTP input. The initial snapshot has no observed size, so use the
// Raft disk limit for the minimum retention calculation.
func (j *VaultJobs) CheckVaultOnboardingSpace(ctx context.Context, in *Installation, wl *kamajik8s.Client) error {
	if j == nil || !j.Enabled || in == nil || wl == nil || !in.Spec.Vault.enabled() || in.Spec.Vault.SizeGiB < 16 || in.Spec.Vault.SizeGiB > 4096 {
		return ErrVaultSpace
	}
	room, err := observeVaultStore(ctx, in, wl)
	if err != nil {
		return ErrVaultSpace
	}
	_, err = room.RetentionDays(min(vaultMaxSnapshot, int64(in.Spec.Vault.SizeGiB)*vaultGiB))
	return err
}

func observeVaultStore(ctx context.Context, in *Installation, wl vaultSpaceCluster) (VaultSpace, error) {
	s, v := in.Spec.ObjectStore, in.Spec.Vault
	if !in.Spec.Vault.enabled() || !s.enabled() || s.distributed() || !in.Status.StoreBootstrapDone || !in.Installed() ||
		s.InternalCapacityGiB < 1 || s.InternalCapacityGiB > 65536 || v.SnapshotBudgetGiB < 1 || v.SnapshotBudgetGiB > s.InternalCapacityGiB {
		return VaultSpace{}, ErrVaultSpace
	}
	bom, ok := Lookup(in.Status.BOM.SHA256)
	if !ok {
		return VaultSpace{}, ErrVaultSpace
	}
	route, err := bom.For(in.Spec).storeGateway()
	if err != nil {
		return VaultSpace{}, ErrVaultSpace
	}
	identity := vaultMountIdentity{namespace: route.Internal, claim: objectStoreInternal + "-data", sizeGiB: s.InternalCapacityGiB}
	for _, vol := range in.Status.Volumes {
		if vol.Component != objectStoreInternal {
			continue
		}
		if identity.handle != "" || vol.PVC != identity.namespace+"/"+identity.claim || vol.Handle == "" {
			return VaultSpace{}, ErrVaultSpace
		}
		identity.handle = vol.Handle
	}
	physical, err := observeVaultMount(ctx, wl, identity)
	if err != nil {
		return VaultSpace{}, err
	}
	return reserveVaultStore(physical, int64(identity.sizeGiB)*vaultGiB, int64(v.SnapshotBudgetGiB)*vaultGiB)
}

func reserveVaultStore(use kamajik8s.ClaimUse, capacity, budget int64) (VaultSpace, error) {
	// Charge the entire physical filesystem to the snapshot budget. This
	// upper bound includes other DB backups, all versions and orphan parts;
	// estimation by the latest version would undercount. It can decline
	// captures early. Uploads also subtract their own in-flight part bytes.
	r := VaultSpace{Capacity: capacity, Free: use.Free, Used: use.Used, Budget: budget, WALReserve: max(int64(vaultWALMinimum), capacity/10)}
	if capacity <= 0 || use.Free <= 0 || use.Free > capacity || use.Used < 0 || use.Used > capacity-use.Free || !r.fits(0, 1) {
		return VaultSpace{}, ErrVaultSpace
	}
	return r, nil
}

func observeVaultGrowth(ctx context.Context, in *Installation, wl vaultSpaceCluster, snapshotSize int64) bool {
	if in.recordedVault() == nil || snapshotSize < 1 || snapshotSize > vaultMaxSnapshot {
		return false
	}
	store, err := observeVaultStore(ctx, in, wl)
	if err != nil || !store.fits(0, max(snapshotSize, int64(vaultPartBytes))) {
		return false
	}
	w := in.Status.Vault.Workload
	use, err := observeVaultMount(ctx, wl, vaultMountIdentity{namespace: FeatureVault, claim: "raft-bao-" + in.ID + "-0", handle: w.VolumeHandle,
		claimUID: w.ClaimUID, pvUID: w.VolumeUID, sizeGiB: w.SizeGiB})
	capacity := int64(w.SizeGiB) * vaultGiB
	return err == nil && use.Free >= capacity/100*15+vaultGiB && use.Free <= capacity && use.Used >= 0 && use.Used <= capacity-use.Free
}

func observeVaultMount(ctx context.Context, wl vaultSpaceCluster, identity vaultMountIdentity) (kamajik8s.ClaimUse, error) {
	var empty kamajik8s.ClaimUse
	if wl == nil || identity.handle == "" || identity.claim == "" || identity.namespace == "" || identity.sizeGiB < 1 {
		return empty, ErrVaultSpace
	}
	claim, err := wl.GetCore(ctx, "persistentvolumeclaims", identity.namespace, identity.claim)
	uid, name := str(claim, "metadata", "uid"), str(claim, "spec", "volumeName")
	if err != nil || claim["kind"] != "PersistentVolumeClaim" || str(claim, "metadata", "namespace") != identity.namespace ||
		str(claim, "metadata", "name") != identity.claim || !vaultClusterID.MatchString(uid) || identity.claimUID != "" && uid != identity.claimUID ||
		name != "pvc-"+uid || dig(claim, "metadata", "deletionTimestamp") != nil || str(claim, "status", "phase") != "Bound" {
		return empty, ErrVaultSpace
	}
	pv, err := wl.GetClusterScoped(ctx, "", "v1", "persistentvolumes", name)
	if err != nil || pv["kind"] != "PersistentVolume" || str(pv, "metadata", "name") != name || !vaultClusterID.MatchString(str(pv, "metadata", "uid")) ||
		identity.pvUID != "" && str(pv, "metadata", "uid") != identity.pvUID || dig(pv, "metadata", "deletionTimestamp") != nil || str(pv, "status", "phase") != "Bound" ||
		str(pv, "spec", "claimRef", "uid") != uid || str(pv, "spec", "claimRef", "name") != identity.claim ||
		str(pv, "spec", "claimRef", "namespace") != identity.namespace || str(pv, "spec", "csi", "driver") != csiDriver ||
		str(pv, "spec", "csi", "volumeHandle") != identity.handle || !storeQuantity(str(pv, "spec", "capacity", "storage"), identity.sizeGiB) {
		return empty, ErrVaultSpace
	}
	pods, err := wl.ListPods(ctx, identity.namespace, "")
	if err != nil || len(pods) > 32 {
		return empty, ErrVaultSpace
	}
	node := ""
	for _, pod := range pods {
		volumes, _ := dig(pod, "spec", "volumes").([]any)
		for _, volume := range volumes {
			v, _ := volume.(map[string]any)
			if str(v, "persistentVolumeClaim", "claimName") != identity.claim {
				continue
			}
			n := str(pod, "spec", "nodeName")
			if node != "" || n == "" || len(n) > 253 || !label.MatchString(strings.ToLower(n)) ||
				str(pod, "metadata", "namespace") != identity.namespace || str(pod, "status", "phase") != "Running" || dig(pod, "metadata", "deletionTimestamp") != nil {
				return empty, ErrVaultSpace
			}
			node = n
		}
	}
	if node == "" {
		return empty, ErrVaultSpace
	}
	stats, err := wl.NodeClaims(ctx, node)
	if err != nil {
		return empty, ErrVaultSpace
	}
	return selectedVaultClaim(stats, identity, time.Now().UTC())
}

func selectedVaultClaim(stats []kamajik8s.ClaimUse, identity vaultMountIdentity, now time.Time) (kamajik8s.ClaimUse, error) {
	var found kamajik8s.ClaimUse
	for _, claim := range stats {
		if claim.Namespace != identity.namespace || claim.Claim != identity.claim {
			continue
		}
		if !found.At.IsZero() || claim.At.IsZero() || claim.At.After(now) || now.Sub(claim.At) > 2*time.Minute || claim.Used < 0 || claim.Free <= 0 {
			return kamajik8s.ClaimUse{}, ErrVaultSpace
		}
		found = claim
	}
	if found.At.IsZero() {
		return kamajik8s.ClaimUse{}, ErrVaultSpace
	}
	return found, nil
}
