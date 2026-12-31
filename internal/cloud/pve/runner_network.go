package pve

import (
	"context"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// RunnerNetwork is an applied project network as a runner VM would join it.
type RunnerNetwork struct {
	VNet, CIDR, Gateway string
	DHCP                bool   // the network's own server hands out the addresses
	First, Last         string // the platform's address range on CIDR, empty with DHCP
	Subnets, Open       []string
}

// RunnerNetwork reads a project's network and refuses one that is not applied, not the project's or not on every node
// given. cidr names the subnet; "" takes the one a server would get. Subnets are the network's own, Open are all of the
// project's: a VM on it may reach those, as a server may.
func (c *Client) RunnerNetwork(ctx context.Context, projectID, vnetID, cidr string, nodes ...string) (RunnerNetwork, error) {
	out := RunnerNetwork{VNet: vnetID}
	pending := url.Values{"pending": {"1"}} // the ordinary lists hide a change that waits for an SDN apply
	var vnets []SDNVnet
	if err := c.get(ctx, "/cluster/sdn/vnets", pending, &vnets); err != nil {
		return out, err
	}
	i := slices.IndexFunc(vnets, func(v SDNVnet) bool { return v.Vnet == vnetID })
	if i < 0 || projectID == "" || vnetID == RunnerVNet {
		return out, conflictf("Runner network is no longer present")
	}
	if owner, _, ok := aliasProject(vnets[i].Alias); !ok || owner != projectID {
		return out, conflictf("Runner network does not belong to this project")
	}
	if vnets[i].State != "" || vnets[i].Pending != nil || vnets[i].VlanAware != 0 {
		return out, conflictf("Runner network has changes that are not applied yet, try again in a moment")
	}
	var zones []SDNZone
	if err := c.get(ctx, "/cluster/sdn/zones", pending, &zones); err != nil {
		return out, err
	}
	z := slices.IndexFunc(zones, func(z SDNZone) bool { return z.Zone == vnets[i].Zone })
	if z < 0 || zones[z].Zone == RunnerZone || zones[z].State != "" || zones[z].Pending != nil {
		return out, conflictf("Runner network has changes that are not applied yet, try again in a moment")
	}
	members := ParseNodeList(zones[z].Nodes) // empty: every node
	if len(members) > 0 && slices.ContainsFunc(nodes, func(n string) bool { return !slices.Contains(members, n) }) {
		return out, conflictf("Runner network is not available on every runner host of this location")
	}
	out.DHCP = zones[z].hasDHCP()
	var chosen SDNSubnet
	for _, v := range vnets {
		if owner, _, ok := aliasProject(v.Alias); !ok || owner != projectID {
			continue
		}
		var subs []SDNSubnet
		if err := c.get(ctx, "/cluster/sdn/vnets/"+url.PathEscape(v.Vnet)+"/subnets", pending, &subs); err != nil {
			return out, err
		}
		for _, sub := range subs {
			if p, err := netip.ParsePrefix(sub.CIDR); err != nil || !p.Addr().Is4() || sub.State != "" || sub.Pending != nil {
				continue
			}
			out.Open = append(out.Open, sub.CIDR)
			if v.Vnet != vnetID {
				continue
			}
			out.Subnets = append(out.Subnets, sub.CIDR)
			if chosen.CIDR == "" && (sub.CIDR == cidr || cidr == "" && (!out.DHCP || len(sub.DHCPRange) > 0)) {
				chosen = sub
			}
		}
	}
	slices.Sort(out.Open)
	slices.Sort(out.Subnets)
	if _, _, ok := runnerSubnet(chosen.CIDR, chosen.Gateway); !ok || out.DHCP && len(chosen.DHCPRange) == 0 {
		return out, conflictf("Runner network needs an applied private IPv4 subnet (/16 to /30) with a gateway, and an address range when it has DHCP")
	}
	out.CIDR, out.Gateway = chosen.CIDR, chosen.Gateway
	if !out.DHCP {
		_, ipnet, err := net.ParseCIDR(chosen.CIDR)
		if err != nil {
			return out, err
		}
		if out.First, out.Last = staticHostRange(ipnet, chosen.Gateway); out.First == "" {
			return out, conflictf("Runner network has no address range for servers")
		}
	}
	return out, nil
}

// projectNetworkValid checks what a lease on a project network adds; the zero value is a lease on RunnerVNet.
func (a RunnerAttachment) projectNetworkValid() bool {
	if a.VNet == "" {
		return a.Project == "" && !a.DHCP && a.Subnets == "" && a.Open == ""
	}
	open := strings.Split(a.Open, ",")
	for _, raw := range open {
		if p, err := netip.ParsePrefix(raw); err != nil || !p.Addr().Is4() || p != p.Masked() || p.Bits() < 8 {
			return false
		}
	}
	subnets := strings.Split(a.Subnets, ",")
	return a.Project != "" && a.VNet != RunnerVNet && slices.Contains(subnets, a.CIDR) &&
		!slices.ContainsFunc(subnets, func(s string) bool { return !slices.Contains(open, s) }) &&
		(!a.DHCP || a.IP == "" && a.Resolver == a.Gateway)
}

// filter is what the VM's one NIC may send from. With DHCP that is the network, as for every server there: Proxmox
// picks the address. 0.0.0.0 lets the request for it through (SecureVM).
func (a RunnerAttachment) filter() []string {
	if a.DHCP {
		return append(strings.Split(a.Subnets, ","), "0.0.0.0")
	}
	return []string{a.IP}
}

// missingFilter lists the entries of filter that the VM's set lacks; not ok when the set lets anything else through.
func (a RunnerAttachment) missingFilter(have []IPSet) ([]string, bool) {
	missing := a.filter()
	for _, e := range have {
		i := slices.Index(missing, strings.TrimSuffix(e.CIDR, "/32")) // Proxmox stores a host without /32
		if i < 0 || e.NoMatch != 0 {
			return nil, false
		}
		missing = slices.Delete(missing, i, i+1)
	}
	return missing, true
}
