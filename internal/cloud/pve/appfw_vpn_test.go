package pve

import (
	"slices"
	"strings"
	"testing"
)

func TestAppVPNFirewall(t *testing.T) {
	ctx := t.Context()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "router", "pc-p1", "virtio,bridge=vtenant,firewall=1", "virtio,bridge=wan,firewall=1")
	vm.cfg["smbios1"] = "uuid=" + appUUID
	vm.cfg["ipconfig0"], vm.cfg["ipconfig1"] = "ip=10.100.0.9/24", "ip=203.0.113.240/24"
	vm.sets["ipfilter-net0"] = []IPSet{{CIDR: "10.100.0.9"}}
	vm.sets["ipfilter-net1"] = []IPSet{{CIDR: "203.0.113.240"}}
	for k, v := range vmFirewallOptions {
		vm.opts[k] = v
	}
	vm.opts["policy_out"] = "DROP"
	vm.rules = egressRules([]string{"1.1.1.1"})
	deny, err := s.AppDeny(ctx, []string{"10.100.8.0/24"}, "10.100.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	policy := AppVPNFirewall{Bridge: "vtenant", PrivateIP: "10.100.0.9", PublicIP: "203.0.113.240"}
	apply := func(cidr string, open bool) error {
		policy.CIDRs = []string{cidr}
		return s.SetAppVPNRules(ctx, theApp, deny, []FirewallRule{AppVPNRule(cidr)}, policy, open, false)
	}
	const a, b = "10.100.0.0/24", "10.100.2.0/24"
	nic := vm.cfg["net1"]
	delete(vm.cfg, "net1")
	if apply(a, true) == nil {
		t.Fatal("accepted a missing public NIC after attach")
	}
	policy.Attaching = true
	if err := apply(a, false); err != nil {
		t.Fatalf("reservation before plug blocked attach: %v", err)
	}
	vm.cfg["net1"] = nic
	policy.Attaching = false
	if err := apply(a, true); err != nil {
		t.Fatal(err)
	}
	if err := apply(b, false); err != nil {
		t.Fatal(err)
	}
	for _, r := range vm.rules {
		if r.Comment == EgressRuleComment {
			continue
		}
		set, ok := strings.CutPrefix(r.Dest, "+guest/")
		if !ok || !appSetLets(vm.sets[set], "9.9.9.9") {
			t.Fatalf("private grant present before health or Internet lost: %+v", r)
		}
		for _, ip := range []string{"10.100.0.4", "10.100.2.4", "10.100.3.4", "192.0.2.11", "203.0.113.7", "169.254.169.254"} {
			if appSetLets(vm.sets[set], ip) {
				t.Fatalf("Internet includes %s", ip)
			}
		}
	}
	// Even on a replay of open, the previous private grant must leave first.
	vm.rules = append(vm.rules, AppVPNRule(a))
	f.writes = nil
	if err := apply(b, true); err != nil || len(f.writes) != 2 || !strings.HasPrefix(f.writes[0], "DELETE ") || !strings.HasPrefix(f.writes[1], "POST ") {
		t.Fatalf("order: %v %v", f.writes, err)
	}
	if !slices.ContainsFunc(vm.rules, func(r FirewallRule) bool { return r.Dest == b && r.Iface == "net0" }) || !sameEntries(vm.sets["ipfilter-net0"], []IPSet{{CIDR: policy.PrivateIP}}) {
		t.Fatal("private scope or IP filter changed")
	}
	f.writes = nil
	for _, invalid := range []string{"10.100.8.0/24", "0.0.0.0/0", "192.0.2.0/24", "10.100.2.9/24"} {
		if apply(invalid, true) == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	f.dcOff = true
	if apply(a, true) == nil {
		t.Fatal("datacenter firewall off")
	}
	f.dcOff = false
	f.fail = func(_, path string) bool { return path == "/cluster/firewall/options" }
	if apply(a, true) == nil {
		t.Fatal("datacenter firewall unreadable")
	}
	f.fail = nil
	vm.opts["enable"] = "0"
	if apply(a, true) == nil {
		t.Fatal("VM firewall off")
	}
	vm.opts["enable"] = "1"
	vm.rules = append(vm.rules, FirewallRule{Type: "group", Action: "default", Enable: 1})
	if apply(a, true) == nil {
		t.Fatal("allowed foreign group")
	}
	vm.rules = vm.rules[:len(vm.rules)-1]
	vm.sets["ipfilter-net0"] = []IPSet{{CIDR: a}}
	if apply(a, true) == nil {
		t.Fatal("unverified source filter")
	}
	vm.cfg["smbios1"] = "uuid=00000000-0000-4000-a000-000000000002"
	if apply(a, true) == nil || len(f.writes) != 0 {
		t.Fatalf("changed unverified VM: %v", f.writes)
	}
}

// An attach that stopped while it rebuilt the filter of net0 leaves no set, an empty one or the subnets of the network.
func TestAppVPNRepin(t *testing.T) {
	ctx := t.Context()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "router", "pc-p1", "virtio,bridge=vtenant,firewall=1")
	vm.cfg["smbios1"], vm.cfg["ipconfig0"] = "uuid="+appUUID, "ip=10.100.0.9/24"
	for k, v := range vmFirewallOptions {
		vm.opts[k] = v
	}
	vm.opts["policy_out"] = "DROP"
	vm.rules = egressRules([]string{"1.1.1.1"})
	deny, err := s.AppDeny(ctx, nil, "10.100.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	subs, err := s.C.ListSDNSubnets(ctx, "vtenant")
	if err != nil || len(subs) == 0 {
		t.Fatalf("the fixture's network has no subnet: %v", err)
	}
	policy := AppVPNFirewall{Bridge: "vtenant", PrivateIP: "10.100.0.9", Repin: true}
	pin := []IPSet{{CIDR: policy.PrivateIP}}
	apply := func(p AppVPNFirewall) error { return s.SetAppVPNRules(ctx, theApp, deny, nil, p, false, false) }
	lost := map[string]func(){
		"missing": func() { delete(vm.sets, "ipfilter-net0") },
		"empty":   func() { vm.sets["ipfilter-net0"] = []IPSet{} },
		"subnet":  func() { vm.sets["ipfilter-net0"] = []IPSet{{CIDR: subs[0].CIDR}} },
	}
	for name, lose := range lost {
		vm.setNote["ipfilter-net0"] = ipFilterComment
		lose()
		plain := policy
		plain.Repin = false
		if apply(plain) == nil {
			t.Errorf("%s: accepted without a pin", name)
		}
		if err := apply(policy); err != nil || !sameEntries(vm.sets["ipfilter-net0"], pin) {
			t.Errorf("%s: %v, %v", name, err, vm.sets["ipfilter-net0"])
		}
	}
	for name, entries := range map[string][]IPSet{"empty": {}, "subnet": {{CIDR: subs[0].CIDR}}} {
		vm.sets["ipfilter-net0"], vm.setNote["ipfilter-net0"] = entries, "ours, do not touch"
		if apply(policy) == nil || !sameEntries(vm.sets["ipfilter-net0"], entries) || vm.setNote["ipfilter-net0"] != "ours, do not touch" {
			t.Errorf("%s: replaced a set that the portal did not make: %v", name, vm.sets["ipfilter-net0"])
		}
	}
	vm.setNote["ipfilter-net0"] = ipFilterComment
	for name, entries := range map[string][]IPSet{
		"no list":          nil,
		"another address":  {{CIDR: "10.100.0.10"}},
		"one more address": {{CIDR: policy.PrivateIP}, {CIDR: "10.100.0.10"}},
		"an exception":     {{CIDR: subs[0].CIDR, NoMatch: 1}},
	} {
		vm.sets["ipfilter-net0"] = entries
		if apply(policy) == nil || !sameEntries(vm.sets["ipfilter-net0"], entries) {
			t.Errorf("%s: accepted or changed: %v", name, vm.sets["ipfilter-net0"])
		}
	}
	for _, key := range []string{"ipconfig0", "net0", "smbios1"} {
		was := vm.cfg[key]
		vm.cfg[key] = map[string]string{"ipconfig0": "ip=10.100.0.10/24", "net0": "virtio,bridge=vother,firewall=1", "smbios1": "uuid=00000000-0000-4000-a000-000000000002"}[key]
		vm.sets["ipfilter-net0"] = []IPSet{}
		if apply(policy) == nil || len(vm.sets["ipfilter-net0"]) != 0 {
			t.Errorf("%s: pinned a server that is not as recorded", key)
		}
		vm.cfg[key] = was
	}
}

func TestAppVPNDHCP(t *testing.T) {
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "router", "pc-p1", "virtio,bridge=vdhcp,firewall=1")
	vm.cfg["smbios1"], vm.cfg["ipconfig0"] = "uuid="+appUUID, "ip=dhcp"
	ctx := t.Context()
	if err := s.SecureVM(ctx, "pve1", 101); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DenyEgress(ctx, "pve1", 101); err != nil {
		t.Fatal(err)
	}
	policy := AppVPNFirewall{Bridge: "vdhcp"}
	apply := func() error {
		return s.SetAppVPNRules(ctx, theApp, []string{"10.121.0.0/16"}, nil, policy, true, false)
	}
	if err := apply(); err != nil {
		t.Fatal(err)
	}
	if !egressRulesMatch(vm.rules, egressRules([]string{"10.121.2.1"})) || !sameEntries(vm.sets["ipfilter-net0"], []IPSet{{CIDR: "0.0.0.0"}, {CIDR: "10.121.2.0/24"}}) {
		t.Fatal("lost the platform's DHCP and resolver controls")
	}
	vm.rules = append(vm.rules, egressRules([]string{"192.0.2.11"})...)
	if apply() == nil {
		t.Fatal("accepted DNS exception for a non-resolver")
	}
}
