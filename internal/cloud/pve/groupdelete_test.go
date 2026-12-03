package pve

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// groupRef is the rule by which a VM's firewall names a security group.
func groupRef(id string) FirewallRule { return FirewallRule{Type: "group", Action: id, Enable: 1} }

func namesGroup(rules []FirewallRule, id string) bool {
	return slices.ContainsFunc(rules, func(r FirewallRule) bool { return r.Type == "group" && r.Action == id })
}

// No VM ever names a group that does not exist (spike V9: Proxmox deletes a referenced group with a 200, and the
// node of a VM that still names it applies no firewall change from then on). So a delete is refused while any VM of
// the project names the group, and the refusal names every one of them, the clone of an image build included.
func TestSecurityGroupDeleteRefusesWhileAVMNamesIt(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	id, err := s.CreateSecurityGroup(ctx, "p1", "app")
	if err != nil {
		t.Fatal(err)
	}
	own := FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Enable: 1}
	web := fake.addVM(201, "web", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant")
	db := fake.addVM(202, "db", "pc-p1", "virtio=BC:24:11:00:00:02,bridge=vtenant")
	fake.addVM(203, "cache", "pc-p1", "virtio=BC:24:11:00:00:03,bridge=vtenant")
	build := fake.addVM(204, imageBuildPrefix+"img1", "pc-p1", "virtio=BC:24:11:00:00:04,bridge=vtenant")
	web.rules = []FirewallRule{groupRef(id)}
	db.rules = []FirewallRule{own, groupRef(id)}
	build.rules = []FirewallRule{groupRef(id)}
	fake.writes = nil

	var ce *ConflictError
	err = s.DeleteSecurityGroup(ctx, "p1", id)
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, "in use by servers ") {
		t.Fatalf("delete of a group three VMs name: %v, want a 409 naming them", err)
	}
	for _, name := range []string{"web", "db", imageBuildPrefix + "img1"} {
		if !strings.Contains(ce.Msg, name) {
			t.Errorf("the refusal %q does not name %s", ce.Msg, name)
		}
	}
	if strings.Contains(ce.Msg, "cache") {
		t.Errorf("the refusal %q names a server that does not use the group", ce.Msg)
	}
	if _, ok := fake.groups[id]; !ok || len(fake.writes) != 0 {
		t.Fatalf("a refused delete wrote %v, group still there: %v", fake.writes, ok)
	}

	// One left: named alone.
	web.rules, build.rules = nil, nil
	if err := s.DeleteSecurityGroup(ctx, "p1", id); !errors.As(err, &ce) || !strings.Contains(ce.Msg, "in use by server db.") {
		t.Fatalf("delete of a group one server names: %v", err)
	}

	// A VM that cannot be read may name it: refused, nothing written.
	db.rules = []FirewallRule{own}
	down := fake.addVM(205, "far", "pc-p1", "virtio=BC:24:11:00:00:05,bridge=vtenant")
	down.node = "pve2"
	if err := s.DeleteSecurityGroup(ctx, "p1", id); !errors.As(err, &ce) || len(fake.writes) != 0 {
		t.Fatalf("delete with a VM on a down node: %v, wrote %v", err, fake.writes)
	}

	// None names it: deleted, and the servers keep their own rules.
	down.node = ""
	if err := s.DeleteSecurityGroup(ctx, "p1", id); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.groups[id]; ok || !slices.Equal(db.rules, []FirewallRule{own}) {
		t.Fatalf("after the delete: group there %v, db's rules %+v", ok, db.rules)
	}
}

