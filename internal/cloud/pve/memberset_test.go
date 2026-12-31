package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// memberRig is project p1 on the stateful fake: groups web (gweb), db (gdb) and a cluster's group (gk8s), server
// 101 "app" in web with the assigned address 10.0.0.11 and server 102 "db" in db with 10.0.0.12. Project p2 has
// group gforeign. addrs is what the portal's allocation rows say, and the tests change it.
type memberRig struct {
	*sandboxFake
	s     *Service
	addrs MemberAddrs
	locks []string // the names the firewall lock was taken under
}

func newMemberRig(t *testing.T) *memberRig {
	t.Helper()
	fake, s := newSandboxFake(t)
	g := &memberRig{sandboxFake: fake, s: s, addrs: MemberAddrs{
		VM:      map[int]string{101: "10.0.0.11", 102: "10.0.0.12"},
		Workers: map[string][]string{"c1": {"10.0.0.250", "10.0.0.251"}},
	}}
	s.ServiceID = "svc"
	s.MemberAddrs = func(context.Context, string) (MemberAddrs, error) { return g.addrs, nil }
	s.FirewallLock = func(ctx context.Context, name string, _, _ time.Duration) (context.Context, func(), bool, error) {
		g.locks = append(g.locks, name)
		return ctx, func() {}, true, nil
	}
	for id, note := range map[string]string{"gweb": "st:p1:web", "gdb": "st:p1:db", "gk8s": "st:p1:k8s-c1", "gforeign": "st:p2:web"} {
		fake.groups[id], fake.grpNote[id] = []FirewallRule{}, note
	}
	fake.addVM(101, "app", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=v1").rules = []FirewallRule{{Type: "group", Action: "gweb", Enable: 1}}
	fake.addVM(102, "db", "pc-p1", "virtio=BC:24:11:00:00:02,bridge=v1").rules = []FirewallRule{{Type: "group", Action: "gdb", Enable: 1}}
	// A cluster rule of the platform: nothing a tenant does may touch the cluster's rule list (rule A6).
	fake.cluster = []FirewallRule{{Type: "in", Action: "DROP", Source: "10.1.0.0/16", Comment: "proxcloud-isolation:p1", Enable: 1}}
	return g
}

// fromWeb is the rule "tcp 5432 from the members of web".
func fromWeb() FirewallRule {
	return FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "5432", Source: RemoteGroupRef("gweb")}
}

func (g *memberRig) members(group string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := cidrsOf(g.sets[MemberSetName(group)])
	slices.Sort(out)
	return out
}

func (g *memberRig) hasSet(group string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.sets[MemberSetName(group)]
	return ok
}

// dangling lists what the lab showed to be harmful: a rule that names a set which is not there (that rule is
// dropped), and a VM that names a group which is not there (its node stops applying firewall changes).
func (g *memberRig) dangling() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	for id, rules := range g.groups {
		for _, r := range rules {
			if set, ok := strings.CutPrefix(ruleRemote(r), memberSetPrefix); ok {
				if _, there := g.sets[set]; !there {
					out = append(out, "rule of "+id+" names the missing set "+set)
				}
			}
		}
	}
	for id, vm := range g.vms {
		for _, r := range vm.rules {
			if _, there := g.groups[r.Action]; r.Type == "group" && !there {
				out = append(out, fmt.Sprintf("vm %d names the missing group %s", id, r.Action))
			}
		}
	}
	slices.Sort(out)
	return out
}

// Rule A1 in the service: the remote of a rule by group is a group of the SAME project, looked up in Proxmox, and
// the set's name and comment are derived from it. Another project's group and a group that is not there are the same
// "not found", and nothing is written for either.
func TestRemoteGroupIsResolvedToAGroupOfTheProject(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	if got := g.setNote[MemberSetName("gweb")]; got != "st:p1:members:web" {
		t.Errorf("the set's comment = %q, want st:p1:members:web", got)
	}
	if got := g.members("gweb"); !slices.Equal(got, []string{"10.0.0.11"}) {
		t.Errorf("members of web = %v, want the address of server app alone", got)
	}
	if rules := g.groups["gdb"]; len(rules) != 1 || rules[0].Source != "+dc/gweb-m" {
		t.Fatalf("rules of db = %+v, want one from +dc/gweb-m", rules)
	}

	g.writes = nil
	for _, ref := range []string{"gforeign", "gnone"} {
		r := fromWeb()
		r.Source = RemoteGroupRef(ref)
		var notFound *SecurityGroupNotFoundError
		if err := g.s.SGAddRule(ctx, "p1", "gdb", r); !errors.As(err, &notFound) || notFound.Ref != ref {
			t.Errorf("remote group %s: err = %v, want not found", ref, err)
		}
	}
	if len(g.writes) != 0 || g.hasSet("gforeign") || len(g.groups["gdb"]) != 1 {
		t.Errorf("a refused remote group wrote %v", g.writes)
	}
}

