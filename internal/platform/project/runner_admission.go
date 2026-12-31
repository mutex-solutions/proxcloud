package project

import (
	"cmp"
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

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

// runnerSiteEnded names the refusal of new work after the first case of the site has ended (runnerSiteProof.slots).
const runnerSiteEnded = "the site's review or trial has ended"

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
		return false, runners.Refused("the GitHub runner link, the Proxmox wiring or VM template updates are switched off", nil)
	}
	site := &qualifiedRunnerSite{h: h, proof: proof, images: templates, pin: approvals.ImageApproved}
	registrar := h.SDKRunnerRegistrar()
	leases := NewRunnerSiteLeases(h.cloud.DB(), site)
	if registrar == nil || leases == nil {
		return false, runners.Refused("runner registrar or address leases are not wired", nil)
	}
	h.SetRunnerGate(site)
	h.SetRunnerRuntime(leases, registrar)
	return true, nil
}

// ConfigureRunnerCleanup is the composition without an admitted site, while pools exist. Its gate knows no site, so
// every new VM, boot and registration is refused; host deadlines, drains and removals of the VMs that exist go on.
func (h *Handler) ConfigureRunnerCleanup(ctx context.Context) (bool, error) {
	db := h.cloud.DB()
	held, err := db.C("runner_pool").Exists(ctx, pgdoc.M{}) // a pool outlives its VMs and its scale set
	if err != nil || !held {
		return false, err
	}
	site := &qualifiedRunnerSite{h: h}
	h.SetRunnerGate(site)
	h.SetRunnerRuntime(NewRunnerSiteLeases(db, site), h.SDKRunnerRegistrar())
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
	if !ok {
		return runners.Admission{}, runners.Refused("no reviewed site for this provider and organization", nil)
	}
	if config.Validate() != nil || config.Max > site.PoolLimit {
		return runners.Admission{}, runners.Refused("pool settings are invalid or over the site's pool limit", nil)
	}
	if project == "" || binding.ProjectID != project || !strings.EqualFold(binding.Organization, config.Organization) || binding.Group != config.Group || !binding.PrivateOnly || !binding.AdminVerified || binding.InstallationID <= 0 || binding.GroupID <= 0 || binding.GrantRevision == "" || binding.CheckedAt.IsZero() || binding.CheckedAt.After(now) || now.Sub(binding.CheckedAt) >= 5*time.Minute {
		return runners.Admission{}, runners.Refused("GitHub organization or runner group binding", nil)
	}
	es, ps, err := g.provider(ctx, site)
	if err != nil {
		return runners.Admission{}, err
	}
	h := g.h
	var proj Project
	if found, err := h.cloud.DB().C("project").Get(ctx, project, &proj); err != nil || !found || proj.ID != project || !proj.HasService(site.Service) || proj.ServicePool(site.Service) == runners.VMGroup {
		return runners.Admission{}, runners.Refused("project is not attached to the provider, or its resource pool is the runner pool", err)
	}
	if err := h.sandboxBillingGate(ctx, &proj); err != nil {
		return runners.Admission{}, runners.Refused("project billing", err)
	}
	fl, problem := h.pveFlavorOf(ctx, config.FlavorID)
	if problem != nil || fl.GPUCount != 0 || fl.VCPUs < 1 || fl.RAMMb < 1 || fl.DiskGb < 1 || fl.DiskGb > 1<<20 {
		return runners.Admission{}, runners.Refused("size is missing, has a GPU or has no root disk", nil)
	}
	size := runners.Size{VCPUs: fl.VCPUs, RAMMiB: fl.RAMMb, DiskGiB: fl.DiskGb}
	p := runners.Pool{ID: poolID, ProjectID: project, Config: config, Binding: binding, Size: size}
	if poolID != "" {
		if old, err := runners.NewStore(h.cloud.DB()).Get(ctx, project, poolID); err != nil || old.Config != config || old.Size != size || old.Binding.GroupID != binding.GroupID || old.Binding.InstallationID != binding.InstallationID || old.Binding.GrantRevision != binding.GrantRevision {
			return runners.Admission{}, runners.Refused("stored pool differs from its settings, size or GitHub binding", err)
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
			return runners.Admission{}, runners.Refused("pending VMs could not be read", err)
		}
		held, err = runners.NewStore(h.cloud.DB()).ProviderVMs(ctx, site.Service)
		if err != nil {
			return runners.Admission{}, runners.Refused("runner reservations could not be read", err)
		}
	}
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil || rows == nil {
		return runners.Admission{}, runners.Refused("VM list could not be read", err)
	}
	nodes, err := ps.C.Nodes(ctx)
	if err != nil || nodes == nil {
		return runners.Admission{}, runners.Refused("node list could not be read", err)
	}
	caps, err := ps.C.DetectStorage(ctx)
	if err != nil || caps == nil {
		return runners.Admission{}, runners.Refused("storage list could not be read", err)
	}
	var reserve map[string]int64
	var vms []pve.ClusterResource
	if placed == nil {
		reserve, err = ps.ReserveMem(ctx, rows)
		if err != nil {
			return runners.Admission{}, runners.Refused("node memory reserve could not be read", err)
		}
		vms = append(slices.Clone(rows), pending(rows)...)
	}
	allowed := map[string]bool{}
	eligible := map[string]bool{}
	choices := map[string]runners.Candidate{}
	var refused []string
	var short runners.Shortage
	refuse := func(node, check string) { refused = append(refused, "node "+node+": "+check) }
	for _, n := range site.Nodes {
		if placed != nil && (placed.Placement.Node != n.Node || placed.Placement.TemplateID != n.Template || placed.Placement.Storage != n.Store || placed.Placement.Version != n.Version || placed.Placement.ServiceID != site.Service) {
			continue
		}
		store := caps[n.Store]
		state := store.Nodes[n.Node]
		headroom, ok := runnerStorageHeadroom(state.Total, es.PVEStorageHeadroomPct())
		if !ok || store.Type != n.StorageKind || !pve.RunnerLinkedStore(store, n.Node) || state.Avail > state.Total ||
			!slices.ContainsFunc(nodes, func(r pve.Node) bool { return r.Node == n.Node && r.Status == "online" && r.MaxCPU > 0 && r.MaxMem > 0 }) {
			refuse(n.Node, "node is offline, or its store is not the reviewed one or has no headroom")
			continue
		}
		candidate := runners.Candidate{Node: n.Node, Images: rows, RootStore: store, HeadroomBytes: headroom, MaxCreating: site.MaxCreating}
		if err := g.checkNode(ctx, ps.C, site, n, size.DiskGiB); err != nil {
			refuse(n.Node, strings.TrimPrefix(err.Error(), runners.ErrBlocked.Error()+": "))
			continue
		}
		eligible[n.Node], choices[n.Node] = true, candidate
		if placed != nil {
			allowed[n.Node] = true
		} else if err := candidate.CheckWithHolds(p, held); err == nil {
			allowed[n.Node] = true
		} else {
			short = cmp.Or(runners.ShortageOf(err), short)
			refuse(n.Node, "the runner image, free disk space or the limit of VMs being created")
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
		short = runnerShortage(effective, len(eligible), len(allowed), short)
		// A full or expired site may still process events and clean VMs. An
		// effective cap of zero blocks boot/resume/ReserveOne but must not be
		// mistaken for a lost private group or pause completions and ACKs.
		if placed != nil || p.State != runners.Active || p.ScaleSetID == 0 || len(eligible) == 0 {
			if effective == 0 {
				refused = append(refused, runnerSiteEnded)
			}
			if len(refused) == 0 {
				refused = []string{"no reviewed node has room for this size, or the VM's node is no longer reviewed"}
			}
			return runners.Admission{}, runners.Short(short, strings.Join(refused, "; "), err)
		}
		for _, n := range site.Nodes {
			if eligible[n.Node] {
				node = n.Node
				break
			}
		}
		effective = 0
	} else {
		short = ""
	}
	// Per-reservation PickNode is authoritative. Effective is an upper bound,
	// not a promise that every site slot currently fits the sampled host.
	return runners.Admission{Binding: binding, PoolLimit: site.PoolLimit, SiteLimit: site.SiteLimit, Effective: effective, ScaleSetID: p.ScaleSetID, Candidate: choices[node], Shortage: short, VMQualified: true, OpenUntil: site.openUntil()}, nil
}

// runnerShortage is what the customer reads when the site has no place for a VM: eligible nodes are fit for runners,
// allowed ones also had the storage, and the scheduler found none among them.
func runnerShortage(effective, eligible, allowed int, storage runners.Shortage) runners.Shortage {
	switch {
	case effective == 0 || eligible == 0:
		return runners.ShortSite
	case allowed > 0:
		return runners.ShortNode
	}
	return storage // empty while only the limit of VMs being created is in the way
}

// runnerClockProven reads the site record's S1(l) case. Only a measured pass on
// every node accepts the times of GitHub's job events as the billable interval;
// a trial or a missing case on any node keeps the job meter at zero.
func runnerClockProven(site runnerSiteProof) bool {
	for _, n := range site.Nodes {
		if !slices.ContainsFunc(n.Gates, func(g runnerGateProof) bool { return g.ID == "S1(l)" && g.Result == "pass" }) {
			return false
		}
	}
	return len(site.Nodes) > 0
}

// ClockProvenUntil implements runners.RunnerClockGate. The end of the review
// stops new work, not the bill of a job that started before it: this process
// may outlive the review, and a job that starts after it is not billed.
func (g *qualifiedRunnerSite) ClockProvenUntil(service, organization string) time.Time {
	if site, ok := g.reviewed(service, organization); ok && runnerClockProven(site) {
		return site.openUntil()
	}
	return time.Time{}
}

func (g *qualifiedRunnerSite) provider(ctx context.Context, site runnerSiteProof) (*externalservice.ExternalService, *pve.Service, error) {
	var raw externalservice.ExternalService
	if ok, err := g.h.cloud.DB().C("externalService").Get(ctx, site.Service, &raw); err != nil || !ok || raw.ID != site.Service || !raw.IsProxmox() || raw.IsDisabled() || externalservice.RawPVEObservationGeneration(&raw) != site.ProviderGeneration {
		return nil, nil, runners.Refused("provider is missing, disabled or changed since its review", err)
	}
	es, err := g.h.esSvc.Get(ctx, site.Service)
	if err != nil || es == nil || es.ID != site.Service {
		return nil, nil, runners.Refused("provider could not be read", err)
	}
	ranges, err := RunnerSiteRanges(ctx, g.h.cloud, es, site.Network.CIDR)
	if err != nil {
		return nil, nil, err
	}
	if !pve.RunnerDeniesRanges(site.Network.Deny, ranges) {
		return nil, nil, runners.Refused("provider networks are not on the runner network's deny list", nil)
	}
	ps, err := g.h.pveFor(es)
	if err != nil || ps == nil || ps.C == nil {
		return nil, nil, runners.Refused("provider has no usable Proxmox connection", err)
	}
	pool, err := ps.C.GetPool(ctx, runners.VMGroup)
	if err != nil || pool == nil || pool.PoolID != runners.VMGroup || pool.Comment != pve.RunnerPoolComment {
		return nil, nil, runners.Refused("Proxmox pool proxcloud-runners is missing or its comment is not \""+pve.RunnerPoolComment+"\"", err)
	}
	return es, ps, nil
}

// RunnerSiteRanges checks provider and tenant conflicts before preparation or
// admission. Names can outlive prefix settings. Admission additionally requires
// deny coverage of all the returned ranges.
func RunnerSiteRanges(ctx context.Context, repo *cloud.Repo, es *externalservice.ExternalService, cidr string) ([]string, error) {
	if !es.IsProxmox() || es.IsDisabled() || strings.HasPrefix(runners.VMGroup, es.PVEPoolPrefix()) || es.PVEConfig().InsecureTLS {
		return nil, runners.Refused("provider is disabled, skips TLS verification or its pool prefix covers the runner pool", nil)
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
			return nil, runners.Refused("projects could not be read", err)
		}
		for _, row := range projects {
			if row.ID <= after {
				return nil, runners.Refused("projects were not read in order", nil)
			}
			proj := Project{Services: row.Services}
			if proj.ServicePool(es.ID) == runners.VMGroup {
				return nil, runners.Refused("project "+row.ID+" uses the runner pool", nil)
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
			return nil, runners.Refused("a project network uses the runner name "+id, err)
		}
	}
	return runnerProviderRanges(es.PVENetworkConfig(), cidr)
}

func runnerProviderRanges(n externalservice.PVENetwork, cidr string) ([]string, error) {
	if n.DefaultZone == pve.RunnerZone || n.ApplyGuardOff {
		return nil, runners.Refused("the provider's default zone is the runner zone, or its SDN apply guard is off", nil)
	}
	if _, exists := n.Zones[pve.RunnerZone]; exists {
		return nil, runners.Refused("the provider's zones name the runner zone", nil)
	}
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return nil, runners.Refused("the runner network is not a valid address range", nil)
	}
	var other []string
	for _, raw := range append(append(slices.Clone(n.BlockedCIDRs), n.SandboxCIDRs...), n.CIDRPool) {
		if raw != "" {
			other = append(other, raw)
		}
	}
	for _, network := range n.PublicNetworks {
		if network.ID == pve.RunnerVNet || network.CIDR == "" {
			return nil, runners.Refused("a public network of the provider uses the runner network's name or has no address range", nil)
		}
		other = append(other, network.CIDR)
	}
	for _, raw := range other {
		p, err := netip.ParsePrefix(raw)
		if err != nil || p.Overlaps(prefix) {
			return nil, runners.Refused("a provider network overlaps the runner network or is not a valid address range", nil)
		}
	}
	return other, nil
}

