package project

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/images"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
)

type qualifiedRunnerSite struct {
	h      *Handler
	proof  runnerEvidenceDoc
	images *templateupdates.Service
	pin    func(string) bool // RunnerApprovals.ImageApproved
}

var _ RunnerGate = (*qualifiedRunnerSite)(nil)
var _ RunnerNetworkQualification = (*qualifiedRunnerSite)(nil)

// ConfigureProductionRunnerSite is startup-only composition. A request flag,
// the App connection and a published VM tag cannot populate reviewed evidence.
// Without an approved site it returns disabled, without any I/O.
func (h *Handler) ConfigureProductionRunnerSite(templates *templateupdates.Service, approvals RunnerApprovals, privateSiteFile string) (bool, error) {
	proof, err := loadRunnerSiteConfig(approvals, privateSiteFile, time.Now().UTC())
	if err != nil || len(proof.Sites) == 0 {
		return false, err
	}
	if h.cloud == nil || h.esSvc == nil || h.pveFor == nil || h.runnerLinks == nil || h.sdnLock == nil || h.pveReservations == nil || templates == nil || !templates.VMEnabled {
		return false, runners.ErrBlocked
	}
	site := &qualifiedRunnerSite{h: h, proof: proof, images: templates, pin: approvals.ImageApproved}
	registrar := h.SDKRunnerRegistrar()
	leases := NewRunnerSiteLeases(h.cloud.DB(), site)
	if registrar == nil || leases == nil {
		return false, runners.ErrBlocked
	}
	h.SetRunnerGate(site)
	h.SetRunnerRuntime(leases, registrar)
	return true, nil
}

// RunnerSites names the admitted providers, each with the end of its trial (zero: every case is measured).
func (h *Handler) RunnerSites() map[string]time.Time {
	out := map[string]time.Time{}
	if g, ok := h.runnerGate.(*qualifiedRunnerSite); ok {
		for _, s := range g.proof.Sites {
			out[s.Service] = s.trialUntil()
		}
	}
	return out
}

func (g *qualifiedRunnerSite) reviewed(service, organization string) (runnerSiteProof, bool) {
	for _, site := range g.proof.Sites {
		if site.Service == service && slices.ContainsFunc(site.AllowedOrganizations, func(o string) bool { return strings.EqualFold(o, organization) }) {
			return site, true
		}
	}
	return runnerSiteProof{}, false
}

func (g *qualifiedRunnerSite) ResolveRunner(ctx context.Context, project, poolID string, config runners.Config, binding runners.Binding) (runners.Admission, error) {
	return g.resolve(ctx, project, poolID, config, binding, nil)
}