// Rule A2: a remote group that cannot be resolved is a refusal, never "from anywhere". When the set cannot be made
// or filled, or the members cannot be read, no rule is written and the group's rule list is what it was.
func TestRuleByGroupIsNotWrittenWithoutItsSet(t *testing.T) {
	ctx := context.Background()
	for name, fail := range map[string]func(method, path string) bool{
		"the set cannot be made":          func(m, p string) bool { return m == "POST" && p == "/cluster/firewall/ipset" },
		"a member cannot be added":        func(m, p string) bool { return m == "POST" && p == "/cluster/firewall/ipset/gweb-m" },
		"the sets cannot be listed":       func(m, p string) bool { return m == "GET" && p == "/cluster/firewall/ipset" },
		"a server's rules cannot be read": func(m, p string) bool { return m == "GET" && strings.HasSuffix(p, "/101/firewall/rules") },
	} {
		g := newMemberRig(t)
		g.groups["gdb"] = []FirewallRule{{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Enable: 1}}
		before := slices.Clone(g.groups["gdb"])
		g.fail = fail
		if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err == nil {
			t.Errorf("%s: the rule was written", name)
		}
		g.fail = nil
		if !reflect.DeepEqual(g.groups["gdb"], before) {
			t.Errorf("%s: rules of db = %+v, want them unchanged", name, g.groups["gdb"])
		}
		if d := g.dangling(); len(d) != 0 {
			t.Errorf("%s: %v", name, d)
		}
	}

	// The same for the edit of a rule: the new rule is not added, the old one stays.
	g := newMemberRig(t)
	if err := g.s.SGAddRule(ctx, "p1", "gdb", FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22"}); err != nil {
		t.Fatal(err)
	}
	old := g.groups["gdb"][0]
	old.Pos = 0
	g.fail = func(m, p string) bool { return m == "POST" && p == "/cluster/firewall/ipset" }
	if err := g.s.SGReplaceRule(ctx, "p1", "gdb", SecurityGroupRuleID("gdb", old), fromWeb()); err == nil {
		t.Error("an edit to a rule by group went through without its set")
	}
	if len(g.groups["gdb"]) != 1 || g.groups["gdb"][0].DPort != "22" {
		t.Errorf("rules of db after the refused edit = %+v", g.groups["gdb"])
	}

	// With no source of addresses (a tool, a test) a rule by group is refused, not written against an empty set:
	// also for a group no server uses, where no member is there to be missed.
	g = newMemberRig(t)
	g.s.MemberAddrs = nil
	fromWorkers := fromWeb()
	fromWorkers.Source = RemoteGroupRef("gk8s")
	for _, r := range []FirewallRule{fromWeb(), fromWorkers} {
		if err := g.s.SGAddRule(ctx, "p1", "gdb", r); err == nil || len(g.groups["gdb"]) != 0 || len(g.sets) != 0 {
			t.Errorf("without addresses, from %s: err %v, rules %+v, sets %v", r.Source, err, g.groups["gdb"], g.sets)
		}
	}
}

// Rules A3 and A17: a member is in the set by the address the platform assigned, and a server that has none (a
// network with DHCP, where a neighbour can send from its address) is no member a set can hold. So the rule is
// refused while the group has such a server, and such a server is refused the group while a rule names it. Both
// before anything is written.
func TestRuleByGroupIsRefusedOnADHCPNetwork(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	dhcp := g.addVM(103, "edge", "pc-p1", "virtio=BC:24:11:00:00:03,bridge=vdhcp")
	dhcp.rules = []FirewallRule{{Type: "group", Action: "gweb", Enable: 1}}
	g.writes = nil
	err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb())
	wantConflict(t, err, "Server edge uses security group web and is on a network with DHCP")
	if len(g.writes) != 0 {
		t.Fatalf("the refused rule wrote %v", g.writes)
	}

	// Without that server the rule is taken. Then the server may not join the group: by an attach ...
	dhcp.rules = nil
	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	g.writes = nil
	wantConflict(t, g.s.AttachSecurityGroup(ctx, "p1", "103", "gweb"), "is on a network with DHCP")
	if len(g.writes) != 0 || len(dhcp.rules) != 0 {
		t.Fatalf("the refused attach wrote %v, rules %+v", g.writes, dhcp.rules)
	}
	// ... or by a create on a network where the platform assigns no address. Refused before the clone.
	_, err = g.s.CreateServer(ctx, CreateServerReq{ProjectID: "p1", Name: "edge2", SecurityGroups: []string{"gweb"}})
	wantConflict(t, err, "Server edge2 uses security group web and is on a network with DHCP")
	if len(g.writes) != 0 {
		t.Fatalf("the refused create wrote %v", g.writes)
	}
	// A group no rule names takes it as before.
	if err := g.s.AttachSecurityGroup(ctx, "p1", "103", "gdb"); err != nil || len(dhcp.rules) != 1 {
		t.Fatalf("attach to a group no rule names: %v, rules %+v", err, dhcp.rules)
	}
}

// A cluster's group: its members are the addresses reserved for the cluster's workers, and a worker VM is in by that
// reservation, not by a row of its own (it has none).
func TestMembersOfAClusterGroupAreItsReservedWorkerAddresses(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	worker := g.addVM(110, "c1-default-x", "pc-p1", "virtio=BC:24:11:00:00:10,bridge=v1")
	worker.tags = "proxcloud;" + WorkerTagPrefix + "c1"
	worker.rules = []FirewallRule{{Type: "group", Action: "gk8s", Enable: 1}}
	r := fromWeb()
	r.Source = RemoteGroupRef("gk8s")
	if err := g.s.SGAddRule(ctx, "p1", "gdb", r); err != nil {
		t.Fatal(err)
	}
	if got := g.members("gk8s"); !slices.Equal(got, []string{"10.0.0.250", "10.0.0.251"}) {
		t.Errorf("members of the cluster's group = %v, want the reserved worker addresses", got)
	}
}

