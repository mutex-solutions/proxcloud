package pve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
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

// PeerSnapshot is c for the PeerMismatch of many grants: it reads each SDN list and the nodes once. What it finds must be
// read again from c before something is changed. Not for concurrent use.
func (c *Client) PeerSnapshot() *Client {
	s := *c
	s.lists = map[string]any{}
	return &s
}

// peerList is GET path, answered from the lists of a PeerSnapshot. A failed or missing list is not kept.
func peerList[T any](ctx context.Context, c *Client, path string, q url.Values) ([]T, error) {
	if kept, ok := c.lists[path].([]T); ok {
		return kept, nil
	}
	var out []T
	if err := c.get(ctx, path, q, &out); err != nil {
		return nil, err
	}
	if c.lists != nil && out != nil {
		c.lists[path] = out
	}
	return out, nil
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
	z, err := c.peerZone(ctx, g.Zone)
	if err != nil {
		return "", err
	}
	exits := ParseNodeList(z.ExitNodes)
	if z.Type == "simple" { // routed by the one node of the cluster, also at one location (PeeringSite)
		if z.DedicatedVRF != 0 {
			return fmt.Sprintf("zone %s has a dedicated VRF", g.Zone), nil
		}
		nodes, err := peerList[Node](ctx, c, "/nodes", nil) // a member that is not open for servers yet still counts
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
		if len(exits) != 1 {
			return fmt.Sprintf("the cluster of the simple zone %s has more than one node", g.Zone), nil
		}
	}
	if g.Gateway != "" && !slices.Equal(exits, []string{g.Gateway}) {
		return fmt.Sprintf("the exit nodes of zone %s are not just %s", g.Zone, g.Gateway), nil
	}
	return "", nil
}

// ErrFirewallRead means Proxmox did not return data needed to check the cluster firewall.
var ErrFirewallRead = errors.New("could not read the cluster firewall")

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
	rule, err := s.joiningRule(ctx, a, b)
	return rule != nil, err
}

// CheckPeerSeparation requires the same proof before activation and after withdrawal.
// Its errors go to the operator, never including rule contents or upstream errors.
func (s *Service) CheckPeerSeparation(ctx context.Context, a, b []string) error {
	rule, err := s.joiningRule(ctx, a, b)
	if rule != nil {
		return fmt.Errorf("datacenter firewall rule at position %d still connects the networks", rule.Pos)
	}
	return err
}

func (s *Service) joiningRule(ctx context.Context, a, b []string) (*FirewallRule, error) {
	_, rangeErr := peerRanges(a, b)
	as, aerr := toCIDRs(a)
	bs, berr := toCIDRs(b)
	if rangeErr != nil || aerr != nil || berr != nil {
		return nil, errors.New("invalid peering address ranges")
	}
	rules, err := s.listedRules(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: rule list", ErrFirewallRead)
	}
	aliases := sync.OnceValues(func() (map[string]string, error) {
		var rows []struct{ Name, CIDR string }
		if err := s.C.get(ctx, "/cluster/firewall/aliases", nil, &rows); err != nil || rows == nil {
			return nil, fmt.Errorf("%w: alias list", ErrFirewallRead)
		}
		out := make(map[string]string, len(rows))
		for _, row := range rows {
			name := strings.ToLower(row.Name)
			if _, duplicate := out[name]; duplicate {
				return nil, errors.New("duplicate firewall alias")
			}
			out[name] = strings.TrimSpace(row.CIDR)
		}
		return out, nil
	})
	var unread, unresolved error
	for _, r := range rules {
		checks := []FirewallRule{r}
		if r.Enable != 0 && r.Type == "group" {
			checks, err = s.C.ListFirewallRules(ctx, r.Action)
			switch {
			case missingFirewallObject(err, "no such security group"):
				unresolved = fmt.Errorf("missing group of datacenter firewall rule at position %d", r.Pos)
				continue
			case err != nil || checks == nil:
				unread = fmt.Errorf("%w: group of datacenter firewall rule at position %d", ErrFirewallRead, r.Pos)
				continue
			}
		}
		for _, check := range checks {
			if check.Enable == 0 || check.Type != "forward" || check.Action != "ACCEPT" {
				continue
			}
			// Either endpoint can rule out the pair, even if the other one cannot be read.
			src, srcErr := s.C.ruleNetworks(ctx, check.Source, aliases)
			srcA, srcB := overlap(src, as), overlap(src, bs)
			if srcErr == nil && !srcA && !srcB {
				continue
			}
			dst, dstErr := s.C.ruleNetworks(ctx, check.Dest, aliases)
			dstA, dstB := overlap(dst, as), overlap(dst, bs)
			if dstErr == nil && !dstA && !dstB {
				continue
			}
			if srcErr != nil || dstErr != nil {
				switch {
				case errors.Is(srcErr, ErrFirewallRead):
					unread = fmt.Errorf("datacenter firewall rule at position %d: %w", r.Pos, srcErr)
				case errors.Is(dstErr, ErrFirewallRead):
					unread = fmt.Errorf("datacenter firewall rule at position %d: %w", r.Pos, dstErr)
				default:
					unresolved = fmt.Errorf("could not resolve the addresses of datacenter firewall rule at position %d", r.Pos)
				}
				continue
			}
			if srcA && dstB || srcB && dstA {
				return &r, nil // for a group, report its reference in the datacenter list
			}
		}
	}
	if unresolved != nil {
		return nil, unresolved
	}
	return nil, unread
}

// Proxmox can report missing firewall objects as HTTP 500 instead of 404.
func missingFirewallObject(err error, reason string) bool {
	var api *APIError
	return errors.As(err, &api) && (IsNotFound(api) ||
		api.Status == http.StatusInternalServerError && strings.Contains(strings.ToLower(api.Error()), reason))
}

// ruleNetworks resolves datacenter aliases in both rules and IP sets, including set exceptions.
func (c *Client) ruleNetworks(ctx context.Context, list string, aliases func() (map[string]string, error)) ([]netip.Prefix, error) {
	if list == "" {
		return []netip.Prefix{netip.PrefixFrom(netip.IPv4Unspecified(), 0)}, nil // any
	}
	resolve := func(names []string) ([]netip.Prefix, error) {
		for i, raw := range names {
			name := strings.TrimSpace(raw)
			if name == "" {
				return nil, errors.New("missing firewall address")
			}
			if !strings.Contains(name, ":") && (name[0] < '0' || name[0] > '9') {
				rows, err := aliases()
				if err != nil {
					return nil, err
				}
				name = rows[strings.TrimPrefix(strings.ToLower(name), "dc/")]
				if _, err := netip.ParseAddr(name); err != nil {
					if _, err := netip.ParsePrefix(name); err != nil {
						return nil, errors.New("missing or invalid firewall alias")
					}
				}
			}
			names[i] = name
		}
		return toCIDRs(slices.DeleteFunc(names, func(n string) bool { return strings.Contains(n, ":") })) // IPv4 only
	}
	var out []netip.Prefix
	for _, e := range strings.Split(list, ",") {
		names, except := []string{e}, []string(nil)
		if set, isSet := strings.CutPrefix(strings.TrimSpace(e), "+"); isSet {
			entries, err := c.ListClusterIPSetEntries(ctx, strings.TrimPrefix(set, "dc/"))
			if missingFirewallObject(err, "no such ipset") {
				return nil, errors.New("missing firewall IP set")
			}
			if err != nil || entries == nil {
				return nil, fmt.Errorf("%w: IP set entries", ErrFirewallRead)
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
		nets, err := resolve(names)
		if err != nil {
			return nil, err
		}
		holes, err := resolve(except)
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
