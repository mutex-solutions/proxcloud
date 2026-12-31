package pve

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

const snapshotRefusal = "Can't move disk used by a snapshot to another VM"

// dies answers as Proxmox does when an API handler dies before it starts a worker: a 500 whose status line is the text,
// with no errors map.
func dies(text string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		defer conn.Close()
		fmt.Fprintf(buf, "HTTP/1.1 500 %s\r\nContent-Type: application/json\r\nContent-Length: 13\r\nConnection: close\r\n\r\n{\"data\":null}", text)
		_ = buf.Flush()
	}
}

// refusalCluster is the project's VMs 101, with the detached volume of cfgSharedUnused, and 102, with the journal.
func refusalCluster(t *testing.T, over fakeRoutes) (*Service, *memHolderStore, map[string][]url.Values) {
	t.Helper()
	m, writes := newMemHolder(), map[string][]url.Values{}
	s := volCluster(t, cfgSharedUnused, writes, fakeRoutes{
		"GET /api2/json/pools/tp-p1":                 say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","node":"pve1","vmid":101},{"id":"qemu/102","type":"qemu","node":"pve1","vmid":102}]}}`),
		"GET /api2/json/nodes/pve1/qemu/101/config":  say(`{"data":{"smbios1":"uuid=source","scsi0":"local-zfs:vm-101-disk-0,size=10G","unused0":"` + sharedDisk + `"}}`),
		"GET /api2/json/nodes/pve1/qemu/101/pending": say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/qemu/102/config":  say(`{"data":{"smbios1":"uuid=target","scsi0":"local-zfs:vm-102-disk-0,size=10G"}}`),
		"GET /api2/json/nodes/pve1/qemu/102/pending": say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/tasks":            say(`{"data":[]}`),
	}, over)
	s.ServiceID, s.HolderOperations, s.HolderBudgets = "svc", m, smallHolderBudgets()
	return s, m, writes
}

// The snapshot can come between the check and the move: Proxmox's refusal then settles the journal row.
func TestMoveRefusedForASnapshotHoldsNoProject(t *testing.T) {
	s, m, _ := refusalCluster(t, fakeRoutes{movePath: dies(snapshotRefusal)})
	_, err := s.AttachVolume(t.Context(), "p1", 101, sharedDisk, "102")
	wantConflict(t, err, "Delete the snapshot first")
	if m.begins != 1 || m.pending != nil || m.settled != "REFUSED" {
		t.Fatalf("begins=%d pending=%+v settled=%q", m.begins, m.pending, m.settled)
	}
}

func snapshotOf(config string) fakeRoutes {
	return fakeRoutes{
		"GET /api2/json/nodes/pve1/qemu/101/snapshot":               say(`{"data":[{"name":"before","snaptime":1},{"name":"current","parent":"before"}]}`),
		"GET /api2/json/nodes/pve1/qemu/101/snapshot/before/config": say(`{"data":` + config + `}`),
	}
}

func TestAttachAsksForTheSnapshotsFirst(t *testing.T) {
	s, m, writes := refusalCluster(t, snapshotOf(`{"scsi0":"local-zfs:vm-101-disk-0,size=10G","scsi1":"`+sharedDisk+`,size=4G"}`))
	_, err := s.AttachVolume(t.Context(), "p1", 101, sharedDisk, "102")
	wantConflict(t, err, "Delete the server's snapshots first")
	if m.begins != 0 || len(writes) != 0 {
		t.Fatalf("begins=%d writes=%v", m.begins, writes)
	}
	// A snapshot from before the volume was there holds nothing of it.
	s, _, writes = refusalCluster(t, snapshotOf(`{"scsi0":"local-zfs:vm-101-disk-0,size=10G"}`))
	s.HolderOperations = nil
	if _, err := s.AttachVolume(t.Context(), "p1", 101, sharedDisk, "102"); err != nil || len(writes["move"]) != 1 {
		t.Fatalf("err=%v writes=%v", err, writes)
	}
}