// Rule A4, the orders: set before rule, rule before set, and no group deleted while a server references it or a
// rule of another group names it. The refusals are the service's own (the handler is not in this test), and the
// delete takes the lock the attach takes: a server that names a missing group stops its node's firewall updates.
func TestGroupDeleteOrderAndRefusals(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	// Set before rule.
	made := slices.Index(g.writes, "POST /cluster/firewall/ipset")
	filled := slices.Index(g.writes, "POST /cluster/firewall/ipset/gweb-m")
	rule := slices.Index(g.writes, "POST /cluster/firewall/groups/gdb")
	if made < 0 || filled < made || rule < filled {
		t.Fatalf("writes = %v, want the set made, then filled, then the rule", g.writes)
	}
	listed := g.groups["gdb"][0]
	listed.Pos = 0
	ruleID := SecurityGroupRuleID("gdb", listed)

	// web is named by a rule of db and referenced by server 101: neither delete goes through.
	g.writes = nil
	wantConflict(t, g.s.DeleteSecurityGroup(ctx, "p1", "gweb"), "This security group is in use by server app. Detach it first")
	g.vms[101].rules = nil
	wantConflict(t, g.s.DeleteSecurityGroup(ctx, "p1", "gweb"), "Rule "+ruleID+" of security group db allows the members of this group")
	if len(g.writes) != 0 {
		t.Fatalf("a refused delete wrote %v", g.writes)
	}
	// db is referenced by server 102.
	wantConflict(t, g.s.DeleteSecurityGroup(ctx, "p1", "gdb"), "This security group is in use by server db. Detach it first")
	// A server that cannot be read may reference it: refused.
	g.vms[102].node = "pve9"
	wantConflict(t, g.s.DeleteSecurityGroup(ctx, "p1", "gdb"), "cannot be checked")
	g.vms[102].node, g.vms[102].rules = "", nil

	// Rule before set: deleting db removes its rule, then the group, then the set only that rule named.
	g.writes, g.locks = nil, nil
	if err := g.s.DeleteSecurityGroup(ctx, "p1", "gdb"); err != nil {
		t.Fatal(err)
	}
	want := []string{"DELETE /cluster/firewall/groups/gdb/0", "DELETE /cluster/firewall/groups/gdb", "DELETE /cluster/firewall/ipset/gweb-m"}
	if !slices.Equal(g.writes, want) {
		t.Fatalf("writes = %v, want %v", g.writes, want)
	}
	if !slices.Equal(g.locks, []string{"pve-firewall-svc"}) {
		t.Errorf("the delete took the locks %v, want the provider's firewall lock once", g.locks)
	}
	g.locks = nil
	if err := g.s.AttachSecurityGroup(ctx, "p1", "101", "gweb"); err != nil || !slices.Equal(g.locks, []string{"pve-firewall-svc", "pve-server-groups-svc-101"}) {
		t.Errorf("attach: %v, locks %v, want the same lock, then the server's own", err, g.locks)
	}
	// A lock that stays busy is "try again", and nothing is read or written.
	g.s.FirewallLock = func(context.Context, string, time.Duration, time.Duration) (context.Context, func(), bool, error) {
		return nil, nil, false, nil
	}
	g.writes = nil
	wantConflict(t, g.s.DeleteSecurityGroup(ctx, "p1", "gweb"), "Try again in a moment")
	if len(g.writes) != 0 {
		t.Fatalf("a delete without the lock wrote %v", g.writes)
	}
}

// A server never names a group that is gone, on the two ways a reference is written besides the attach. A create
// resolves its groups before the clone, which takes its time: one deleted since is refused under the lock, and
// nothing is written. A worker gets its cluster's group from the sync: the same.
func TestNoReferenceToAGroupThatIsGone(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	fresh := g.addVM(120, "new", "pc-p1", "virtio=BC:24:11:00:00:20,bridge=v1")
	g.writes, g.locks = nil, nil
	req := CreateServerReq{ProjectID: "p1", Name: "new", SecurityGroups: []string{"gweb", "ggone"}}
	wantConflict(t, g.s.fwLocked(ctx, func(ctx context.Context) error { return g.s.attachNewServer(ctx, req, "pve1", 120, "10.0.0.20") }), "ggone was deleted while the server was being created")
	if slices.ContainsFunc(fresh.rules, func(r FirewallRule) bool { return r.Action == "ggone" }) || len(g.dangling()) != 0 {
		t.Fatalf("the new server's rules = %+v", fresh.rules)
	}
	// With its groups there, the new server references them and joins the members of the one a rule names.
	fresh.rules = nil
	req.SecurityGroups = []string{"gweb"}
	if err := g.s.attachNewServer(ctx, req, "pve1", 120, "10.0.0.20"); err != nil || len(fresh.rules) != 1 {
		t.Fatalf("attach of a new server: %v, rules %+v", err, fresh.rules)
	}
	if got := g.members("gweb"); !slices.Equal(got, []string{"10.0.0.11", "10.0.0.20"}) {
		t.Errorf("members of web = %v, want the new server among them", got)
	}

	worker := g.addVM(110, "c1-default-x", "pc-p1", "virtio=BC:24:11:00:00:10,bridge=v1")
	g.locks = nil
	_, err := g.s.secureWorker(ctx, "pve1", 110, "ggone", []string{"10.0.0.250"}, true)
	wantConflict(t, err, "security group ggone is gone")
	if len(worker.rules) != 0 || !slices.Equal(g.locks, []string{"pve-firewall-svc"}) {
		t.Fatalf("the worker's rules = %+v, locks %v", worker.rules, g.locks)
	}
	if _, err := g.s.secureWorker(ctx, "pve1", 110, "gk8s", []string{"10.0.0.250"}, true); err != nil || len(worker.rules) != 1 || worker.rules[0].Action != "gk8s" {
		t.Fatalf("a worker gets its cluster's group: %v, rules %+v", err, worker.rules)
	}
}

