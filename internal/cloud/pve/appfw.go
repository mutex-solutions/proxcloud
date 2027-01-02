package pve

// appfw.go — the firewall of an app's server. Its outbound policy is deny (egress.go), so nothing leaves but what a rule
// names: the platform's DNS rules, and here the internet without the networks of the site and without TCP 25 (direct
// SMTP), then what the app itself needs. "The internet" is an IP set of the VM's own: the two halves of IPv4 with every
// network that is not to be reached as an exception. All rules are ACCEPTs, so neither their order nor a pass that was
// cut opens anything.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
)

const (
	// AppInternet as the peer of an AppRule is the internet without the networks that SetAppRules is told to deny.
	AppInternet = "internet"
	// appRuleComment marks a rule of an app's server as the platform's, and its IP sets.
	appRuleComment = "proxcloud:app"
	appSetPrefix   = "app-net-"
)

var appSetRe = regexp.MustCompile("^" + appSetPrefix + "[0-9a-f]{8}$")

// appOwnSet says whether appInternet named the set and the platform made it: an operator's set can begin with the same
// letters.
func appOwnSet(x IPSet) bool { return appSetRe.MatchString(x.Name) && x.Comment == appRuleComment }

// AppRule is one ACCEPT for an app's server. dir is "in" or "out"; port is a port, a range "a:b" or a list, "" for
// all; peer is an address, a CIDR, AppInternet, or "" for any.
func AppRule(dir, protocol, port, peer string) FirewallRule {
	r := FirewallRule{Type: dir, Action: "ACCEPT", Proto: protocol, DPort: port, Enable: 1, Comment: appRuleComment}
	if dir == "out" {
		r.Dest = peer
	} else {
		r.Source = peer
	}
	return r
}

// AppDeny lists the networks an app's server never reaches, on top of the private ranges: the nodes' management networks
// and every address of a node, the provider's blocked networks and, last, its address pool. A node that does not report is an
// error: a list without its networks would open them.
func (s *Service) AppDeny(ctx context.Context, blocked []string, pool string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	mgmt, complete, err := s.C.ManagementCIDRs(ctx)
	if err != nil {
		return nil, err
	}
	hosts, hostsComplete, err := s.C.NodeAddresses(ctx)
	if err != nil {
		return nil, err
	}
	if !complete || !hostsComplete || len(hosts) == 0 {
		return nil, errors.New("pve app: a Proxmox node did not report its networks, so the networks an app's server may not reach are not known")
	}
	return slices.Concat(mgmt, hosts, blocked, []string{pool}), nil
}

// ErrAppNetworks identifies a bad deny list without logging the provider's input.
var ErrAppNetworks = errors.New("pve app: invalid blocked networks")

// appInternet is the IP set of the internet without deny: its name, which carries a hash of its content, and its
// entries, the exceptions first.
func appInternet(deny []string) (name string, entries []IPSet, err error) {
	if len(deny) == 0 {
		return "", nil, errors.New("pve app: the networks an app's server may not reach are not given")
	}
	nets, err := toCIDRs(IsolationBlocked(sandboxPrivate, deny))
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrAppNetworks, err)
	}
	for _, n := range nets {
		entries = append(entries, IPSet{CIDR: pveCIDR(n), NoMatch: 1})
	}
	entries = append(entries, IPSet{CIDR: "0.0.0.0/1"}, IPSet{CIDR: "128.0.0.0/1"})
	content, _ := json.Marshal(entries)
	sum := sha256.Sum256(content)
	return appSetPrefix + hex.EncodeToString(sum[:4]), entries, nil
}

func appInternetRules(set string) []FirewallRule {
	peer := "+guest/" + set
	return []FirewallRule{AppRule("out", "tcp", sandboxInternetTCP, peer), AppRule("out", "udp", "", peer), AppRule("out", "icmp", "", peer)}
}

// SetAppRules makes the platform's rules of an app's server exactly these: out to the internet without deny (AppDeny)
// by TCP but port 25, UDP and ICMP, and want, rules of AppRule. Rules of anyone else stay. The server may be off. Rules
// are added before others go, and a set is read back whole before a rule names it. Each write is sent only after one more
// look that the VM is still the record's.
func (s *Service) SetAppRules(ctx context.Context, g AppGuest, deny []string, want []FirewallRule) error {
	return s.setAppRules(ctx, g, deny, want, false)
}

// RefreshAppRules updates egress and peers but keeps existing public and project
// ingress until the new version has passed health. It does not open new ports.
func (s *Service) RefreshAppRules(ctx context.Context, g AppGuest, deny []string, want []FirewallRule) error {
	return s.setAppRules(ctx, g, deny, want, true)
}