// An attach and a delete of the same group, side by side: one wins, never both, and the server never names a group
// that is gone. Both take the group lock, so the delete's read of who uses the group and its delete cannot have an
// attach between them. Without the lock about half the rounds end with the server naming a deleted group.
func TestSecurityGroupAttachAndDeleteNeverBothWin(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	web := fake.addVM(201, "web", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant,firewall=1")
	attachWon, deleteWon := 0, 0
	for round := range 200 {
		id, err := s.CreateSecurityGroup(ctx, "p1", "app")
		if err != nil {
			t.Fatal(err)
		}
		// Each starts after a jitter of its own, so both orders and every overlap come up.
		var aerr, derr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		run := func(f func()) {
			wg.Add(1)
			jitter := time.Duration(rand.IntN(600)) * time.Microsecond
			go func() { defer wg.Done(); <-start; time.Sleep(jitter); f() }()
		}
		run(func() { aerr = s.AttachSecurityGroup(ctx, "p1", "201", id) })
		run(func() { derr = s.DeleteSecurityGroup(ctx, "p1", id) })
		close(start)
		wg.Wait()
		fake.mu.Lock()
		_, exists := fake.groups[id]
		named := namesGroup(web.rules, id)
		web.rules = nil
		delete(fake.groups, id)
		fake.mu.Unlock()
		var ce *ConflictError
		switch {
		case named && !exists:
			t.Fatalf("round %d: the server names a group that is gone (attach %v, delete %v)", round, aerr, derr)
		case aerr == nil && derr == nil:
			t.Fatalf("round %d: the attach and the delete both won", round)
		case aerr == nil && errors.As(derr, &ce) && named && exists:
			attachWon++
		case derr == nil && !named && !exists:
			deleteWon++
		default:
			t.Fatalf("round %d: attach %v, delete %v, named %v, group there %v", round, aerr, derr, named, exists)
		}
	}
	t.Logf("attach first %d, delete first %d", attachWon, deleteWon)
}

// Rule A4's teardown order: every reference a VM of the project holds to one of its groups, then the groups' rules,
// then the groups. A VM's own rules and another project's group and references are left alone, and a VM that
// cannot be read stops it before anything is written.
func TestProjectTeardownTakesEveryReferenceBeforeAGroup(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	var ids []string
	for _, name := range []string{"web", "db"} {
		id, err := s.CreateSecurityGroup(ctx, "p1", name)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	other, err := s.CreateSecurityGroup(ctx, "p2", "web")
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{"80", "443"} {
		if err := s.SGAddRule(ctx, "p1", ids[0], FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: port}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SGAddRule(ctx, "p1", ids[1], FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "5432"}); err != nil {
		t.Fatal(err)
	}
	own := FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Enable: 1}
	vm := fake.addVM(201, "web", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant")
	vm.rules = []FirewallRule{groupRef(ids[0]), own, groupRef(ids[1])}
	neighbour := fake.addVM(301, "web", "pc-p2", "virtio=BC:24:11:00:00:02,bridge=vtenant")
	neighbour.rules = []FirewallRule{groupRef(other)}

	down := fake.addVM(202, "far", "pc-p1", "virtio=BC:24:11:00:00:03,bridge=vtenant")
	down.node = "pve2"
	fake.writes = nil
	var ce *ConflictError
	if err := s.DeleteProjectSecurityGroups(ctx, "p1"); !errors.As(err, &ce) || len(fake.writes) != 0 {
		t.Fatalf("teardown with a VM on a down node: %v, wrote %v", err, fake.writes)
	}
	delete(fake.vms, 202)

	if err := s.DeleteProjectSecurityGroups(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	// 0 = a VM's reference, 1 = a group's rule, 2 = a group; the writes must never go back to a lower step.
	step := func(w string) int {
		switch {
		case strings.Contains(w, "/qemu/"):
			return 0
		case strings.Count(strings.TrimPrefix(w, "DELETE /cluster/firewall/groups/"), "/") == 1:
			return 1
		default:
			return 2
		}
	}
	var steps []int
	for _, w := range fake.writes {
		steps = append(steps, step(w))
	}
	if !slices.Equal(steps, []int{0, 0, 1, 1, 1, 2, 2}) {
		t.Fatalf("teardown wrote %v, want both references, then the three rules, then the two groups", fake.writes)
	}
	if !slices.Equal(vm.rules, []FirewallRule{own}) || !slices.Equal(neighbour.rules, []FirewallRule{groupRef(other)}) {
		t.Fatalf("after teardown: the server holds %+v, the other project's server %+v", vm.rules, neighbour.rules)
	}
	if _, ok := fake.groups[other]; !ok || len(fake.groups) != 1 {
		t.Fatalf("after teardown the groups are %v, want the other project's alone", fake.groups)
	}
}

// A server's create references its groups only once they are all still there, under the lock a delete takes: a
// group deleted while the clone ran refuses the create, and the new VM names nothing that is gone.
func TestServerCreateRefusesAGroupDeletedMeanwhile(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	fake.addVM(9000, "tpl", "pc-templates", "virtio=BC:24:11:00:00:09,bridge=vtenant")
	id, err := s.CreateSecurityGroup(ctx, "p1", "app")
	if err != nil {
		t.Fatal(err)
	}
	fake.onClone = func() { delete(fake.groups, id) }
	_, err = s.CreateServer(ctx, CreateServerReq{ProjectID: "p1", Name: "web", TemplateVMID: 9000, TemplateNode: "pve1",
		Spec: ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, SecurityGroups: []string{id}})
	var ce *ConflictError
	if !errors.As(err, &ce) || !strings.Contains(ce.Msg, id+" was deleted while the server was being created") {
		t.Fatalf("create with a group deleted during the clone: %v, want a 409 naming the group", err)
	}
	for vmid, vm := range fake.vms {
		if namesGroup(vm.rules, id) {
			t.Fatalf("VM %d names the deleted group %s", vmid, id)
		}
	}
}

// The sync's pass that puts a worker behind its cluster's group, beside "Remove the worker firewall" (which takes
// the group off the workers and deletes it): the worker never ends naming a group that is gone. The pass references
// the group under the group lock and only while it is there; the remove holds that lock from its read to its delete.
func TestWorkerPassAndRemoveNeverLeaveAMissingGroup(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	f := testWorkerFirewall()
	w := fake.addVM(201, f.ClusterID+"-default-pve1-abc", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant,firewall=1")
	w.tags = "proxcloud;" + WorkerTagPrefix + f.ClusterID
	passFirst, removeFirst := 0, 0
	for round := range 150 {
		group, err := s.EnsureWorkerGroup(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		var perr, rerr error
		var wg sync.WaitGroup
		start := make(chan struct{})
		// The pass reads the worker for a while before it references the group, and the remove takes the lock first
		// thing: the remove's longer jitter lets the pass win some rounds.
		run := func(maxJitter int, fn func()) {
			wg.Add(1)
			jitter := time.Duration(rand.IntN(maxJitter)) * time.Microsecond
			go func() { defer wg.Done(); <-start; time.Sleep(jitter); fn() }()
		}
		run(600, func() { _, perr = s.SecureClusterWorkers(ctx, "p1", f.ClusterID, group, workerAddrs(f)) })
		run(4000, func() { rerr = s.UnsecureClusterWorkers(ctx, "p1", f.ClusterID) })
		close(start)
		wg.Wait()
		fake.mu.Lock()
		_, exists := fake.groups[group]
		named := namesGroup(w.rules, group)
		w.rules = nil
		delete(fake.groups, group)
		fake.mu.Unlock()
		if rerr != nil {
			t.Fatalf("round %d: remove: %v", round, rerr)
		}
		switch {
		case named && !exists:
			t.Fatalf("round %d: the worker names a group that is gone (pass %v)", round, perr)
		case perr == nil:
			passFirst++
		default:
			removeFirst++
		}
	}
	t.Logf("pass first %d, remove first %d", passFirst, removeFirst)
}

// The cluster's release deletes its group once the workers are gone. A worker still there and naming it keeps the
// group (409): deleted, it would stop the firewall of that worker's node.
func TestWorkerGroupReleaseKeepsAGroupAWorkerStillNames(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	f := testWorkerFirewall()
	group, err := s.EnsureWorkerGroup(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	w := fake.addVM(201, f.ClusterID+"-default-pve1-abc", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant,firewall=1")
	w.tags = "proxcloud;" + WorkerTagPrefix + f.ClusterID
	w.rules = []FirewallRule{groupRef(group)}
	fake.writes = nil
	var ce *ConflictError
	if err := s.DeleteWorkerGroup(ctx, "p1", f.ClusterID); !errors.As(err, &ce) || !strings.Contains(ce.Msg, w.name) {
		t.Fatalf("release with a worker naming the group: %v, want a 409 naming it", err)
	}
	if _, ok := fake.groups[group]; !ok || len(fake.writes) != 0 {
		t.Fatalf("the group must stay untouched: there %v, wrote %v", ok, fake.writes)
	}
	delete(fake.vms, 201)
	if err := s.DeleteWorkerGroup(ctx, "p1", f.ClusterID); err != nil || len(fake.groups) != 0 {
		t.Fatalf("release once the worker is gone: %v, groups %v", err, fake.groups)
	}
}
