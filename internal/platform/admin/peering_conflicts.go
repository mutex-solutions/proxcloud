package admin

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

type peerConflicts struct {
	sites map[string]*peerConflictSite
}

type peerClaim struct {
	kind   string
	prefix netip.Prefix
}

type peerConflictSite struct {
	name    string
	pool    netip.Prefix
	gateway bool
	claims  []peerClaim
	unread  []string
}

type peerSubnets struct {
	cidrs []netip.Prefix
	err   error
}

// peeringConflicts only reads. A tunnel routes an entire remote pool, so the
// checks include addresses that do not belong to a tenant or to the current pool.
func (h *Handler) peeringConflicts(ctx context.Context) (*peerConflicts, error) {
	all, err := h.otherProxmox(ctx, "")
	if err != nil {
		return nil, err
	}
	var live *peerRead
	var wg sync.WaitGroup
	wg.Go(func() { live = h.readPeers(ctx, all, nil) })
	subnets := make([]peerSubnets, len(all))
	for i, es := range all {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(ctx, membersTimeout)
			defer cancel()
			c, err := pve.New(es.PVEConfig())
			if err != nil {
				subnets[i].err = err
				return
			}
			subnets[i].cidrs, subnets[i].err = c.PeeringSubnetCIDRs(ctx)
		})
	}
	wg.Wait()
	if live.err != nil {
		return nil, live.err
	}
	peers, err := h.peersOf(ctx, all)
	if err != nil {
		return nil, err
	}
	installations, err := (&platformlife.Store{DB: h.repo.db}).List(ctx)
	if err != nil {
		return nil, err
	}
	ranges := collectPeerRanges(all, peers, installations, live)
	return newPeerConflicts(all, peers, ranges, live, subnets), nil
}

const localBlock = "locally blocked range"

func newPeerConflicts(all []externalservice.ExternalService, peers []externalservice.PVEPeer, ranges peerRanges, live *peerRead, subnets []peerSubnets) *peerConflicts {
	out := &peerConflicts{sites: make(map[string]*peerConflictSite, len(all))}
	for i, es := range all {
		r, peer := ranges.sites[es.ID], peers[i]
		n := peer.Network
		network, _ := es.Config["network"].(map[string]any)
		peering, _ := network["peering"].(map[string]any)
		pool, _ := netip.ParsePrefix(n.CIDRPool)
		s := &peerConflictSite{name: es.Name, pool: pool.Masked(), gateway: peering["gateway"] != nil, unread: r.unread}
		out.sites[es.ID] = s
		if nodes := live.nodes[es.ID]; nodes != nil {
			if nodes.apiUnresolved {
				s.unread = append(s.unread, "could not resolve a Proxmox API endpoint to IPv4; check DNS")
			}
			s.add("management network", nodes.cidrs[:nodes.managementEnd]...)
			s.add("node address", nodes.cidrs[nodes.managementEnd:nodes.nodeEnd]...)
			s.add("API address", nodes.cidrs[nodes.nodeEnd:]...)
		}
		if nodes := live.nodes[es.ID]; nodes == nil || !nodes.complete && !nodes.apiUnresolved {
			s.unread = append(s.unread, "could not read all node or management addresses; check that every node answers")
		}
		s.add("installation API address", r.installAPI...)
		s.add("sandbox network", n.SandboxCIDRs...)
		s.add("sandbox worker range", r.workers...)
		s.add("load balancer range", r.lbs...)
		for _, ip := range r.ingress {
			s.add("public service ingress", ip.Unmap().String())
		}
		for _, pn := range n.PublicNetworks {
			s.add("public network", pn.CIDR)
		}
		s.add("held public address", peer.Held...)
		s.add("platform or service range", r.platform...)
		s.add("platform or service range", r.infra...)
		s.add("platform or service range", n.PlatformCIDRs...)
		if subnets[i].err != nil {
			s.unread = append(s.unread, "could not read all SDN subnets; check the connection and token's SDN inventory permissions")
		}
		for _, p := range subnets[i].cidrs {
			s.claims = append(s.claims, peerClaim{"live subnet", p})
		}
		for _, ep := range live.public {
			// An unassigned endpoint may be used at any location.
			if ep.site != es.ID && ranges.sites[ep.site] != nil {
				continue
			}
			if len(ep.ips) == 0 {
				s.unread = append(s.unread, "could not resolve public service ingress to IPv4; check DNS")
			}
			for _, ip := range ep.ips {
				s.add("public service ingress", ip.Unmap().String())
			}
		}
		s.add(localBlock, n.LocalBlockedCIDRs...)
	}
	return out
}