// Deleting the rule deletes the set no rule names any more, and keeps one another rule still names.
func TestMemberSetGoesWithItsLastRule(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	for _, port := range []string{"5432", "6379"} {
		r := fromWeb()
		r.DPort = port
		if err := g.s.SGAddRule(ctx, "p1", "gdb", r); err != nil {
			t.Fatal(err)
		}
	}
	del := func() {
		t.Helper()
		top := g.groups["gdb"][0]
		top.Pos, top.Digest = 0, fmt.Sprint(len(g.groups["gdb"]))
		if err := g.s.SGDeleteRule(ctx, "p1", "gdb", SecurityGroupRuleID("gdb", top)); err != nil {
			t.Fatal(err)
		}
	}
	del()
	if !g.hasSet("gweb") {
		t.Fatal("the set went while a rule still names it")
	}
	g.writes = nil
	del()
	if want := []string{"DELETE /cluster/firewall/groups/gdb/0", "DELETE /cluster/firewall/ipset/gweb-m"}; !slices.Equal(g.writes, want) {
		t.Fatalf("writes = %v, want the rule, then its set: %v", g.writes, want)
	}
}

// Rule A4, teardown: two groups that name each other, a server and an image that still reference them. Every
// reference of a VM goes first, then all rules, then the groups, then the sets, and nothing of the project is left.
// Another project's group and set are not touched.
func TestProjectTeardownLeavesNoGroupAndNoSet(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	fromDB := fromWeb()
	fromDB.Source = RemoteGroupRef("gdb")
	if err := g.s.SGAddRule(ctx, "p1", "gweb", fromDB); err != nil {
		t.Fatal(err)
	}
	g.sets["gforeign-m"], g.setNote["gforeign-m"] = []IPSet{{CIDR: "10.9.0.1"}}, "st:p2:members:web"
	// An image made from server app keeps its reference to web: an image names a group as a server does.
	image := g.addVM(130, "app-image", "pc-p1")
	image.template, image.rules = true, []FirewallRule{{Type: "group", Action: "gweb", Enable: 1}}
	g.writes = nil
	if err := g.s.DeleteProjectSecurityGroups(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	for id := range g.groups {
		if id != "gforeign" {
			t.Errorf("group %s is left", id)
		}
	}
	if len(g.sets) != 1 || !g.hasSet("gforeign") {
		t.Errorf("sets left: %v, want the other project's alone", g.sets)
	}
	if d := g.dangling(); len(d) != 0 {
		t.Errorf("%v", d)
	}
	// The order, by kind of write.
	kind := func(w string) int {
		switch {
		case strings.Contains(w, "/qemu/"):
			return 0 // a VM's reference
		case strings.HasPrefix(w, "DELETE /cluster/firewall/groups/") && strings.Count(w, "/") == 5:
			return 1 // a rule
		case strings.HasPrefix(w, "DELETE /cluster/firewall/groups/"):
			return 2 // a group
		case strings.HasPrefix(w, "DELETE /cluster/firewall/ipset/"):
			return 3 // a set
		}
		return -1
	}
	kinds := make([]int, 0, len(g.writes))
	for _, w := range g.writes {
		kinds = append(kinds, kind(w))
	}
	if !slices.IsSorted(kinds) || slices.Contains(kinds, -1) || !slices.Contains(kinds, 0) || !slices.Contains(kinds, 3) {
		t.Errorf("writes = %v, want VM references, then rules, then groups, then sets", g.writes)
	}
}

// Rule A5: a member set changes entry by entry. Across an attach, a detach, an address given back and a sync pass
// the fake records no delete of a set, and with one server unread the pass changes no set at all.
func TestMemberSetChangesEntryByEntry(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	g.writes = nil
	step := func(what string, err error, want ...string) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := g.members("gweb"); !slices.Equal(got, want) {
			t.Fatalf("%s: members of web = %v, want %v", what, got, want)
		}
	}
	step("server db joins web", g.s.AttachSecurityGroup(ctx, "p1", "102", "gweb"), "10.0.0.11", "10.0.0.12")
	step("server app leaves web", g.s.DetachSecurityGroup(ctx, "p1", "101", "gweb"), "10.0.0.12")
	// The detach took the address out before the server's reference.
	out := slices.Index(g.writes, "DELETE /cluster/firewall/ipset/gweb-m/10.0.0.11")
	ref := slices.IndexFunc(g.writes, func(w string) bool { return strings.HasPrefix(w, "DELETE /nodes/pve1/qemu/101/firewall/rules/") })
	if out < 0 || ref < out {
		t.Errorf("writes = %v, want the address out of the set before the reference goes", g.writes)
	}
	step("the address of db goes back to the pool", g.s.RemoveMemberAddresses(ctx, "p1", []string{"10.0.0.12"}))

	// The sync: server db is still in web (its row is back), server app joined by hand in Proxmox, and a stale
	// address sits in the set.
	g.vms[101].rules = []FirewallRule{{Type: "group", Action: "gweb", Enable: 1}}
	g.sets["gweb-m"] = []IPSet{{CIDR: "10.0.0.99"}}
	step("sync", g.s.ReconcileMemberSets(ctx, "p1", true), "10.0.0.11", "10.0.0.12")

	// One server unread: its node is down. The pass ends with an error and writes nothing, in either direction.
	g.sets["gweb-m"] = []IPSet{{CIDR: "10.0.0.99"}}
	g.vms[102].node = "pve9"
	written := len(g.writes)
	if err := g.s.ReconcileMemberSets(ctx, "p1", true); err == nil || len(g.writes) != written {
		t.Fatalf("sync with a server unread: err %v, writes %v, want an error and no write", err, g.writes[written:])
	}
	// A rule list unread: the same.
	g.vms[102].node = ""
	g.fail = func(m, p string) bool { return m == "GET" && p == "/cluster/firewall/groups/gdb" }
	if err := g.s.ReconcileMemberSets(ctx, "p1", true); err == nil || len(g.writes) != written {
		t.Fatalf("sync with a rule list unread: err %v, writes %v, want an error and no write", err, g.writes[written:])
	}
	g.fail = nil

	for _, w := range g.writes {
		if strings.HasPrefix(w, "DELETE /cluster/firewall/ipset/") && strings.Count(w, "/") == 4 {
			t.Errorf("a set was deleted during a membership change: %s", w)
		}
	}
}

