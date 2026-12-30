package pve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// RunnerClusterReady requires a complete online member view and quorum when
// clustered. A standalone online member is allowed by the reviewed S-gates.
func (c *Client) RunnerClusterReady(ctx context.Context, node string) error {
	var rows []struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Quorate int    `json:"quorate"`
		Online  int    `json:"online"`
		Nodes   int    `json:"nodes"`
	}
	if err := c.get(ctx, "/cluster/status", nil, &rows); err != nil {
		return err
	}
	cluster, count := false, 0
	seen := map[string]bool{}
	for _, r := range rows {
		switch r.Type {
		case "cluster":
			if cluster || r.Name == "" || r.Quorate != 1 || r.Nodes < 1 {
				return ErrRunnerVMIdentity
			}
			cluster, count = true, r.Nodes
		case "node":
			if r.Name == "" || seen[r.Name] || r.Online != 1 {
				return ErrRunnerVMIdentity
			}
			seen[r.Name] = true
		}
	}
	if !seen[node] || (cluster && count != len(seen)) || (!cluster && len(seen) != 1) {
		return ErrRunnerVMIdentity
	}
	return nil
}

// RunnerManagerVersion reads the exact installed pve-manager build on the
// candidate node; /version on the API endpoint could describe another node.
func (c *Client) RunnerManagerVersion(ctx context.Context, node string) (string, error) {
	var rows []struct{ Package, Version string }
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/apt/versions", nil, &rows); err != nil {
		return "", err
	}
	var version string
	for _, row := range rows {
		if row.Package != "pve-manager" {
			continue
		}
		if version != "" || row.Version == "" {
			return "", ErrRunnerVMIdentity
		}
		version = row.Version
	}
	if version == "" {
		return "", ErrRunnerVMIdentity
	}
	return version, nil
}

