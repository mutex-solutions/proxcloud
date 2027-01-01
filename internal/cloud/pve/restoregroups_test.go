package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// ownRule is a rule of the server's own, which no pass over its groups may change.
var ownRule = FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Enable: 1}

// restoreGroupsRig is VM 101 in the groups gwebwebw and gdbdbdbd, with an archive from the time when it was in gdbdbdbd,
// goldoldo (still there) and ggoneone (deleted since) and had a rule of its own.
func restoreGroupsRig(t *testing.T) *backupCluster {
	b := newBackupCluster(t)
	b.groups = []string{"gwebwebw", "gdbdbdbd", "goldoldo"}
	b.fw = []FirewallRule{groupRef("gwebwebw"), groupRef("gdbdbdbd")}
	b.archiveFW = []FirewallRule{groupRef("ggoneone"), groupRef("gdbdbdbd"), ownRule, groupRef("goldoldo")}
	return b
}

func restoreOld(b *backupCluster) error {
	_, err := b.s.RestoreServerBackup(context.Background(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes)
	return err
}

func TestSetServerGroupsKeepsMatchingRulesInPlace(t *testing.T) {
	drop := FirewallRule{Type: "in", Action: "DROP", Enable: 1}
	web, db, gone := groupRef("gwebwebw"), groupRef("gdbdbdbd"), groupRef("ggoneone")
	dbOff := db
	dbOff.Enable = 0
	for _, tc := range []struct {
		name                string
		rules, groups, want []FirewallRule
		writes              int
	}{
		{"obsolete", []FirewallRule{gone, drop, db, ownRule, gone}, []FirewallRule{db, gone}, []FirewallRule{drop, db, ownRule}, 2},
		{"missing", []FirewallRule{drop, db, ownRule}, []FirewallRule{web, db}, []FirewallRule{web, drop, db, ownRule}, 1},
		{"out of order", []FirewallRule{drop, db, web, ownRule}, []FirewallRule{web, db}, []FirewallRule{drop, web, db, ownRule}, 1},
		{"settings of a later group", []FirewallRule{drop, web, db}, []FirewallRule{web, dbOff}, []FirewallRule{drop, web, dbOff}, 1},
		{"settings of an earlier group", []FirewallRule{drop, dbOff, web}, []FirewallRule{db, web}, []FirewallRule{drop, db, web}, 1},
		{"missing after a retained one", []FirewallRule{drop, web, ownRule}, []FirewallRule{web, db}, []FirewallRule{drop, web, db, ownRule}, 2},
		{"a second copy", []FirewallRule{dbOff, drop, db}, []FirewallRule{db}, []FirewallRule{drop, db}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, s := newSandboxFake(t)
			fake.groups[web.Action], fake.groups[db.Action] = nil, nil
			vm := fake.addVM(101, "web", "pc-p1")
			vm.rules = tc.rules
			row := &ClusterResource{Node: "pve1", VMID: 101}
			if err := s.setServerGroups(t.Context(), row, tc.groups); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(vm.rules, tc.want) || len(fake.writes) != tc.writes {
				t.Fatalf("rules %+v, want %+v; writes %v, want %d", vm.rules, tc.want, fake.writes, tc.writes)
			}
			fake.writes = nil
			if err := s.setServerGroups(t.Context(), row, tc.groups); err != nil || len(fake.writes) != 0 {
				t.Fatalf("reconcile again: %v, writes %v", err, fake.writes)
			}
		})
	}
}

