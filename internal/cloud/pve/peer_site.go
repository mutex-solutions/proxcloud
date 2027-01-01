package pve

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"slices"

	"golang.org/x/mod/semver"
)

// PeerRefused is a reason the customer can see, not a failed Proxmox read.
type PeerRefused struct{ Reason string }

func (e *PeerRefused) Error() string { return e.Reason }

type PeerNetwork struct {
	Zone    string
	CIDRs   []string
	Pending bool
}

// peerZone includes changes awaiting an SDN apply. A missing zone has an empty ID.
func (c *Client) peerZone(ctx context.Context, zone string) (SDNZone, error) {
	var zones []SDNZone
	if err := c.get(ctx, "/cluster/sdn/zones", url.Values{"pending": {"1"}}, &zones); err != nil {
		return SDNZone{}, err
	}
	if zones == nil {
		return SDNZone{}, fmt.Errorf("pve: no SDN zone list returned")
	}
	for _, z := range zones {
		if z.Zone == zone {
			return z, nil
		}
	}
	return SDNZone{}, nil
}

// PeerNetwork reads just the named network. Pending changes prevent a new
// connection, but a pending edit alone does not revoke an existing grant.
func (c *Client) PeerNetwork(ctx context.Context, projectID, vnet string) (PeerNetwork, error) {
	// Also when an older version or an operator gave its subnet a gateway on the node.
	if IsCustomerGatewayVNet(vnet) {
		return PeerNetwork{}, &PeerRefused{"A network with its own gateway server cannot be connected."}
	}
	pending := url.Values{"pending": {"1"}}
	var vnets []SDNVnet
	if err := c.get(ctx, "/cluster/sdn/vnets", pending, &vnets); err != nil {
		return PeerNetwork{}, err
	}
	if vnets == nil {
		return PeerNetwork{}, fmt.Errorf("pve: no SDN vnet list returned")
	}
	i := slices.IndexFunc(vnets, func(v SDNVnet) bool { return v.Vnet == vnet })
	if i < 0 || vnet == "" {
		return PeerNetwork{}, &PeerRefused{"This network is no longer available."}
	}
	v := vnets[i]
	if v.State == "deleted" {
		return PeerNetwork{}, &PeerRefused{"This network is marked for deletion."}
	}
	// New objects can carry their fields under pending. For edits, check the
	// running owner's alias and gateway, not their proposed replacements.
	if v.State == "new" && !runnerSDNCreation(v.State, v.Pending, &v) {
		return PeerNetwork{}, fmt.Errorf("pve: could not read the staged vnet")
	}
	if owner, _, ok := aliasProject(v.Alias); !ok || owner != projectID {
		return PeerNetwork{}, &PeerRefused{"This network does not belong to this project."}
	}
	if v.VlanAware != 0 {
		return PeerNetwork{}, &PeerRefused{"A VLAN-aware network cannot connect to another network."}
	}
	z, err := c.peerZone(ctx, v.Zone)
	if err != nil {
		return PeerNetwork{}, err
	}
	if z.Zone == "" {
		return PeerNetwork{}, &PeerRefused{"This network's zone is not available."}
	}
	var subs []SDNSubnet
	if err := c.get(ctx, "/cluster/sdn/vnets/"+url.PathEscape(vnet)+"/subnets", pending, &subs); err != nil {
		return PeerNetwork{}, err
	}
	if subs == nil {
		return PeerNetwork{}, fmt.Errorf("pve: no SDN subnet list returned")
	}
	out := PeerNetwork{Zone: z.Zone, Pending: v.State != "" || v.Pending != nil || z.State != "" || z.Pending != nil}
	for _, sub := range subs {
		out.Pending = out.Pending || sub.State != "" || sub.Pending != nil
		if sub.State == "deleted" {
			continue
		}
		if sub.State == "new" && !runnerSDNCreation(sub.State, sub.Pending, &sub) {
			return PeerNetwork{}, fmt.Errorf("pve: could not read the staged subnet")
		}
		p, err := netip.ParsePrefix(sub.CIDR)
		if err != nil || !p.Addr().Is4() || p != p.Masked() || p.Bits() == 0 {
			return PeerNetwork{}, &PeerRefused{"Only networks with valid IPv4 subnets can be connected."}
		}
		// On a VLAN the gateway address belongs to an external router, not the node.
		gw, err := netip.ParseAddr(sub.Gateway)
		if z.Type == "vlan" || err != nil || !gw.Is4() || gw.IsUnspecified() || p.Bits() != 32 && !p.Contains(gw) {
			return PeerNetwork{}, &PeerRefused{"Every subnet needs a gateway provided by the platform."}
		}
		out.CIDRs = append(out.CIDRs, sub.CIDR)
	}
	if len(out.CIDRs) == 0 {
		return PeerNetwork{}, &PeerRefused{"The network needs at least one subnet to connect."}
	}
	slices.Sort(out.CIDRs)
	return out, nil
}

