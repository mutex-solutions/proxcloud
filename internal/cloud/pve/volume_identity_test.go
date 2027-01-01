package pve

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

func uidProof() holderProof {
	const disk = "z:vm-101-disk-1"
	return holderProof{Kind: "move", Pool: "tp-p1", Slot: "unused0", TargetSlot: "unused1", Disk: disk,
		Source: holderVMIdentity{VMID: 101, Node: "pve1", UUID: "uuid=src", Disks: map[string]string{"unused0": disk}},
		Target: &holderVMIdentity{VMID: 900, Node: "pve1", UUID: "uuid=dst", Disks: map[string]string{}},
		Volume: &cloud.VolumeMove{RowID: "row", UID: "disk", Service: "svc", Project: "p1", Source: disk, VMID: 101, UUID: "src"}}
}

func TestVolumeUIDAllocationReceipt(t *testing.T) {
	before := map[string]string{"scsi0": "z:vm-101-disk-0,size=16G"}
	cfg := VMConfig{"scsi0": before["scsi0"], "scsi1": "vm-data:vm-101-disk-1,size=8G"}
	if id, ok := allocatedVolumeID(before, "scsi1", "vm-data:8", cfg); !ok || id != "vm-data:vm-101-disk-1" {
		t.Fatal(id, ok)
	}
	for _, bad := range []VMConfig{{"scsi0": before["scsi0"], "scsi1": before["scsi0"]}, {"scsi1": "z:vm-101-disk-2,size=8G"}, {"scsi0": before["scsi0"], "scsi1": "z:vm-101-disk-2,size=4G"}} {
		if id, ok := allocatedVolumeID(before, "scsi1", "z:8", bad); ok || id != "" {
			t.Fatalf("ambiguous receipt %v", bad)
		}
	}
}

func TestVolumeUIDMoveProof(t *testing.T) {
	p := uidProof()
	src, dst := VMConfig{"smbios1": "uuid=src"}, VMConfig{"smbios1": "uuid=dst", "unused1": "z:vm-900-disk-0"}
	if d, ok := movedDisk(p, src, dst, false); !ok || d.VolID != dst.Str("unused1") {
		t.Fatal(d, ok)
	}
	if _, ok := movedDisk(p, src, dst, true); ok {
		t.Fatal("failed task with effects cleared")
	}
	for key, value := range map[string]string{"smbios1": "uuid=reuse", "unused2": "z:vm-900-disk-1", "unused1": "other:vm-900-disk-0"} {
		bad := maps.Clone(dst)
		bad[key] = value
		if _, ok := movedDisk(p, src, bad, false); ok {
			t.Errorf("accepted %s=%s", key, value)
		}
	}
	src["unused0"] = p.Disk
	if _, ok := movedDisk(p, src, dst, false); ok {
		t.Fatal("source still present")
	}
	delete(dst, "unused1")
	if _, ok := movedDisk(p, src, dst, true); !ok {
		t.Fatal("failed with unchanged maps is a refusal")
	}
	p.Kind, p.Target, p.Params = "retype", nil, map[string]string{"storage": "fast"}
	src["unused0"] = "fast:vm-101-disk-3"
	if _, ok := movedDisk(p, src, nil, false); !ok {
		t.Fatal("exact retype refused")
	}
	src["unused1"] = "fast:vm-101-disk-4"
	if _, ok := movedDisk(p, src, nil, false); ok {
		t.Fatal("second candidate accepted")
	}
}

