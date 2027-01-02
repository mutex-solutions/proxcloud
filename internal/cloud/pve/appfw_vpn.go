package pve

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// AppVPNFirewall describes the app's own NICs, not the addresses of VPN clients.
// Forwarded traffic must leave net0 with the VM's address, like any other packet.
type AppVPNFirewall struct {
	Bridge, PrivateIP, PublicIP string // no PrivateIP for a DHCP attachment
	Attaching                   bool   // the public address is reserved but net1 may not be plugged yet
	Repin                       bool   // an interrupted attach may have taken PrivateIP, a proven allocation, out of net0's filter
	CIDRs                       []string
}

func AppVPNRule(cidr string) FirewallRule {
	r := AppRule("out", "", "", cidr)
	r.Iface = "net0"
	return r
}

var errVPNFirewall = errors.New("pve app: VPN firewall does not match the server and its networks")

// PinAppNIC makes sure that the filter of net0 holds the address of a server and nothing else, an app's or (ReconcileServerPins) any. An attach that stopped
// while it rebuilt the filter leaves no set, or a set of the portal that is empty or holds subnets of the network: the pin is
// narrower than each. A set with anything else, one that the portal did not make, and the set of a server that is not as
// recorded stay as they are, with an error.
func (s *Service) PinAppNIC(ctx context.Context, node string, vmid int, bridge, ip string, still func() error) error {
	refused := conflictf("The address filter ipfilter-net0 of VM %d is not as the portal made it. It must hold only the server's own address.", vmid)
	sets, err := s.C.ListVMIPSets(ctx, node, vmid)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(sets, func(set IPSet) bool { return set.Name == "ipfilter-net0" }); i >= 0 {
		entries, err := s.C.ListVMIPSetEntries(ctx, node, vmid, "ipfilter-net0")
		if err != nil || sameEntries(entries, []IPSet{{CIDR: ip}}) {
			return err
		}
		subs, err := s.C.ListSDNSubnets(ctx, bridge)
		if err != nil {
			return err
		}
		// No list at all is not an empty one.
		if entries == nil || sets[i].Comment != ipFilterComment || slices.ContainsFunc(entries, func(e IPSet) bool {
			return e.NoMatch != 0 || !slices.ContainsFunc(subs, func(sub SDNSubnet) bool { return sub.CIDR == e.CIDR })
		}) {
			return refused
		}
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, node, vmid)
	if err != nil {
		return err
	}
	if ip == "" || bridge == "" || nicBridge(cfg.Str("net0")) != bridge || ipconfigAddr(cfg.Str("ipconfig0")) != ip {
		return refused
	}
	if err := still(); err != nil {
		return err
	}
	return s.SetIPFilter(ctx, node, vmid, "net0", []string{ip + "/32"})
}

