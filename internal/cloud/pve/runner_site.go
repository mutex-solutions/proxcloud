package pve

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// RunnerClusterReady requires a complete online member view and quorum when
// clustered. A standalone online member is allowed by the reviewed S-gates.
func (c *Client) RunnerClusterReady(ctx context.Context, nodes ...string) error {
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
	if len(nodes) == 0 || (cluster && count != len(seen)) || (!cluster && len(seen) != 1) {
		return ErrRunnerVMIdentity
	}
	for _, node := range nodes {
		if !seen[node] {
			return ErrRunnerVMIdentity
		}
	}
	return nil
}

// RunnerManagerVersion reads the exact installed pve-manager build on the
// candidate node; /version on the API endpoint could describe another node.
func (c *Client) RunnerManagerVersion(ctx context.Context, node string) (string, error) {
	var rows []struct{ Package, OldVersion, Version string } // Version is the one apt would install, OldVersion the installed one
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/apt/versions", nil, &rows); err != nil {
		return "", err
	}
	var version string
	for _, row := range rows {
		if row.Package != "pve-manager" {
			continue
		}
		if version != "" {
			return "", ErrRunnerVMIdentity
		}
		if version = cmp.Or(row.OldVersion, row.Version); version == "" {
			return "", ErrRunnerVMIdentity
		}
	}
	if version == "" {
		return "", ErrRunnerVMIdentity
	}
	return version, nil
}

const RunnerPoolComment = "proxcloud: managed runner VMs"

type runnerNetwork struct {
	Zone   SDNZone
	VNet   SDNVnet
	Subnet SDNSubnet
}

func validRunnerZone(z SDNZone) bool {
	return z.Zone == RunnerZone && z.Type == "simple" && z.Nodes != "" && z.Bridge == "" && z.Peers == "" &&
		z.ExitNodes == "" && z.VRFVxlan == 0 && z.DedicatedVRF == 0 && z.DHCP == "" && z.IPAM == ""
}

func (n *runnerNetwork) applied() bool {
	// Proxmox builds pending=1 rows without the config file's edit digest.
	return n.Zone.Zone == RunnerZone && n.VNet.Vnet == RunnerVNet && n.Subnet.Subnet != "" &&
		n.Zone.State == "" && n.VNet.State == "" && n.Subnet.State == "" &&
		n.Zone.Pending == nil && n.VNet.Pending == nil && n.Subnet.Pending == nil
}

// A new object can have its staged fields under pending rather than alongside
// its ID. Check the values that would be applied, never resume an edit/delete.
func runnerSDNCreation(state string, pending, row any) bool {
	if state != "new" {
		return state == "" && pending == nil
	}
	if pending == nil {
		return true
	}
	b, err := json.Marshal(pending)
	return err == nil && json.Unmarshal(b, row) == nil
}

// runnerRightsErr names the missing rights and the commands that grant them to
// the user and its privilege-separated token. The default grants leave out
// Sys.Audit on /access, and ProxCloud never grants a right to itself.
func (c *Client) runnerRightsErr(missing sdnRightsMissing) error {
	user, _, _ := strings.Cut(c.tokenID, "!")
	var grants []string
	for _, m := range missing {
		role, propagate := "PVEAuditor", "1"
		if m.Path == "/access" {
			propagate = "0"
		} else if strings.HasPrefix(m.Path, "/sdn/") { // a row replaces what /sdn passes down
			role = PlatformRole
		}
		grants = append(grants, fmt.Sprintf("pveum acl modify %s --users %s --tokens %s --roles %s --propagate %s", m.Path, shellQuote(user), shellQuote(c.tokenID), role, propagate))
	}
	return conflictf("Runners need another grant in Proxmox: %s. Run as root on one cluster node, then retry: %s (delete a NoAccess row on the same path first)", missing, strings.Join(grants, " && "))
}