// A restore brings back the firewall file of the archive. Before the server starts, the file names the groups the server
// was in when the restore began, each only while the cluster holds it: a node applies no firewall change while a VM on it
// names a missing group, and a group the server has left opens its ports again. Rules that name no group stay as archived.
func TestRestoreKeepsTheGroupsOfTheServer(t *testing.T) {
	b := restoreGroupsRig(t)
	if err := restoreOld(b); err != nil || b.started != 1 {
		t.Fatalf("restore: %v, %d starts", err, b.started)
	}
	if want := []FirewallRule{groupRef("gwebwebw"), groupRef("gdbdbdbd"), ownRule}; !slices.Equal(b.startFW, want) {
		t.Fatalf("the server started with the rules %+v, want %+v", b.startFW, want)
	}

	// A group of the server that is deleted while the restore runs does not come back.
	b = restoreGroupsRig(t)
	b.requestHook = func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.Contains(r.URL.Path, "/tasks/") && b.restored != nil {
			b.groups = []string{"gdbdbdbd", "goldoldo"}
		}
		return false
	}
	if err := restoreOld(b); err != nil {
		t.Fatal(err)
	}
	if want := []FirewallRule{groupRef("gdbdbdbd"), ownRule}; !slices.Equal(b.startFW, want) {
		t.Fatalf("the server started with the rules %+v, want %+v", b.startFW, want)
	}
}

// A restore task that fails has written the archive's firewall file by then: it is put right as after a good one.
func TestFailedRestoreKeepsTheGroupsOfTheServer(t *testing.T) {
	b := restoreGroupsRig(t)
	b.requestHook = func(_ http.ResponseWriter, _ *http.Request) bool {
		if b.restored != nil {
			b.taskErr, b.cfg = "command failed", `{"memory":"128"}`
		}
		return false
	}
	wantConflict(t, restoreOld(b), "Restore a backup again")
	if want := []FirewallRule{groupRef("gwebwebw"), groupRef("gdbdbdbd"), ownRule}; !slices.Equal(b.fw, want) || b.started != 0 {
		t.Fatalf("after a failed restore: rules %+v, %d starts, want %+v and none", b.fw, b.started, want)
	}
}

// Proxmox writes the archive's firewall file as the task begins, and the disks can take hours: the file is put right
// while the task still runs.
func TestRunningRestoreKeepsTheGroupsOfTheServer(t *testing.T) {
	every := restoreGroupsEvery
	restoreGroupsEvery = 5 * time.Millisecond
	t.Cleanup(func() { restoreGroupsEvery = every })
	b := restoreGroupsRig(t)
	want := []FirewallRule{groupRef("gwebwebw"), groupRef("gdbdbdbd"), ownRule}
	polls := 0
	b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		if b.restored == nil || !strings.Contains(r.URL.Path, "/tasks/") {
			return false
		}
		// Report running at least once, even if the watcher repaired the rules before the first poll.
		if polls > 0 && slices.Equal(b.fw, want) {
			return false
		}
		if polls++; polls > 6 {
			t.Errorf("the task still runs and the rules are %+v, want %+v", b.fw, want)
			return false
		}
		fmt.Fprint(w, `{"data":{"status":"running"}}`)
		return true
	}
	if err := restoreOld(b); err != nil || polls == 0 {
		t.Fatalf("restore: %v, %d polls of a running task", err, polls)
	}
}

// A server whose groups cannot be set after a restore is not started, and one whose groups cannot be read before it is
// not restored.
func TestRestoreWithoutTheGroupsOfTheServer(t *testing.T) {
	b := restoreGroupsRig(t)
	b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/firewall/rules") {
			return false
		}
		http.Error(w, "no", http.StatusInternalServerError)
		return true
	}
	wantConflict(t, restoreOld(b), "security groups could not be set, so it is stopped")
	if b.started != 0 || namesGroup(b.fw, "ggoneone") {
		t.Fatalf("%d starts with the rules %+v", b.started, b.fw)
	}

	b = restoreGroupsRig(t)
	b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/firewall/rules") {
			return false
		}
		http.Error(w, "no", http.StatusInternalServerError)
		return true
	}
	if err := restoreOld(b); err == nil || b.restored != nil || b.stopped != 0 {
		t.Fatalf("restore with unread groups: %v, restored %v, %d stops", err, b.restored, b.stopped)
	}
}

