package pve

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const (
	customerGatewayPrefix = "xfw"
	gatewayRuleComment    = "proxcloud:gateway"
	// TagGateway marks the VM that routes a customer gateway network.
	TagGateway = "pc-gateway"
)

// IsCustomerGatewayVNet identifies a network routed by a customer's server.
// The node rules match the bridge name, not the cached network row.
func IsCustomerGatewayVNet(vnet string) bool {
	return len(vnet) == 8 && strings.HasPrefix(vnet, customerGatewayPrefix)
}

type gatewayRowKey struct{}

// WithGatewayRow pins a gateway operation to the server's UUID, not just its reusable VM number.
func WithGatewayRow(ctx context.Context, row *cloud.CloudResource) context.Context {
	return context.WithValue(ctx, gatewayRowKey{}, row)
}

func gatewayRow(ctx context.Context, vm *ClusterResource, cfg VMConfig) *cloud.CloudResource {
	row, _ := ctx.Value(gatewayRowKey{}).(*cloud.CloudResource)
	if row == nil || row.ExternalID != itoa(vm.VMID) {
		return nil
	}
	server, _ := row.Data["server"].(map[string]any)
	if server["gateway"] == true || HasTag(vm.Tags, TagGateway) || HasTag(cfg.Str("tags"), TagGateway) {
		return row
	}
	return nil
}

// Keep the pre-recovery role even when only the config showed it. A restore or
// rollback can replace the tags before the next read.
func rememberGateway(vm *ClusterResource, cfg VMConfig) {
	if HasTag(cfg.Str("tags"), TagGateway) {
		vm.Tags = addTag(vm.Tags, TagGateway)
	}
}

// The recovery records of an older version can still name both cards.
func scopeGatewayGroups(vm *ClusterResource, groups []FirewallRule) {
	if HasTag(vm.Tags, TagGateway) {
		for i := range groups {
			groups[i].Iface = "net1"
		}
	}
}

func gatewayStartError(ctx context.Context, err error) error {
	noteUnanswered(ctx, err)
	return conflictf("The gateway's firewall rules could not be checked. Try again")
}

// ResumeSuspendedVM resumes a VM paused with its project. Unlike START, this
// must never boot a VM that a member stopped in the meantime.
func (s *Service) ResumeSuspendedVM(ctx context.Context, vm *ClusterResource) (UPID, error) {
	if HasTag(vm.Tags, TagGateway) {
		cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
		if err != nil {
			return "", gatewayStartError(ctx, err)
		}
		if err := s.beforeGatewayStart(ctx, vm, cfg, false); err != nil {
			return "", err
		}
	}
	return s.C.ResumeVM(ctx, vm.Node, vm.VMID)
}

// A restore can replace both the tags and the firewall file. Never rebuild the
// public filter here: only the public NIC action knows its assigned address.
func (s *Service) beforeGatewayStart(ctx context.Context, vm *ClusterResource, cfg VMConfig, recovery bool) error {
	if !HasTag(vm.Tags, TagGateway) && !HasTag(cfg.Str("tags"), TagGateway) {
		return nil
	}
	if err := sameVM(ctx, vm, cfg); err != nil {
		return err
	}
	if recovery && !HasTag(cfg.Str("tags"), TagGateway) {
		if cfg.Str("digest") == "" || !IsCustomerGatewayVNet(nicBridge(cfg.Str("net0"))) {
			return gatewayStartError(ctx, nil)
		}
		if err := s.putVMTags(ctx, vm, cfg, addTag(cfg.Str("tags"), TagGateway)); err != nil {
			return gatewayStartError(ctx, err)
		}
		after, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
		if err != nil || vmConfigUUID(after) != vmConfigUUID(cfg) {
			return gatewayStartError(ctx, err)
		}
		cfg = after
	}
	if err := s.secureGateway(ctx, vm.Node, vm.VMID, cfg); err != nil {
		return gatewayStartError(ctx, err)
	}
	if err := s.C.SetVMFirewallOptions(ctx, vm.Node, vm.VMID, vmFirewallOptions); err != nil {
		return gatewayStartError(ctx, err)
	}
	return nil
}

// secureGateway installs the private-card rules and confines group rules to the
// public card before opening the private address filter. It never changes net1's filter.
func (s *Service) secureGateway(ctx context.Context, node string, vmid int, cfg VMConfig) error {
	return s.fwLocked(ctx, func(ctx context.Context) error {
		if err := s.ensureGatewayRules(ctx, node, vmid, cfg); err != nil {
			return err
		}
		for {
			rules, err := s.C.ListVMFirewallRules(ctx, node, vmid)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(rules, func(r FirewallRule) bool { return r.Type == "group" && r.Iface != "net1" })
			if i < 0 {
				break
			}
			r := rules[i]
			if r.Digest == "" {
				return fmt.Errorf("pve: missing digest for gateway security group")
			}
			r.Iface = "net1"
			if err := s.C.updateVMGroupRule(ctx, node, vmid, r.Pos, r.Digest, r); err != nil {
				return err
			}
		}
		// Proxmox does not accept /0 in an IP set.
		return s.setIPFilter(ctx, node, vmid, "net0", []string{"0.0.0.0/1", "128.0.0.0/1"})
	})
}