func (s *peerConflictSite) add(kind string, values ...string) {
	for _, raw := range values {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if p, err := netip.ParsePrefix(raw); err == nil && !p.Addr().Is4() {
			continue // IPv6 cannot overlap an IPv4 tunnel route.
		}
		if ip, err := netip.ParseAddr(raw); err == nil && !ip.Is4() {
			continue
		}
		ps, err := pve.IPv4Prefixes([]string{raw})
		if err != nil {
			msg := "could not read a " + kind
			if !slices.Contains(s.unread, msg) {
				s.unread = append(s.unread, msg)
			}
		}
		for _, p := range ps {
			s.claims = append(s.claims, peerClaim{kind, p})
		}
	}
}

// Incomplete reports only unread inventory, not an overlap or an invalid pool.
func (c *peerConflicts) Incomplete(id string) string {
	if s := c.sites[id]; s != nil {
		return strings.Join(s.unread, "; ")
	}
	return "the location is not registered"
}

var privatePeeringRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"),
}

// Between returns a refusal for either direction of a tunnel, or an empty string.
func (c *peerConflicts) Between(a, b string) string {
	if a > b {
		a, b = b, a
	}
	for _, id := range []string{a, b} {
		s := c.sites[id]
		if s == nil {
			return "The locations could not be checked: a location is not registered."
		}
		if why := c.Incomplete(id); why != "" {
			return fmt.Sprintf("Location %q could not be checked: %s.", s.name, why)
		}
		if !s.pool.IsValid() {
			return fmt.Sprintf("Location %q needs a valid private IPv4 tenant pool (cidrPool).", s.name)
		}
		if !slices.ContainsFunc(privatePeeringRanges, func(p netip.Prefix) bool {
			return p.Bits() <= s.pool.Bits() && p.Contains(s.pool.Addr())
		}) {
			return fmt.Sprintf("The tenant pool %s on %q is not a private IPv4 range.", s.pool, s.name)
		}
	}
	x, y := c.sites[a], c.sites[b]
	if x.pool.Overlaps(y.pool) {
		return fmt.Sprintf("The tenant pool %s of %q overlaps the tenant pool %s of %q.", x.pool, x.name, y.pool, y.name)
	}
	for _, pair := range [][2]*peerConflictSite{{x, y}, {y, x}} {
		remote, local := pair[0], pair[1]
		for _, claim := range local.claims {
			if remote.pool.Overlaps(claim.prefix) {
				msg := fmt.Sprintf("The tenant pool %s of %q overlaps the %s %s on %q.", remote.pool, remote.name, claim.kind, claim.prefix, local.name)
				if claim.kind == localBlock {
					msg += " Use the portal's peer fence instead of a manual block."
				}
				return msg
			}
		}
		for _, id := range slices.Sorted(maps.Keys(c.sites)) {
			third := c.sites[id]
			if id != a && id != b && third.gateway && remote.pool.Overlaps(third.pool) {
				return fmt.Sprintf("The tenant pool %s of %q overlaps the tenant pool %s of %q, which already has a peering gateway.", remote.pool, remote.name, third.pool, third.name)
			}
		}
	}
	return ""
}