// The sync's pass repairs what was left half done: a set deleted by hand under a rule comes back with its members
// (until then that rule matches nothing), and a set no rule names goes. A project with no rule by group and no set
// is not written, not locked, and costs one read.
func TestReconcileMemberSets(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	reads := 0
	g.fail = func(m, _ string) bool {
		if m == "GET" {
			reads++
		}
		return false
	}
	if err := g.s.ReconcileMemberSets(ctx, "p1", false); err != nil || len(g.writes) != 0 || len(g.locks) != 0 || reads != 1 {
		t.Fatalf("idle project: err %v, writes %v, locks %v, reads %d", err, g.writes, g.locks, reads)
	}
	g.fail = nil

	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	delete(g.sets, "gweb-m")
	g.sets["gdb-m"], g.setNote["gdb-m"] = []IPSet{{CIDR: "10.0.0.12"}}, "st:p1:members:db"
	if len(g.dangling()) != 1 {
		t.Fatalf("the test's own state: %v", g.dangling())
	}
	g.locks = nil
	if err := g.s.ReconcileMemberSets(ctx, "p1", true); err != nil {
		t.Fatal(err)
	}
	if got := g.members("gweb"); !slices.Equal(got, []string{"10.0.0.11"}) || g.hasSet("gdb") || len(g.dangling()) != 0 {
		t.Errorf("after the pass: members of web %v, set of db there %v, dangling %v", got, g.hasSet("gdb"), g.dangling())
	}
	if !slices.Equal(g.locks, []string{"pve-firewall-svc"}) {
		t.Errorf("the pass took the locks %v, want the provider's firewall lock", g.locks)
	}
	// A member whose address is not known is left out: the closed side.
	delete(g.addrs.VM, 101)
	if err := g.s.ReconcileMemberSets(ctx, "p1", true); err != nil || len(g.members("gweb")) != 0 {
		t.Errorf("a member without an address: err %v, members %v, want none", err, g.members("gweb"))
	}
}

// A cluster's release deletes its group in the background, where nobody can answer a refusal. A rule of another
// group that allows the cluster's workers goes first, then the group, then its set.
func TestDeleteWorkerGroupTakesTheRulesThatNameIt(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	r := fromWeb()
	r.Source = RemoteGroupRef("gk8s")
	if err := g.s.SGAddRule(ctx, "p1", "gdb", r); err != nil {
		t.Fatal(err)
	}
	if err := g.s.SGAddRule(ctx, "p1", "gdb", FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22"}); err != nil {
		t.Fatal(err)
	}
	g.writes = nil
	if err := g.s.DeleteWorkerGroup(ctx, "p1", "c1"); err != nil {
		t.Fatal(err)
	}
	want := []string{"DELETE /cluster/firewall/groups/gdb/1", "DELETE /cluster/firewall/groups/gk8s", "DELETE /cluster/firewall/ipset/gk8s-m"}
	if !slices.Equal(g.writes, want) || len(g.groups["gdb"]) != 1 || g.groups["gdb"][0].DPort != "22" {
		t.Fatalf("writes = %v, want %v; rules of db %+v", g.writes, want, g.groups["gdb"])
	}
}