func TestVolumeUIDRestoreFence(t *testing.T) {
	b := newBackupCluster(t)
	b.s.FenceRestoreVolumes = func(context.Context, cloud.VolumeRestore, map[string]string) error { return cloud.ErrVolumeIdentity }
	_, err := b.s.RestoreServerBackup(t.Context(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes)
	wantConflict(t, err, "still moving")
	if b.restored != nil {
		t.Fatalf("restore dispatched with unverified disk: %v", b.restored)
	}
}

func TestVolumeUIDBind(t *testing.T) {
	p := uidProof()
	row := &cloud.CloudResource{UID: "disk", ID: "row", ExternalID: p.Disk, ProjectID: "p1", ServiceID: "svc", Data: map[string]any{"volume": map[string]any{"vmid": 101, "pveUUID": "src"}}}
	ctx := WithVolumeMoves(t.Context(), VolumeMoves{row.ExternalID: row})
	p.Volume = nil
	if err := bindVolumeMove(ctx, &p); err != nil || p.Volume == nil || p.Volume.UID != row.UID {
		t.Fatal(err, p.Volume)
	}
	p.Target.Disks[p.TargetSlot] = "occupied"
	if err := bindVolumeMove(ctx, &p); err == nil {
		t.Fatal("occupied destination")
	}
	delete(p.Target.Disks, p.TargetSlot)
	p.Source.UUID = "uuid=different"
	if err := bindVolumeMove(ctx, &p); err == nil {
		t.Fatal("reused VMID")
	}
}

func TestVolumeUIDTaskAndDelete(t *testing.T) {
	p := uidProof()
	if !validVolumeTask("UPID:pve1:0:0:0:qmmove:101-unused0>900-unused1:u:", p) {
		t.Fatal("matching task refused")
	}
	for _, up := range []UPID{"UPID:pve1:0:0:0:qmmove:101-unused0>900-unused2:u:", "UPID:pve1:0:0:0:qmconfig:101:u:", "UPID:pve2:0:0:0:qmmove:101:u:"} {
		if validVolumeTask(up, p) {
			t.Fatalf("accepted foreign task %s", up)
		}
	}
	p.Kind, p.Target, p.Volume.Delete, p.Delete = "config", nil, true, []string{"unused0"}
	if !validVolumeTask("UPID:pve1:0:0:0:qmconfig:101:u:", p) || validVolumeTask(moveUPID, p) {
		t.Fatal("delete task not pinned")
	}
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/pools/tp-p1":                 say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","node":"pve1","vmid":101}]}}`),
		"GET /api2/json/nodes/pve1/qemu/101/config":  say(`{"data":{"smbios1":"uuid=src"}}`),
		"GET /api2/json/nodes/pve1/qemu/101/pending": say(`{"data":[]}`),
	})
	s := Service{C: c, PoolPrefix: "tp-", ServiceID: "svc"}
	if row, ok, err := s.observeVolumeMove(t.Context(), p, false); err != nil || !ok || row != nil {
		t.Fatal(row, ok, err)
	}
	if _, ok, _ := s.observeVolumeMove(t.Context(), p, true); ok {
		t.Fatal("delete with failed task and changed disks was settled")
	}
}

type uidJournal struct {
	*memHolderStore
	got *cloud.CloudResource
}

func (m *uidJournal) Settle(ctx context.Context, x lock.Lease, op *HolderOperation, state string) error {
	m.got = op.volumeResult
	return m.memHolderStore.Settle(ctx, x, op, state)
}

func TestVolumeUIDRecoveryAfterToggle(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		m := &uidJournal{memHolderStore: newMemHolder()}
		p := uidProof()
		b, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		m.pending = &HolderOperation{ID: "existing", Scope: "pve-holders/svc/tp-p1"}
		if err = json.Unmarshal(b, &m.pending.Proof); err != nil {
			t.Fatal(err)
		}
		_, c := fakePVE(t, fakeRoutes{
			moveStatus:                   say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
			"GET /api2/json/pools/tp-p1": say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","node":"pve1","vmid":101},{"id":"qemu/900","type":"qemu","node":"pve1","vmid":900}]}}`),
			"GET /api2/json/nodes/pve1/qemu/101/config":  say(`{"data":{"smbios1":"uuid=src"}}`),
			"GET /api2/json/nodes/pve1/qemu/101/pending": say(`{"data":[]}`),
			"GET " + carrierPath + "/config":             say(`{"data":{"smbios1":"uuid=dst","unused1":"z:vm-900-disk-0,size=4G"}}`),
			"GET " + carrierPath + "/pending":            say(`{"data":[]}`),
		})
		s := &Service{C: c, PoolPrefix: "tp-", ServiceID: "svc", HolderOperations: m, HolderBudgets: smallHolderBudgets(), VolumeIdentity: !enabled}
		if err := s.PollHolderOperation(t.Context(), "p1", "existing"); err == nil || m.pending == nil {
			t.Fatal("missing UPID settled")
		}
		s.VolumeIdentity = enabled
		m.pending.UPID = UPID(moveUPID)
		m.now = m.now.Add(24 * time.Hour)
		if err := s.PollHolderOperation(t.Context(), "p1", "existing"); err != nil {
			t.Fatal(err)
		}
		if m.pending != nil || m.begins != 0 || m.got == nil || m.got.UID != "disk" || m.got.ExternalID != "z:vm-900-disk-0" {
			t.Fatalf("recovery: %+v, begins %d", m.got, m.begins)
		}
	}
}

// The repair after a restore writes only to the VM that the restore was of: a VM made since then under the same number keeps
// its tags. fakePVE answers every request with an error, so a write would show as another error.
func TestRestoreRepairLeavesAnotherVMAlone(t *testing.T) {
	_, c := fakePVE(t, fakeRoutes{})
	s := &Service{C: c, PoolPrefix: "tp-"}
	vm := &ClusterResource{Node: "pve1", VMID: 101, Status: "stopped"}
	cfg := VMConfig{"smbios1": "uuid=now", "tags": tagProtected}
	for _, expected := range []string{"", "before"} {
		if err := s.repairRestoredVM(t.Context(), vm, cfg, expected, "", true); !errors.Is(err, cloud.ErrVolumeIdentity) {
			t.Errorf("restore of %q, VM %q: %v", expected, vmConfigUUID(cfg), err)
		}
	}
	if err := s.repairRestoredVM(t.Context(), vm, cfg, "now", "", true); err == nil || errors.Is(err, cloud.ErrVolumeIdentity) {
		t.Errorf("the own VM was not written to: %v", err)
	}
}