// readRunnerNetwork accepts missing objects and exact, newly staged creations so
// preparation can resume. Admission requires all three applied. Always ask for
// pending status: ordinary list calls can hide a change awaiting an SDN apply.
func (c *Client) readRunnerNetwork(ctx context.Context, cidr, gateway string, deny []netip.Prefix) (*runnerNetwork, error) {
	prefix, _, ok := runnerSubnet(cidr, gateway)
	if !ok {
		return nil, conflictf("The runner network %s with gateway %s is not a private IPv4 subnet of /16 to /30 with a usable gateway", cidr, gateway)
	}
	var extraRoots []string
	if ctx.Value(sdnLockKey{}) != nil {
		extraRoots = []string{"/sdn/controllers", "/sdn/fabrics", "/nodes", "/sdn/prefix-lists", "/sdn/route-maps"}
	}
	acl, err := c.verifyGlobalSDNVisibility(ctx, extraRoots...)
	var missing sdnRightsMissing
	if errors.As(err, &missing) {
		return nil, c.runnerRightsErr(missing)
	}
	if err != nil {
		return nil, err
	}
	if acl == nil {
		return nil, ErrRunnerVMIdentity
	}
	physical, err := c.NodesWithIface(ctx, RunnerVNet)
	if err != nil {
		return nil, fmt.Errorf("read the node networks: %w", err)
	}
	if len(physical) > 0 {
		return nil, conflictf("Node %s has a network interface named %s, the name of the runner network: rename it", strings.Join(physical, ", "), RunnerVNet)
	}
	n := &runnerNetwork{}
	pending := url.Values{"pending": {"1"}}
	var zones []SDNZone
	if err := c.get(ctx, "/cluster/sdn/zones", pending, &zones); err != nil {
		return nil, fmt.Errorf("read the SDN zones: %w", err)
	}
	if zones == nil {
		return nil, ErrRunnerVMIdentity
	}
	for _, z := range zones {
		if z.Zone != RunnerZone {
			if deny == nil && (z.State != "" || z.Pending != nil) {
				return nil, runnerForeignEdit("zone", z.Zone)
			}
			continue
		}
		if !runnerSDNCreation(z.State, z.Pending, &z) || !validRunnerZone(z) || n.Zone.Zone != "" {
			return nil, runnerObjectDiffers("zone " + RunnerZone)
		}
		n.Zone = z
	}
	var vnets []SDNVnet
	if err := c.get(ctx, "/cluster/sdn/vnets", pending, &vnets); err != nil {
		return nil, fmt.Errorf("read the SDN vnets: %w", err)
	}
	if vnets == nil || len(vnets) > 1024 {
		return nil, ErrRunnerVMIdentity
	}
	seen := map[string]bool{}
	for _, v := range vnets {
		if v.Vnet == RunnerVNet {
			if !runnerSDNCreation(v.State, v.Pending, &v) || v.Vnet != RunnerVNet {
				return nil, runnerObjectDiffers("vnet " + RunnerVNet)
			}
		} else if v.State != "" || v.Pending != nil {
			return nil, runnerForeignEdit("vnet", v.Vnet)
		}
		if v.Vnet == "" || seen[v.Vnet] || v.Zone == "" {
			return nil, ErrRunnerVMIdentity
		}
		seen[v.Vnet] = true
		var subs []SDNSubnet
		if err := c.get(ctx, "/cluster/sdn/vnets/"+url.PathEscape(v.Vnet)+"/subnets", pending, &subs); err != nil {
			return nil, fmt.Errorf("read the subnets of vnet %s: %w", v.Vnet, err)
		}
		if subs == nil || len(subs) > 1024 {
			return nil, ErrRunnerVMIdentity
		}
		if v.Zone == RunnerZone || v.Vnet == RunnerVNet {
			if n.Zone.Zone == "" || v.Zone != RunnerZone || v.Vnet != RunnerVNet || len(subs) > 1 || v.VlanAware != 0 || v.Tag != 0 {
				return nil, runnerObjectDiffers("zone " + RunnerZone + " with vnet " + RunnerVNet + " alone")
			}
			n.VNet = v
			if len(subs) == 1 {
				sub := subs[0]
				wantID := RunnerZone + "-" + strings.ReplaceAll(cidr, "/", "-")
				if !runnerSDNCreation(sub.State, sub.Pending, &sub) || sub.Subnet != wantID || sub.CIDR != cidr || sub.Gateway != gateway || sub.SNAT != 1 || len(sub.DHCPRange) != 0 {
					return nil, runnerObjectDiffers(fmt.Sprintf("subnet %s with gateway %s, SNAT and no DHCP", cidr, gateway))
				}
				n.Subnet = sub
			}
			continue
		}
		for _, sub := range subs {
			p, err := netip.ParsePrefix(sub.CIDR)
			switch {
			case err != nil || p.Masked() != p:
				return nil, conflictf("The subnet %q of vnet %s is not a valid address range", sub.CIDR, v.Vnet)
			case sub.State != "" || sub.Pending != nil:
				return nil, runnerForeignEdit("subnet", sub.CIDR)
			case p.Overlaps(prefix):
				return nil, conflictf("The runner network %s overlaps the subnet %s of vnet %s", cidr, sub.CIDR, v.Vnet)
			case deny != nil && p.Addr().Is4() && !runnerPrefixDenied(p, deny):
				return nil, conflictf("Runners could reach the subnet %s of vnet %s: add it to the deny list", sub.CIDR, v.Vnet)
			}
		}
	}
	return n, nil
}