// The rule list shows a rule by group as that group and never the set's name. A set that is not a group of the
// project (a rule made in Proxmox) is listed as it is.
func TestListedGroupRuleNamesTheRemoteGroup(t *testing.T) {
	own := map[string]string{"gweb": "web"}
	in := listedGroupRule("gdb", fromWeb(), own)
	if in["remote_group_id"] != "gweb" || in["remote_ip_prefix"] != "" {
		t.Errorf("inbound: %v", in)
	}
	out := listedGroupRule("gdb", FirewallRule{Type: "out", Action: "ACCEPT", Dest: RemoteGroupRef("gweb"), Enable: 1}, own)
	if out["remote_group_id"] != "gweb" || out["remote_ip_prefix"] != "" || out["direction"] != "egress" {
		t.Errorf("outbound: %v", out)
	}
	for _, v := range in {
		if s, ok := v.(string); ok && strings.Contains(s, memberSetSuffix) && s != in["id"] {
			t.Errorf("the row shows the set's name: %v", in)
		}
	}
	foreign := listedGroupRule("gdb", FirewallRule{Type: "in", Action: "ACCEPT", Source: "+dc/gother-m", Enable: 1}, own)
	if _, has := foreign["remote_group_id"]; has || foreign["remote_ip_prefix"] != "+dc/gother-m" {
		t.Errorf("a set of no group of the project: %v", foreign)
	}
	if RemoteGroupOf("10.0.0.0/24") != "" || RemoteGroupOf("+dc/blocked") != "" || RemoteGroupOf("+guest/gweb-m") != "" {
		t.Error("RemoteGroupOf takes something that is no member set")
	}
}

// Rules A4 and A6 together, with a failure at every step. A tenant's whole life with rules by group runs once to
// count the calls to Proxmox, then once per call with that one call failing (reads and writes alike), every later
// action still attempted as it would be. After every action, whatever failed: no rule names a missing set, no VM
// names a missing group, and the cluster's rule list is what it was.
func TestNoFailureLeavesADanglingReference(t *testing.T) {
	ctx := context.Background()
	ruleIDs := func(g *memberRig, group string) []string {
		g.mu.Lock()
		defer g.mu.Unlock()
		var ids []string
		for i, r := range g.groups[group] {
			r.Pos = i
			ids = append(ids, SecurityGroupRuleID(group, r))
		}
		return ids
	}
	deleteRules := func(g *memberRig, group string) error {
		var errs []error
		for range ruleIDs(g, group) {
			if ids := ruleIDs(g, group); len(ids) > 0 {
				errs = append(errs, g.s.SGDeleteRule(ctx, "p1", group, ids[0]))
			}
		}
		return errors.Join(errs...)
	}
	fromDB := fromWeb()
	fromDB.Source = RemoteGroupRef("gdb")
	toWeb := FirewallRule{Type: "out", Action: "ACCEPT", Proto: "tcp", DPort: "443", Dest: RemoteGroupRef("gweb")}
	actions := []struct {
		name string
		do   func(g *memberRig) error
	}{
		{"rule: db from web", func(g *memberRig) error { return g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()) }},
		{"rule: web from db", func(g *memberRig) error { return g.s.SGAddRule(ctx, "p1", "gweb", fromDB) }},
		{"server db joins web", func(g *memberRig) error { return g.s.AttachSecurityGroup(ctx, "p1", "102", "gweb") }},
		{"sync", func(g *memberRig) error { return g.s.ReconcileMemberSets(ctx, "p1", true) }},
		{"edit: db to web", func(g *memberRig) error {
			ids := ruleIDs(g, "gdb")
			if len(ids) == 0 {
				return nil
			}
			return g.s.SGReplaceRule(ctx, "p1", "gdb", ids[0], toWeb)
		}},
		{"server app leaves web", func(g *memberRig) error { return g.s.DetachSecurityGroup(ctx, "p1", "101", "gweb") }},
		{"delete web (refused: named and in use)", func(g *memberRig) error { return g.s.DeleteSecurityGroup(ctx, "p1", "gweb") }},
		{"an address goes back to the pool", func(g *memberRig) error { return g.s.RemoveMemberAddresses(ctx, "p1", []string{"10.0.0.11"}) }},
		{"delete the rules of db", func(g *memberRig) error { return deleteRules(g, "gdb") }},
		{"server db leaves db", func(g *memberRig) error { return g.s.DetachSecurityGroup(ctx, "p1", "102", "gdb") }},
		{"delete db (refused: a rule of web names it)", func(g *memberRig) error { return g.s.DeleteSecurityGroup(ctx, "p1", "gdb") }},
		{"delete the rules of web", func(g *memberRig) error { return deleteRules(g, "gweb") }},
		{"delete db", func(g *memberRig) error { return g.s.DeleteSecurityGroup(ctx, "p1", "gdb") }},
		{"the cluster's group goes", func(g *memberRig) error { return g.s.DeleteWorkerGroup(ctx, "p1", "c1") }},
		{"sync again", func(g *memberRig) error { return g.s.ReconcileMemberSets(ctx, "p1", true) }},
		{"teardown", func(g *memberRig) error { return g.s.DeleteProjectSecurityGroups(ctx, "p1") }},
	}
	run := func(failAt int) (calls int, failed []string) {
		g := newMemberRig(t)
		cluster := slices.Clone(g.cluster)
		g.fail = func(string, string) bool {
			calls++
			return calls == failAt
		}
		for _, a := range actions {
			if err := a.do(g); err != nil {
				failed = append(failed, a.name)
			}
			if d := g.dangling(); len(d) != 0 {
				t.Fatalf("call %d made to fail, after %q: %v", failAt, a.name, d)
			}
		}
		if !reflect.DeepEqual(g.cluster, cluster) || slices.ContainsFunc(g.writes, func(w string) bool { return strings.Contains(w, "/cluster/firewall/rules") }) {
			t.Fatalf("call %d made to fail: the cluster's rule list was written: %v", failAt, g.writes)
		}
		if failAt == 0 {
			// The run with no failure ends with nothing of the project left.
			if len(g.sets) != 0 || len(g.groups) != 1 {
				t.Fatalf("after the teardown: sets %v, groups %v", g.sets, g.grpNote)
			}
		}
		return calls, failed
	}
	total, failed := run(0)
	// Only the deletes that must be refused fail in the clean run.
	if !slices.Equal(failed, []string{"delete web (refused: named and in use)", "delete db (refused: a rule of web names it)"}) {
		t.Fatalf("the run without a failure: failed actions %v", failed)
	}
	if total < 100 {
		t.Fatalf("the scenario made %d calls: it does not exercise what it should", total)
	}
	for at := 1; at <= total; at++ {
		run(at)
	}
}