// A delete that keeps the volumes stopped the server and detached the disk before Proxmox refused the move.
func TestRetireAsksForTheSnapshotsFirst(t *testing.T) {
	for _, journal := range []bool{true, false} {
		routes := snapshotOf(`{"scsi0":"local-zfs:vm-101-disk-0,size=10G","scsi1":"local-zfs:vm-101-disk-1,size=20G"}`)
		touched := []string{}
		for _, p := range []string{"DELETE /api2/json/cluster/ha/resources/vm:101", "POST /api2/json/nodes/pve1/qemu/101/status/stop", "DELETE /api2/json/nodes/pve1/qemu/101"} {
			routes[p] = func(http.ResponseWriter, *http.Request) { touched = append(touched, p) }
		}
		routes["GET /api2/json/nodes/pve1/qemu/101/config"] = say(`{"data":{"smbios1":"uuid=source","tags":"pc-protected","scsi0":"local-zfs:vm-101-disk-0,size=10G","scsi1":"local-zfs:vm-101-disk-1,size=20G"}}`)
		s, m, writes := refusalCluster(t, routes)
		if !journal {
			s.HolderOperations = nil
		}
		kept, err := s.RetireServer(t.Context(), "p1", "101", "", true)
		wantConflict(t, err, "Delete the server's snapshots first")
		if len(kept) != 0 || len(writes) != 0 || len(touched) != 0 || m.pending != nil {
			t.Fatalf("journal=%v kept=%v writes=%v touched=%v pending=%v", journal, kept, writes, touched, m.pending)
		}
	}
}

func TestSynchronousRefusals(t *testing.T) {
	for _, text := range []string{
		snapshotRefusal,
		"Can't move disks from protected VMs - protection mode enabled",
		"Both VMs need to be on the same node (pve1 != pve2)",
		"Target disk key 'scsi1' is already in use for VM '102'",
		"Disk 'unused0' for VM '101' does not exist",
		"disk 'unused0' does not exist",
		"Storage does not support moving of this disk to another VM",
		"Cannot move disk to a replicated VM. Storage does not support replication!",
		"VM 101: detected modified configuration - file changed by other user? Try again.",
		"checksum mismatch (file change by other user?)",
		"Configuration file 'nodes/pve1/qemu-server/101.conf' does not exist",
		"cannot add non-replicatable volume to a replicated VM",
		"can't remove VM 101 - protection mode enabled",
		"VM 101 is running - destroy failed",
		"unable to destroy VM 101 - cfs-lock 'file-used-guest-ids_list' error: got lock request timeout",
		"storage 'nas' is not available on node 'pve2'",
		"cluster not ready - no quorum?",
		"cfs-lock 'file-replication_cfg' error: got lock request timeout",
		"delete resource failed: cfs-lock 'domain-ha' error: no quorum!",
		"no such job '101-0'",
		"VM is locked (backup)",
	} {
		if err := error(&APIError{Status: 500, Message: text}); !holderRefused(err) || !taskRefused(err) {
			t.Errorf("not taken as a refusal: %s", text)
		}
	}
	// The worker may be there: nothing is known.
	for _, err := range []error{
		&APIError{Status: 500, Message: "Internal Server Error"},
		&APIError{Status: 500, Message: "got no worker upid - start worker failed"},
		&APIError{Status: 500, Message: "starting worker failed: " + snapshotRefusal},
		&APIError{Status: 596, Message: "Connection timed out"},
		&APIError{Status: 502, Message: snapshotRefusal},
		errors.New(snapshotRefusal),
	} {
		if holderRefused(err) {
			t.Errorf("taken as a refusal: %v", err)
		}
	}
}