// The groups of a server do not change from before a restore reads them until it has set them again, whatever the server's
// config says meanwhile: an edit in between would be answered with success and then undone.
func TestGroupsStayWhileARestoreRuns(t *testing.T) {
	b := restoreGroupsRig(t)
	ctx, tried := context.Background(), map[string]bool{}
	b.requestHook = func(_ http.ResponseWriter, r *http.Request) bool {
		at := ""
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/nodes/pve1/qemu"):
			at = "the groups are read, the restore not begun"
		case strings.Contains(r.URL.Path, "/tasks/") && b.restored != nil && b.started == 0:
			at = "the restore has ended, the groups are not set"
		}
		if at == "" || tried[at] {
			return false
		}
		tried[at] = true
		b.mu.Unlock()
		defer b.mu.Lock()
		wantConflict(t, b.s.DetachSecurityGroup(ctx, "p1", "101", "gwebwebw"), "being restored")
		wantConflict(t, b.s.AttachSecurityGroup(ctx, "p1", "101", "goldoldo"), "being restored")
		return false
	}
	if err := restoreOld(b); err != nil || len(tried) != 2 {
		t.Fatalf("restore: %v, edits tried %v", err, tried)
	}
	if want := []FirewallRule{groupRef("gwebwebw"), groupRef("gdbdbdbd"), ownRule}; !slices.Equal(b.fw, want) {
		t.Fatalf("rules %+v, want %+v", b.fw, want)
	}
	if err := b.s.DetachSecurityGroup(ctx, "p1", "101", "gwebwebw"); err != nil || namesGroup(b.fw, "gwebwebw") {
		t.Fatalf("detach after the restore: %v, rules %+v", err, b.fw)
	}
}

// A rule that names a group comes back as it was, not only its group: one switched off stays off, whether the archive has
// no such rule or one with other settings.
func TestRestoreKeepsTheSettingsOfGroupRules(t *testing.T) {
	b := restoreGroupsRig(t)
	b.groups = append(b.groups, "site-base")
	off := FirewallRule{Type: "group", Action: "site-base", Comment: "maintenance", Iface: "net0"}
	db := groupRef("gdbdbdbd")
	db.Enable = 0
	b.fw = []FirewallRule{off, db, groupRef("gwebwebw")}
	if err := restoreOld(b); err != nil {
		t.Fatal(err)
	}
	if want := []FirewallRule{off, db, groupRef("gwebwebw"), ownRule}; !slices.Equal(b.startFW, want) {
		t.Fatalf("the server started with the rules %+v, want %+v", b.startFW, want)
	}
}

// The sync takes a reference to a deleted group of the product out of a project's VM, whatever made it, and leaves the
// rest: other rules, groups with another form of name, VMs outside the project pools, and every reference while the
// cluster holds no group of the product (a lost firewall file).
func TestCheckFirewallDropsMissingGroups(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	fake.groups["gwebwebw"], fake.grpNote["gwebwebw"] = []FirewallRule{}, "st:p1:web"
	server := fake.addVM(201, "web", "pc-p1")
	server.rules = []FirewallRule{groupRef("ggoneone"), ownRule, groupRef("gwebwebw"), groupRef("ggoneone")}
	image := fake.addVM(202, "img", "pc-p2")
	image.template, image.rules = true, []FirewallRule{groupRef("ggoneone")}
	if reason, _, err := s.CheckFirewall(ctx); err != nil || reason != "" {
		t.Fatalf("after the repair: %q, %v", reason, err)
	}
	if want := []FirewallRule{ownRule, groupRef("gwebwebw")}; !slices.Equal(server.rules, want) || len(image.rules) != 0 {
		t.Fatalf("server %+v, image %+v", server.rules, image.rules)
	}

	foreign := fake.addVM(100, "owner-vm", "")
	foreign.rules = []FirewallRule{groupRef("ggoneone")}
	server.rules = []FirewallRule{groupRef("site-base")}
	fake.writes = nil
	unchanged := func(names ...string) {
		t.Helper()
		reason, _, err := s.CheckFirewall(ctx)
		if err != nil || len(fake.writes) != 0 {
			t.Fatalf("%v, wrote %v", err, fake.writes)
		}
		for _, name := range names {
			if !strings.Contains(reason, name) {
				t.Errorf("%q does not say %q", reason, name)
			}
		}
	}
	unchanged("VM 100 (owner-vm)", "VM 201 (web) names the security group site-base")

	server.rules = []FirewallRule{groupRef("gwebwebw")}
	delete(fake.groups, "gwebwebw")
	unchanged("VM 201 (web) names the security group gwebwebw")

	// A reference that cannot be deleted is still reported.
	fake.groups["gdbdbdbd"], fake.grpNote["gdbdbdbd"] = []FirewallRule{}, "st:p1:db"
	fake.fail = func(method, _ string) bool { return method == http.MethodDelete }
	unchanged("VM 201 (web) names the security group gwebwebw")

	// The lock of a group delete is held for the repair.
	fake.fail = nil
	s.FirewallLock = func(context.Context, string, time.Duration, time.Duration) (context.Context, func(), bool, error) {
		return nil, nil, false, errors.New("no lock")
	}
	unchanged("VM 201 (web) names the security group gwebwebw")
}

