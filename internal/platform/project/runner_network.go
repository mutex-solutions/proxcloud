package project

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// runner_network.go: runner pools on a network of their project. The default stays the site's isolated network.

// checkRunnerNetwork refuses to take away a network or subnet that a runner pool names. The caller holds the SDN lock,
// as runnerRequest does while it stores the pool.
func (h *Handler) checkRunnerNetwork(ctx context.Context, serviceID, vnet string) error {
	id, err := runners.NewStore(h.cloud.DB()).NetworkHolder(ctx, serviceID, vnet)
	if err != nil {
		return err
	}
	if id != "" {
		return httpx.NewError(409, 409, "Network is in use by runner pool "+id)
	}
	return nil
}

// runnerNetworkOf resolves the customer's choice, a row or vnet ID, among the project's own networks on the provider.
func (h *Handler) runnerNetworkOf(ctx context.Context, projectID, serviceID, ref string) (string, error) {
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, serviceID, ref)
	if err == nil && row == nil {
		row, err = h.cloud.FindByID(ctx, ref)
	}
	if err != nil {
		return "", err
	}
	if row == nil || row.ProjectID != projectID || row.ServiceID != serviceID || row.Type != cloud.TypeNetwork || row.ExternalID == "" {
		return "", httpx.BadRequest("Runner network was not found in this project and location")
	}
	return row.ExternalID, nil
}

// runnerNetwork reads the network live, with the rules that keep it apart from other projects.
func (h *Handler) runnerNetwork(ctx context.Context, projectID, serviceID, vnet, cidr string, nodes ...string) (pve.RunnerNetwork, error) {
	es, err := h.esSvc.Get(ctx, serviceID)
	if err != nil {
		return pve.RunnerNetwork{}, err
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return pve.RunnerNetwork{}, err
	}
	n, err := ps.C.RunnerNetwork(ctx, projectID, vnet, cidr, nodes...)
	if err != nil {
		return n, pveVolumeErr(err)
	}
	cfg := es.PVENetworkConfig()
	if err := ps.CheckIsolation(ctx, cfg.CIDRPool, cfg.BlockedCIDRs, cfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
		slog.Warn("runner network: project isolation is not verified", "serviceId", serviceID, "err", err)
		return n, httpx.NewError(409, 409, "Runner network is not available: the isolation between projects is not verified in this location. Ask your operator")
	}
	return n, nil
}

func runnerNetworkMode(n pve.RunnerNetwork) string {
	if n.DHCP {
		return runners.NetworkDHCP
	}
	return runners.NetworkStatic
}

// chooseRunnerNetwork checks the choice of a pool that is created, edited or resumed. The caller holds the SDN lock.
// old is the stored pool, empty for a new one: a network it keeps must still hand out addresses the way it was chosen.
func (h *Handler) chooseRunnerNetwork(ctx context.Context, projectID string, c runners.Config, old runners.Pool) (string, error) {
	site, ok := h.runnerSite(c)
	if !ok {
		return "", runners.ErrBlocked
	}
	n, err := h.runnerNetwork(ctx, projectID, c.ServiceID, c.NetworkID, "", site.nodeNames()...)
	if err != nil {
		return "", err
	}
	mode := runnerNetworkMode(n)
	if site.networkUntil(mode, time.Now().UTC()).IsZero() {
		if n.DHCP {
			return "", httpx.NewError(409, 409, "Runner network has DHCP, which this location does not offer for runners")
		}
		return "", httpx.NewError(409, 409, "Runner network has fixed addresses, which this location does not offer for runners")
	}
	if c.NetworkID == old.NetworkID && mode != old.NetworkMode {
		return "", httpx.NewError(409, 409, "Runner network now hands out addresses in another way. Create the pool again")
	}
	return mode, nil
}

// limitRunnerNetwork ends new work, not the pool, while its network cannot take a VM: no slot and no more jobs, but
// running jobs are still completed and their VMs removed.
func (h *Handler) limitRunnerNetwork(ctx context.Context, projectID, poolID string, c runners.Config, a *runners.Admission, placed bool) {
	if poolID == "" {
		return // a pool that is created or edited: chooseRunnerNetwork, with the reason
	}
	site, ok := h.runnerSite(c)
	if c.NetworkID == "" && (!ok || placed) {
		return // the site gate already checked this slot's isolated network
	}
	store := runners.NewStore(h.cloud.DB())
	pool := externalservice.PVEPublicNetwork{ID: pve.RunnerVNet, CIDR: site.Network.CIDR, Gateway: site.Network.Gateway}
	if c.NetworkID != "" {
		p, err := store.Get(ctx, projectID, poolID)
		if !ok || err != nil {
			a.Effective, a.OpenUntil, a.Shortage = 0, time.Time{}, runners.ShortSite
			return
		}
		until := site.networkUntil(p.NetworkMode, time.Now().UTC())
		// ponytail: the network must be on every host of the site; pass its hosts to the placement when sites need less
		n, readErr := h.runnerNetwork(ctx, projectID, c.ServiceID, c.NetworkID, "", site.nodeNames()...)
		if until.IsZero() || readErr != nil || runnerNetworkMode(n) != p.NetworkMode {
			a.Effective, a.OpenUntil, a.Shortage = 0, time.Time{}, runners.ShortSite
			return
		}
		if until.Before(a.OpenUntil) {
			a.OpenUntil = until
		}
		if n.DHCP || placed {
			return // a placed VM must be able to recover its own lease even when the subnet is full
		}
		pool = runnerAddressPool(n)
	}
	if a.Effective == 0 && a.Shortage != "" {
		return
	}
	// Reserve only as many new slots as can get an address. An unleased clone already counts against that limit.
	vms, err := store.VMs(ctx, projectID, poolID, false)
	if err != nil || h.publicIPs == nil {
		a.Effective, a.Shortage = 0, runners.ShortSite
		return
	}
	pool.Exclude, err = h.publicIPs.takenAddresses(ctx, c.ServiceID, "", pool)
	if err == nil && c.NetworkID == "" {
		var leases []runnerLeaseRow
		err = h.cloud.DB().C("runner_address").Find(ctx, pgdoc.M{"Attachment.Cluster": site.Cluster}, &leases)
		for _, row := range leases {
			if row.Attachment.VNet == "" {
				pool.Exclude = append(pool.Exclude, row.Attachment.IP)
			}
		}
	}
	spans, _, valid := pool.Pool()
	if err != nil || !valid {
		a.Effective, a.Shortage = 0, runners.ShortSite
		return
	}
	room := 0
	for _, span := range spans {
		room += int(span.Hi-span.Lo) + 1
	}
	for _, v := range vms {
		if v.Attachment.IP != "" {
			room++
		}
	}
	// A starting VM can also fill the simultaneous clone limit (Effective zero, no shortage reason).
	if room < a.Effective || a.Effective == 0 && room < c.Max {
		a.Effective, a.Shortage = min(room, a.Effective), runners.ShortAddress
	}
}