func (g *qualifiedRunnerSite) resolve(ctx context.Context, project, poolID string, config runners.Config, binding runners.Binding, placed *runners.VM) (runners.Admission, error) {
	site, ok := g.reviewed(config.ServiceID, binding.Organization)
	now := time.Now().UTC()
	if !ok || config.Validate() != nil || project == "" || binding.ProjectID != project || !strings.EqualFold(binding.Organization, config.Organization) || binding.Group != config.Group || !binding.PrivateOnly || !binding.AdminVerified || binding.InstallationID <= 0 || binding.GroupID <= 0 || binding.GrantRevision == "" || binding.CheckedAt.IsZero() || binding.CheckedAt.After(now) || now.Sub(binding.CheckedAt) >= 5*time.Minute || config.Max > site.PoolLimit {
		return runners.Admission{}, runners.ErrBlocked
	}
	es, ps, err := g.provider(ctx, site)
	if err != nil {
		return runners.Admission{}, err
	}
	h := g.h
	var proj Project
	if found, err := h.cloud.DB().C("project").Get(ctx, project, &proj); err != nil || !found || proj.ID != project || !proj.HasService(site.Service) || proj.ServicePool(site.Service) == runners.VMGroup || h.sandboxBillingGate(ctx, &proj) != nil {
		return runners.Admission{}, runners.ErrBlocked
	}
	fl, problem := h.pveFlavorOf(ctx, config.FlavorID)
	if problem != nil || fl.GPUCount != 0 || fl.VCPUs < 1 || fl.RAMMb < 1 || fl.DiskGb < 1 || fl.DiskGb > 1<<20 {
		return runners.Admission{}, runners.ErrBlocked
	}
	size := runners.Size{VCPUs: fl.VCPUs, RAMMiB: fl.RAMMb, DiskGiB: fl.DiskGb}
	p := runners.Pool{ID: poolID, ProjectID: project, Config: config, Binding: binding, Size: size}
	if poolID != "" {
		if old, err := runners.NewStore(h.cloud.DB()).Get(ctx, project, poolID); err != nil || old.Config != config || old.Size != size || old.Binding.GroupID != binding.GroupID || old.Binding.InstallationID != binding.InstallationID || old.Binding.GrantRevision != binding.GrantRevision {
			return runners.Admission{}, runners.ErrBlocked
		} else {
			p = old
		}
	}
	// Pending CPU/RAM is collected before the provider VM snapshot. Existing
	// reservations participate in the same placement lock as tenant compute.
	var pending func([]pve.ClusterResource) []pve.ClusterResource
	var held []runners.VM
	if placed == nil {
		pending, err = h.PendingVMs(ctx, es)
		if err != nil {
			return runners.Admission{}, runners.ErrBlocked
		}
		held, err = runners.NewStore(h.cloud.DB()).ProviderVMs(ctx, site.Service)
		if err != nil {
			return runners.Admission{}, runners.ErrBlocked
		}
	}
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil || rows == nil {
		return runners.Admission{}, runners.ErrBlocked
	}
	nodes, err := ps.C.Nodes(ctx)
	if err != nil || nodes == nil {
		return runners.Admission{}, runners.ErrBlocked
	}
	caps, err := ps.C.DetectStorage(ctx)
	if err != nil || caps == nil {
		return runners.Admission{}, runners.ErrBlocked
	}
	var reserve map[string]int64
	var vms []pve.ClusterResource
	if placed == nil {
		reserve, err = ps.ReserveMem(ctx, rows)
		if err != nil {
			return runners.Admission{}, runners.ErrBlocked
		}
		vms = append(slices.Clone(rows), pending(rows)...)
	}
	allowed := map[string]bool{}
	eligible := map[string]bool{}
	choices := map[string]runners.Candidate{}
	for _, n := range site.Nodes {
		if placed != nil && (placed.Placement.Node != n.Node || placed.Placement.TemplateID != n.Template || placed.Placement.Storage != n.Store || placed.Placement.Version != n.Version || placed.Placement.ServiceID != site.Service) {
			continue
		}
		store := caps[n.Store]
		state := store.Nodes[n.Node]
		headroom, ok := runnerStorageHeadroom(state.Total, es.PVEStorageHeadroomPct())
		if !ok || store.Type != n.StorageKind || !pve.RunnerLinkedStore(store, n.Node) || state.Avail > state.Total ||
			!slices.ContainsFunc(nodes, func(r pve.Node) bool { return r.Node == n.Node && r.Status == "online" && r.MaxCPU > 0 && r.MaxMem > 0 }) {
			continue
		}
		candidate := runners.Candidate{Node: n.Node, Images: rows, RootStore: store, HeadroomBytes: headroom, MaxCreating: site.MaxCreating}
		if g.checkNode(ctx, ps.C, site, n, size.DiskGiB) != nil {
			continue
		}
		eligible[n.Node], choices[n.Node] = true, candidate
		if placed != nil || candidate.CheckWithHolds(p, held) == nil {
			allowed[n.Node] = true
		}
	}
	var node string
	if placed != nil {
		// Do not ask a charged slot to fit its own RAM/CPU again and never
		// substitute a different candidate for the VM's pinned generation.
		node = placed.Placement.Node
	} else {
		node, err = pve.PickNode(nodes, vms, pve.SchedReq{VCPUs: size.VCPUs, RAMMb: int64(size.RAMMiB), OvercommitCPU: es.PVEOvercommitCPU(), AllowedNodes: allowed, ReserveMem: reserve})
	}
	effective := site.slots(config.Max, g.pin, time.Now().UTC())
	if err != nil || !allowed[node] || placed == nil && effective == 0 {
		// A full or expired site may still process events and clean VMs. An
		// effective cap of zero blocks boot/resume/ReserveOne but must not be
		// mistaken for a lost private group or pause completions and ACKs.
		if placed != nil || p.State != runners.Active || p.ScaleSetID == 0 || len(eligible) == 0 {
			return runners.Admission{}, runners.ErrBlocked
		}
		for _, n := range site.Nodes {
			if eligible[n.Node] {
				node = n.Node
				break
			}
		}
		effective = 0
	}
	// Per-reservation PickNode is authoritative. Effective is an upper bound,
	// not a promise that every site slot currently fits the sampled host.
	return runners.Admission{Binding: binding, PoolLimit: site.PoolLimit, SiteLimit: site.SiteLimit, Effective: effective, ScaleSetID: p.ScaleSetID, Candidate: choices[node], VMQualified: true, OpenUntil: site.openUntil()}, nil
}

