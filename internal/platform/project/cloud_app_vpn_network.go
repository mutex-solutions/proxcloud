package project

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	vpnMaxRanges = 64 // of one network, and of all that a VPN forwards

	vpnCustomerGateway = "This network has its own gateway server. Choose another network for the VPN."
	vpnStaticNetwork   = "Headscale needs a private network where the platform can assign a static IPv4 address."
	vpnVLANRouting     = "The site router must route between the selected VLAN networks and enforce project isolation."

	headscaleApp       = "vpn-headscale"
	headscaleAuthority = "Headscale needs publicly trusted certificates that this site gets by itself (ACME). An uploaded certificate cannot be used. Ask your operator."
	headscalePublic    = "This location has no public IPv4 network for this project. Ask your operator."
	headscaleNetworks  = "Create a private network in this location's tenant IPv4 pool where the platform assigns static addresses, without a customer gateway."
)

var (
	errVPNInventory = httpx.NewError(503, 503, "The VPN networks could not be checked right now. Try again.")
	errVPNFence     = httpx.NewError(409, 409, "VPNs need enforced tenant network isolation at this location. Ask your operator.")
)

type vpnScope struct {
	NetworkIDs   []string
	CIDRs        []string
	Node         string
	Options      []vpnNetwork
	Stranded     []string
	attachment   vpnNetwork
	zone, kind   string
	autoApprover string
}

// Only a matching archive of the exact row ID proves a removed target. A
// missing live VNet, an unreadable row or a row belonging elsewhere does not.
type vpnNetworkError struct {
	field, message string
	removedID      string
}

func (e *vpnNetworkError) Error() string { return e.message }