// runnerNetworkModes is what the console may offer: per provider of the project, the address modes that its site
// qualifies for this organization now. A provider without one is left out; the choice itself is checked again.
func (h *Handler) runnerNetworkModes(p *Project, organization string) map[string][]string {
	out := map[string][]string{}
	for service := range h.RunnerSites() {
		site, ok := h.runnerSite(runners.Config{ServiceID: service, Organization: organization})
		if !ok || !p.HasService(service) {
			continue
		}
		for _, mode := range []string{runners.NetworkStatic, runners.NetworkDHCP} {
			if !site.networkUntil(mode, time.Now().UTC()).IsZero() {
				out[service] = append(out[service], mode)
			}
		}
	}
	return out
}

func (h *Handler) runnerSite(c runners.Config) (runnerSiteProof, bool) {
	g, ok := h.runnerGate.(*qualifiedRunnerSite)
	if !ok {
		return runnerSiteProof{}, false
	}
	return g.reviewed(c.ServiceID, c.Organization)
}

// ShownAddresses is RunnerNetworkQualification.ShownAddresses.
func (g *qualifiedRunnerSite) ShownAddresses(ctx context.Context, serviceID, networkID string) ([]pve.GuestAddress, error) {
	return g.h.shownAddresses(ctx, serviceID, networkID)
}

// ProjectNetwork is the pool's network on the node of a placed VM, while the site offers its address mode.
func (g *qualifiedRunnerSite) ProjectNetwork(ctx context.Context, p runners.Pool, v runners.VM) (pve.RunnerNetwork, error) {
	site, ok := g.reviewed(p.ServiceID, p.Organization)
	if !ok || p.NetworkID == "" || site.networkUntil(p.NetworkMode, time.Now().UTC()).IsZero() {
		return pve.RunnerNetwork{}, runners.ErrBlocked
	}
	n, err := g.h.runnerNetwork(ctx, p.ProjectID, p.ServiceID, p.NetworkID, v.Attachment.CIDR, v.Placement.Node)
	if err != nil {
		return n, err
	}
	if runnerNetworkMode(n) != p.NetworkMode {
		return n, runners.ErrBlocked
	}
	return n, nil
}

// networkGate is the S4 case of one project network mode in a site record.
func networkGate(mode string) string { return "S4(" + mode + ")" }

func knownNetworkGates(gates []runnerGateProof) bool {
	seen := map[string]bool{}
	for _, g := range gates {
		if seen[g.ID] || g.ID != networkGate(runners.NetworkDHCP) && g.ID != networkGate(runners.NetworkStatic) {
			return false
		}
		seen[g.ID] = true
	}
	return true
}

// networkUntil is when the site stops offering a project network mode; zero when one of its nodes does not qualify now.
// Such a case ends only its own mode, unlike those in Gates.
func (s runnerSiteProof) networkUntil(mode string, now time.Time) time.Time {
	var until time.Time
	for _, n := range s.Nodes {
		i := slices.IndexFunc(n.NetworkGates, func(g runnerGateProof) bool { return g.ID == networkGate(mode) })
		if i < 0 || !n.NetworkGates[i].valid(now) {
			return time.Time{}
		}
		if end := n.NetworkGates[i].ValidUntil; until.IsZero() || end.Before(until) {
			until = end
		}
	}
	return until
}

func (s runnerSiteProof) networkTrial() bool {
	return slices.ContainsFunc(s.Nodes, func(n runnerNodeProof) bool {
		return slices.ContainsFunc(n.NetworkGates, func(g runnerGateProof) bool { return g.Result == "trial" })
	})
}

func (s runnerSiteProof) nodeNames() []string {
	out := make([]string, 0, len(s.Nodes))
	for _, n := range s.Nodes {
		out = append(out, n.Node)
	}
	return out
}
