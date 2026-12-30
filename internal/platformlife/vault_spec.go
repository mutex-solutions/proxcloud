package platformlife

import (
	"errors"
	"slices"
)

// VaultSpec contains only non-secret placement and backup budget intent.
// No topology is activatable; there is no customer listener or adoption path.
type VaultSpec struct {
	Enabled           bool     `json:"enabled"`
	Host              string   `json:"host,omitempty"`
	Address           string   `json:"address,omitempty"`
	PortalSources     []string `json:"portalSources,omitempty"`
	Replicas          int      `json:"replicas,omitempty"` // omitted means one; three requires separate system placements
	SizeGiB           int      `json:"sizeGiB,omitempty"`
	SnapshotBudgetGiB int      `json:"snapshotBudgetGiB,omitempty"`
}

func (v *VaultSpec) enabled() bool { return v != nil && v.Enabled }

// KeepVault preserves a block omitted by an older client, including on a
// draft. Never alias the stored intent into the edit callback.
func KeepVault(old, next *Spec) {
	if next.Vault == nil && old.Vault != nil {
		v := *old.Vault
		v.PortalSources = slices.Clone(v.PortalSources)
		next.Vault = &v
	}
}

func (in *Installation) validateVault(bad func(string, ...any), c ClusterSpec, pool addrRange, poolOK bool) {
	v, s := in.Spec.Vault, in.Spec.ObjectStore
	if !v.enabled() {
		return
	}
	if v.SizeGiB < 16 || v.SizeGiB > 4096 {
		bad("spec.vault requires a 16–4096 GiB Raft disk per voter")
	}
	if v.Replicas == 3 && in.vaultRecorded() {
		bad("spec.vault cannot switch or adopt a recorded workload as three voters")
	}
	if !s.enabled() || v.SnapshotBudgetGiB < 1 || v.SnapshotBudgetGiB > s.InternalCapacityGiB {
		bad("spec.vault.snapshotBudgetGiB must fit within the managed internal store")
	}
	ip, err := (&RenderVault{Host: v.Host, Address: v.Address}).privateEndpoint()
	r, built := in.Spec.Registry, in.Status.Registry
	if err != nil || !poolOK || !pool.contains(ip) || in.Spec.registryAddressTaken(v.Address) != "" || in.Status.storeGatewayTaken(v.Address) != "" ||
		s.enabled() && s.Host == v.Host || r.enabled() && (v.Host == r.Host || v.Address == r.Address) || built != nil && (v.Host == built.Host || v.Address == built.Address) {
		bad("spec.vault requires a dedicated DNS host and an unused IPv4 address in the workload MetalLB range")
	}
	if s.enabled() {
		admin, err := storeAdminSources(s, in.Spec.Seed.APISources)
		if err != nil || !poolOK || !vaultSourcesOK(v.PortalSources, admin, pool) {
			bad("spec.vault.portalSources requires distinct IPv4 /32s within the store admin fence, outside MetalLB")
		}
	}
	if !slices.ContainsFunc(c.NodeGroups, func(g NodeGroup) bool {
		return g.Name == GroupSystem && vaultPlacement(v.Replicas, g.floor(), g.MemoryMiB, g.Nodes)
	}) {
		bad("spec.vault requires one or three voters, capacity for one voter and edge per system machine, and three distinct system host placements at the floor for three voters")
	}
}

// No release BOM pins this workload and no production path verifies all its
// custody and backup prerequisites. A flag, chart pin or deleteData approval
// alone must never turn this into a successful apply or a public provider.
var ErrVaultUnavailable = errors.New("managed Vault activation is unavailable: a released chart, verified custody handover and first verified backup are required")

func (in *Installation) VaultProblems() []string {
	if in.Spec.Vault.enabled() {
		return []string{ErrVaultUnavailable.Error()}
	}
	return nil
}