// vpnNetworkIDs reads the already validated form, including its persisted JSON
// shape. Never drop a malformed item from a network reference list.
func vpnNetworkIDs(v any) ([]string, bool) {
	ids, ok := v.([]any)
	if !ok || len(ids) == 0 || len(ids) > 16 {
		return nil, false
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		s, ok := id.(string)
		if !ok || s == "" || slices.Contains(out, s) {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func vpnIPv4Prefix(s string) (netip.Prefix, bool) {
	p, err := netip.ParsePrefix(s)
	return p, err == nil && p.Addr().Is4() && p == p.Masked()
}

func vpnOverlaps(p netip.Prefix, ranges []netip.Prefix) bool {
	return slices.ContainsFunc(ranges, p.Overlaps)
}

func (h *Handler) vpnCheck(ctx context.Context, p *Project, es *externalservice.ExternalService, bridge string, ids []string) (vpnScope, error) {
	return h.vpnCheckMode(ctx, p, es, bridge, ids, false)
}

func (h *Handler) vpnCheckMode(ctx context.Context, p *Project, es *externalservice.ExternalService, bridge string, ids []string, headscale bool) (vpnScope, error) {
	return h.vpnNetworks(ctx, p, es, bridge, ids, headscale, false)
}

func (h *Handler) vpnNetworks(ctx context.Context, p *Project, es *externalservice.ExternalService, bridge string, ids []string, headscale, listing bool) (vpnScope, error) {
	scope := vpnScope{NetworkIDs: []string{}, CIDRs: []string{}, Options: []vpnNetwork{}, Stranded: []string{}}
	if p == nil || es == nil || !p.HasService(es.ID) || !es.IsProxmox() {
		return scope, httpx.NotFound("Location not found")
	}
	if len(ids) > 16 {
		return scope, &vpnNetworkError{field: "networks", message: "Choose at most 16 networks."}
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil {
		return scope, errVPNInventory
	}
	cfg := es.PVENetworkConfig()
	pool, ok := vpnIPv4Prefix(cfg.CIDRPool)
	if !ok {
		return scope, errVPNFence
	}
	// listApps uses the last sync's enforcement result instead of scanning every VM and group.
	// Check isolation live even for the listing.
	if !listing {
		if reason, _, err := ps.C.FirewallNotEnforcing(ctx); err != nil || reason != "" {
			return scope, errVPNFence
		}
	}
	if err := ps.CheckIsolation(ctx, cfg.CIDRPool, cfg.BlockedCIDRs, cfg.SandboxCIDRs, es.PVESandboxEndpoints()...); err != nil {
		return scope, errVPNFence
	}
	deny, err := ps.AppDeny(ctx, slices.Concat(cfg.BlockedCIDRs, cfg.SandboxCIDRs), cfg.CIDRPool)
	if err != nil {
		return scope, errVPNInventory
	}
	blocked := []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")}
	if headscale {
		blocked = append(blocked, netip.MustParsePrefix("198.18.0.0/15"))
	}
	for _, s := range deny[:len(deny)-1] { // the pool itself is last; only selections inside it are eligible
		prefix, err := netip.ParsePrefix(s)
		if err != nil {
			return scope, errVPNFence
		}
		blocked = append(blocked, prefix)
	}
	if !headscale && !vpnOverlaps(pool, blocked) {
		scope.autoApprover = fmt.Sprintf(`{"tagOwners":{"tag:proxcloud":["autogroup:owner","autogroup:admin"]},"autoApprovers":{"routes":{"%s":["tag:proxcloud"]}}}`, pool)
	}

	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, p.ID, cloud.TypeNetwork)
	if err != nil {
		return scope, errVPNInventory
	}
	vnets, err := ps.C.ListSDNVnets(ctx)
	if err != nil || vnets == nil {
		return scope, errVPNInventory
	}
	zones, err := ps.C.ListSDNZones(ctx)
	if err != nil || zones == nil {
		return scope, errVPNInventory
	}
	byID := make(map[string]*cloud.CloudResource, len(rows))
	var attached *cloud.CloudResource
	for i := range rows {
		row := &rows[i]
		byID[row.ID] = row
		if row.ExternalID == bridge {
			attached = row
		}
	}
	if bridge != "" && attached == nil {
		return scope, &vpnNetworkError{field: "networkId", message: "Choose a private network in this project and location."}
	}

	// Use live subnets only when the row describes the same network. A staged
	// change or a stale row is not evidence that a CIDR can carry traffic.
	read := func(row *cloud.CloudResource) (vpnNetwork, pve.SDNZone, []netip.Prefix, error) {
		invalid := errors.New("Choose a network with current, in-pool IPv4 subnets in this project and location.")
		if row == nil || row.ProjectID != p.ID || row.ServiceID != es.ID || row.Type != cloud.TypeNetwork || row.ExternalID == "" {
			return vpnNetwork{}, pve.SDNZone{}, nil, invalid
		}
		if pve.IsCustomerGatewayVNet(row.ExternalID) {
			return vpnNetwork{}, pve.SDNZone{}, nil, errors.New(vpnCustomerGateway)
		}
		ni := slices.IndexFunc(vnets, func(v pve.SDNVnet) bool { return v.Vnet == row.ExternalID })
		if ni < 0 {
			return vpnNetwork{}, pve.SDNZone{}, nil, invalid
		}
		v := vnets[ni]
		owner, _, owned := pve.SplitOwnershipAlias(v.Alias)
		net, _ := row.Data["network"].(map[string]any)
		if !owned || owner != p.ID || v.Zone == "" || v.Zone != strAny(net["zone"]) || v.Vnet != strAny(net["vnet"]) || v.State != "" || v.Pending != nil {
			return vpnNetwork{}, pve.SDNZone{}, nil, invalid
		}
		zi := slices.IndexFunc(zones, func(z pve.SDNZone) bool { return z.Zone == v.Zone })
		if zi < 0 || zones[zi].State != "" || zones[zi].Pending != nil || !slices.Contains([]string{"evpn", "simple", "vlan"}, zones[zi].Type) {
			return vpnNetwork{}, pve.SDNZone{}, nil, errors.New("Choose a network in an EVPN, Simple or VLAN zone.")
		}
		zone := zones[zi]
		subs, err := ps.C.ListSDNSubnets(ctx, v.Vnet)
		if err != nil || subs == nil {
			return vpnNetwork{}, pve.SDNZone{}, nil, errVPNInventory
		}
		cidrs := networkCIDRs(row)
		slices.Sort(cidrs)
		if len(cidrs) == 0 || len(cidrs) > vpnMaxRanges || len(subs) != len(cidrs) {
			return vpnNetwork{}, pve.SDNZone{}, nil, invalid
		}
		if v, ok := net["cidr"]; ok {
			if _, ok := v.(string); !ok {
				return vpnNetwork{}, pve.SDNZone{}, nil, invalid
			}
		}
		if cached, ok := net["subnets"].([]any); !ok || slices.ContainsFunc(cached, func(v any) bool { return strAny(v) == "" }) {
			return vpnNetwork{}, pve.SDNZone{}, nil, invalid
		}
		var prefixes []netip.Prefix
		for _, s := range subs {
			prefix, ok := vpnIPv4Prefix(s.CIDR)
			if !ok || prefix.Bits() < pool.Bits() || !pool.Contains(prefix.Addr()) || vpnOverlaps(prefix, blocked) ||
				!slices.Contains(cidrs, s.CIDR) || s.State != "" || s.Pending != nil {
				return vpnNetwork{}, pve.SDNZone{}, nil, invalid
			}
			if vpnOverlaps(prefix, prefixes) {
				return vpnNetwork{}, pve.SDNZone{}, nil, errors.New("VPN network ranges must not overlap.")
			}
			if zone.Type == "evpn" {
				gw, err := netip.ParseAddr(s.Gateway)
				if err != nil || !prefix.Contains(gw) || gw == prefix.Addr() {
					return vpnNetwork{}, pve.SDNZone{}, nil, errors.New("Choose an EVPN network with a platform gateway on each subnet.")
				}
			}
			prefixes = append(prefixes, prefix)
		}
		return vpnNetwork{ID: row.ID, Name: strAny(net["name"]), CIDRs: cidrs}, zone, prefixes, nil
	}

	var attachRanges []netip.Prefix
	var problem error
	if attached != nil {
		var zone pve.SDNZone
		scope.attachment, zone, attachRanges, err = read(attached)
		if errors.Is(err, errVPNInventory) {
			return scope, err
		}
		if err != nil {
			problem = &vpnNetworkError{field: "networkId", message: err.Error()}
		} else {
			scope.zone, scope.kind = zone.Zone, zone.Type
		}
	}
	var selectedRanges []netip.Prefix
	checked := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || checked[id] {
			return scope, &vpnNetworkError{field: "networks", message: "Choose each network only once."}
		}
		checked[id] = true
	}
	allowed := func(n vpnNetwork, zone pve.SDNZone, prefixes []netip.Prefix) error {
		if scope.zone != "" && (scope.zone != zone.Zone || scope.kind == "simple" && n.ID != scope.attachment.ID) {
			if scope.kind == "simple" {
				return errors.New("On a Simple zone, advertise only the attached network.")
			}
			return errors.New("Choose target networks in the same SDN zone as the attachment.")
		}
		if n.ID != scope.attachment.ID && slices.ContainsFunc(prefixes, func(p netip.Prefix) bool { return vpnOverlaps(p, attachRanges) }) {
			return errors.New("VPN network ranges must not overlap.")
		}
		return nil
	}
	for i := range rows {
		row := &rows[i]
		n, zone, ranges, err := scope.attachment, pve.SDNZone{Zone: scope.zone, Type: scope.kind}, attachRanges, error(nil)
		if n.ID != row.ID {
			n, zone, ranges, err = read(row)
		}
		if err == nil {
			err = allowed(n, zone, ranges)
		}
		if err == nil {
			if listing && headscale { // the attachment needs a static address, and here each network may become that
				static, err := h.serverIPPool(ctx, ps, row.ExternalID, "")
				if err != nil {
					return scope, errVPNInventory
				}
				if static == nil || static.Gateway == "" {
					continue
				}
			}
			scope.Options = append(scope.Options, n)
			if listing {
				return scope, nil // One eligible network is enough to open the form.
			}
		} else if checked[row.ID] {
			if errors.Is(err, errVPNInventory) {
				return scope, err
			}
			if problem == nil {
				problem = &vpnNetworkError{field: "networks", message: err.Error()}
			}
		}
		if err != nil || !checked[row.ID] {
			continue
		}
		if slices.ContainsFunc(ranges, func(p netip.Prefix) bool { return vpnOverlaps(p, selectedRanges) }) {
			problem = &vpnNetworkError{field: "networks", message: "VPN network ranges must not overlap."}
		}
		selectedRanges = append(selectedRanges, ranges...)
		scope.CIDRs = append(scope.CIDRs, n.CIDRs...)
		scope.NetworkIDs = append(scope.NetworkIDs, row.ID)
	}
	for _, id := range ids {
		if byID[id] != nil {
			continue
		}
		if row, err := h.cloud.FindByID(ctx, id); err != nil {
			return scope, errVPNInventory
		} else if row != nil {
			return scope, &vpnNetworkError{field: "networks", message: "Choose target networks in this project and location."}
		}
		archived, err := h.cloud.FindArchived(ctx, id, p.ID, es.ID, cloud.TypeNetwork)
		if err != nil {
			return scope, errVPNInventory
		}
		missing := &vpnNetworkError{field: "networks", message: "Choose target networks in this project and location."}
		if archived != nil && archived.ExternalID != "" && problem == nil {
			net, _ := archived.Data["network"].(map[string]any)
			if archived.ExternalID == strAny(net["vnet"]) {
				missing.removedID = id
			}
		}
		return scope, missing
	}
	slices.Sort(scope.CIDRs)
	slices.Sort(scope.NetworkIDs)
	slices.SortFunc(scope.Options, func(a, b vpnNetwork) int { return strings.Compare(a.ID, b.ID) })
	if problem != nil {
		return scope, problem
	}
	if len(scope.CIDRs) > vpnMaxRanges {
		return scope, &vpnNetworkError{field: "networks", message: "Choose no more than 64 IPv4 subnet ranges in total."}
	}
	if scope.kind == "simple" {
		scope.Node, scope.Stranded, err = vpnSimpleNode(ctx, ps, p.ID, bridge)
		if err != nil {
			return scope, errVPNInventory
		}
	}
	if headscale && scope.attachment.ID != "" {
		static, err := h.serverIPPool(ctx, ps, bridge, "")
		if err != nil || static == nil || static.Gateway == "" {
			return scope, &vpnNetworkError{field: "networkId", message: vpnStaticNetwork}
		}
	}
	return scope, nil
}

func vpnSimpleNode(ctx context.Context, ps *pve.Service, projectID, bridge string) (string, []string, error) {
	ids, err := ps.VnetVMs(ctx, projectID, bridge)
	if err != nil {
		return "", nil, err
	}
	members := make(map[string]int)
	for _, id := range ids {
		vm, err := ps.ResolveVM(ctx, projectID, id)
		if err != nil && !errors.Is(err, pve.ErrBuilding) {
			return "", nil, err
		}
		if vm == nil || vm.NodeDown {
			continue
		}
		if vm.StatusErr != nil || vm.Node == "" {
			return "", nil, errors.New("VPN network member has no readable node and status")
		}
		if vm.Status == "running" {
			members[vm.Node]++
		}
	}
	node := ""
	stranded := []string{}
	for n, count := range members {
		if node == "" || count > members[node] || count == members[node] && n < node {
			node = n
		}
		stranded = append(stranded, n)
	}
	stranded = slices.DeleteFunc(stranded, func(n string) bool { return n == node })
	slices.Sort(stranded)
	return node, stranded, nil
}

// vpnAppCheck is shared by the registered Tailscale and Headscale adapters.
func (h *Handler) vpnAppCheck(ctx context.Context, c appHookCheck) (appHookChecked, error) {
	ids, valid := vpnNetworkIDs(c.Values["networks"])
	var scope vpnScope
	var err error
	if c.Manifest.Name == headscaleApp {
		scope, err = h.vpnCheckMode(ctx, c.Project, c.Service, c.Bridge, ids, true)
	} else {
		scope, err = h.vpnCheck(ctx, c.Project, c.Service, c.Bridge, ids)
	}
	out := appHookChecked{Node: scope.Node, vpnScope: &scope,
		VPN: &vpnCheckData{Networks: scope.Options, StrandedNodes: scope.Stranded, AutoApproverRule: scope.autoApprover}}
	if c.Manifest.Name == headscaleApp {
		out.Problems = vpnSignInProblems(c.Values)
	}
	var invalid *vpnNetworkError
	if errors.As(err, &invalid) {
		out.Problems = append(out.Problems, apps.Problem{Field: invalid.field, Message: invalid.message})
		return out, nil
	}
	if err != nil {
		return out, err
	}
	if c.Bridge == "" {
		out.Problems = append(out.Problems, apps.Problem{Field: "networkId", Message: "Choose a private network in this project and location."})
	}
	if !valid {
		out.Problems = append(out.Problems, apps.Problem{Field: "networks", Message: "Choose 1 to 16 networks."})
	}
	if scope.kind == "vlan" {
		out.Items = []dnsnames.Item{{ID: "vpn-vlan-routing", Kind: "app", Title: "VLAN routing", Values: []dnsnames.LabelValue{}, State: dnsnames.Waiting, Message: vpnVLANRouting}}
	}
	if vpnExternalSignIn(c.Manifest.Name, c.Values) {
		if host := strAny(c.Values["hostname"]); host != "" {
			out.VPN.RedirectURI = "https://" + host + "/dex/callback"
		}
	}
	return out, nil
}

// vpnGuardNetwork is called with SDN held and never takes an app lock. Both
// sets matter after a failed settings run has committed a new selection.
func (h *Handler) vpnGuardNetwork(ctx context.Context, p *Project, serviceID, networkRowID string) error {
	return h.vpnEach(ctx, p, serviceID, func(a *appRow, ids []string) error {
		if slices.Contains(ids, networkRowID) || a.VPN != nil && slices.Contains(a.VPN.AppliedNetworkIDs, networkRowID) {
			return appConflict("This network is selected by a VPN. Remove it from the VPN's settings and wait for the change to apply, or delete the VPN first.")
		}
		return nil
	})
}

// vpnGuardSubnet refuses the subnet that a VPN could not take. A VPN cannot leave the network it is attached to, and
// vpnGuardNetwork would keep the subnet there. Called with SDN held, as vpnGuardNetwork. It counts at Proxmox: a row lacks
// the subnet whose change could not refresh it, until the next sync.
func (h *Handler) vpnGuardSubnet(ctx context.Context, ps *pve.Service, p *Project, network *cloud.CloudResource) error {
	count := func(vnet string) (int, error) {
		subs, err := ps.C.ListSDNSubnets(ctx, vnet)
		if err != nil || subs == nil { // no list at all is not a network without subnets
			return 0, errVPNInventory
		}
		return len(slices.DeleteFunc(subs, func(s pve.SDNSubnet) bool { return s.State == "deleted" })), nil
	}
	return h.vpnEach(ctx, p, network.ServiceID, func(a *appRow, ids []string) error {
		if a.NetworkID != network.ExternalID && !slices.Contains(ids, network.ID) {
			return nil
		}
		own, err := count(network.ExternalID)
		if err != nil {
			return err
		}
		if a.NetworkID == network.ExternalID && own >= vpnMaxRanges {
			return appConflict("A VPN is attached to this network, so it can have at most 64 subnets. Create another network for more.")
		}
		if !slices.Contains(ids, network.ID) {
			return nil
		}
		n := own
		for _, id := range ids {
			if id == network.ID {
				continue
			}
			row, err := h.cloud.FindByID(ctx, id)
			if err != nil {
				return errVPNInventory
			}
			if row == nil { // removed while an older version ran: the VPN skips it
				continue
			}
			other, err := count(row.ExternalID)
			if err != nil {
				return err
			}
			n += other
		}
		if n >= vpnMaxRanges {
			return appConflict("A VPN forwards this network, and a VPN can forward at most 64 subnets. Remove a network from the VPN's settings first, or create another network.")
		}
		return nil
	})
}

// vpnEach calls check with each VPN of the project at a location and the networks it is to forward. A row that cannot be
// read is an error: it may name any network.
func (h *Handler) vpnEach(ctx context.Context, p *Project, serviceID string, check func(a *appRow, ids []string) error) error {
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, serviceID, p.ID, cloud.TypeApp)
	if err != nil {
		return errVPNInventory
	}
	for i := range rows {
		a, err := appOfRow(&rows[i])
		if err != nil || a.App == "" {
			return errVPNInventory
		}
		if !apps.VPN(a.App) {
			continue
		}
		ids, ok := vpnNetworkIDs(a.Values["networks"])
		if !ok {
			return errVPNInventory
		}
		if err := check(a, ids); err != nil {
			return err
		}
	}
	return nil
}

// vpnLockPlan closes the gap between initial validation/placement and the
// queue transaction for a new VM. Callers release all holds on refusal.
func (h *Handler) vpnLockPlan(ctx context.Context, p *Project, es *externalservice.ExternalService, a *appRow, m *apps.Manifest, prior appHookChecked, plans []*pveServerPlan, wait time.Duration) (context.Context, func(), error) {
	work, unlock, err := h.lockSDN(ctx, ctx, wait)
	if err != nil {
		return nil, nil, err
	}
	changed := appConflict("The VPN's networks or placement changed. Check the app settings and try again.")
	live, err := h.esSvc.Get(work, es.ID)
	if err != nil {
		unlock()
		return nil, nil, errVPNInventory
	}
	c := appHookCheck{Project: p, Service: live, Manifest: m, Bridge: a.NetworkID, Values: a.Values}
	if prior.vpnScope != nil {
		c.NetworkID = prior.vpnScope.attachment.ID
	}
	checked, err := h.appRunCheck(work, c)
	if err == nil && (len(checked.Problems) != 0 || checked.Node != prior.Node) {
		err = changed
	}
	if err == nil && m.Name == headscaleApp && slices.ContainsFunc(m.Roles, func(r apps.Role) bool { return r.Public }) &&
		!vpnPublicReady(pveAllowedPublicNetwork(live, p, a.PublicNetworkID)) {
		err = changed
	}
	if err == nil && prior.vpnScope != nil && checked.vpnScope != nil {
		x, y := prior.vpnScope, checked.vpnScope
		if x.zone != y.zone || x.kind != y.kind || x.attachment.ID != y.attachment.ID || !slices.Equal(x.attachment.CIDRs, y.attachment.CIDRs) ||
			!slices.Equal(x.NetworkIDs, y.NetworkIDs) || !slices.Equal(x.CIDRs, y.CIDRs) {
			err = changed
		} else if ps, newErr := h.pveFor(live); newErr != nil || ps == nil {
			err = errVPNInventory
		} else if pool, newErr := h.serverIPPool(work, ps, a.NetworkID, ""); newErr != nil {
			err = errVPNInventory
		} else if slices.ContainsFunc(plans, func(plan *pveServerPlan) bool { return !reflect.DeepEqual(plan.Pool, pool) }) {
			err = changed
		}
	}
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return work, unlock, nil
}

// vpnPublicReady uses the same pool definition as address allocation.
func vpnPublicReady(n *externalservice.PVEPublicNetwork) bool {
	if n == nil {
		return false
	}
	spans, _, ok := n.Pool()
	gw, err := netip.ParseAddr(n.Gateway)
	return ok && len(spans) > 0 && err == nil && gw.Is4() && !gw.IsUnspecified()
}

func vpnOnceOptional(a *appRow, in *appInstance, f apps.Field) bool {
	return a.App == tailscaleApp && f.Key == "key" && f.Once && slices.Contains(in.OnceGone, f.Key)
}

// The offer needs one eligible network. Check and create validate the actual selection and placement.
func (h *Handler) vpnLocation(ctx context.Context, p *Project, es *externalservice.ExternalService, image string, images []externalservice.PVETemplate, headscale bool) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := h.pveResolveTemplateIn(ctx, es, p, image, images); err != nil {
		return "Missing image: " + image
	}
	scope, err := h.vpnNetworks(ctx, p, es, "", nil, headscale, true)
	switch {
	case err == nil && len(scope.Options) > 0:
		return ""
	case err == errVPNFence && ctx.Err() == nil:
		return errVPNFence.Msg
	case err != nil || ctx.Err() != nil:
		return errVPNInventory.Msg
	case headscale:
		return headscaleNetworks
	default:
		return "Create a private network in this location's tenant IPv4 pool without a customer gateway."
	}
}

// headscaleCertificates says whether the certificate Headscale orders is one its server accepts: the server checks the chain
// like any client. An uploaded certificate does not help, the app always orders its own. nil: no order is known here.
func (h *Handler) headscaleCertificates() bool {
	return h.certOrders == nil || len(h.certAuthorities()) > 0 && h.certTrusted(h.certDefaultAuthority())
}

// headscaleLocation says what Headscale needs beyond Tailscale: a trusted certificate and a public IPv4 address. Both are known
// without asking the provider. A hostname needs no zone of the site, customers can bring their own.
func (h *Handler) headscaleLocation(ctx context.Context, p *Project, es *externalservice.ExternalService, image string, images []externalservice.PVETemplate) string {
	if !h.headscaleCertificates() {
		return headscaleAuthority
	}
	if !slices.ContainsFunc(es.PVENetworkConfig().PublicNetworks, func(n externalservice.PVEPublicNetwork) bool {
		return publicNetworkAllowed(p, es.ID, n.ID) && vpnPublicReady(&n)
	}) {
		return headscalePublic
	}
	return h.vpnLocation(ctx, p, es, image, images, true)
}