// PeeringSite reports operator-facing reasons. An empty reason means the
// location supports that kind of connection. Only a tunnel needs a gateway.
type PeeringSite struct {
	OneLocation string
	Gateway     string
	Tunnel      string
}

func (c *Client) PeeringSite(ctx context.Context, zone string) (PeeringSite, error) {
	z, err := c.peerZone(ctx, zone)
	if err != nil {
		return PeeringSite{}, err
	}
	unsupported := func(reason string) (PeeringSite, error) {
		return PeeringSite{OneLocation: reason, Tunnel: reason}, nil
	}
	var node string
	switch {
	case z.Zone == "":
		return unsupported("The zone does not exist yet.")
	case z.State != "" || z.Pending != nil:
		return unsupported("The zone has changes waiting for an SDN apply.")
	case z.Type == "evpn":
		exits := ParseNodeList(z.ExitNodes)
		if len(exits) != 1 {
			return PeeringSite{Tunnel: "A tunnel needs exactly one EVPN exit node."}, nil
		}
		node = exits[0]
	case z.Type == "simple":
		if z.DedicatedVRF != 0 {
			return unsupported("A simple zone with a dedicated VRF cannot connect networks.")
		}
		nodes, err := c.AllNodes(ctx)
		if err != nil {
			return PeeringSite{}, err
		}
		if len(nodes) == 0 || nodes[0].Node == "" {
			return PeeringSite{}, fmt.Errorf("pve: no cluster node returned")
		}
		if len(nodes) != 1 { // A member that is offline or not open for servers yet still counts.
			return unsupported("A simple zone needs a cluster with exactly one node.")
		}
		node = nodes[0].Node
	case z.Type == "vlan":
		return unsupported("A VLAN zone cannot connect networks.")
	default:
		return unsupported("Connecting networks requires an EVPN or simple zone.")
	}
	// The API endpoint may run a different release from the gateway.
	installed, err := c.installedPackages(ctx, node)
	if err != nil {
		return PeeringSite{Tunnel: fmt.Sprintf("Could not read the Proxmox VE version on node %s.", node)}, nil
	}
	if semver.Compare("v"+installed["pve-manager"], "v9.3") < 0 {
		return PeeringSite{Tunnel: fmt.Sprintf("A tunnel needs Proxmox VE 9.3 or later on node %s.", node)}, nil
	}
	return PeeringSite{Gateway: node}, nil
}

// NotEnforced names a known firewall problem for the operator.
type NotEnforced struct{ Reason string }

func (e *NotEnforced) Error() string { return e.Reason }

// PeeringEnforced checks the saved configuration. The API cannot show the
// table actually loaded on a node. Host rules run before cluster isolation.
func (c *Client) PeeringEnforced(ctx context.Context) error {
	// A warning about a skipped security group rule does not stop forwarding rules.
	reason, _, err := c.FirewallNotEnforcing(ctx)
	if err != nil {
		return err
	}
	if reason != "" {
		return &NotEnforced{reason}
	}
	return c.PeeringHostRulesEnforced(ctx)
}

// PeeringHostRulesEnforced checks the host overrides not covered by FirewallNotEnforcing or its stored sample.
func (c *Client) PeeringHostRulesEnforced(ctx context.Context) error {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return err
	}
	permitsForward := func(r FirewallRule) bool {
		return r.Enable != 0 && r.Type == "forward" && r.Action != "DROP" && r.Action != "REJECT"
	}
	online := false
	for _, n := range nodes {
		if n.Status == "offline" {
			continue
		}
		if n.Status != "online" || n.Node == "" {
			return fmt.Errorf("pve: unknown status for node %s", n.Node)
		}
		online = true
		var rules []FirewallRule
		if err := c.get(ctx, "/nodes/"+url.PathEscape(n.Node)+"/firewall/rules", nil, &rules); err != nil {
			return fmt.Errorf("read firewall rules of node %s: %w", n.Node, err)
		}
		if rules == nil {
			return fmt.Errorf("pve: no firewall rule list returned for node %s", n.Node)
		}
		for _, r := range rules {
			if permitsForward(r) {
				return &NotEnforced{fmt.Sprintf("node %s has a FORWARD rule at position %d that can allow traffic before the cluster rules", n.Node, r.Pos)}
			}
			if r.Enable == 0 || r.Type != "group" {
				continue
			}
			group, err := c.ListFirewallRules(ctx, r.Action)
			if err != nil {
				return fmt.Errorf("read firewall group %s of node %s: %w", r.Action, n.Node, err)
			}
			if group == nil {
				return fmt.Errorf("pve: no rule list returned for firewall group %s of node %s", r.Action, n.Node)
			}
			if slices.ContainsFunc(group, permitsForward) {
				return &NotEnforced{fmt.Sprintf("node %s uses firewall group %s with a FORWARD rule that can allow traffic before the cluster rules", n.Node, r.Action)}
			}
		}
	}
	if !online {
		return fmt.Errorf("pve: no online node to check for peering")
	}
	return nil
}
