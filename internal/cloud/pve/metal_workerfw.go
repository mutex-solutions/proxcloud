package pve

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
)

const metalWorkerRulePrefix = "pc-metal-worker:"

func metalPeerRules(leaseID, from string) []FirewallRule {
	rules := workerPeerRules(from)
	for i := range rules {
		rules[i].Comment = metalWorkerRulePrefix + leaseID
	}
	return rules
}

// AddMetalWorkerPeer lets the leased address reach the cluster's VM workers as they reach each other. Only rules
// marked with the lease are read or written; the workers' source filters are not part of this.
func (s *Service) AddMetalWorkerPeer(ctx context.Context, projectID, clusterID, leaseID string, ip netip.Addr) error {
	if leaseID == "" || !ip.Is4() {
		return conflictf("Invalid Metal worker address or lease")
	}
	return s.metalWorkerPeer(ctx, projectID, clusterID, leaseID, metalPeerRules(leaseID, netip.PrefixFrom(ip, 32).String()))
}

// RemoveMetalWorkerPeer deletes every rule of the cluster's group that is marked with the lease.
func (s *Service) RemoveMetalWorkerPeer(ctx context.Context, projectID, clusterID, leaseID string) error {
	return s.metalWorkerPeer(ctx, projectID, clusterID, leaseID, nil)
}

func (s *Service) metalWorkerPeer(ctx context.Context, projectID, clusterID, leaseID string, want []FirewallRule) error {
	return s.fwLocked(ctx, func(ctx context.Context) error {
		group, err := s.WorkerGroup(ctx, projectID, clusterID)
		if err != nil {
			return err
		}
		if group == "" {
			if want == nil {
				return nil
			}
			return conflictf("The cluster must have a worker firewall")
		}
		return reconcileMetalRules(ctx, leaseID, want,
			func() ([]FirewallRule, error) { return s.C.ListFirewallRules(ctx, group) },
			func(r FirewallRule) error { return s.C.AddFirewallRule(ctx, group, r) },
			func(r FirewallRule) error { return s.C.DeleteFirewallRule(ctx, group, r.Pos, r.Digest) })
	})
}

func sameMetalRule(a, b FirewallRule) bool {
	a.Pos, b.Pos, a.Digest, b.Digest = 0, 0, "", ""
	// PVE can represent a single host with or without its /32.
	a.Source, b.Source = strings.TrimSuffix(a.Source, "/32"), strings.TrimSuffix(b.Source, "/32")
	a.Dest, b.Dest = strings.TrimSuffix(a.Dest, "/32"), strings.TrimSuffix(b.Dest, "/32")
	return a == b
}

func metalRuleIndex(want []FirewallRule, rule FirewallRule) int {
	return slices.IndexFunc(want, func(r FirewallRule) bool { return sameMetalRule(r, rule) })
}

// reconcileMetalRules leaves exactly want among the rules marked with the lease; no want removes them all. One rule at
// a time, with the list's digest: a delete moves the rules below it. A rule marked with the lease that differs from
// want was changed by hand in Proxmox: adding stops there, removing takes it too.
func reconcileMetalRules(ctx context.Context, leaseID string, want []FirewallRule, list func() ([]FirewallRule, error), add, del func(FirewallRule) error) error {
	if leaseID == "" {
		return conflictf("Metal worker firewall rules need a lease")
	}
	tries := len(want) + 1
	if len(want) == 0 {
		tries = 64
	}
	for range tries {
		if err := ctx.Err(); err != nil {
			return err
		}
		rules, err := list()
		if err != nil {
			return err
		}
		rules = slices.DeleteFunc(rules, func(r FirewallRule) bool { return r.Comment != metalWorkerRulePrefix+leaseID })
		if len(want) == 0 {
			if len(rules) == 0 {
				return nil
			}
			if rules[0].Digest == "" {
				return conflictf("Metal worker firewall rule has no revision")
			}
			if err := del(rules[0]); err != nil {
				return err
			}
			continue
		}
		seen := make([]bool, len(want))
		for _, r := range rules {
			i := metalRuleIndex(want, r)
			if i < 0 || seen[i] {
				return conflictf("Metal worker firewall rules differ from the binding")
			}
			seen[i] = true
		}
		i := slices.Index(seen, false)
		if i < 0 {
			return nil
		}
		if err := add(want[i]); err != nil {
			return err
		}
	}
	return conflictf("Metal worker firewall rules did not converge")
}

