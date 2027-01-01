package pve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
)

// PeerEnd is a network of a peering at this cluster, with the ranges that were agreed.
type PeerEnd struct {
	ProjectID, VNet string
	CIDRs           []string
}

// PeerGrant is an accepted connection of two networks. Here are its ends at this cluster: both, or one when the other
// network is at another location and Remote has its ranges. Zone is the zone the ends must be in. Gateway is the node
// that ends the tunnel, "" at one location.
type PeerGrant struct {
	ID            string
	Here          []PeerEnd
	Remote        []string
	Zone, Gateway string
}

// peerEndedComment, with the peering's ID, marks the disabled rule of MarkEnded.
const peerEndedComment = "proxcloud:peering-ended:"

// peerRanges is the sorted union of range lists. A list that is empty ("any" in a rule) or holds anything but IPv4
// networks narrower than /0 is an error.
func peerRanges(lists ...[]string) ([]string, error) {
	var out []string
	for _, list := range lists {
		if len(list) == 0 {
			return nil, errors.New("a side has no address range")
		}
		for _, c := range list {
			if p, err := netip.ParsePrefix(c); err != nil || !p.Addr().Is4() || p != p.Masked() || p.Bits() == 0 {
				return nil, fmt.Errorf("invalid address range %q", c)
			}
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// peerRules are the project's rules for its connections with other networks: for each grant that the live cluster still
// agrees with, one ACCEPT between all its ranges. Each connection has its own rule, so A-B and B-C do not join A and C.
// FORWARD only: a peer gets nothing of the node.
func (s *Service) peerRules(ctx context.Context, projectID string) ([]FirewallRule, error) {
	grants, err := s.Peers(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("pve isolation: read the network peerings: %w", err)
	}
	var out []FirewallRule
	for _, g := range grants {
		var lists [][]string
		for _, end := range g.Here {
			lists = append(lists, end.CIDRs)
		}
		remote := len(g.Remote) > 0
		if remote {
			lists = append(lists, g.Remote)
		}
		if len(lists) != 2 || len(g.Here) == 0 || remote != (g.Gateway != "") {
			return nil, fmt.Errorf("pve isolation: network peering %s is incomplete", g.ID)
		}
		rules, err := peeringAccepts(projectID, lists...)
		if err != nil {
			return nil, fmt.Errorf("pve isolation: network peering %s: %w", g.ID, err)
		}
		why, err := s.C.PeerMismatch(ctx, g)
		if err != nil {
			return nil, fmt.Errorf("pve isolation: check network peering %s: %w", g.ID, err)
		}
		if why != "" {
			slog.WarnContext(ctx, "pve isolation: a network peering has no rule, the cluster is not as agreed", "peering", g.ID, "project", projectID, "reason", why)
			continue
		}
		out = append(out, rules...)
	}
	return out, nil
}

func peeringAccepts(projectID string, lists ...[]string) ([]FirewallRule, error) {
	ranges, err := peerRanges(lists...)
	if err != nil {
		return nil, err
	}
	list := strings.Join(ranges, ",")
	return splitRules([]FirewallRule{{Type: "forward", Action: "ACCEPT", Source: list, Dest: list, Enable: 1, Comment: isolationComment + ":" + projectID}}), nil
}

// PeeringRulesPresent checks the project's exact ACCEPTs in a cluster rule snapshot. An unrelated or partial ACCEPT
// is not proof that the peering was installed.
func (s *Service) PeeringRulesPresent(rules []FirewallRule, projectID string, a, b []string) bool {
	want, err := peeringAccepts(projectID, a, b)
	return err == nil && !slices.ContainsFunc(want, func(w FirewallRule) bool {
		for _, r := range rules {
			if sameLiveRule(w, r) && !narrowed(r) {
				return false
			}
			if (r.Comment == s.isolationOwner() || strings.HasPrefix(r.Comment, tunnelComment)) && shadows(r, w) {
				return true
			}
		}
		return true
	})
}

// PeerMismatch says what of a grant the live cluster does not agree with, "" when it agrees. A change that only waits
// for an SDN apply is no mismatch.
func (c *Client) PeerMismatch(ctx context.Context, g PeerGrant) (string, error) {
	for _, end := range g.Here {
		n, err := c.PeerNetwork(ctx, end.ProjectID, end.VNet)
		var no *PeerRefused
		if errors.As(err, &no) {
			return end.VNet + ": " + no.Reason, nil
		}
		if err != nil {
			return "", err
		}
		if n.Zone != g.Zone {
			return end.VNet + " is not in zone " + g.Zone, nil
		}
		if !slices.Equal(n.CIDRs, slices.Sorted(slices.Values(end.CIDRs))) {
			return end.VNet + " has other address ranges", nil
		}
	}
	if g.Gateway == "" {
		return "", nil
	}
	z, err := c.peerZone(ctx, g.Zone)
	if err != nil {
		return "", err
	}
	exits := ParseNodeList(z.ExitNodes)
	if z.Type == "simple" { // routed by the one node of the cluster
		nodes, err := c.Nodes(ctx)
		if err != nil {
			return "", err
		}
		if len(nodes) == 0 || slices.ContainsFunc(nodes, func(n Node) bool { return n.Node == "" }) {
			return "", errors.New("pve: no complete list of the cluster's nodes returned")
		}
		exits = nil
		for _, n := range nodes {
			exits = append(exits, n.Node)
		}
	}
	if !slices.Equal(exits, []string{g.Gateway}) {
		return fmt.Sprintf("the exit nodes of zone %s are not just %s", g.Zone, g.Gateway), nil
	}
	return "", nil
}

// errNoRuleList: Proxmox answered without a rule list. No rule is an empty list.
var errNoRuleList = errors.New("pve: no cluster firewall rule list returned")

// listedRules are the cluster firewall rules, for a caller to whom a missing rule is evidence.
func (s *Service) listedRules(ctx context.Context) ([]FirewallRule, error) {
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err == nil && rules == nil {
		err = errNoRuleList
	}
	return rules, err
}

// MarkEnded notes in the cluster firewall that a peering between these ranges ended, for the clean-up script of the
// nodes, which ends the connections that are still open. The rule is disabled: it has no effect on traffic.
func (s *Service) MarkEnded(ctx context.Context, id string, a, b []string) error {
	src, err := peerRanges(a)
	if err != nil {
		return fmt.Errorf("pve: mark the end of network peering %s: %w", id, err)
	}
	dst, err := peerRanges(b)
	if err != nil {
		return fmt.Errorf("pve: mark the end of network peering %s: %w", id, err)
	}
	rules, err := s.listedRules(ctx)
	if err != nil {
		return err
	}
	for _, r := range splitRules([]FirewallRule{{Type: "forward", Action: "DROP", Source: strings.Join(src, ","), Dest: strings.Join(dst, ","), Comment: peerEndedComment + id}}) {
		if slices.ContainsFunc(rules, func(have FirewallRule) bool { return sameLiveRule(have, r) }) {
			continue
		}
		form := ruleForm(r)
		form.Set("enable", "0") // ruleForm always switches a rule on
		if err := s.C.post(ctx, "/cluster/firewall/rules", form, nil); err != nil {
			return err
		}
	}
	return nil
}

// ClearEnded removes the rules of MarkEnded.
func (s *Service) ClearEnded(ctx context.Context, id string) error {
	rules, err := s.listedRules(ctx)
	if err != nil {
		return err
	}
	for _, r := range rules {
		if r.Comment != peerEndedComment+id {
			continue
		}
		if err := s.deleteClusterRule(ctx, r); err != nil {
			return err
		}
	}
	return nil
}

// Joined reports whether an enabled FORWARD ACCEPT of the cluster firewall, whoever wrote it, lets any address of a
// reach one of b or the other way round.
func (s *Service) Joined(ctx context.Context, a, b []string) (bool, error) {
	for _, list := range [][]string{a, b} {
		if _, err := peerRanges(list); err != nil {
			return false, fmt.Errorf("pve: look for rules between two networks: %w", err)
		}
	}
	as, err := toCIDRs(a)
	if err != nil {
		return false, err
	}
	bs, err := toCIDRs(b)
	if err != nil {
		return false, err
	}
	rules, err := s.listedRules(ctx)
	if err != nil {
		return false, err
	}
	joins := func(r FirewallRule) (bool, error) {
		if r.Enable == 0 || r.Type != "forward" || r.Action != "ACCEPT" {
			return false, nil
		}
		src, err := s.C.ruleNetworks(ctx, r.Source)
		if err != nil {
			return false, fmt.Errorf("pve: read the source of firewall rule %d: %w", r.Pos, err)
		}
		if !overlap(src, as) && !overlap(src, bs) {
			return false, nil
		}
		dst, err := s.C.ruleNetworks(ctx, r.Dest)
		if err != nil {
			return false, fmt.Errorf("pve: read the destination of firewall rule %d: %w", r.Pos, err)
		}
		return overlap(src, as) && overlap(dst, bs) || overlap(src, bs) && overlap(dst, as), nil
	}
	var unread error
	for _, r := range rules {
		checks := []FirewallRule{r}
		if r.Enable != 0 && r.Type == "group" {
			checks, err = s.C.ListFirewallRules(ctx, r.Action)
			if err != nil || checks == nil {
				unread = fmt.Errorf("pve: could not read the group of cluster firewall rule %d", r.Pos)
				continue
			}
		}
		for _, check := range checks {
			ok, err := joins(check)
			if ok {
				return true, nil
			}
			if err != nil {
				unread = err
			}
		}
	}
	return false, unread
}

// ruleNetworks are the IPv4 networks a rule's source or dest names, with those of an IP set of the cluster less the
// set's exceptions. Anything it cannot read, as an alias, is an error.
func (c *Client) ruleNetworks(ctx context.Context, list string) ([]netip.Prefix, error) {
	if list == "" {
		return []netip.Prefix{netip.PrefixFrom(netip.IPv4Unspecified(), 0)}, nil // any
	}
	var out []netip.Prefix
	for _, e := range strings.Split(list, ",") {
		names, except := []string{e}, []string(nil)
		if set, isSet := strings.CutPrefix(strings.TrimSpace(e), "+"); isSet {
			entries, err := c.ListClusterIPSetEntries(ctx, strings.TrimPrefix(set, "dc/"))
			if err != nil {
				return nil, err
			}
			if entries == nil {
				return nil, fmt.Errorf("pve: no entry list returned for IP set %s", set)
			}
			names = nil
			for _, entry := range entries {
				if entry.NoMatch == 0 {
					names = append(names, entry.CIDR)
				} else {
					except = append(except, entry.CIDR)
				}
			}
		}
		isIPv6 := func(n string) bool { return strings.Contains(n, ":") }
		nets, err := toCIDRs(slices.DeleteFunc(names, isIPv6))
		if err != nil {
			return nil, err
		}
		holes, err := toCIDRs(slices.DeleteFunc(except, isIPv6))
		if err != nil {
			return nil, err
		}
		out = append(out, subtractCIDRs(nets, holes)...)
	}
	return out, nil
}

// subtractCIDRs is what of nets lies in none of holes.
func subtractCIDRs(nets, holes []netip.Prefix) (out []netip.Prefix) {
	for _, n := range nets {
		i := slices.IndexFunc(holes, n.Overlaps)
		switch {
		case i < 0:
			out = append(out, n)
		case holes[i].Bits() > n.Bits(): // a part of n: look at its halves
			low := netip.PrefixFrom(n.Addr(), n.Bits()+1)
			high := netip.PrefixFrom(lastAddr(low).Next(), low.Bits())
			out = append(out, subtractCIDRs([]netip.Prefix{low, high}, holes)...)
		}
	}
	return out
}
