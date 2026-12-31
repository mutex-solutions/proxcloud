package platformlife

import (
	"context"
	"errors"
	"math"
	"math/big"
	"slices"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

var (
	errVaultClaimCapacityUnknown = errors.New("platform: incomplete or inconsistent vault claim capacity data")
	errVaultClaimCapacityShort   = errors.New("platform: insufficient space for the raft claim on a candidate system node")
)

// VaultClaimCapacity reads the site's boot-store headroom for the raft claim's
// original placement. capi is the installation's already loaded stored CAPI
// credential, passed through the seam so the gate never re-reads the secrets;
// a nil reader or a nil credential refuses the claim. Its answer is candidate
// free space only: never the actual placement (the class waits for a
// consumer), a reservation against another writer, or ownership of any disk.
type VaultClaimCapacity interface {
	CheckVaultClaimCapacity(ctx context.Context, in *Installation, capi *TokenCredential) error
}

// VaultClaimSpaceProblem reads the cluster storage definitions and every
// candidate system node's boot store with capi and checks that the one raft
// claim fits each candidate with the headroom kept free. A read that fails is
// unknown, never a pass; the read error stays here, because a provider error
// can carry the site's own details. It writes nothing and proves nothing
// beyond the candidates' free space: not the actual placement, a reservation,
// ownership, a CSI allocation or a fresh medium.
func VaultClaimSpaceProblem(ctx context.Context, in *Installation, capi *pve.Client) error {
	if in == nil || capi == nil {
		return errVaultClaimCapacityUnknown
	}
	defs, err := capi.ListStorage(ctx)
	if err != nil {
		return errVaultClaimCapacityUnknown
	}
	rows := map[string][]pve.NodeStorage{}
	for _, name := range vaultClaimCandidateNodes(in) {
		st, err := capi.NodeStorages(ctx, name)
		if err != nil {
			return errVaultClaimCapacityUnknown
		}
		rows[name] = st
	}
	return checkVaultClaimCapacity(in, defs, rows, storeHeadroomPct)
}

// checkVaultClaimCapacity checks supplied PVE observations for the one raft
// claim of the original placement before the claim is created: every system
// node that can take the consumer must hold the whole size on its own boot
// store with the headroom kept free, because the class waits for a consumer
// and no node is chosen yet. It never pools free space across nodes or sums
// views of shared storage. A shared boot store stays closed for the claim,
// and so does a backend that is not local to a node even when its definition
// reports Shared=0 or omits the flag: the per-node fit below is only
// meaningful for a store each candidate node owns, and the type allowlist is
// the one the managed boot-store paths already check. An empty candidate set
// or any missing or inconsistent observation is unknown, never short and
// never a pass. The calculation neither reserves storage nor verifies a
// binding: it proves candidate free space only, not the actual placement, a
// reservation against another writer, or ownership of any disk.
func checkVaultClaimCapacity(in *Installation, defs []pve.StorageDef, byNode map[string][]pve.NodeStorage, headroomPct float64) error {
	if in == nil || len(in.Spec.Clusters) != 1 || in.Validate() != nil || math.IsNaN(headroomPct) || headroomPct < 0 || headroomPct >= 100 {
		return errVaultClaimCapacityUnknown
	}
	if !in.Spec.Vault.enabled() || in.Spec.Vault.SizeGiB < 16 || in.Spec.Vault.SizeGiB > 4096 {
		return errVaultClaimCapacityUnknown
	}
	need := int64(in.Spec.Vault.SizeGiB) << 30
	candidates := vaultClaimCandidateNodes(in)
	if len(candidates) == 0 {
		return errVaultClaimCapacityUnknown
	}
	var def *pve.StorageDef
	for i := range defs {
		if defs[i].Storage == in.Spec.Storage.Boot {
			if def != nil {
				return errVaultClaimCapacityUnknown
			}
			def = &defs[i]
		}
	}
	if def == nil || def.Disable != 0 || def.Shared != 0 || !slices.Contains(localStoreTypes, def.Type) || !storeListContains(def.Content, "images") {
		return errVaultClaimCapacityUnknown
	}
	// Compare the requested decimal percentage with an exact fraction of
	// bytes: float64 loses single-byte differences above 2^53.
	reserve, ok := new(big.Rat).SetString(strconv.FormatFloat(headroomPct, 'g', -1, 64))
	if !ok {
		return errVaultClaimCapacityUnknown
	}
	reserve.Quo(reserve, big.NewRat(100, 1))
	short := false
	for _, node := range candidates {
		if def.Nodes != "" && !storeListContains(def.Nodes, node) {
			return errVaultClaimCapacityUnknown
		}
		st, ok := storeNodeObservation(*def, byNode[node])
		if !ok {
			// Unknown evidence takes precedence over a shortage,
			// independent of node order.
			return errVaultClaimCapacityUnknown
		}
		if st.Avail < need || big.NewRat(st.Avail-need, st.Total).Cmp(reserve) < 0 {
			short = true
		}
	}
	if short {
		return errVaultClaimCapacityShort
	}
	return nil
}

// vaultClaimCandidateNodes are the Proxmox nodes that can hold one machine of
// the system group, as the settings place them: the same source the store
// pair's capacity check reads. An empty set is no candidate at all.
func vaultClaimCandidateNodes(in *Installation) []string {
	if in == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, unit := range rollUnits(in.Spec.platformCluster()) {
		if unit.Group != GroupSystem || unit.Machines == 0 || seen[unit.Node] {
			continue
		}
		seen[unit.Node] = true
		out = append(out, unit.Node)
	}
	return out
}
