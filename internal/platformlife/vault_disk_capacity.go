package platformlife

import (
	"context"
	"errors"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

var (
	errVaultClaimCapacityUnknown = errors.New("platform: incomplete or inconsistent vault claim capacity data")
	errVaultClaimCapacityShort   = errors.New("platform: insufficient space for the raft claim on a candidate system node")
)

// VaultClaimCapacity uses the installation's already loaded CAPI credential.
// It measures candidate free space, not a reservation or an actual placement.
type VaultClaimCapacity interface {
	CheckVaultClaimCapacity(ctx context.Context, in *Installation, capi *TokenCredential) error
}

// A saved edit need not have been applied. Each chosen host has at least one
// machine at the floor, so require the same set of hosts on the seed, including
// deployments whose new workers have not registered on the workload API yet.
func vaultSystemHosts(in *Installation, live groupLive) bool {
	if len(in.Spec.Clusters) != 1 || !live.Current || len(live.Nodes) == 0 {
		return false
	}
	for _, g := range in.Spec.Clusters[0].NodeGroups {
		if g.Name != GroupSystem {
			continue
		}
		if len(g.Nodes) != len(live.Nodes) {
			return false
		}
		for _, host := range g.Nodes {
			if live.Nodes[host] < 1 {
				return false
			}
		}
		return true
	}
	return false
}

// Run before either intent, while the operator can still correct placement.
// Registered workers may outlive their deployment, even while unready.
func vaultDiskPreflight(ctx context.Context, in *Installation, seed *kamajik8s.Client, wl vaultClaimCluster, capacity VaultClaimCapacity, capi *TokenCredential) error {
	if seed == nil || wl == nil || capacity == nil || capi == nil {
		return ErrVaultUnavailable
	}
	groups, err := platformGroups(ctx, seed)
	system := groups[GroupSystem]
	if err != nil || !vaultSystemHosts(in, system) {
		return ErrVaultPreserved
	}
	nodes, err := wl.ListNodes(ctx)
	if err != nil || !freshSystemNode(nodes) {
		return ErrVaultUnavailable
	}
	for _, n := range nodes {
		if str(n, "metadata", "labels", GroupLabel) == GroupSystem && system.Nodes[str(n, "metadata", "labels", storeZoneKey)] < 1 {
			return ErrVaultPreserved
		}
	}
	if capacity.CheckVaultClaimCapacity(ctx, in, capi) != nil {
		return ErrVaultSpace
	}
	return nil
}

// VaultClaimSpaceProblem reads the boot store on every system host at the
// group's floor. Provider errors can include site details and stay here.
func VaultClaimSpaceProblem(ctx context.Context, in *Installation, capi *pve.Client) error {
	if in == nil || len(in.Spec.Clusters) != 1 || capi == nil {
		return errVaultClaimCapacityUnknown
	}
	defs, err := capi.ListStorage(ctx)
	if err != nil {
		return errVaultClaimCapacityUnknown
	}
	rows := map[string][]pve.NodeStorage{}
	for _, unit := range rollUnits(in.Spec.platformCluster()) {
		if unit.Group != GroupSystem || unit.Machines == 0 {
			continue
		}
		rows[unit.Node], err = capi.NodeStorages(ctx, unit.Node)
		if err != nil {
			return errVaultClaimCapacityUnknown
		}
	}
	return checkVaultClaimCapacity(in, defs, rows, storeHeadroomPct)
}

// The class waits for a consumer, so any candidate must fit the entire
// claim. Like distributed stores, Raft requires a known node-local backend
// even when the provider omits the shared flag.
func checkVaultClaimCapacity(in *Installation, defs []pve.StorageDef, byNode map[string][]pve.NodeStorage, headroomPct float64) error {
	if in == nil || len(in.Spec.Clusters) != 1 || in.Validate() != nil || !in.Spec.Vault.enabled() || !storeDistributedStorage(defs, in.Spec.Storage.Boot) {
		return errVaultClaimCapacityUnknown
	}
	need := int64(in.Spec.Vault.SizeGiB) * vaultGiB
	_, err := checkBootCapacity(in, defs, byNode, GroupSystem, need, headroomPct)
	switch err {
	case nil:
		return nil
	case errStoreCapacityShort:
		return errVaultClaimCapacityShort
	default:
		return errVaultClaimCapacityUnknown
	}
}