func (g *qualifiedRunnerSite) provider(ctx context.Context, site runnerSiteProof) (*externalservice.ExternalService, *pve.Service, error) {
	var raw externalservice.ExternalService
	if ok, err := g.h.cloud.DB().C("externalService").Get(ctx, site.Service, &raw); err != nil || !ok || raw.ID != site.Service || !raw.IsProxmox() || raw.IsDisabled() || externalservice.RawPVEObservationGeneration(&raw) != site.ProviderGeneration {
		return nil, nil, runners.ErrBlocked
	}
	es, err := g.h.esSvc.Get(ctx, site.Service)
	if err != nil || es == nil || es.ID != site.Service {
		return nil, nil, runners.ErrBlocked
	}
	ranges, err := RunnerSiteRanges(ctx, g.h.cloud, es, site.Network.CIDR)
	if err != nil || !pve.RunnerDeniesRanges(site.Network.Deny, ranges) {
		return nil, nil, runners.ErrBlocked
	}
	ps, err := g.h.pveFor(es)
	if err != nil || ps == nil || ps.C == nil {
		return nil, nil, runners.ErrBlocked
	}
	pool, err := ps.C.GetPool(ctx, runners.VMGroup)
	if err != nil || pool == nil || pool.PoolID != runners.VMGroup || pool.Comment != pve.RunnerPoolComment {
		return nil, nil, runners.ErrBlocked
	}
	return es, ps, nil
}

// RunnerSiteRanges checks provider and tenant conflicts before preparation or
// admission. Names can outlive prefix settings. Admission additionally requires
// deny coverage of all the returned ranges.
func RunnerSiteRanges(ctx context.Context, repo *cloud.Repo, es *externalservice.ExternalService, cidr string) ([]string, error) {
	if !es.IsProxmox() || es.IsDisabled() || strings.HasPrefix(runners.VMGroup, es.PVEPoolPrefix()) || es.PVEConfig().InsecureTLS {
		return nil, runners.ErrBlocked
	}
	const pageSize = 256
	for after := ""; ; {
		var projects []struct {
			ID       string `json:"id"`
			Services []any  `json:"services"`
		}
		filter := pgdoc.M{}
		if after != "" {
			filter["_id"] = pgdoc.M{"$gt": after}
		}
		if err := repo.DB().C("project").Find(ctx, filter, &projects, pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.Limit(pageSize)); err != nil {
			return nil, runners.ErrBlocked
		}
		for _, row := range projects {
			if row.ID <= after {
				return nil, runners.ErrBlocked
			}
			proj := Project{Services: row.Services}
			if proj.ServicePool(es.ID) == runners.VMGroup {
				return nil, runners.ErrBlocked
			}
			after = row.ID
		}
		if len(projects) < pageSize {
			break
		}
	}
	for _, id := range []string{pve.RunnerVNet, pve.RunnerZone} {
		row, err := repo.FindByServiceIDAndExternalID(ctx, es.ID, id)
		if err != nil || row != nil {
			return nil, runners.ErrBlocked
		}
	}
	return runnerProviderRanges(es.PVENetworkConfig(), cidr)
}

