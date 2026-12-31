package pve

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// A binding adds the six peer rules for the leased address once, and the way back takes only those.
func TestMetalWorkerPeerRules(t *testing.T) {
	ctx := t.Context()
	fake, s := newSandboxFake(t)
	f := testWorkerFirewall()
	ip := netip.MustParseAddr("10.100.0.9")
	if err := s.AddMetalWorkerPeer(ctx, f.ProjectID, f.ClusterID, "l1", ip); err == nil {
		t.Fatal("a cluster without a worker firewall was bound")
	}
	group, err := s.EnsureWorkerGroup(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	before := slices.Clone(fake.groups[group])
	for range 2 {
		if err := s.AddMetalWorkerPeer(ctx, f.ProjectID, f.ClusterID, "l1", ip); err != nil {
			t.Fatal(err)
		}
	}
	var got []string
	for _, r := range fake.groups[group] {
		if r.Comment == metalWorkerRulePrefix+"l1" {
			got = append(got, strings.Join([]string{r.Type, r.Action, r.Proto, r.Source, r.DPort}, "|"))
		}
	}
	slices.Sort(got)
	from := "|10.100.0.9/32|"
	want := []string{"in|ACCEPT|icmp" + from, "in|ACCEPT|tcp" + from + "10250", "in|ACCEPT|tcp" + from + "4240", "in|ACCEPT|tcp" + from + "7946", "in|ACCEPT|udp" + from + "7946", "in|ACCEPT|udp" + from + "8472"}
	if !slices.Equal(got, want) || len(fake.groups[group]) != len(before)+6 {
		t.Fatalf("rules %q of %d", got, len(fake.groups[group]))
	}

	// Another lease's rules and the project's own are not this binding's; the project's API cannot take or forge one.
	if err := s.AddMetalWorkerPeer(ctx, f.ProjectID, f.ClusterID, "l2", netip.MustParseAddr("10.100.0.10")); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(fake.groups[group], func(r FirewallRule) bool { return r.Comment == metalWorkerRulePrefix+"l1" })
	listed, err := s.C.ListFirewallRules(ctx, group)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SGDeleteRule(ctx, f.ProjectID, group, SecurityGroupRuleID(group, listed[i])); err == nil || !strings.Contains(err.Error(), "Metal worker binding owns") {
		t.Fatalf("the project deleted a rule of the binding: %v", err)
	}
	if err := s.SGAddRule(ctx, f.ProjectID, group, FirewallRule{Type: "in", Action: "ACCEPT", Source: "0.0.0.0/0", Enable: 1, Comment: metalWorkerRulePrefix + "l1"}); err == nil {
		t.Fatal("the project added a rule marked as a binding's")
	}
	// Removing asks for the lease alone, and takes a rule someone edited in Proxmox, too.
	fake.groups[group][i].DPort = "1:65535"
	if err := s.AddMetalWorkerPeer(ctx, f.ProjectID, f.ClusterID, "l1", ip); err == nil {
		t.Fatal("bound with a rule that is wider than the binding")
	}
	for range 2 {
		if err := s.RemoveMetalWorkerPeer(ctx, f.ProjectID, f.ClusterID, "l1"); err != nil {
			t.Fatal(err)
		}
	}
	if len(fake.groups[group]) != len(before)+6 || slices.ContainsFunc(fake.groups[group], func(r FirewallRule) bool { return r.Comment == metalWorkerRulePrefix+"l1" }) {
		t.Fatalf("after the way back: %+v", fake.groups[group])
	}
	if err := s.RemoveMetalWorkerPeer(ctx, f.ProjectID, f.ClusterID, "l2"); err != nil || !slices.EqualFunc(fake.groups[group], before, sameLiveRule) {
		t.Fatalf("the cluster's own rules changed: %v %+v", err, fake.groups[group])
	}
	if err := s.RemoveMetalWorkerPeer(ctx, f.ProjectID, f.ClusterID, ""); err == nil {
		t.Fatal("removed rules without a lease")
	}
}

func TestMetalPortWorkerRules(t *testing.T) {
	ctx := t.Context()
	f, p := newPortFake(t)
	if err := p.EnsurePort(ctx); err != nil {
		t.Fatal(err)
	}
	policy := MetalWorkerPortPolicy{Workers: []string{"10.100.0.232", "10.100.0.233"}, Endpoint: netip.MustParseAddr("192.0.2.5")}
	if err := p.AddWorkerPeers(ctx, policy); err == nil {
		t.Fatal("bound a closed port")
	}
	if err := p.SetStage(ctx, PortCustomer); err != nil {
		t.Fatal(err)
	}
	vm := f.vms[210]
	for range 2 {
		if err := p.AddWorkerPeers(ctx, policy); err != nil {
			t.Fatal(err)
		}
	}
	var out []string
	for _, r := range vm.rules {
		if r.Type == "out" {
			out = append(out, r.Proto+"|"+r.Dest+"|"+r.DPort)
		}
	}
	slices.Sort(out)
	if len(vm.rules) != 9 || !slices.Equal(out, []string{"tcp|192.0.2.5/32|6443", "tcp|192.0.2.5/32|8132"}) || !slices.Equal(cidrsOf(vm.sets["ipfilter-net0"]), []string{p.IP}) {
		t.Fatalf("bound port: %+v, filter %v", vm.rules, vm.sets)
	}
	// Without a binding on record these rules are drift. With one they are what the port must carry, all of them once
	// the binding is no longer being made.
	if _, err := p.Observe(ctx); err == nil {
		t.Fatal("rules of no binding pass")
	}
	partial := false
	p.WorkerRules = func(context.Context) (*MetalWorkerPortPolicy, bool, error) { return &policy, partial, nil }
	if _, err := p.Observe(ctx); err != nil {
		t.Fatal(err)
	}
	// A port that closes and opens again keeps them.
	for _, stage := range []string{PortClosed, PortCustomer} {
		if err := p.SetStage(ctx, stage); err != nil {
			t.Fatal(stage, err)
		}
	}
	if len(vm.rules) != 9 {
		t.Fatalf("reopened port: %+v", vm.rules)
	}
	// So does one whose VM a restart of the node stopped. A rule that is missing by then is a change, not a restart.
	vm.status = "stopped"
	rules := slices.Clone(vm.rules)
	vm.rules = vm.rules[:8]
	if _, err := p.Observe(ctx); err == nil || errors.Is(err, ErrPortRestarted) {
		t.Fatalf("stopped, without a worker rule: %v", err)
	}
	vm.rules = rules
	if _, err := p.Observe(ctx); !errors.Is(err, ErrPortRestarted) {
		t.Fatalf("stopped: %v", err)
	}
	if err := errors.Join(p.SetStage(ctx, PortClosed), p.EnsurePort(ctx), p.SetStage(ctx, PortCustomer)); err != nil || len(vm.rules) != 9 {
		t.Fatalf("after a restart of the node: %v, %+v", err, vm.rules)
	}
	i := slices.IndexFunc(vm.rules, func(r FirewallRule) bool { return r.Type == "out" })
	vm.rules = slices.Delete(vm.rules, i, i+1)
	if _, err := p.Observe(ctx); err == nil {
		t.Fatal("a missing rule passes")
	}
	partial = true
	if _, err := p.Observe(ctx); err != nil {
		t.Fatalf("while the binding is made: %v", err)
	}
	p.WorkerRules = nil
	for range 2 {
		if err := p.RemoveWorkerPeers(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(vm.rules) != 1 || vm.rules[0].Type != "group" {
		t.Fatalf("after the way back: %+v", vm.rules)
	}
	if _, err := p.Observe(ctx); err != nil {
		t.Fatal(err)
	}
}

// The fence takes the rules of the lease and puts the block in, on an open port at once and on a closed one before it
// opens again. The block holds until it is no longer wanted.
func TestFenceWorker(t *testing.T) {
	ctx := t.Context()
	f, p := newPortFake(t)
	if err := p.EnsurePort(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.SetStage(ctx, PortCustomer); err != nil {
		t.Fatal(err)
	}
	policy := MetalWorkerPortPolicy{Workers: []string{"10.100.0.232"}, Endpoint: netip.MustParseAddr("192.0.2.5")}
	if err := p.AddWorkerPeers(ctx, policy); err != nil {
		t.Fatal(err)
	}
	blocked := []string{"192.0.2.5"}
	p.Blocked = func(context.Context) ([]string, error) { return blocked, nil }
	before := f.installs
	for range 2 {
		if err := p.FenceWorker(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if vm := f.vms[210]; len(vm.rules) != 1 || vm.rules[0].Type != "group" || !slices.Equal(f.blocked, blocked) || f.installs != before+1 {
		t.Fatalf("rules %+v, blocked %v after %d installs", vm.rules, f.blocked, f.installs-before)
	}
	if o, err := p.Observe(ctx); err != nil || !o.Forwarding {
		t.Fatalf("the machine lost its own network: %+v %v", o, err)
	}
	// A block that was lost comes back, and the block of an expired certificate goes: neither is drift.
	for _, now := range [][]string{nil, {"192.0.2.5"}} {
		f.blocked = now
		if _, err := p.Observe(ctx); err != nil || !slices.Equal(f.blocked, blocked) {
			t.Fatalf("%v: blocked %v, %v", now, f.blocked, err)
		}
	}
	blocked = nil
	if _, err := p.Observe(ctx); err != nil || len(f.blocked) != 0 {
		t.Fatalf("blocked %v, %v", f.blocked, err)
	}
	// A guest that started again forwards nothing, so the fence is done. The block comes with the rules of a new open.
	f.guestNew, before = true, f.installs
	if err := p.FenceWorker(ctx); err != nil || f.installs != before {
		t.Fatalf("%d installs: %v", f.installs-before, err)
	}
	f.guestNew = false
	// Closed: no path, and no guest that has to answer.
	if err := p.SetStage(ctx, PortClosed); err != nil {
		t.Fatal(err)
	}
	blocked = []string{"192.0.2.5"}
	if err := p.FenceWorker(ctx); err != nil || len(f.blocked) != 0 {
		t.Fatal(f.blocked, err)
	}
	for _, step := range []func() error{func() error { return p.EnsurePort(ctx) }, func() error { return p.SetStage(ctx, PortCustomer) }} {
		if err := step(); err != nil || !slices.Equal(f.blocked, blocked) {
			t.Fatalf("a port opens without the block: %v, %v", f.blocked, err)
		}
	}
	p.Blocked = func(context.Context) ([]string, error) { return nil, errPortIdentity }
	if err := p.FenceWorker(ctx); err == nil {
		t.Fatal("fenced without knowing what to block")
	}
	delete(f.vms, 210)
	if err := p.FenceWorker(ctx); err != nil {
		t.Fatal("a port VM that is gone has no path:", err)
	}
}
