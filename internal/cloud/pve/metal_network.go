package pve

import (
	"context"
	"net/url"
	"slices"
	"strings"
)

// CheckMetalVNet verifies the target is an applied, project-owned EVPN
// network for the pinned node. This is control-plane readback, not wire or
// firewall qualification. Hold the portal SDN lock across readback and binding.
func (s *Service) CheckMetalVNet(ctx context.Context, projectID, vnetID, cidr, node string) error {
	pending := url.Values{"pending": {"1"}}
	var vnets []SDNVnet
	if err := s.C.get(ctx, "/cluster/sdn/vnets", pending, &vnets); err != nil {
		return err
	}
	v := slices.IndexFunc(vnets, func(v SDNVnet) bool { return v.Vnet == vnetID })
	if v < 0 {
		return conflictf("Metal target VNet is not present")
	}
	vnet := vnets[v]
	if vnet.Zone != ZoneIDFor(projectID) || vnet.State != "" || vnet.Pending != nil || vnet.VlanAware != 0 {
		return conflictf("Metal requires an applied project-owned VNet without VLAN passthrough")
	}
	for _, v := range vnets {
		if owner, _, ok := aliasProject(v.Alias); v.Zone == vnet.Zone && (!ok || owner != projectID) {
			return conflictf("Metal requires an exclusively project-owned EVPN zone")
		}
	}
	var zones []SDNZone
	if err := s.C.get(ctx, "/cluster/sdn/zones", pending, &zones); err != nil {
		return err
	}
	z := slices.IndexFunc(zones, func(z SDNZone) bool { return z.Zone == vnet.Zone })
	if z < 0 || zones[z].Type != "evpn" || zones[z].State != "" || zones[z].Pending != nil || zones[z].hasDHCP() {
		return conflictf("Metal requires an applied EVPN zone without DHCP")
	}
	if members := zones[z].Nodes; members != "" && !slices.Contains(strings.Split(members, ","), node) {
		return conflictf("Metal pinned node is not a member of the EVPN zone")
	}
	nodes, err := s.C.Nodes(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(nodes, func(n Node) bool { return n.Node == node && n.Status == "online" }) {
		return conflictf("Metal pinned node is not verified online")
	}
	var subnets []SDNSubnet
	if err := s.C.get(ctx, "/cluster/sdn/vnets/"+url.PathEscape(vnetID)+"/subnets", pending, &subnets); err != nil {
		return err
	}
	if !slices.ContainsFunc(subnets, func(s SDNSubnet) bool {
		return s.CIDR == cidr && s.State == "" && s.Pending == nil && len(s.DHCPRange) == 0
	}) {
		return conflictf("Metal requires an applied subnet without DHCP")
	}
	return nil
}
