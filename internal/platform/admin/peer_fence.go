package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Resolve both the portal's endpoints and the API the installation's machines use.
func peerIPv4(ctx context.Context, raw string) []netip.Addr {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	ips, _ := net.DefaultResolver.LookupNetIP(ctx, "ip4", u.Hostname())
	return ips
}

type peerNodes struct {
	cidrs         []string // management ranges, node addresses, then API endpoints
	managementEnd int
	nodeEnd       int
	complete      bool
	apiUnresolved bool
}

// Test connection supplies the already authorized connection for the provider being edited.
func readPeerNodes(ctx context.Context, all []externalservice.ExternalService, preview map[string]pve.Config) map[string]*peerNodes {
	out := make(map[string]*peerNodes, len(all))
	var wg sync.WaitGroup
	for i := range all {
		cfg := all[i].PVEConfig()
		n := &peerNodes{}
		if test, ok := preview[all[i].ID]; ok {
			cfg = test
		}
		out[all[i].ID] = n
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, membersTimeout)
			defer cancel()
			if c, err := pve.New(cfg); err == nil {
				mgmt, ok, err := c.ManagementCIDRs(ctx)
				hosts, full, herr := c.NodeAddresses(ctx)
				n.cidrs = append(mgmt, hosts...)
				n.managementEnd, n.nodeEnd = len(mgmt), len(n.cidrs)
				n.complete = ok && full && err == nil && herr == nil && len(n.cidrs) != 0
			}
			// The portal may use an API VIP rather than a node's address.
			for _, raw := range cfg.Endpoints() {
				ips := peerIPv4(ctx, raw)
				if len(ips) == 0 {
					n.complete = false
					n.apiUnresolved = true
				}
				for _, ip := range ips {
					if ip.IsGlobalUnicast() {
						n.cidrs = append(n.cidrs, ip.Unmap().String()+"/32")
					}
				}
			}
		})
	}
	wg.Wait()
	return out
}

type peerEndpoint struct {
	site string
	ips  []netip.Addr // empty when IPv4 DNS failed
}

type peerRead struct {
	nodes      map[string]*peerNodes
	apis       map[string][]netip.Addr
	ingress    []netip.Addr
	public     []peerEndpoint
	unresolved []string
	unmanaged  map[string]string // Proxmox id to a Kubernetes provider without a console installation
	err        error
}