// A project that is held already by a refusal the portal did not know gets out with its next volume action, or with the
// operator's poll, once Proxmox shows that nothing runs and nothing changed.
func TestUnstartedOperationSettlesByProof(t *testing.T) {
	const vm = "GET /api2/json/nodes/pve1/qemu/101/"
	move := func() holderProof {
		return holderProof{Kind: "move", Pool: "tp-p1", Slot: "unused0", TargetSlot: "scsi1", Disk: sharedDisk,
			Source: holderVMIdentity{Node: "pve1", VMID: 101, UUID: "uuid=source", Disks: map[string]string{"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused0": sharedDisk}},
			Target: &holderVMIdentity{Node: "pve1", VMID: 102, UUID: "uuid=target", Disks: map[string]string{"scsi0": "local-zfs:vm-102-disk-0,size=10G"}}}
	}
	create := func() holderProof {
		return holderProof{Kind: "create", Pool: "tp-p1", Source: holderVMIdentity{Node: "pve1", VMID: 900, UUID: "uuid=holder"}}
	}
	migrate := func() holderProof {
		p := move()
		p.Kind, p.Target = "migrate", &holderVMIdentity{Node: "pve2", VMID: 101, UUID: "uuid=source"}
		return p
	}
	for _, tc := range []struct {
		name   string
		proof  func() holderProof
		age    time.Duration
		routes fakeRoutes
		free   bool
	}{
		{name: "refused move", proof: move, age: time.Hour, free: true},
		{name: "refused migration", proof: migrate, age: time.Hour, free: true},
		{name: "refused create", proof: create, age: time.Hour, free: true},
		{name: "a request that can still be on its way", proof: move, age: time.Minute},
		{name: "a task runs on the VM", proof: move, age: time.Hour, routes: fakeRoutes{"GET /api2/json/nodes/pve1/tasks": say(`{"data":[{"id":"101-unused0>102-scsi1","type":"qmmove","node":"pve1"}]}`)}},
		{name: "the task list is unreadable", proof: move, age: time.Hour, routes: fakeRoutes{"GET /api2/json/nodes/pve1/tasks": refuse}},
		{name: "the VM is locked", proof: move, age: time.Hour, routes: fakeRoutes{vm + "config": say(`{"data":{"smbios1":"uuid=source","lock":"migrate","scsi0":"local-zfs:vm-101-disk-0,size=10G","unused0":"` + sharedDisk + `"}}`)}},
		{name: "the disk left the source", proof: move, age: time.Hour, routes: fakeRoutes{vm + "config": say(`{"data":{"smbios1":"uuid=source","scsi0":"local-zfs:vm-101-disk-0,size=10G"}}`)}},
		{name: "the target has a new disk", proof: move, age: time.Hour, routes: fakeRoutes{"GET /api2/json/nodes/pve1/qemu/102/config": say(`{"data":{"smbios1":"uuid=target","scsi0":"local-zfs:vm-102-disk-0,size=10G","scsi1":"nas:102/vm-102-disk-1.raw"}}`)}},
		{name: "another VM has the number", proof: move, age: time.Hour, routes: fakeRoutes{vm + "config": say(`{"data":{"smbios1":"uuid=other","scsi0":"local-zfs:vm-101-disk-0,size=10G","unused0":"` + sharedDisk + `"}}`)}},
		{name: "the create made its VM", proof: create, age: time.Hour, routes: fakeRoutes{
			"GET /api2/json/pools/tp-p1":      say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/900","type":"qemu","node":"pve1","vmid":900}]}}`),
			"GET " + carrierPath + "/config":  say(`{"data":{"smbios1":"uuid=holder"}}`),
			"GET " + carrierPath + "/pending": say(`{"data":[]}`)}},
		{name: "a refused create, its number another VM's now", proof: create, age: time.Hour, free: true, routes: fakeRoutes{
			"GET /api2/json/pools/tp-p1":      say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/900","type":"qemu","node":"pve1","vmid":900}]}}`),
			"GET " + carrierPath + "/config":  say(`{"data":{"smbios1":"uuid=other"}}`),
			"GET " + carrierPath + "/pending": say(`{"data":[]}`)}},
	} {
		for _, by := range []string{"poll", "action"} {
			t.Run(tc.name+"/"+by, func(t *testing.T) {
				s, m, writes := refusalCluster(t, tc.routes)
				m.pending = &HolderOperation{ID: "held", Scope: "pve-holders/svc/tp-p1", State: "DISPATCHING", Proof: tc.proof(), CreatedAt: time.Now().Add(-tc.age)}
				var err error
				if by == "poll" {
					err = s.PollHolderOperation(t.Context(), "p1", "held")
					if (err == nil) != tc.free {
						t.Fatalf("poll: %v", err)
					}
				} else {
					// The action that finds it is not sent: the customer looks at the volumes again first.
					err = s.DetachVolume(t.Context(), "p1", 101, sharedDisk)
					if err == nil {
						t.Fatal("the action went on")
					}
				}
				if (m.pending == nil) != tc.free || len(writes) != 0 || m.begins != 0 || tc.free && m.settled != "REFUSED" {
					t.Fatalf("pending=%+v settled=%q writes=%v err=%v", m.pending, m.settled, writes, err)
				}
			})
		}
	}
}

