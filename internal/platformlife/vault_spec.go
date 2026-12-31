package platformlife

import (
	"errors"
	"slices"
)

// VaultSpec contains only non-secret placement, backup budget and listener intent.
type VaultSpec struct {
	Enabled           bool             `json:"enabled"`
	Host              string           `json:"host,omitempty"`
	TLS               *StoreTLS        `json:"tls,omitempty"`
	Address           string           `json:"address,omitempty"`
	PortalSources     []string         `json:"portalSources,omitempty"`
	Replicas          int              `json:"replicas,omitempty"` // omitted means one; three only for a new workload, on three system hosts
	SizeGiB           int              `json:"sizeGiB,omitempty"`
	SnapshotBudgetGiB int              `json:"snapshotBudgetGiB,omitempty"`
	Native            *VaultNativeSpec `json:"native,omitempty"`
}

// VaultNativeSpec opts in to a separate workload edge using VaultSpec.Host
// as its public TLS name. Secret fields are references, never TLS material.
type VaultNativeSpec struct {
	PublicAddress           string `json:"publicAddress"`
	PortalAddress           string `json:"portalAddress"`
	PortalHost              string `json:"portalHost"`
	PublicCertificateSecret string `json:"publicCertificateSecret"`
	EdgeClientTrustSecret   string `json:"edgeClientTrustSecret"`
	TLSSecret               string `json:"tlsSecret"` // immutable workload bundle produced by enrollment
}

func (v *VaultSpec) enabled() bool { return v != nil && v.Enabled }

// KeepVault preserves a block omitted by an older client, including on a
// draft. Never alias the stored intent into the edit callback.
func KeepVault(old, next *Spec) {
	if next.Vault == nil && old.Vault != nil {
		v := *old.Vault
		v.PortalSources = slices.Clone(v.PortalSources)
		if v.TLS != nil {
			tls := *v.TLS
			v.TLS = &tls
		}
		if v.Native != nil {
			n := *v.Native
			v.Native = &n
		}
		next.Vault = &v
	}
}

func (in *Installation) validateVault(bad func(string, ...any), c ClusterSpec, pool addrRange, poolOK bool) {
	v, s := in.Spec.Vault, in.Spec.ObjectStore
	if !v.enabled() {
		return
	}
	if why := vaultTLSProblem(v.TLS); why != "" {
		bad("%s", why)
	}
	if v.SizeGiB < 16 || v.SizeGiB > 4096 {
		bad("spec.vault requires a 16–4096 GiB Raft disk per voter")
	}
	began := in.Status.Vault != nil && in.Status.Vault.Onboarding.Replicas == vaultHAVoters
	if v.threeVoters() && !began && in.vaultRecorded() {
		bad("spec.vault cannot switch or adopt a recorded workload as three voters")
	}
	if began && !v.threeVoters() {
		bad("spec.vault.replicas must stay 3: a workload that began with three voters is not reduced")
	}
	for _, node := range in.vaultNodes() {
		if !slices.ContainsFunc(rollUnits(c), func(u rollUnit) bool {
			return u.Group == GroupSystem && u.Node == node && u.Machines > 0
		}) {
			bad("spec.vault: the Vault disk is on node %s, so group %s must keep a machine there", node, GroupSystem)
		}
	}
	if !s.enabled() || v.SnapshotBudgetGiB < 1 || v.SnapshotBudgetGiB > s.InternalCapacityGiB {
		bad("spec.vault.snapshotBudgetGiB must fit within the managed internal store")
	}
	ip, err := (&RenderVault{Host: v.Host, Address: v.Address}).privateEndpoint()
	r, built := in.Spec.Registry, in.Status.Registry
	taken := func(addr string) bool {
		return in.Spec.registryAddressTaken(addr) != "" || in.Status.storeGatewayTaken(addr) != "" ||
			r.enabled() && addr == r.Address || built != nil && addr == built.Address
	}
	if err != nil || !poolOK || !pool.contains(ip) || taken(v.Address) ||
		s.enabled() && s.Host == v.Host || r.enabled() && v.Host == r.Host || built != nil && v.Host == built.Host {
		bad("spec.vault requires a dedicated DNS host and an unused IPv4 address in the workload MetalLB range")
	}
	if n := v.Native; n != nil {
		if public, ok := n.endpoints(in.ID, v.Host, v.Address); !ok || !poolOK || !pool.contains(public) || taken(n.PublicAddress) || taken(n.PortalAddress) {
			bad("spec.vault.native requires an unused public IPv4 address in the workload MetalLB range, a distinct portal IPv4 and TLS name, and dedicated TLS Secret references")
		}
	}
	if s.enabled() {
		admin, err := storeAdminSources(s, in.Spec.Seed.APISources)
		if err != nil || !poolOK || !vaultSourcesOK(v.PortalSources, admin, pool) {
			bad("spec.vault.portalSources requires distinct IPv4 /32s within the store admin fence, outside MetalLB")
		}
	}
	if !slices.ContainsFunc(c.NodeGroups, func(g NodeGroup) bool {
		return g.Name == GroupSystem && vaultPlacement(v.Replicas, g.floor(), g.MemoryMiB-v.Native.memoryMiB(), g.Nodes)
	}) {
		bad("spec.vault requires one or three voters, capacity for one voter and edge per system machine, and three distinct system host placements at the floor for three voters")
	}
}

// The release BOM pins this workload, but only the Vault actions install it:
// they verify custody and the first backup. A flag, the chart pin or a
// deleteData approval alone must never turn this into a successful apply or a
// public provider.
var ErrVaultUnavailable = errors.New("managed Vault activation is unavailable: a released chart, verified custody handover and first verified backup are required")

func (in *Installation) VaultProblems() []string {
	if !in.Spec.Vault.enabled() {
		return nil
	}
	err := ErrVaultUnavailable
	if in.vaultRecorded() {
		err = in.vaultHeld()
	}
	if err == nil {
		return nil
	}
	return []string{err.Error()}
}