func (s *Service) setAppRules(ctx context.Context, g AppGuest, deny []string, want []FirewallRule, keepIngress bool) error {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	set, entries, err := appInternet(deny)
	if err != nil {
		return err
	}
	vm, err := s.appVM(ctx, g)
	if err != nil {
		return err
	}
	still := s.appStill(ctx, g, vm.Node)
	rules := append(appInternetRules(set), want...)
	if keepIngress {
		live, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
		if err != nil {
			return err
		}
		for _, r := range live {
			// A peer is a single IP; project ingress is a network prefix.
			prefix, err := netip.ParsePrefix(r.Source)
			if r.Comment == appRuleComment && r.Type == "in" && r.Action == "ACCEPT" && r.Enable == 1 && (r.Source == "" || err == nil && prefix.Bits() < 32) {
				rules = append(rules, r)
			}
		}
	}
	for i := range rules {
		r := &rules[i]
		r.Comment = appRuleComment
		for _, peer := range []*string{&r.Source, &r.Dest} {
			if *peer == AppInternet {
				*peer = "+guest/" + set
			}
		}
	}
	if err := s.ensureAppSet(ctx, vm.Node, vm.VMID, still, set, entries, rules); err != nil {
		return err
	}
	if err := s.setVMRules(ctx, vm.Node, vm.VMID, still, vmRuleKey, rules, appRuleComment); err != nil {
		return err
	}
	// The sets of before, last: a rule that names a set that is not there stops the firewall updates of its node.
	sets, err := s.C.ListVMIPSets(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	now, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	for _, old := range sets {
		if appOwnSet(old) && old.Name != set && !slices.ContainsFunc(now, namesSet(old.Name)) {
			if err := still(); err != nil {
				return err
			}
			if err := s.C.DeleteVMIPSet(ctx, vm.Node, vm.VMID, old.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) appStill(ctx context.Context, g AppGuest, node string) func() error {
	return func() error {
		now, err := s.appVM(ctx, g)
		if err == nil && now.Node != node { // it moved: the next pass finds it there
			return ErrAppGuestAway
		}
		return err
	}
}

func namesSet(set string) func(FirewallRule) bool {
	return func(r FirewallRule) bool { return strings.Contains(r.Source+" "+r.Dest, set) }
}

// ensureAppSet makes the set hold exactly entries. One that holds something else (a pass was cut while it was filled, or
// it was changed in Proxmox) is made anew, after the platform's rules that name it are gone. A set of that name that the
// platform did not make stays as it is, with an error.
func (s *Service) ensureAppSet(ctx context.Context, node string, vmid int, still func() error, set string, entries []IPSet, rules []FirewallRule) error {
	whole := func() (bool, error) {
		have, err := s.C.ListVMIPSetEntries(ctx, node, vmid, set)
		return sameEntries(have, entries), err
	}
	sets, err := s.C.ListVMIPSets(ctx, node, vmid)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(sets, func(x IPSet) bool { return x.Name == set }); i >= 0 {
		if !appOwnSet(sets[i]) {
			return fmt.Errorf("pve app: VM %d has an IP set %s that is not the portal's (its comment is not %q): rename or remove it", vmid, set, appRuleComment)
		}
		if ok, err := whole(); err != nil || ok {
			return err
		}
		named := namesSet(set)
		now, err := s.C.ListVMFirewallRules(ctx, node, vmid)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(now, func(r FirewallRule) bool { return named(r) && r.Comment != appRuleComment }) {
			return fmt.Errorf("pve app: the IP set %s of VM %d was changed, and a rule that is not the portal's names it: remove that rule", set, vmid)
		}
		if slices.ContainsFunc(now, named) {
			if err := s.setVMRules(ctx, node, vmid, still, vmRuleKey, slices.DeleteFunc(slices.Clone(rules), named), appRuleComment); err != nil {
				return err
			}
		}
		if err := still(); err != nil {
			return err
		}
		if err := s.C.DeleteVMIPSet(ctx, node, vmid, set); err != nil {
			return err
		}
	}
	if err := still(); err != nil {
		return err
	}
	if err := s.C.CreateVMIPSet(ctx, node, vmid, set, appRuleComment); err != nil {
		return err
	}
	for _, e := range entries {
		if err := still(); err != nil {
			return err
		}
		if err := s.C.AddVMIPSetEntry(ctx, node, vmid, set, e.CIDR, e.NoMatch == 1); err != nil {
			return err
		}
	}
	ok, err := whole()
	if err == nil && !ok {
		err = fmt.Errorf("pve app: the IP set %s of VM %d does not read back as it was written", set, vmid)
	}
	return err
}
