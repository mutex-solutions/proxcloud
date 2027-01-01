package pve

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"
)

// appSetLets says whether the set lets an address through, as the firewall reads it.
func appSetLets(entries []IPSet, ip string) bool {
	in, out := false, false
	for _, e := range entries {
		p, err := netip.ParsePrefix(e.CIDR)
		if err != nil {
			p = netip.PrefixFrom(netip.MustParseAddr(e.CIDR), 32)
		}
		if p.Contains(netip.MustParseAddr(ip)) {
			in, out = in || e.NoMatch == 0, out || e.NoMatch == 1
		}
	}
	return in && !out
}

func appRules(vm *fakeVM) (ours, others []FirewallRule) {
	for _, r := range vm.rules {
		if r.Comment == appRuleComment {
			ours = append(ours, r)
		} else {
			others = append(others, r)
		}
	}
	return ours, others
}

func TestSetAppRules(t *testing.T) {
	ctx := context.Background()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "app", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant")
	vm.cfg["smbios1"] = "uuid=" + appUUID
	foreign := []FirewallRule{
		{Type: "out", Action: "ACCEPT", Proto: "udp", Dest: "1.1.1.1", DPort: "53", Enable: 1, Comment: EgressRuleComment},
		{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Enable: 1, Comment: "somebody's own"},
	}
	vm.rules = slices.Clone(foreign)
	vm.sets["ipfilter-net0"] = []IPSet{{CIDR: "10.100.0.7"}}

	deny, err := s.AppDeny(ctx, []string{"203.0.113.64/26"}, "100.100.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	// Whatever a rule names while the calls run is whole: nothing is ever let out that the end does not let out.
	f.before = func(method, path string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, r := range vm.rules {
			if set, ok := strings.CutPrefix(r.Dest, "+guest/"); ok && (!appSetLets(vm.sets[set], "8.8.8.8") || appSetLets(vm.sets[set], "192.0.2.11") || appSetLets(vm.sets[set], "10.1.2.3")) {
				t.Errorf("at %s %s a rule names the set %s as it is being made: %v", method, path, set, vm.sets[set])
			}
		}
	}
	want := []FirewallRule{AppRule("in", "tcp", "443", ""), AppRule("out", "tcp", "5432", "10.100.0.8")}
	if err := s.SetAppRules(ctx, theApp, deny, want); err != nil {
		t.Fatal(err)
	}
	ours, others := appRules(vm)
	set := ""
	var got []string
	for _, r := range ours {
		if name, ok := strings.CutPrefix(r.Dest, "+guest/"); ok {
			set, r.Dest = name, AppInternet
		}
		if r.Action != "ACCEPT" || r.Enable != 1 || r.Type == "group" {
			t.Errorf("rule %+v", r)
		}
		got = append(got, strings.Join([]string{r.Type, r.Proto, r.Source, r.Dest, r.DPort}, " "))
	}
	slices.Sort(got)
	if wantRules := []string{"in tcp   443", "out icmp  internet ", "out tcp  10.100.0.8 5432", "out tcp  internet 1:24,26:65535", "out udp  internet "}; !slices.Equal(got, wantRules) {
		t.Errorf("rules %q", got)
	}
	if !slices.Equal(others, foreign) {
		t.Errorf("the rules of others: %+v", others)
	}
	entries := vm.sets[set]
	if len(entries) < 3 || entries[len(entries)-2].CIDR != "0.0.0.0/1" || entries[len(entries)-1].CIDR != "128.0.0.0/1" || entries[len(entries)-3].NoMatch != 1 {
		t.Errorf("the exceptions do not come first: %v", entries)
	}
	for ip, lets := range map[string]bool{"9.9.9.9": true, "203.0.113.9": true, "198.51.100.12": true,
		"10.1.2.3": false, "172.20.0.1": false, "192.168.1.1": false, "169.254.169.254": false, "127.0.0.1": false, // private
		"192.0.2.77": false, "198.51.100.11": false, "203.0.113.7": false, // the nodes' management network and addresses
		"203.0.113.70": false, "100.100.3.4": false} { // blocked, and the pool
		if appSetLets(entries, ip) != lets {
			t.Errorf("%s: want %v", ip, lets)
		}
	}

	again := func(deny []string, want []FirewallRule) []string {
		t.Helper()
		f.writes = nil
		if err := s.SetAppRules(ctx, theApp, deny, want); err != nil {
			t.Fatal(err)
		}
		return f.writes
	}
	if w := again(append(slices.Clone(deny), "2001:db8::1/128", "2001:db8::2"), want); len(w) != 0 {
		t.Errorf("IPv6 blocks changed the IPv4 rules: %v", w)
	}
	vm.status = "stopped" // the rules come before the start
	if w := again(deny, want); len(w) != 0 {
		t.Errorf("of a stopped server: %v", w)
	}

	// Another list is another set: the old rules go after the new ones are there, the old set last.
	w := again(append(slices.Clone(deny), "9.9.9.0/24"), want[:1])
	if !strings.HasSuffix(w[len(w)-1], "/ipset/"+set) || len(vm.sets) != 2 {
		t.Errorf("writes %v, sets %v", w, vm.sets)
	}
	if ours, others = appRules(vm); len(ours) != 4 || !slices.Equal(others, foreign) {
		t.Errorf("after the change: %+v %+v", ours, others)
	}

	// Back, with a pass that was cut at each of its writes: the next one finishes it.
	for n := 1; ; n++ {
		vm.rules, vm.sets = slices.Clone(foreign), map[string][]IPSet{}
		left := n
		f.fail = func(method, _ string) bool {
			if method != "GET" {
				left--
			}
			return method != "GET" && left <= 0
		}
		err := s.SetAppRules(ctx, theApp, deny, want)
		f.fail = nil
		if left > 0 {
			if err != nil || n < 20 {
				t.Fatalf("whole after %d: %v", n, err)
			}
			break
		}
		if err == nil {
			t.Fatalf("a pass cut at write %d says it is done", n)
		}
		again(deny, want)
		if ours, _ := appRules(vm); len(ours) != 5 || !sameEntries(vm.sets[set], entries) || len(vm.sets) != 1 {
			t.Fatalf("after a pass cut at write %d: %+v %v", n, ours, vm.sets)
		}
	}
}

func TestRefreshAppRulesKeepsExistingIngress(t *testing.T) {
	ctx := t.Context()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "app", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant")
	vm.cfg["smbios1"] = "uuid=" + appUUID
	public := AppRule("in", "tcp", "443", "")
	project := AppRule("in", "tcp", "80", "100.100.0.0/16")
	oldPeer := AppRule("in", "tcp", "5432", "10.100.0.8")
	newPeer := AppRule("in", "tcp", "5432", "10.100.0.9")
	vm.rules = []FirewallRule{public, project, oldPeer}
	if err := s.RefreshAppRules(ctx, theApp, []string{"192.0.2.0/24"}, []FirewallRule{newPeer}); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []FirewallRule{public, project, newPeer} {
		if !slices.ContainsFunc(vm.rules, func(r FirewallRule) bool { return vmRuleKey(r) == vmRuleKey(rule) }) {
			t.Errorf("rule was dropped: %+v", rule)
		}
	}
	if slices.ContainsFunc(vm.rules, func(r FirewallRule) bool { return vmRuleKey(r) == vmRuleKey(oldPeer) }) {
		t.Fatal("previous peer rule was not removed")
	}
}

// A set that was changed by hand under the platform's own rules is made anew, those rules away first. Under somebody
// else's rule it stays, with an error.
func TestSetAppRulesMendsItsSet(t *testing.T) {
	ctx := context.Background()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "app", "pc-p1")
	vm.cfg["smbios1"] = "uuid=" + appUUID
	deny := []string{"192.0.2.0/24"}
	if err := s.SetAppRules(ctx, theApp, deny, nil); err != nil {
		t.Fatal(err)
	}
	set, entries, _ := appInternet(deny)
	vm.sets[set] = vm.sets[set][1:]
	if err := s.SetAppRules(ctx, theApp, deny, nil); err != nil || !sameEntries(vm.sets[set], entries) || len(vm.rules) != 3 {
		t.Fatalf("mended: %v %v %v", err, vm.sets, vm.rules)
	}
	vm.sets[set] = vm.sets[set][1:]
	vm.rules = append(vm.rules, FirewallRule{Type: "out", Action: "ACCEPT", Dest: "+guest/" + set, Enable: 1})
	f.writes = nil
	if err := s.SetAppRules(ctx, theApp, deny, nil); err == nil || len(f.writes) != 0 {
		t.Errorf("under another's rule: %v, %v", err, f.writes)
	}
}