// checkNode compares the live node with its record. The dates are the callers' check: removals go on after them.
func (g *qualifiedRunnerSite) checkNode(ctx context.Context, c *pve.Client, site runnerSiteProof, n runnerNodeProof, disk int) error {
	if c.ClusterCAFingerprint(ctx, n.Node) != site.Cluster {
		return runners.Refused("cluster certificate differs from the review or could not be read", nil)
	}
	if err := c.RunnerClusterReady(ctx, n.Node); err != nil {
		return runners.Refused("cluster has no quorum or a member is offline", err)
	}
	version, err := c.RunnerManagerVersion(ctx, n.Node)
	if err != nil || !runnerProofRef.MatchString(version) { // only a plain version goes into the log below
		return runners.Refused("installed Proxmox version could not be read", err)
	}
	if version != n.ManagerVersion {
		return runners.Refused("Proxmox version differs from the review: installed "+version+", the site record names "+n.ManagerVersion, nil)
	}
	digest, err := c.RunnerTopologyEvidence(ctx, n.Node, site.Network.CIDR, site.Network.Gateway, site.Network.Deny)
	if err != nil || digest != site.NetworkDigest {
		return runners.Refused("runner network, SDN objects or firewall differ from the review", err)
	}
	if err := c.RunnerSource(ctx, n.Node, n.Template, n.Version, n.Store, disk); err != nil {
		return runners.Refused("runner template or its store", err)
	}
	cfg, err := c.GetVMConfig(ctx, n.Node, n.Template)
	if err != nil {
		return runners.Refused("runner template could not be read", err)
	}
	if err := g.images.VerifyRunnerImage(ctx, templateupdates.RunnerImageEvidence{Service: site.Service, Node: n.Node, Store: n.Store, Manifest: n.Manifest, Version: n.Version, SmokeConfigDigest: n.SmokeConfigDigest, ConfigDigest: n.ConfigDigest, Template: n.Template}, cfg); err != nil {
		return runners.Refused("runner image import, smoke test or withdrawal", err)
	}
	return nil
}

