package pve

import (
	"context"
	"encoding/json"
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