// An IP set that somebody else made stays, whatever its name: one that only begins like the platform's, one with the
// platform's form of a name, and one under the very name the platform needs, which is an error.
func TestSetAppRulesLeavesTheSetsOfOthers(t *testing.T) {
	ctx := context.Background()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "app", "pc-p1")
	vm.cfg["smbios1"] = "uuid=" + appUUID
	deny := []string{"192.0.2.0/24"}
	set, entries, _ := appInternet(deny)
	vm.sets["app-net-office"], vm.setNote["app-net-office"] = []IPSet{{CIDR: "198.51.100.1"}}, appRuleComment
	vm.sets["app-net-0123abcd"] = []IPSet{{CIDR: "198.51.100.2"}}
	vm.sets["app-net-deadbeef"], vm.setNote["app-net-deadbeef"] = []IPSet{{CIDR: "198.51.100.3"}}, appRuleComment
	if err := s.SetAppRules(ctx, theApp, deny, nil); err != nil {
		t.Fatal(err)
	}
	if vm.sets["app-net-office"] == nil || vm.sets["app-net-0123abcd"] == nil || vm.sets["app-net-deadbeef"] != nil || len(vm.sets) != 3 {
		t.Errorf("sets after: %v", vm.sets)
	}
	for name, have := range map[string][]IPSet{"another content": {{CIDR: "198.51.100.4"}}, "the same content": entries} {
		vm.rules, f.writes = nil, nil
		vm.sets[set], vm.setNote[set] = have, "the office"
		if err := s.SetAppRules(ctx, theApp, deny, nil); err == nil || len(f.writes) != 0 {
			t.Errorf("%s: %v, written %v", name, err, f.writes)
		}
	}
}