func TestAttachStopsOnLostLock(t *testing.T) {
	for _, key := range []string{"pve-firewall-svc", "pve-server-groups-svc-101"} {
		t.Run(key, func(t *testing.T) {
			g := newMemberRig(t)
			var lose context.CancelFunc
			g.s.FirewallLock = func(ctx context.Context, name string, _, _ time.Duration) (context.Context, func(), bool, error) {
				work, cancel := context.WithCancel(ctx)
				if name == key {
					lose = cancel
				}
				return work, cancel, true, nil
			}
			transport := g.s.C.http.Transport
			g.s.C.http.Transport = holderRoundTrip(func(r *http.Request) (*http.Response, error) {
				res, err := transport.RoundTrip(r)
				if r.Method != http.MethodGet && lose != nil {
					lose()
				}
				return res, err
			})
			err := g.s.AttachSecurityGroup(t.Context(), "p1", "101", "gdb")
			if !errors.Is(err, context.Canceled) || len(g.writes) != 1 {
				t.Fatalf("attach: %v, writes %v", err, g.writes)
			}
		})
	}
}

// One writer per provider, on every path that writes a group, a group's rules, a member set or a server's reference
// to a group. The sync's pass deletes a set that no rule names: a rule write outside the lock could lose its set
// between the two writes, and that rule would then match nothing (lab, V9). Delete, attach, a worker's attach and the
// pass itself are held to the lock by the tests above; these are the others (the create's attach only in the drill:
// no test here runs a create that far).
func TestEveryGroupWriterTakesTheFirewallLock(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	firstRule := func(group string) string {
		g.mu.Lock()
		defer g.mu.Unlock()
		r := g.groups[group][0]
		r.Pos = 0
		return SecurityGroupRuleID(group, r)
	}
	for _, w := range []struct {
		name string
		do   func() error
	}{
		{"add a rule by group", func() error { return g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()) }},
		{"edit it", func() error {
			r := fromWeb()
			r.DPort = "5433"
			return g.s.SGReplaceRule(ctx, "p1", "gdb", firstRule("gdb"), r)
		}},
		{"an address goes back to the pool", func() error { return g.s.RemoveMemberAddresses(ctx, "p1", []string{"10.0.0.11"}) }},
		{"detach", func() error { return g.s.DetachSecurityGroup(ctx, "p1", "101", "gweb") }},
		{"delete the rule", func() error { return g.s.SGDeleteRule(ctx, "p1", "gdb", firstRule("gdb")) }},
		{"the default group", func() error { _, err := g.s.EnsureDefaultSecurityGroup(ctx, "p1", "10.0.0.0/24"); return err }},
		{"a cluster's release", func() error { return g.s.DeleteWorkerGroup(ctx, "p1", "c1") }},
		{"the worker firewall removed", func() error { return g.s.UnsecureClusterWorkers(ctx, "p1", "c1") }},
		{"teardown", func() error { return g.s.DeleteProjectSecurityGroups(ctx, "p1") }},
	} {
		g.locks = nil
		if err := w.do(); err != nil {
			t.Fatalf("%s: %v", w.name, err)
		}
		want := []string{"pve-firewall-svc"}
		if w.name == "detach" {
			want = append(want, "pve-server-groups-svc-101") // the server's own, which a restore holds
		}
		if !slices.Equal(g.locks, want) {
			t.Errorf("%s took the locks %v, want %v", w.name, g.locks, want)
		}
	}
}

// Removing a cluster's worker firewall is refused before anything is written while a rule of another group allows
// the cluster's workers: the delete of the group at its end would be refused, and the workers would have been left
// without their firewall until the next sync put it back.
func TestWorkerFirewallStaysWhileARuleNamesItsGroup(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	worker := g.addVM(110, "c1-default-x", "pc-p1", "virtio=BC:24:11:00:00:10,bridge=v1")
	worker.tags, worker.rules, worker.opts["enable"] = "proxcloud;"+WorkerTagPrefix+"c1", []FirewallRule{{Type: "group", Action: "gk8s", Enable: 1}}, 1
	r := fromWeb()
	r.Source = RemoteGroupRef("gk8s")
	if err := g.s.SGAddRule(ctx, "p1", "gdb", r); err != nil {
		t.Fatal(err)
	}
	g.writes = nil
	wantConflict(t, g.s.UnsecureClusterWorkers(ctx, "p1", "c1"), "Delete that rule first")
	if len(g.writes) != 0 {
		t.Fatalf("a refused removal wrote %v", g.writes)
	}
}