func runnerForeignEdit(kind, name string) error {
	return conflictf("The SDN %s %s has a change that is not applied: apply or revert it in Proxmox", kind, name)
}

func runnerObjectDiffers(want string) error {
	return conflictf("The runner network in Proxmox is not the %s that the runner site preparation makes, or has a change that is not applied", want)
}

// RunnerTopologyEvidence binds the reviewed packet tests to the dedicated
// network. Visibility, deny coverage and firewall enforcement are live checks,
// not fingerprints of unrelated tenant resources. This does not test packets.
// A failed check is a ConflictError with what the operator can do about it.
func (c *Client) RunnerTopologyEvidence(ctx context.Context, node, cidr, gateway, deny string) (string, error) {
	denies, ok := runnerParseDeny(deny)
	if !ok {
		return "", conflictf("The deny list must have 1 or more IPv4 networks, for example 192.0.2.0/24")
	}
	n, err := c.readRunnerNetwork(ctx, cidr, gateway, denies)
	if err != nil {
		return "", err
	}
	if !n.applied() || !slices.Contains(ParseNodeList(n.Zone.Nodes), node) {
		return "", conflictf("The runner network is not set up on node %s: prepare the runner site with all of its nodes", node)
	}
	addresses, complete, err := c.NodeAddresses(ctx)
	if err != nil {
		return "", fmt.Errorf("read the node addresses: %w", err)
	}
	if !complete || len(addresses) == 0 {
		return "", conflictf("Not every node of the cluster answers with its addresses: check that all nodes are online")
	}
	for _, a := range addresses {
		if !RunnerDeniesRanges(deny, []string{a}) {
			return "", conflictf("Runners could reach the node address %s: add it or its network to the deny list", a)
		}
	}
	why, warn, err := c.FirewallNotEnforcing(ctx)
	if err != nil {
		return "", fmt.Errorf("read the Proxmox firewall: %w", err)
	}
	if why != "" || warn != "" {
		return "", conflictf("The Proxmox firewall does not enforce all rules: %s", strings.Trim(why+"; "+warn, "; "))
	}
	var hostOpts struct {
		NFTables int `json:"nftables"`
	}
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/firewall/options", nil, &hostOpts); err != nil {
		return "", fmt.Errorf("read the firewall options of node %s: %w", node, err)
	}
	if hostOpts.NFTables != 1 {
		return "", conflictf("Node %s runs the legacy iptables firewall: set nftables to 1 (Node > Firewall > Options)", node)
	}
	rules, err := c.ListClusterFirewallRules(ctx)
	if err != nil {
		return "", fmt.Errorf("read the cluster firewall rules: %w", err)
	}
	if rules == nil {
		return "", ErrRunnerVMIdentity
	}
	// The PVE edit digest can cover the entire vnet configuration file.
	n.VNet.Digest = ""
	// Proxmox lists the nodes of a zone in another order in every answer.
	n.Zone.Nodes = sortList(n.Zone.Nodes)
	blob, err := json.Marshal(n)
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