// A rule of the platform's that was switched off or narrowed by hand does not count as there. A host with /32 does.
func TestSetAppRulesMendsItsRules(t *testing.T) {
	ctx := context.Background()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "app", "pc-p1")
	vm.cfg["smbios1"] = "uuid=" + appUUID
	deny, want := []string{"192.0.2.0/24"}, []FirewallRule{AppRule("out", "tcp", "5432", "10.100.0.8")}
	set := func() error { return s.SetAppRules(ctx, theApp, deny, want) }
	if err := set(); err != nil {
		t.Fatal(err)
	}
	good := slices.Clone(vm.rules)
	for name, change := range map[string]func(r *FirewallRule){
		"off":         func(r *FirewallRule) { r.Enable = 0 },
		"one device":  func(r *FirewallRule) { r.Iface = "net1" },
		"source port": func(r *FirewallRule) { r.SPort = "1" },
		"macro":       func(r *FirewallRule) { r.Macro = "SSH" },
		"icmp type":   func(r *FirewallRule) { r.ICMPType = "echo-reply" },
	} {
		for i := range good {
			vm.rules = slices.Clone(good)
			change(&vm.rules[i])
			if err := set(); err != nil || len(vm.rules) != len(good) {
				t.Fatalf("%s: %v %+v", name, err, vm.rules)
			}
			for _, r := range good {
				if !slices.Contains(vm.rules, r) {
					t.Errorf("%s: %+v is missing in %+v", name, r, vm.rules)
				}
			}
		}
	}
	for i := range vm.rules {
		if vm.rules[i].Dest == "10.100.0.8" {
			vm.rules[i].Dest = "10.100.0.8/32"
		}
	}
	f.writes = nil
	if err := set(); err != nil || len(f.writes) != 0 {
		t.Errorf("a host with /32: %v, written %v", err, f.writes)
	}
	// Somebody takes a rule away after it was found: the call does not say that it is there.
	lists := 0
	f.before = func(method, path string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if method == "GET" && strings.HasSuffix(path, "/firewall/rules") {
			if lists++; lists == 2 {
				vm.rules = vm.rules[1:]
			}
		}
	}
	if err := set(); err == nil {
		t.Error("a rule that went missing was not noticed")
	}
}

