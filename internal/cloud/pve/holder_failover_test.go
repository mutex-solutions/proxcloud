package pve

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// The node of a protected server dies during a volume change, HA starts the server on pve2, and the node comes back. The
// operation settles by what the server's config says there, with the same identity and the same disks as anywhere.
func TestHolderOperationSettlesAfterAFailover(t *testing.T) {
	const (
		boot    = "local-zfs:vm-101-disk-0,size=10G"
		data    = "nas:101/vm-101-disk-1.raw"
		retyped = "fast:101/vm-101-disk-2.raw"
		ended   = `{"data":{"status":"stopped","exitstatus":"unexpected status"}}`
		good    = `{"data":{"status":"stopped","exitstatus":"OK"}}`
		target  = `{"smbios1":"uuid=target","scsi0":"local-zfs:vm-102-disk-0,size=10G"}`
	)
	config := func(uuid, disk string) string {
		return `{"smbios1":"uuid=` + uuid + `","name":"a","scsi0":"` + boot + `","scsi1":"` + disk + `"}`
	}
	retype := func(tracked bool) holderProof {
		p := holderProof{Kind: "retype", Pool: "tp-p1", Slot: "scsi1", Disk: data, Params: map[string]string{"storage": "fast"},
			Source: holderVMIdentity{Node: "pve1", VMID: 101, UUID: "uuid=source", Disks: map[string]string{"scsi0": boot, "scsi1": data + ",size=20G"}}}
		if tracked {
			p.Volume = &cloud.VolumeMove{RowID: "row", UID: "disk", Service: "svc", Project: "p1", Source: data, VMID: 101, UUID: "source"}
		}
		return p
	}
	as := func(change func(*holderProof)) holderProof {
		p := retype(false)
		change(&p)
		return p
	}
	same := config("source", data+",size=20G")
	for _, tc := range []struct {
		name    string
		proof   holderProof
		task    string // "" = the operation has no task ID
		at101   string // the config on pve2
		settled string // "" = stays open
		moved   bool
	}{
		{name: "type change", proof: retype(true), task: ended, at101: same, settled: "FAILED"},
		{name: "type change of a volume without identity", proof: retype(false), task: ended, at101: same, settled: "FAILED"},
		{name: "type change without a task", proof: retype(true), at101: same, settled: "REFUSED"},
		{name: "type change without a task or identity", proof: retype(false), at101: same, settled: "REFUSED"},
		{name: "type change that was done", proof: retype(true), task: good, at101: config("source", retyped+",size=20G"), settled: "SUCCEEDED", moved: true},
		{name: "node died after the config had the new disk", proof: retype(true), task: ended, at101: config("source", retyped+",size=20G"), settled: "SUCCEEDED", moved: true},
		{name: "resize", proof: as(func(p *holderProof) { p.Kind, p.Params = "resize", map[string]string{"size": "30"} }), task: ended, at101: same, settled: "FAILED"},
		{name: "config", proof: as(func(p *holderProof) { p.Kind, p.Params = "config", map[string]string{"name": "a"} }), task: good, at101: same, settled: "SUCCEEDED"},
		{name: "move to a server that failed over too", proof: as(func(p *holderProof) {
			p.Kind, p.Params, p.TargetSlot = "move", nil, "scsi1"
			p.Target = &holderVMIdentity{Node: "pve1", VMID: 102, UUID: "uuid=target", Disks: map[string]string{"scsi0": "local-zfs:vm-102-disk-0,size=10G"}}
		}), task: ended, at101: same, settled: "FAILED"},

		{name: "another VM has the number", proof: retype(true), task: ended, at101: config("other", data+",size=20G")},
		{name: "another VM has the number, without identity or task", proof: retype(false), at101: config("other", data+",size=20G")},
		{name: "another disk is in the slot", proof: retype(true), task: ended, at101: config("source", "nas:101/vm-101-disk-7.raw,size=20G")},
		{name: "the task still runs", proof: retype(true), task: `{"data":{"status":"running"}}`, at101: same},
		{name: "a migration is proved on its own nodes", proof: as(func(p *holderProof) {
			p.Kind, p.Target = "migrate", &holderVMIdentity{Node: "pve3", VMID: 101, UUID: "uuid=source"}
		}), task: ended, at101: same},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, m, writes := refusalCluster(t, fakeRoutes{
				"GET /api2/json/pools/tp-p1":                 say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","node":"pve2","vmid":101},{"id":"qemu/102","type":"qemu","node":"pve2","vmid":102}]}}`),
				"GET /api2/json/nodes/pve2/qemu/101/config":  say(`{"data":` + tc.at101 + `}`),
				"GET /api2/json/nodes/pve2/qemu/101/pending": say(`{"data":[]}`),
				"GET /api2/json/nodes/pve2/qemu/102/config":  say(`{"data":` + target + `}`),
				"GET /api2/json/nodes/pve2/qemu/102/pending": say(`{"data":[]}`),
				moveStatus: say(tc.task),
			})
			recorded, err := json.Marshal(tc.proof)
			if err != nil {
				t.Fatal(err)
			}
			m.pending = &HolderOperation{ID: "held", Scope: "pve-holders/svc/tp-p1", State: "DISPATCHING", Proof: tc.proof, CreatedAt: time.Now().Add(-time.Hour)}
			if tc.task != "" {
				m.pending.UPID, m.pending.State = moveUPID, "OBSERVING"
			}
			if tc.settled != "" {
				s.HolderBudgets = roomyHolderBudgets()
				err = s.SettleHolderOperation(t.Context(), "p1") // as the sync does
			} else {
				err = s.PollHolderOperation(t.Context(), "p1", "held")
			}
			if (err == nil) != (tc.settled != "") || (m.pending == nil) != (tc.settled != "") || m.settled != tc.settled || len(writes) != 0 || m.begins != 0 {
				t.Fatalf("err=%v pending=%+v settled=%q writes=%v", err, m.pending, m.settled, writes)
			}
			if (m.moved != nil) != tc.moved || tc.moved && (m.moved.ExternalID != retyped || m.moved.UID != "disk") {
				t.Fatalf("the volume's row: %+v", m.moved)
			}
			if m.pending != nil {
				if kept, _ := json.Marshal(m.pending.Proof); string(kept) != string(recorded) {
					t.Fatalf("the journal row changed: %s, was %s", kept, recorded)
				}
			}
		})
	}
}

// While the request itself watches its task, a server that is on another node is not the one it wrote to.
func TestHolderOperationKeepsItsNodeWhileItRuns(t *testing.T) {
	s, m, _ := refusalCluster(t, fakeRoutes{
		"GET /api2/json/pools/tp-p1":                 say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","node":"pve2","vmid":101}]}}`),
		"GET /api2/json/nodes/pve2/qemu/101/config":  say(`{"data":{"smbios1":"uuid=source","name":"a"}}`),
		"GET /api2/json/nodes/pve2/qemu/101/pending": say(`{"data":[]}`),
		moveStatus: say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
	})
	ctx, release, err := s.beginHolders(t.Context(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	op, err := m.Begin(ctx, holderFrom(ctx).lease, holderProof{Kind: "config", Pool: "tp-p1", Params: map[string]string{"name": "a"},
		Source: holderVMIdentity{Node: "pve1", VMID: 101, UUID: "uuid=source"}})
	if err != nil {
		t.Fatal(err)
	}
	op.UPID = moveUPID
	if err := s.observeHolder(ctx, op, false); err == nil || m.pending == nil {
		t.Fatalf("err=%v settled=%q", err, m.settled)
	}
}