// Check the existing server protections. Never replace a site's rules or widen
// the IP filter to accommodate routed (non-NAT) traffic.
func (s *Service) vpnFirewall(ctx context.Context, vm *ClusterResource, g AppGuest, f AppVPNFirewall) ([]FirewallRule, error) {
	if reason, _, err := s.C.FirewallNotEnforcing(ctx); err != nil || reason != "" {
		return nil, errVPNFirewall
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil {
		return nil, err
	}
	if vmConfigUUID(cfg) != g.UUID || f.Bridge == "" || nicBridge(cfg.Str("net0")) != f.Bridge {
		return nil, ErrOtherVM
	}
	opts, err := s.C.GetVMFirewallOptions(ctx, vm.Node, vm.VMID)
	if err != nil || !egressEnforced(cfg, opts) {
		return nil, errVPNFirewall
	}
	for k, v := range vmFirewallOptions {
		have, ok := opts[k]
		if !ok {
			have = vmFirewallDefaults[k]
		}
		if fmt.Sprint(have) != v {
			return nil, errVPNFirewall
		}
	}
	for _, nic := range nicKeys(cfg) {
		ip := f.PrivateIP
		if nic == "net1" && f.PublicIP != "" {
			ip = f.PublicIP
		} else if nic != "net0" {
			return nil, errVPNFirewall
		}
		entries, err := s.C.ListVMIPSetEntries(ctx, vm.Node, vm.VMID, "ipfilter-"+nic)
		if err != nil || ipconfigAddr(cfg.Str("ipconfig"+nic[3:])) != ip {
			return nil, errVPNFirewall
		}
		if ip != "" {
			if !sameEntries(entries, []IPSet{{CIDR: ip}}) {
				return nil, errVPNFirewall
			}
			continue
		}
		subs, err := s.C.ListSDNSubnets(ctx, f.Bridge)
		if err != nil || len(subs) == 0 || cfg.Str("ipconfig0") != "ip=dhcp" {
			return nil, errVPNFirewall
		}
		// An added subnet need not be a source: the existing DHCP lease
		// and DISCOVER are enough. Do not broaden the filter on an update.
		discover, source := false, false
		for _, e := range entries {
			switch {
			case e.NoMatch != 0:
				return nil, errVPNFirewall
			case strings.TrimSuffix(e.CIDR, "/32") == "0.0.0.0":
				discover = true
			case slices.ContainsFunc(subs, func(sub SDNSubnet) bool { return sub.CIDR == e.CIDR }):
				source = true
			default:
				return nil, errVPNFirewall
			}
		}
		if !discover || !source {
			return nil, errVPNFirewall
		}
	}
	if f.PublicIP != "" && !f.Attaching && cfg.Str("net1") == "" {
		return nil, errVPNFirewall
	}
	resolvers, err := s.EgressResolvers(ctx, vm.Node, cfg)
	if err != nil || len(resolvers) == 0 {
		return nil, errVPNFirewall
	}
	live, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
	if err != nil || !egressRulesMatch(live, egressRules(resolvers)) {
		return nil, errVPNFirewall
	}
	for _, r := range live {
		if r.Enable != 0 && r.Comment != appRuleComment && r.Comment != EgressRuleComment {
			return nil, errVPNFirewall
		}
	}
	return live, nil
}

// AppDeny ends with the tenant pool. Only the selected prefixes inside it
// can be exceptions, and never where they overlap a node or site network.
func (f AppVPNFirewall) outbound(deny []string, set string) (map[string]bool, error) {
	pool, err := netip.ParsePrefix(deny[len(deny)-1])
	if err != nil || !pool.Addr().Is4() || pool != pool.Masked() || len(f.CIDRs) > 64 {
		return nil, errVPNFirewall
	}
	blocked, err := IPv4Prefixes(deny[:len(deny)-1])
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, r := range appInternetRules(set) {
		allowed[vmRuleKey(r)] = true
	}
	for _, cidr := range f.CIDRs {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || p.Masked().String() != cidr || p.Bits() < pool.Bits() || !pool.Contains(p.Addr()) || slices.ContainsFunc(blocked, p.Overlaps) {
			return nil, errVPNFirewall
		}
		allowed[vmRuleKey(AppVPNRule(cidr))] = true
	}
	return allowed, nil
}

// Before apply, keep only private grants already in force and still wanted.
// Even a resumed open removes stale rules before adding any. The guest's
// apply/health must have replaced its forwarding filter before open can run.
func (s *Service) SetAppVPNRules(ctx context.Context, g AppGuest, deny []string, want []FirewallRule, f AppVPNFirewall, opening, refresh bool) error {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	vm, err := s.appVM(ctx, g)
	if err != nil {
		return err
	}
	if f.Repin {
		if err := s.PinAppNIC(ctx, vm.Node, vm.VMID, f.Bridge, f.PrivateIP, s.appStill(ctx, g, vm.Node)); err != nil {
			return err
		}
	}
	live, err := s.vpnFirewall(ctx, vm, g, f)
	if err != nil {
		return err
	}
	set, _, err := appInternet(deny)
	if err != nil {
		return err
	}
	allowed, err := f.outbound(deny, set)
	if err != nil {
		return err
	}
	var keep []FirewallRule
	for _, r := range live {
		if r.Comment == appRuleComment && (r.Type == "in" || allowed[vmRuleKey(r)]) {
			keep = append(keep, r)
		}
	}
	var next []FirewallRule
	for _, r := range want {
		if r.Type != "in" {
			if !allowed[vmRuleKey(r)] {
				return errVPNFirewall
			}
			if !opening && !slices.ContainsFunc(keep, func(k FirewallRule) bool { return vmRuleKey(k) == vmRuleKey(r) }) {
				continue
			}
		}
		next = append(next, r)
	}
	still := s.appStill(ctx, g, vm.Node)
	if err := s.trimVMRules(ctx, vm.Node, vm.VMID, still, vmRuleKey, keep, false, appRuleComment); err != nil {
		return err
	}
	return s.setAppRules(ctx, g, deny, next, refresh)
}

// VerifyAppVPN re-reads the rules and the complete Internet set. The health
// script checks live forwarding against the environment; check that it is
// checking this run's scope, without reading guest output into the portal.
func (s *Service) VerifyAppVPN(ctx context.Context, g AppGuest, deny []string, f AppVPNFirewall, role string) error {
	ctx, cancel := context.WithTimeout(ctx, appCallTimeout)
	defer cancel()
	vm, err := s.appVM(ctx, g)
	if err != nil {
		return err
	}
	live, err := s.vpnFirewall(ctx, vm, g, f)
	if err != nil {
		return err
	}
	set, entries, err := appInternet(deny)
	if err != nil {
		return err
	}
	have, err := s.C.ListVMIPSetEntries(ctx, vm.Node, vm.VMID, set)
	if err != nil || !sameEntries(have, entries) {
		return errVPNFirewall
	}
	missing, err := f.outbound(deny, set)
	if err != nil {
		return err
	}
	for _, r := range live {
		if r.Comment == appRuleComment && r.Type != "in" {
			k := vmRuleKey(r)
			if !missing[k] {
				return errVPNFirewall
			}
			delete(missing, k)
		}
	}
	if len(missing) != 0 || !appRoleRe.MatchString(role) {
		return errVPNFirewall
	}
	const verify = appDirs + `[ "$(grep '^FORM_NETWORKS=' "$E/env")" = "FORM_NETWORKS='$2'" ]
` + appHealthy
	_, err = (appShell{s, g}).must(ctx, "checking VPN forwarding", verify, role, strings.Join(f.CIDRs, " "))
	return err
}