// The number goes to another VM after any look: nothing is written from then on.
func TestSetAppRulesStopsWhenTheVMIsReplaced(t *testing.T) {
	ctx := context.Background()
	for after := 1; ; after++ {
		f, s := newSandboxFake(t)
		vm := f.addVM(101, "app", "pc-p1")
		vm.cfg["smbios1"] = "uuid=" + appUUID
		// A set of before, a broken one of now under a rule, and a rule to take away: every kind of write happens.
		deny := []string{"192.0.2.0/24"}
		set, _, _ := appInternet(deny)
		vm.sets["app-net-deadbeef"], vm.setNote["app-net-deadbeef"] = nil, appRuleComment
		vm.sets[set], vm.setNote[set] = nil, appRuleComment
		vm.rules = []FirewallRule{AppRule("out", "udp", "", "+guest/"+set), AppRule("in", "tcp", "22", "")}
		reads := 0
		f.before = func(method, path string) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if strings.HasSuffix(path, "/qemu/101/config") {
				if reads++; reads > after {
					vm.cfg["smbios1"] = "uuid=another"
				}
			}
			if method != "GET" && reads > after {
				t.Errorf("replaced after look %d: %s %s", after, method, path)
			}
		}
		err := s.SetAppRules(ctx, theApp, deny, nil)
		if reads <= after {
			if err != nil || len(vm.sets) != 1 || len(vm.rules) != 3 || after != len(f.writes)+1 {
				t.Fatalf("whole: %v after %d looks and %d writes, %v %v", err, after, len(f.writes), vm.sets, vm.rules)
			}
			return
		}
		if !errors.Is(err, ErrOtherVM) {
			t.Errorf("replaced after look %d: %v", after, err)
		}
	}
}

func TestSetAppRulesOnlyOnTheRecordsVM(t *testing.T) {
	ctx := context.Background()
	f, s := newSandboxFake(t)
	vm := f.addVM(101, "other", "pc-p1")
	vm.cfg["smbios1"] = "uuid=another"
	if err := s.SetAppRules(ctx, theApp, []string{"192.0.2.0/24"}, nil); !errors.Is(err, ErrOtherVM) {
		t.Errorf("another VM: %v", err)
	}
	vm.cfg["smbios1"] = "uuid=" + appUUID
	for name, deny := range map[string][]string{"no list": nil, "a list that cannot be read": {"not a network"}, "invalid IPv6": {"2001:db8::/129"}} {
		if err := s.SetAppRules(ctx, theApp, deny, nil); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	// A node that does not report: no list, so nothing to change the rules with.
	f.netDown = true
	if deny, err := s.AppDeny(ctx, nil, "10.100.0.0/16"); err == nil || deny != nil {
		t.Errorf("a node that does not report: %v %v", deny, err)
	}
	if len(f.writes) != 0 {
		t.Errorf("written: %v", f.writes)
	}
}