// MetalWorkerPortPolicy opens the six reverse peer rules and two TCP API
// paths. The port's source filter still allows only the leased address.
type MetalWorkerPortPolicy struct {
	Workers  []string
	Endpoint netip.Addr
}

func (p MetalWorkerPortPolicy) rules(leaseID string) ([]FirewallRule, error) {
	peers, err := hostCIDRs(p.Workers)
	if err != nil || len(peers) == 0 || !p.Endpoint.Is4() {
		return nil, conflictf("Invalid Metal worker firewall target")
	}
	rules := metalPeerRules(leaseID, strings.Join(peers, ","))
	for _, port := range []string{"6443", "8132"} {
		rules = append(rules, FirewallRule{Type: "out", Action: "ACCEPT", Proto: "tcp", Dest: netip.PrefixFrom(p.Endpoint, 32).String(), DPort: port, Enable: 1, Comment: metalWorkerRulePrefix + leaseID})
	}
	return rules, nil
}

// AddWorkerPeers opens an identified delivered port to the workers in place. No other rule changes.
func (p MetalPort) AddWorkerPeers(ctx context.Context, policy MetalWorkerPortPolicy) error {
	want, err := policy.rules(p.LeaseID)
	if err != nil {
		return err
	}
	return p.workerPeers(ctx, want)
}

// RemoveWorkerPeers deletes every rule marked with the lease, also while the port is closed.
func (p MetalPort) RemoveWorkerPeers(ctx context.Context) error { return p.workerPeers(ctx, nil) }

// FenceWorker takes the machine off the workers and its cluster API: no rule of the lease is left, and the port VM drops
// every packet to the addresses in Blocked. The guest drops them before it forwards, so a connection that is already
// open ends too, which a Proxmox rule would let live on. A port that is closed has no path and gets the block before it
// opens again; neither has a VM that is gone, or one whose system started again and has no
// rules yet.
func (p MetalPort) FenceWorker(ctx context.Context) error {
	if err := p.RemoveWorkerPeers(ctx); err != nil {
		if id, gone, goneErr := p.gone(ctx); goneErr == nil && (gone || id == nil) {
			return nil
		}
		return err
	}
	v, err := p.owned(ctx)
	if err != nil || !v.running || v.isolated() {
		return err
	}
	if err := p.checkGuest(ctx, v); !errors.Is(err, ErrPortRestarted) {
		return err
	}
	return nil
}

func (p MetalPort) workerPeers(ctx context.Context, want []FirewallRule) error {
	if p.Maintenance != nil {
		return conflictf("Not a delivered Metal port")
	}
	return p.fwLocked(ctx, func(ctx context.Context) error {
		v, err := p.owned(ctx)
		if err != nil {
			return err
		}
		if want != nil && (!v.settled() || !v.running || !v.links(v.live, false)) {
			return portDrift("the lease port is not open")
		}
		if err := reconcileMetalRules(ctx, p.LeaseID, want,
			func() ([]FirewallRule, error) { return p.C.ListVMFirewallRules(ctx, p.Node, v.VMID) },
			func(r FirewallRule) error { return p.C.AddVMFirewallRule(ctx, p.Node, v.VMID, r) },
			func(r FirewallRule) error { return p.C.DeleteVMFirewallRule(ctx, p.Node, v.VMID, r.Pos, r.Digest) }); err != nil || want == nil {
			return err
		}
		opts, err := p.options(ctx, v)
		if err != nil {
			return err
		}
		return p.verifyPortRules(ctx, v, opts, want, false)
	})
}