// The installer publishes S3 at the management ingress, not necessarily in a public pool.
// Read only public endpoints, never the store's internal or admin URL.
func (h *Handler) readPeers(ctx context.Context, all []externalservice.ExternalService, preview map[string]pve.Config) *peerRead {
	r := &peerRead{nodes: readPeerNodes(ctx, all, preview), unmanaged: make(map[string]string), apis: make(map[string][]netip.Addr)}
	var services []externalservice.ExternalService
	r.err = h.repo.c(externalServiceCollection).Find(ctx, pgdoc.M{"type": externalservice.TypeCloud}, &services, pgdoc.Sort(pgdoc.Asc("name")))
	if r.err != nil {
		return r
	}
	installations, err := (&platformlife.Store{DB: h.repo.db}).List(ctx)
	if err != nil {
		r.err = err
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	locations := make(map[string]string, len(installations))
	for _, in := range installations {
		if in.Status.Phase != platformlife.PhaseRemoved {
			locations[in.ID] = in.ServiceID
			if raw := in.Spec.PVEAPIURL; raw != "" {
				r.apis[raw] = peerIPv4(ctx, raw)
			}
		}
	}
	for _, svc := range services {
		var endpoints []string
		switch {
		case svc.IsObjectStore():
			endpoints = []string{svc.S3Endpoint(), svc.S3WebsiteEndpoint()}
		case svc.IsRegistry():
			reg, _ := svc.Config["registry"].(map[string]any)
			if host := str(reg["host"]); host != "" {
				endpoints = []string{"https://" + host}
			}
		case svc.IsKamaji() && svc.OwningInstallation() == "":
			r.unmanaged[kamajiCompute(svc.Config)] = svc.Name
		}
		location := locations[svc.OwningInstallation()]
		if location == "" {
			location = str(svc.Config[externalservice.ProxmoxServiceIDKey])
		}
		for _, raw := range endpoints {
			if raw == "" {
				continue
			}
			ips := peerIPv4(ctx, raw)
			r.public = append(r.public, peerEndpoint{site: location, ips: ips})
			if len(ips) > 0 {
				r.ingress = append(r.ingress, ips...)
				continue
			}
			if !slices.Contains(r.unresolved, svc.Name) {
				r.unresolved = append(r.unresolved, svc.Name)
			}
		}
	}
	return r
}

// One direction only: tenant traffic from ServiceID to the other locations.
type peerFence struct {
	ServiceID string   `json:"serviceId"`
	Current   []string `json:"current,omitempty"`
	Proposed  []string `json:"proposed,omitempty"`
	Unfenced  []string `json:"unfenced,omitempty"`
	Warnings  []string `json:"warnings,omitempty"`
}

// A rule at any location must leave every location's public services reachable, including addresses
// still held after a pool was narrowed. The load balancer range is only part of the platform subnet.
func publicConflict(p netip.Prefix, peers []externalservice.PVEPeer, lbs []string, ingress []netip.Addr) string {
	for _, ip := range ingress {
		if p.Contains(ip.Unmap()) {
			return "public service ingress " + ip.Unmap().String()
		}
	}
	for _, peer := range peers {
		if ip := peer.PublicOverlap(p); ip != "" {
			return fmt.Sprintf("public addresses %s on %q", ip, peer.Name)
		}
	}
	for _, r := range lbs {
		ranges, err := pve.IPv4Prefixes([]string{r})
		if err == nil && slices.ContainsFunc(ranges, p.Overlaps) {
			return "load balancer range " + r
		}
	}
	return ""
}

func appendInstallerIngress(ingress []netip.Addr, installer map[string]any) []netip.Addr {
	// Older registrations only have the scalars. Keep protecting them during handoff.
	addresses := append([]string{str(installer["ingress"]), str(installer["sandboxIngress"])}, stringSlice(installer["ingressAddresses"])...)
	for _, address := range addresses {
		if ip, err := netip.ParseAddr(address); err == nil {
			ingress = append(ingress, ip)
		}
	}
	return ingress
}

type peerLocationRanges struct {
	infra      []string // the exact addresses proposed by the peer fence
	platform   []string // full platform subnets, not proposed by the peer fence
	workers    []string
	sandboxes  []netip.Prefix
	lbs        []string
	ingress    []netip.Addr
	warnings   []string
	unread     []string
	installAPI []string
}

type peerRanges struct {
	sites   map[string]*peerLocationRanges
	lbs     []string
	ingress []netip.Addr
}

// Collect ranges before either caller decides whether an overlap should be skipped or refused.
func collectPeerRanges(all []externalservice.ExternalService, peers []externalservice.PVEPeer, installations []platformlife.Installation, live *peerRead) peerRanges {
	r := peerRanges{sites: make(map[string]*peerLocationRanges, len(all)), ingress: live.ingress}
	for _, es := range all {
		r.sites[es.ID] = &peerLocationRanges{}
	}
	addLB := func(s *peerLocationRanges, raw ...string) {
		s.lbs = append(s.lbs, raw...)
		r.lbs = append(r.lbs, raw...)
	}
	for _, in := range installations {
		s := r.sites[in.ServiceID]
		if in.Status.Phase == platformlife.PhaseRemoved || s == nil {
			continue
		}
		s.infra = in.Unfenced(nil) // exact seed, platform API and nodes, not the platform subnet
		s.platform = append(s.platform, in.Spec.Network.Prefix)
		if raw := in.Spec.PVEAPIURL; raw != "" {
			if len(live.apis[raw]) == 0 {
				s.warnings = append(s.warnings, fmt.Sprintf("Could not resolve the installation API of %q to IPv4. Check DNS.", in.Name))
				s.unread = append(s.unread, "could not resolve the installation API to IPv4; check DNS")
			}
			for _, ip := range live.apis[raw] {
				cidr := ip.Unmap().String() + "/32"
				s.infra = append(s.infra, cidr)
				s.installAPI = append(s.installAPI, cidr)
			}
		}
		// An off setting is a request. Built addresses are fixed until the run removes the workers.
		var workers, proxy string
		if built := in.Status.Sandbox; built != nil {
			workers, proxy = built.NodeRange, built.ProxyAddress
		} else if sb := in.Spec.Sandbox; sb != nil && sb.Placement != platformlife.SandboxOff {
			workers, proxy = sb.NodeRange, sb.ProxyAddress
		}
		if workers != "" {
			s.infra = append(s.infra, workers)
			s.sandboxes = prefixes([]string{workers})
			s.workers = append(s.workers, workers)
			addLB(s, proxy)
		}
		for _, c := range in.Spec.Clusters {
			addLB(s, c.MetalLBRange)
		}
	}
	for i, es := range all {
		s, n := r.sites[es.ID], peers[i].Network
		installer, _ := es.Config["installerNetwork"].(map[string]any)
		owned := stringSlice(installer["platformCidrs"])
		if name, ok := live.unmanaged[es.ID]; ok && len(owned) == 0 {
			s.warnings = append(s.warnings, fmt.Sprintf("No services API or node ranges are registered for %q on %q. For an installer site, run stage 60 before routing between locations.", name, es.Name))
			if installer == nil {
				s.unread = append(s.unread, "service API and node ranges are not registered")
			}
		}
		s.infra = append(s.infra, owned...)
		s.platform = append(s.platform, str(installer["platformPrefix"]))
		addLB(s, stringSlice(installer["loadBalancers"])...)
		s.ingress = appendInstallerIngress(nil, installer)
		r.ingress = append(r.ingress, s.ingress...)
		if sb, ok := es.PVESandboxConfig(); ok {
			addLB(s, sb.LoadBalancers...)
			addLB(s, sb.Proxy.Address)
			s.workers = append(s.workers, sb.Nodes...)
			// Installer workers have no installation record and can use first-last ranges.
			if sb.Owner == "" {
				workers, err := pve.IPv4Prefixes(sb.Nodes)
				if err != nil {
					s.warnings = append(s.warnings, fmt.Sprintf("Check the sandbox worker range on %q. It could not be read.", es.Name))
				}
				for _, p := range workers {
					s.infra = append(s.infra, p.String())
				}
			}
		}
		// Match pve.sandboxNets, including whitespace and host bits in a saved CIDR.
		for _, raw := range n.SandboxCIDRs {
			if _, subnet, err := net.ParseCIDR(strings.TrimSpace(raw)); err == nil && subnet.IP.To4() != nil {
				s.sandboxes = append(s.sandboxes, netip.MustParsePrefix(subnet.String()))
			}
		}
		if read := live.nodes[es.ID]; read != nil && !read.complete {
			s.warnings = append(s.warnings, fmt.Sprintf("Could not read all node or API addresses of %q. Check the connection before replacing any rules.", es.Name))
		}
	}
	return r
}

func (h *Handler) peerFences(ctx context.Context, all []externalservice.ExternalService, live *peerRead) ([]peerFence, error) {
	if live.err != nil {
		return nil, live.err
	}
	peers, err := h.peersOf(ctx, all)
	if err != nil {
		return nil, err
	}
	// Read the settings again after discovery: a save can move a range while a cluster answers.
	// Turning off the installation routes does not take down a running platform.
	installations, err := (&platformlife.Store{DB: h.repo.db}).List(ctx)
	if err != nil {
		return nil, err
	}
	ranges := collectPeerRanges(all, peers, installations, live)
	out := make([]peerFence, len(all))
	for i, es := range all {
		out[i] = peerFence{ServiceID: es.ID, Current: peers[i].Network.PeerCIDRs}
	}
	for j, other := range all {
		s := ranges.sites[other.ID]
		for i := range out {
			if out[i].ServiceID != other.ID {
				out[i].Warnings = append(out[i].Warnings, s.warnings...)
			}
		}
		infra := slices.Clip(s.infra)
		if nodes := live.nodes[other.ID]; nodes != nil {
			infra = append(infra, nodes.cidrs...)
		}
		// Older pools can be smaller than the /24 required for a new provider.
		for _, p := range prefixes(append(infra, peers[j].Network.CIDRPool)) {
			if !p.Addr().Is4() || p.Bits() == 0 {
				continue
			}
			conflict := publicConflict(p, peers, ranges.lbs, ranges.ingress)
			for i, es := range all {
				if es.ID == other.ID {
					continue
				}
				f, why := &out[i], conflict
				if slices.ContainsFunc(ranges.sites[es.ID].sandboxes, p.Overlaps) {
					why = "the local sandbox network" // sandboxNets rejects overlapping DROPs
				}
				if why != "" {
					msg := fmt.Sprintf("Left out %s of %q on %q: it overlaps %s.", p, other.Name, es.Name, why)
					if !slices.Contains(f.Warnings, msg) {
						f.Warnings = append(f.Warnings, msg)
					}
				} else {
					f.Proposed = append(f.Proposed, p.String())
				}
			}
		}
	}
	for i := range out {
		f, n := &out[i], peers[i].Network
		// Collapse only after the public check: even if a whole subnet was skipped, the API itself may be private.
		ps, err := pve.IPv4Prefixes(f.Proposed)
		if err != nil {
			return nil, err
		}
		f.Proposed = nil
		if len(live.unresolved) != 0 {
			f.Warnings = append(f.Warnings, fmt.Sprintf("Left out %v on %q: could not resolve the public ingress of %q. Check DNS.", ps, all[i].Name, live.unresolved))
			continue
		}
		local, saved := prefixes(n.LocalBlockedCIDRs), prefixes(f.Current)
		for _, p := range ps {
			covers := func(l netip.Prefix) bool { return l.Bits() <= p.Bits() && l.Contains(p.Addr()) }
			if slices.ContainsFunc(local, covers) {
				continue
			}
			f.Proposed = append(f.Proposed, p.String())
			if !slices.ContainsFunc(saved, covers) {
				f.Unfenced = append(f.Unfenced, p.String())
			}
		}
	}
	return out, nil
}

// GET previews the saved settings. PUT is a separate operator action, never part of registration,
// a settings save or a run. An explicit [] removes the list even when discovery is down.
func (h *Handler) providerPeerFence(w http.ResponseWriter, r *http.Request) {
	perm := "admin:service:read"
	write := r.Method == http.MethodPut
	if write {
		perm = externalServiceManagePerm
	}
	if !h.require(w, r, perm) {
		return
	}
	var body struct {
		Confirm []string `json:"confirmPeerBlockedCidrs"`
	}
	if write && (json.NewDecoder(r.Body).Decode(&body) != nil || body.Confirm == nil) {
		httpx.WriteError(w, httpx.BadRequest("Send confirmPeerBlockedCidrs as a list of addresses, or [] to remove the fence."))
		return
	}
	ctx, id := r.Context(), chi.URLParam(r, "id")
	if h.esSvc == nil {
		httpx.WriteError(w, serviceNotFoundErr(id))
		return
	}
	all, err := h.otherProxmox(ctx, "")
	if httpx.WriteError(w, err) {
		return
	}
	isTarget := func(es externalservice.ExternalService) bool { return es.ID == id }
	if !slices.ContainsFunc(all, isTarget) {
		httpx.WriteError(w, serviceNotFoundErr(id))
		return
	}
	var live *peerRead
	if len(all) > 1 && (!write || len(body.Confirm) > 0) {
		live = h.readPeers(ctx, all, nil)
	}
	var plan *peerFence
	check := func(ctx context.Context) error {
		col := h.repo.c(externalServiceCollection)
		if write {
			// A platform save also edits the network block. Lock the row before deciding whether
			// we need to create that block, so the fence never replaces newly saved local rules.
			var row externalservice.ExternalService
			if found, err := col.GetForUpdate(ctx, id, &row); err != nil {
				return err
			} else if !found || !row.IsProxmox() {
				return serviceNotFoundErr(id)
			}
			if len(body.Confirm) == 0 {
				_, err := col.SetByID(ctx, id, nil, []string{"config.network.peerBlockedCidrs"})
				return err
			}
			now, err := h.otherProxmox(ctx, "")
			if err != nil {
				return err
			}
			if err := sameAsAsked(all, now); err != nil {
				return err
			}
			all = now
		}
		i := slices.IndexFunc(all, isTarget)
		if i < 0 {
			return serviceNotFoundErr(id)
		}
		if len(all) > 1 && live != nil {
			plans, err := h.peerFences(ctx, all, live)
			if err != nil {
				return err
			}
			plan = &plans[i]
		} else if current := all[i].PVENetworkConfig().PeerCIDRs; len(current) > 0 {
			// After the last peer is deleted only explicit removal remains available.
			plan = &peerFence{ServiceID: id, Current: current}
		}
		if !write {
			return nil
		}
		if plan == nil || !slices.Equal(body.Confirm, plan.Proposed) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The proposal changed. Review the new list. Nothing was saved.").WithDetails(pgdoc.M{"peerFence": plan})
		}
		set := pgdoc.M{"config.network.peerBlockedCidrs": plan.Proposed}
		if _, ok := all[i].Config["network"].(map[string]any); !ok {
			set = pgdoc.M{"config.network": pgdoc.M{"peerBlockedCidrs": plan.Proposed}}
		}
		plan.Current, plan.Unfenced = plan.Proposed, nil
		_, err := col.SetByID(ctx, id, set, nil)
		return err
	}
	if write {
		err = h.compared(ctx, check)
	} else {
		err = check(ctx)
	}
	if !httpx.WriteError(w, err) {
		httpx.OK(w, plan)
	}
}