// A new server is a clone and carries its source's firewall file. None of the source's rules stay, a reference to a group
// that is gone included.
func TestNewServerNamesOnlyItsOwnGroups(t *testing.T) {
	fake, s := newSandboxFake(t)
	fake.groups["gwebwebw"], fake.grpNote["gwebwebw"] = []FirewallRule{}, "st:p1:web"
	vm := fake.addVM(210, "web", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant")
	vm.rules = []FirewallRule{groupRef("ggoneone"), ownRule}
	if err := s.newServerFirewall(context.Background(), CreateServerReq{ProjectID: "p1", SecurityGroups: []string{"gwebwebw"}}, "pve1", 210, "", ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(vm.rules, []FirewallRule{groupRef("gwebwebw")}) {
		t.Fatalf("rules %+v", vm.rules)
	}
}

// The archive's firewall file holds the outbound policy of its time too. RestoreEgress puts it right before the server
// starts, and a server where that failed is not started, also when the restore failed before it touched a disk.
func TestRestoreSetsTheOutboundPolicyBeforeTheStart(t *testing.T) {
	for _, tc := range []struct {
		name, taskErr, says string
		fails               bool
		starts              int
	}{
		{name: "restored", starts: 1},
		{name: "restored, not set", fails: true, says: "outbound filter could not be set, so it is stopped"},
		{name: "failed before the disks", taskErr: "storage 'old' does not exist", says: "failed before it changed anything", starts: 1},
		{name: "failed before the disks, not set", taskErr: "storage 'old' does not exist", fails: true, says: "Its disks are as they were, but its outbound filter could not be set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := restoreGroupsRig(t)
			b.requestHook = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/nodes/pve1/qemu") {
					b.taskErr = tc.taskErr
				}
				if strings.HasSuffix(r.URL.Path, "/status/start") {
					b.taskErr = ""
				}
				return false
			}
			calls := 0
			b.s.RestoreEgress = func(_ context.Context, vm *ClusterResource) error {
				calls++
				if vm.VMID != 101 || b.restored == nil || b.started != 0 {
					t.Errorf("set for VM %d, restored %v, %d starts", vm.VMID, b.restored != nil, b.started)
				}
				if tc.fails {
					return errors.New("no answer")
				}
				return nil
			}
			if err := restoreOld(b); tc.says != "" {
				wantConflict(t, err, tc.says)
			} else if err != nil {
				t.Fatal(err)
			}
			if calls != 1 || b.started != tc.starts {
				t.Fatalf("set %d times, %d starts, want 1 and %d", calls, b.started, tc.starts)
			}
		})
	}
}