func runnerProviderRanges(n externalservice.PVENetwork, cidr string) ([]string, error) {
	if n.DefaultZone == pve.RunnerZone || n.ApplyGuardOff {
		return nil, runners.ErrBlocked
	}
	if _, exists := n.Zones[pve.RunnerZone]; exists {
		return nil, runners.ErrBlocked
	}
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return nil, runners.ErrBlocked
	}
	var other []string
	for _, raw := range append(append(slices.Clone(n.BlockedCIDRs), n.SandboxCIDRs...), n.CIDRPool) {
		if raw != "" {
			other = append(other, raw)
		}
	}
	for _, network := range n.PublicNetworks {
		if network.ID == pve.RunnerVNet || network.CIDR == "" {
			return nil, runners.ErrBlocked
		}
		other = append(other, network.CIDR)
	}
	for _, raw := range other {
		p, err := netip.ParsePrefix(raw)
		if err != nil || p.Overlaps(prefix) {
			return nil, runners.ErrBlocked
		}
	}
	return other, nil
}

// checkNode compares the live node with its record. The dates are the callers' check: removals go on after them.
func (g *qualifiedRunnerSite) checkNode(ctx context.Context, c *pve.Client, site runnerSiteProof, n runnerNodeProof, disk int) error {
	if c.ClusterCAFingerprint(ctx, n.Node) != site.Cluster || c.RunnerClusterReady(ctx, n.Node) != nil {
		return runners.ErrBlocked
	}
	version, err := c.RunnerManagerVersion(ctx, n.Node)
	if err != nil || version != n.ManagerVersion {
		return runners.ErrBlocked
	}
	digest, err := c.RunnerTopologyEvidence(ctx, n.Node, site.Network.CIDR, site.Network.Gateway, site.Network.Deny)
	if err != nil || digest != site.NetworkDigest {
		return runners.ErrBlocked
	}
	if err := c.RunnerSource(ctx, n.Node, n.Template, n.Version, n.Store, disk); err != nil {
		return runners.ErrBlocked
	}
	cfg, err := c.GetVMConfig(ctx, n.Node, n.Template)
	if err != nil {
		return runners.ErrBlocked
	}
	return g.images.VerifyRunnerImage(ctx, templateupdates.RunnerImageEvidence{Service: site.Service, Node: n.Node, Store: n.Store, Manifest: n.Manifest, Version: n.Version, SmokeConfigDigest: n.SmokeConfigDigest, ConfigDigest: n.ConfigDigest, Template: n.Template}, cfg)
}

func (g *qualifiedRunnerSite) Settings(ctx context.Context, p runners.Pool, v runners.VM) (RunnerNetworkSettings, error) {
	site, ok := g.reviewed(p.ServiceID, p.Organization)
	if !ok || !site.valid(g.pin, time.Now().UTC()) || p.State != runners.Active || v.PoolID != p.ID || v.ProviderRevision != site.ProviderGeneration || v.Cluster != site.Cluster || v.Placement.ServiceID != p.ServiceID || v.Placement.DiskGiB != p.Size.DiskGiB {
		return RunnerNetworkSettings{}, runners.ErrBlocked
	}
	_, ps, err := g.provider(ctx, site)
	if err != nil {
		return RunnerNetworkSettings{}, err
	}
	for _, n := range site.Nodes {
		if n.Node == v.Placement.Node && n.Store == v.Placement.Storage && n.Version == v.Placement.Version && n.Template == v.Placement.TemplateID {
			if err := g.checkNode(ctx, ps.C, site, n, v.Placement.DiskGiB); err == nil && site.valid(g.pin, time.Now().UTC()) {
				return site.Network, nil
			}
			break
		}
	}
	return RunnerNetworkSettings{}, runners.ErrBlocked
}