func (s *Service) ensureGatewayRules(ctx context.Context, node string, vmid int, cfg VMConfig) error {
	bridge := nicBridge(cfg.Str("net0"))
	if !HasTag(cfg.Str("tags"), TagGateway) || !IsCustomerGatewayVNet(bridge) {
		return fmt.Errorf("pve: gateway server is not on a customer gateway network")
	}
	subs, err := s.C.ListSDNSubnets(ctx, bridge)
	if err != nil {
		return err
	}
	if len(subs) != 1 {
		return fmt.Errorf("pve: a gateway network must have one IPv4 subnet")
	}
	cidr, err := netip.ParsePrefix(subs[0].CIDR)
	if err != nil || !cidr.Addr().Is4() {
		return fmt.Errorf("pve: a gateway network must have one IPv4 subnet")
	}
	subnet := cidr.Masked().String()
	return s.setGatewayRules(ctx, node, vmid, []FirewallRule{
		{Type: "in", Action: "ACCEPT", Iface: "net0", Source: subnet, Enable: 1, Comment: gatewayRuleComment},
		{Type: "out", Action: "ACCEPT", Iface: "net0", Dest: subnet, Enable: 1, Comment: gatewayRuleComment},
		{Type: "out", Action: "DROP", Iface: "net0", Enable: 1, Comment: gatewayRuleComment},
	})
}

func sameGatewayRule(a, b FirewallRule) bool {
	a.Pos, a.Digest = 0, ""
	return a == b
}

// Install missing rules first. Proxmox prepends, so add the DROP before the
// ACCEPTs, then repair their order where needed. Scope takes precedence over
// unscoped rules, but net1-only rules can stay anywhere. Delete only rules
// marked as ours, using a fresh position and digest for each mutation.
func (s *Service) setGatewayRules(ctx context.Context, node string, vmid int, want []FirewallRule) error {
	rules, err := s.C.ListVMFirewallRules(ctx, node, vmid)
	if err != nil {
		return err
	}
	added := false
	for i := len(want) - 1; i >= 0; i-- {
		w := want[i]
		if !slices.ContainsFunc(rules, func(r FirewallRule) bool { return sameGatewayRule(r, w) }) {
			form := ruleForm(w)
			form.Set("iface", w.Iface)
			if err := s.C.post(ctx, vmFirewallPath(node, vmid)+"/rules", form, nil); err != nil {
				return err
			}
			added = true
		}
	}
	if added {
		if rules, err = s.C.ListVMFirewallRules(ctx, node, vmid); err != nil {
			return err
		}
	}
	// A successful pass moves at most one copy of each wanted rule and deletes
	// at most the original list's length. Stop if the backend makes no progress.
	for range len(want) + len(rules) + 1 {
		relevant := slices.DeleteFunc(rules, func(r FirewallRule) bool { return r.Iface == "net1" && r.Comment != gatewayRuleComment })
		moved := false
		for i, w := range want {
			if i >= len(relevant) {
				return fmt.Errorf("pve: gateway rule is missing after write")
			}
			if sameGatewayRule(relevant[i], w) {
				continue
			}
			j := slices.IndexFunc(relevant[i+1:], func(r FirewallRule) bool { return sameGatewayRule(r, w) })
			if j < 0 {
				return fmt.Errorf("pve: gateway rule is missing after write")
			}
			r := relevant[i+1+j]
			if r.Digest == "" {
				return fmt.Errorf("pve: missing digest for gateway rule")
			}
			if err := s.C.moveVMFirewallRule(ctx, node, vmid, r.Pos, relevant[i].Pos, r.Digest); err != nil {
				return err
			}
			moved = true
			break
		}
		if !moved {
			i := slices.IndexFunc(relevant[len(want):], func(r FirewallRule) bool { return r.Comment == gatewayRuleComment })
			if i < 0 {
				return nil
			}
			r := relevant[len(want)+i]
			if r.Digest == "" {
				return fmt.Errorf("pve: missing digest for gateway rule")
			}
			if err := s.C.DeleteVMFirewallRule(ctx, node, vmid, r.Pos, r.Digest); err != nil {
				return err
			}
		}
		if rules, err = s.C.ListVMFirewallRules(ctx, node, vmid); err != nil {
			return err
		}
	}
	return fmt.Errorf("pve: gateway rules did not settle")
}

func (c *Client) addServerGroupRule(ctx context.Context, node string, vmid int, group string, gateway bool) error {
	if gateway {
		return c.putBackVMGroupRule(ctx, node, vmid, FirewallRule{Action: group, Enable: 1, Iface: "net1"})
	}
	return c.AddVMGroupRule(ctx, node, vmid, group)
}