func (g *qualifiedRunnerSite) Settings(ctx context.Context, p runners.Pool, v runners.VM) (RunnerNetworkSettings, error) {
	site, ok := g.reviewed(p.ServiceID, p.Organization)
	if !ok || p.State != runners.Active || v.PoolID != p.ID || v.ProviderRevision != site.ProviderGeneration || v.Cluster != site.Cluster || v.Placement.ServiceID != p.ServiceID || v.Placement.DiskGiB != p.Size.DiskGiB {
		return RunnerNetworkSettings{}, runners.Refused("pool or VM differs from the reviewed site", nil)
	}
	if !site.valid(g.pin, time.Now().UTC()) {
		return RunnerNetworkSettings{}, runners.Refused(runnerSiteEnded, nil)
	}
	_, ps, err := g.provider(ctx, site)
	if err != nil {
		return RunnerNetworkSettings{}, err
	}
	for _, n := range site.Nodes {
		if n.Node == v.Placement.Node && n.Store == v.Placement.Storage && n.Version == v.Placement.Version && n.Template == v.Placement.TemplateID {
			if err := g.checkNode(ctx, ps.C, site, n, v.Placement.DiskGiB); err != nil {
				return RunnerNetworkSettings{}, runners.Refused("node "+n.Node, err)
			}
			if !site.valid(g.pin, time.Now().UTC()) {
				return RunnerNetworkSettings{}, runners.Refused(runnerSiteEnded, nil)
			}
			return site.Network, nil
		}
	}
	return RunnerNetworkSettings{}, runners.Refused("the VM's node is no longer reviewed", nil)
}