// A failed migration leaves the carrier on its node, where the read back has to look for it.
func TestFailedMigrationSettles(t *testing.T) {
	s, m, _ := refusalCluster(t, fakeRoutes{moveStatus: say(`{"data":{"status":"stopped","exitstatus":"migration aborted"}}`)})
	disks := map[string]string{"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused0": sharedDisk}
	m.pending = &HolderOperation{ID: "held", Scope: "pve-holders/svc/tp-p1", UPID: moveUPID, CreatedAt: time.Now(), Proof: holderProof{Kind: "migrate", Pool: "tp-p1",
		Source: holderVMIdentity{Node: "pve1", VMID: 101, UUID: "uuid=source", Disks: disks}, Target: &holderVMIdentity{Node: "pve2", VMID: 101, UUID: "uuid=source", Disks: disks}}}
	if err := s.PollHolderOperation(t.Context(), "p1", "held"); err != nil || m.pending != nil || m.settled != "FAILED" {
		t.Fatalf("err=%v pending=%+v settled=%q", err, m.pending, m.settled)
	}
}

// Proxmox removed the VM and could not free one disk. The pool-scoped token cannot read the VM any more.
func TestDeleteThatEndsWithWarningsSettles(t *testing.T) {
	const status = "GET /api2/json/nodes/pve1/tasks/UPID:pve1:0:0:0:qmdestroy:101:u:/status"
	s, m, deletes := fencedCluster(t, fakeRoutes{status: say(`{"data":{"status":"stopped","exitstatus":"WARNINGS: 1"}}`)})
	if err := s.DeleteServer(t.Context(), "p1", "101"); err != nil {
		t.Fatal(err)
	}
	if *deletes != 1 || m.pending != nil || m.settled != "SUCCEEDED" {
		t.Fatalf("deletes=%d pending=%+v settled=%q", *deletes, m.pending, m.settled)
	}
}

func TestTaskWithWarningsDidItsWork(t *testing.T) {
	for exit, ok := range map[string]bool{"OK": true, "WARNINGS: 1": true, "WARNINGS: 12": true, "WARNINGS: ": false, "WARNINGS: 1 more": false, "x WARNINGS: 1": false, "boom": false, "": false} {
		if TaskOK(exit) != ok {
			t.Errorf("TaskOK(%q) = %v", exit, !ok)
		}
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]string{"status": "stopped", "exitstatus": "WARNINGS: 2"}})
	s, _, _ := refusalCluster(t, fakeRoutes{moveStatus: say(string(body))})
	warned, err := s.C.WaitTaskWarned(t.Context(), moveUPID)
	if !warned || err != nil || s.C.WaitTask(t.Context(), moveUPID) != nil {
		t.Fatalf("warned=%v err=%v", warned, err)
	}
	if r := s.C.WaitTaskBounded(t.Context(), moveUPID, time.Second); r.Outcome != TaskSucceeded || r.Err != nil || r.ExitStatus != "WARNINGS: 2" {
		t.Fatalf("%+v", r)
	}
	// A start with the warning about an old EFI disk: the server runs.
	if fault, err := s.FollowPowerTask(t.Context(), "p1", "101", moveUPID, "START"); fault != "" || err != nil {
		t.Fatalf("fault=%q err=%v", fault, err)
	}
}