// A join and a leave that fail half way: an attach whose reference cannot be written lets no address in (the set
// would admit a server that is not in the group), and a detach whose reference cannot be removed puts the address
// back (the server is still in the group).
func TestHalfDoneJoinAndLeave(t *testing.T) {
	ctx := context.Background()
	g := newMemberRig(t)
	if err := g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()); err != nil {
		t.Fatal(err)
	}
	g.fail = func(m, p string) bool { return m == "POST" && p == "/nodes/pve1/qemu/102/firewall/rules" }
	if err := g.s.AttachSecurityGroup(ctx, "p1", "102", "gweb"); err == nil {
		t.Fatal("the attach went through without its reference")
	}
	if got := g.members("gweb"); !slices.Equal(got, []string{"10.0.0.11"}) {
		t.Errorf("after an attach without its reference: members of web %v, want server app alone", got)
	}
	g.fail = func(m, p string) bool {
		return m == "DELETE" && strings.HasPrefix(p, "/nodes/pve1/qemu/101/firewall/rules/")
	}
	if err := g.s.DetachSecurityGroup(ctx, "p1", "101", "gweb"); err == nil {
		t.Fatal("the detach went through with its reference left")
	}
	if got := g.members("gweb"); !slices.Equal(got, []string{"10.0.0.11"}) {
		t.Errorf("after a detach that left the reference: members of web %v, want server app back", got)
	}
}

// What the API may call "refused before anything was written" on a rule add, edit or delete (Retry-After: the same
// request can be sent again). The provider's firewall lock that stays taken is that for all three, whatever the rule:
// ErrFirewallLockBusy, and nothing was written. Proxmox's own lock timing out (ErrFirewallBusy) is that for a delete
// and for a rule whose remote is an address range, where the refused write is the first. It is not for a rule whose
// remote is a group: the group's member set is written before the rule. An edit whose delete meets it answers that
// the old rule is still there, never ErrFirewallBusy.
func TestRuleWritesRefusedBeforeAnyWrite(t *testing.T) {
	pause := clusterFirewallPause
	clusterFirewallPause = 0
	t.Cleanup(func() { clusterFirewallPause = pause })
	ctx := context.Background()
	g := newMemberRig(t)
	byRange := FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Source: "192.0.2.0/24", Enable: 1}
	if err := g.s.SGAddRule(ctx, "p1", "gdb", byRange); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	listed := g.groups["gdb"][0]
	g.mu.Unlock()
	listed.Pos = 0
	ruleID := SecurityGroupRuleID("gdb", listed)
	edited := byRange
	edited.DPort = "2222"
	const rules = "/cluster/firewall/groups/gdb"
	for _, tt := range []struct {
		name string
		busy func(method, path string) bool // nil: the provider's lock stays taken instead
		do   func() error
		want error    // errors.Is; nil: a conflict that is neither of the two
		made []string // the writes that went through
	}{
		{"lock taken: add by group", nil, func() error { return g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()) }, ErrFirewallLockBusy, nil},
		{"lock taken: edit", nil, func() error { return g.s.SGReplaceRule(ctx, "p1", "gdb", ruleID, edited) }, ErrFirewallLockBusy, nil},
		{"lock taken: delete", nil, func() error { return g.s.SGDeleteRule(ctx, "p1", "gdb", ruleID) }, ErrFirewallLockBusy, nil},
		{"busy: add by range", func(m, p string) bool { return m == "POST" && p == rules },
			func() error { return g.s.SGAddRule(ctx, "p1", "gdb", edited) }, ErrFirewallBusy, nil},
		{"busy: edit by range, the add", func(m, p string) bool { return m == "POST" && p == rules },
			func() error { return g.s.SGReplaceRule(ctx, "p1", "gdb", ruleID, edited) }, ErrFirewallBusy, nil},
		{"busy: delete", func(m, _ string) bool { return m == "DELETE" },
			func() error { return g.s.SGDeleteRule(ctx, "p1", "gdb", ruleID) }, ErrFirewallBusy, nil},
		{"busy: add by group, the rule", func(m, p string) bool { return m == "POST" && p == rules },
			func() error { return g.s.SGAddRule(ctx, "p1", "gdb", fromWeb()) }, ErrFirewallBusy,
			[]string{"POST /cluster/firewall/ipset", "POST /cluster/firewall/ipset/gweb-m"}},
		// Last: it leaves the new rule beside the old one.
		{"busy: edit by range, the delete", func(m, _ string) bool { return m == "DELETE" },
			func() error { return g.s.SGReplaceRule(ctx, "p1", "gdb", ruleID, edited) }, nil, []string{"POST " + rules}},
	} {
		lock := g.s.FirewallLock
		if g.busy = tt.busy; tt.busy == nil {
			g.s.FirewallLock = func(context.Context, string, time.Duration, time.Duration) (context.Context, func(), bool, error) {
				return nil, nil, false, nil
			}
		}
		g.writes = nil
		err := tt.do()
		g.s.FirewallLock, g.busy = lock, nil
		var ce *ConflictError
		if !errors.As(err, &ce) || (tt.want != nil && !errors.Is(err, tt.want)) ||
			(tt.want == nil && (errors.Is(err, ErrFirewallBusy) || errors.Is(err, ErrFirewallLockBusy))) {
			t.Errorf("%s: %v, want %v", tt.name, err, tt.want)
		}
		if !slices.Equal(g.writes, tt.made) {
			t.Errorf("%s: wrote %v, want %v", tt.name, g.writes, tt.made)
		}
	}
}
