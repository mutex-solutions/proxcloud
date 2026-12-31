package pve

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// CheckMetalVNet verifies the target is an applied, project-owned EVPN
// network for the pinned node. This is control-plane readback, not wire or
// firewall qualification. Hold the portal SDN lock across readback and binding.
func (s *Service) CheckMetalVNet(ctx context.Context, projectID, vnetID, cidr, node string) error {
	return s.checkMetalVNet(ctx, projectID, vnetID, cidr, node, 0)
}

func (s *Service) checkMetalVNet(ctx context.Context, projectID, vnetID, cidr, node string, mtu int) error {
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
	if zones[z].MTU < mtu {
		return conflictf("Metal requires a VNet that carries the qualified path MTU")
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

// metalPackages decide what passes a wire: the firewall, the bridges and the SDN of a node. The wire tests hold for
// the versions they ran on.
var metalPackages = []string{"pve-manager", "pve-firewall", "proxmox-firewall", "libpve-network-perl", "ifupdown2"}

// metalBridgeKeys are the settings of a bridge that decide what it forwards. "options" is not one: it holds free lines,
// and a command in them may carry a password.
var metalBridgeKeys = []string{"active", "address", "address6", "bridge_ports", "bridge_vids", "bridge_vlan_aware", "mtu"}

// MetalNode is what the API shows of a node that carries machine wires.
type MetalNode struct {
	ClusterCA string            // root certificate of the cluster that answered
	BootedAt  time.Time         // by the clock of the node, to a few seconds
	Packages  map[string]string // installed versions of metalPackages; one that is not installed is left out
	Bridge    map[string]string // metalBridgeKeys that are set; nil when the API does not list the bridge
	// BridgeOptions are the other lines of the bridge, with its hook commands: never save, show or log them.
	BridgeOptions string
}

// MetalNode reads an online node. Proxmox lists the bridges of /etc/network/interfaces only, not those of files that it
// sources, and no nftables rule: a nil Bridge means "not visible here", and the node itself must check the rest.
func (s *Service) MetalNode(ctx context.Context, node, bridge string) (MetalNode, error) {
	nodes, err := s.C.Nodes(ctx)
	if err != nil {
		return MetalNode{}, err
	}
	if !slices.ContainsFunc(nodes, func(n Node) bool { return n.Node == node && n.Status == "online" }) {
		return MetalNode{}, conflictf("Metal node is not verified online")
	}
	base := "/nodes/" + url.PathEscape(node)
	// First, so that what follows is never older than the start it is saved with.
	booted, err := s.nodeBootedAt(ctx, base)
	if err != nil {
		return MetalNode{}, err
	}
	var rows []struct {
		Package      string `json:"Package"`
		CurrentState string `json:"CurrentState"`
		OldVersion   string `json:"OldVersion"` // the installed one, beside Version, the one apt would install
		Version      string `json:"Version"`
	}
	if err := s.C.get(ctx, base+"/apt/versions", nil, &rows); err != nil {
		return MetalNode{}, err
	}
	var ifaces []map[string]any
	if err := s.C.get(ctx, base+"/network", nil, &ifaces); err != nil {
		return MetalNode{}, err
	}
	out := MetalNode{
		ClusterCA: s.C.ClusterCAFingerprint(ctx, node),
		BootedAt:  booted,
		Packages:  map[string]string{},
	}
	for _, r := range rows {
		if r.CurrentState == "Installed" && slices.Contains(metalPackages, r.Package) {
			out.Packages[r.Package] = cmp.Or(r.OldVersion, r.Version)
		}
	}
	for _, i := range ifaces {
		if i["iface"] != bridge {
			continue
		}
		out.Bridge = map[string]string{}
		for _, k := range metalBridgeKeys {
			if v := i[k]; v != nil {
				out.Bridge[k] = fmt.Sprint(v)
			}
		}
		if v := i["options"]; v != nil {
			out.BridgeOptions = fmt.Sprint(v)
		}
	}
	if out.ClusterCA == "" || out.Packages["pve-manager"] == "" {
		return MetalNode{}, conflictf("Metal node does not report its cluster certificate and Proxmox version")
	}
	return out, nil
}

// nodeBootedAt is when the node started, by its own clock: the same value whichever replica asks. The API shows no boot
// ID to a token that may only audit. The timeout bounds the time between the two reads, and so the error.
func (s *Service) nodeBootedAt(ctx context.Context, base string) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var status struct {
		Uptime int64 `json:"uptime"`
	}
	if err := s.C.get(ctx, base+"/status", nil, &status); err != nil {
		return time.Time{}, err
	}
	var clock struct {
		Time int64 `json:"time"`
	}
	if err := s.C.get(ctx, base+"/time", nil, &clock); err != nil {
		return time.Time{}, err
	}
	if status.Uptime <= 0 || clock.Time <= status.Uptime {
		return time.Time{}, conflictf("Metal node does not report its uptime and time")
	}
	return time.Unix(clock.Time-status.Uptime, 0).UTC(), nil
}