// RunnerTopologyEvidence verifies the pre-existing dedicated namespace,
// complete SDN inventory, known deny coverage and nftables configuration,
// without creating a pool, touching networking, or running probes. The hash
// binds the independently reviewed packet-test record to the applied objects
// and operator-owned local routes. It does not prove packet enforcement.
func (c *Client) RunnerTopologyEvidence(ctx context.Context, node, cidr, gateway, deny string) (string, error) {
	acl, err := c.verifyGlobalSDNVisibility(ctx)
	if err != nil {
		return "", err
	}
	if acl == nil {
		return "", ErrRunnerVMIdentity
	}
	zones, err := c.ListSDNZones(ctx)
	if err != nil || zones == nil {
		return "", ErrRunnerVMIdentity
	}
	var zone SDNZone
	for _, z := range zones {
		if z.Zone == RunnerZone {
			if zone.Zone != "" {
				return "", ErrRunnerVMIdentity
			}
			zone = z
		}
	}
	if zone.Zone == "" || zone.Type != "simple" || zone.Bridge != "" || zone.Peers != "" || zone.ExitNodes != "" || zone.VRFVxlan != 0 || zone.DHCP != "" || zone.IPAM != "" || zone.State != "" || zone.Pending != nil || zone.Nodes == "" || !slices.Contains(strings.Split(zone.Nodes, ","), node) {
		return "", ErrRunnerVMIdentity
	}
	// Read all vnets, not just a targeted successful read: another vnet in the
	// zone or another subnet using this range is not an isolated allocation.
	vnets, err := c.ListSDNVnets(ctx)
	if err != nil || vnets == nil || len(vnets) > 1024 {
		return "", ErrRunnerVMIdentity
	}
	rangeOfRunner, err := netip.ParsePrefix(cidr)
	if err != nil || !rangeOfRunner.Addr().Is4() || rangeOfRunner.Masked() != rangeOfRunner {
		return "", ErrRunnerVMIdentity
	}
	denyPrefixes, ok := runnerParseDeny(deny)
	if !ok {
		return "", ErrRunnerVMIdentity
	}
	physical, err := c.NodesWithIface(ctx, RunnerVNet)
	if err != nil || len(physical) > 0 {
		return "", ErrRunnerVMIdentity
	}
	addresses, complete, err := c.NodeAddresses(ctx)
	if err != nil || !complete || len(addresses) == 0 || !RunnerDeniesRanges(deny, addresses) {
		return "", ErrRunnerVMIdentity
	}
	var vnet SDNVnet
	var subnet SDNSubnet
	var destinationRanges []string
	seen := map[string]bool{}
	for _, v := range vnets {
		if v.Vnet == "" || seen[v.Vnet] || v.Zone == "" || v.State != "" || v.Pending != nil {
			return "", ErrRunnerVMIdentity
		}
		seen[v.Vnet] = true
		subs, err := c.ListSDNSubnets(ctx, v.Vnet)
		if err != nil || subs == nil || len(subs) > 1024 {
			return "", ErrRunnerVMIdentity
		}
		if v.Zone == RunnerZone || v.Vnet == RunnerVNet {
			if v.Zone != RunnerZone || v.Vnet != RunnerVNet || len(subs) != 1 || v.VlanAware != 0 || v.Tag != 0 || v.Digest == "" {
				return "", ErrRunnerVMIdentity
			}
			vnet, subnet = v, subs[0]
			if subnet.Subnet == "" || subnet.CIDR != cidr || subnet.Gateway != gateway || subnet.SNAT != 1 || subnet.State != "" || subnet.Pending != nil || len(subnet.DHCPRange) != 0 {
				return "", ErrRunnerVMIdentity
			}
			continue
		}
		for _, sub := range subs {
			p, err := netip.ParsePrefix(sub.CIDR)
			if err != nil || sub.State != "" || sub.Pending != nil || p.Masked() != p || p.Overlaps(rangeOfRunner) {
				return "", ErrRunnerVMIdentity
			}
			if p.Addr().Is4() && !runnerPrefixDenied(p, denyPrefixes) {
				return "", ErrRunnerVMIdentity
			}
			destinationRanges = append(destinationRanges, p.String())
		}
	}
	if vnet.Vnet == "" {
		return "", ErrRunnerVMIdentity
	}
	why, warn, err := c.FirewallNotEnforcing(ctx)
	if err != nil || why != "" || warn != "" {
		return "", ErrRunnerVMIdentity
	}
	var hostOpts struct {
		NFTables int `json:"nftables"`
	}
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/firewall/options", nil, &hostOpts); err != nil || hostOpts.NFTables != 1 {
		return "", ErrRunnerVMIdentity
	}
	rules, err := c.ListClusterFirewallRules(ctx)
	if err != nil || rules == nil {
		return "", ErrRunnerVMIdentity
	}
	for i := range rules {
		rules[i].Digest = ""
	}
	slices.SortFunc(rules, func(a, b FirewallRule) int { return a.Pos - b.Pos })
	slices.Sort(destinationRanges)
	blob, err := json.Marshal(struct {
		Zone      SDNZone
		VNet      SDNVnet
		Subnet    SDNSubnet
		Ranges    []string
		Addresses []string
		Rules     []FirewallRule
		ACL       []ACLEntry
	}{zone, vnet, subnet, destinationRanges, addresses, rules, acl})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(blob)
	return hex.EncodeToString(sum[:]), nil
}

func runnerParseDeny(deny string) ([]netip.Prefix, bool) {
	if deny == "" || len(deny) > 4096 {
		return nil, false
	}
	out := []netip.Prefix{}
	for _, s := range append(slices.Clone(runnerDeny), strings.Split(deny, ",")...) {
		p, err := netip.ParsePrefix(s)
		if err != nil || !p.Addr().Is4() || p != p.Masked() {
			return nil, false
		}
		out = append(out, p)
	}
	return out, true
}

func runnerPrefixDenied(p netip.Prefix, denies []netip.Prefix) bool {
	return slices.ContainsFunc(denies, func(d netip.Prefix) bool { return d.Bits() <= p.Bits() && d.Contains(p.Addr()) })
}

// RunnerDeniesRanges checks reviewed egress coverage of additional registered
// site destinations. An unknown or invalid IPv4 range is not simply ignored.
func RunnerDeniesRanges(deny string, ranges []string) bool {
	prefixes, ok := runnerParseDeny(deny)
	if !ok {
		return false
	}
	for _, raw := range ranges {
		p, err := netip.ParsePrefix(raw)
		if err != nil || p != p.Masked() || p.Addr().Is4() && !runnerPrefixDenied(p, prefixes) {
			return false
		}
	}
	return true
}
