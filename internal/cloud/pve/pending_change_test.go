package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

// bootingVM is VM 101 of refusalCluster, running, with a guest that takes no disk change: a config task ends, and the
// change stays pending until a revert or a stop. As in Proxmox, a volume that an attach names leaves its unused slot at
// once, and the revert of an attach gives the volume the lowest free one.
type bootingVM struct {
	conf, pending map[string]string
	deleted       map[string]bool
	exit          string // how a change's task ends
	noRevert      bool
	writes        []string
	n             int
	exits         map[string]string
	takes         bool // the VM takes a change at once
	// before sees each change before Proxmox looks at its digest: refused is a 500 with that text ("lost": no answer at
	// all), exit ends the task so, with nothing changed. after follows a change.
	before func() (refused, exit string)
	after  func()
}

func (v *bootingVM) digest() string { return fmt.Sprint(v.conf, v.pending, v.deleted) }

func (v *bootingVM) unuse(vol string) {
	for i := 0; ; i++ {
		if k := fmt.Sprint("unused", i); v.conf[k] == "" {
			v.conf[k] = vol
			return
		}
	}
}

// stop applies what is pending, as the next stop of the VM does.
func (v *bootingVM) stop() {
	for k := range v.deleted {
		v.unuse(diskVol(v.conf[k]))
		delete(v.conf, k)
	}
	maps.Copy(v.conf, v.pending)
	v.pending, v.deleted = map[string]string{}, map[string]bool{}
}

func (v *bootingVM) serve(vmid int) fakeRoutes {
	base := fmt.Sprintf(" /api2/json/nodes/pve1/qemu/%d/", vmid)
	send := func(w http.ResponseWriter, data any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": data}) }
	return fakeRoutes{
		"GET" + base + "config": func(w http.ResponseWriter, r *http.Request) {
			cfg := maps.Clone(v.conf)
			if r.URL.Query().Get("current") != "1" {
				maps.Copy(cfg, v.pending)
				for k := range v.deleted {
					delete(cfg, k)
				}
			}
			cfg["digest"] = v.digest()
			send(w, cfg)
		},
		"GET" + base + "pending": func(w http.ResponseWriter, _ *http.Request) {
			rows := []map[string]any{}
			for k, val := range v.conf {
				row := map[string]any{"key": k, "value": val}
				if v.deleted[k] {
					row["delete"] = 1
				}
				rows = append(rows, row)
			}
			for k, val := range v.pending {
				rows = append(rows, map[string]any{"key": k, "pending": val})
			}
			send(w, rows)
		},
		"POST" + base + "config": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			v.n++
			up := fmt.Sprintf("UPID:pve1:%X:0:0:qmconfig:%d:u:", v.n, vmid)
			v.exits[up] = v.exit
			if v.before != nil && !r.PostForm.Has("revert") {
				refused, exit := v.before()
				if refused == "lost" {
					panic(http.ErrAbortHandler)
				}
				if refused != "" {
					dies(refused)(w, r)
					return
				}
				if exit != "" {
					v.exits[up] = exit
					send(w, up)
					return
				}
			}
			if d := r.PostForm.Get("digest"); d != "" && d != v.digest() { // before any other field changes it
				dies("checksum mismatch (file change by other user?)")(w, r)
				return
			}
			for k := range r.PostForm {
				val := r.PostForm.Get(k)
				switch {
				case k == "digest":
				case k == "revert":
					v.writes = append(v.writes, "revert="+val)
					if v.exits[up] = "OK"; v.noRevert {
						v.exits[up] = "can't lock file"
						break
					}
					for key := range strings.SplitSeq(val, ",") {
						if vol := v.pending[key]; vol != "" {
							v.unuse(diskVol(vol))
						}
						delete(v.pending, key)
						delete(v.deleted, key)
					}
				case k == "delete":
					v.writes = append(v.writes, "delete="+val)
					v.deleted[val] = true
				default:
					v.writes = append(v.writes, k+"="+val)
					if store, asked := allocationStore(val); asked {
						val = fmt.Sprintf("%s:%d/vm-%d-disk-7.raw,size=4G", store, vmid, vmid)
					}
					v.pending[k] = val
					for slot, vol := range v.conf {
						if strings.HasPrefix(slot, "unused") && vol == diskVol(val) {
							delete(v.conf, slot)
						}
					}
					if v.takes {
						v.conf[k] = val
						delete(v.pending, k)
					}
				}
			}
			if v.after != nil && !r.PostForm.Has("revert") {
				v.after()
			}
			send(w, up)
		},
	}
}

func (v *bootingVM) tasks(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(r.URL.Path, "/")
	fmt.Fprintf(w, `{"data":{"status":"stopped","exitstatus":%q}}`, v.exits[parts[len(parts)-2]])
}

const (
	unplugFailed = "400 Parameter verification failed."
	dataDisk     = "local-zfs:vm-101-disk-1"
)

func newBootingVM(uuid, exit string, disks map[string]string) *bootingVM {
	v := &bootingVM{conf: map[string]string{"smbios1": "uuid=" + uuid}, pending: map[string]string{}, deleted: map[string]bool{}, exits: map[string]string{}, exit: exit}
	maps.Copy(v.conf, disks)
	return v
}

func bootingCluster(t *testing.T, v *bootingVM) (*Service, *memHolderStore) {
	routes := v.serve(101)
	for n := range 9 {
		routes[fmt.Sprintf("GET /api2/json/nodes/pve1/tasks/UPID:pve1:%X:0:0:qmconfig:101:u:/status", n+1)] = v.tasks
	}
	s, m, _ := refusalCluster(t, routes)
	return s, m
}

func withDataDisk() map[string]string {
	return map[string]string{"scsi0": "local-zfs:vm-101-disk-0,size=10G", "scsi1": dataDisk + ",size=20G"}
}

// The guest does not release the disk: the task fails, or ends well where the VM has no hotplug, and the deletion stays.
func TestDetachThatTheGuestDidNotTake(t *testing.T) {
	for _, exit := range []string{unplugFailed, "OK"} {
		t.Run(exit, func(t *testing.T) {
			v := newBootingVM("source", exit, withDataDisk())
			s, m := bootingCluster(t, v)
			for n := 1; n <= 2; n++ { // the second is sent: nothing holds the project
				wantConflict(t, s.DetachVolume(t.Context(), "p1", 101, dataDisk), "did not let go of the volume")
				if m.begins != n || m.pending != nil || m.settled != "FAILED" || m.releases != n {
					t.Fatalf("begins=%d pending=%+v settled=%q releases=%d", m.begins, m.pending, m.settled, m.releases)
				}
				if len(v.deleted) != 0 || v.conf["scsi1"] != dataDisk+",size=20G" || len(v.writes) != 2*n {
					t.Fatalf("conf=%v deleted=%v writes=%v", v.conf, v.deleted, v.writes)
				}
			}
		})
	}
}

func TestRevertThatFailsKeepsTheHoldAndSaysWhatEndsIt(t *testing.T) {
	v := newBootingVM("source", unplugFailed, withDataDisk())
	v.noRevert = true
	s, m := bootingCluster(t, v)
	for range 2 { // of the request, and of the one after it
		wantConflict(t, s.DetachVolume(t.Context(), "p1", 101, dataDisk), "(OBSERVING): the server did not take the change, and it waits for the server's next stop. Stop the server, then try again")
		if m.begins != 1 || m.pending == nil || m.releases != 0 {
			t.Fatalf("begins=%d pending=%+v releases=%d", m.begins, m.pending, m.releases)
		}
		m.now = m.until // the lease of the first request runs out
	}
	v.stop()
	wantConflict(t, s.DetachVolume(t.Context(), "p1", 101, dataDisk), "settled. Refresh")
	if m.pending != nil || m.settled != "FAILED" || v.conf["unused0"] != dataDisk {
		t.Fatalf("pending=%+v settled=%q conf=%v", m.pending, m.settled, v.conf)
	}
}

// A row that an older version left open ends by the sync, and by nothing when the pending change is not its own.
func TestSyncEndsAnOpenDetach(t *testing.T) {
	disks := map[string]string{"scsi0": "local-zfs:vm-101-disk-0,size=10G", "scsi1": dataDisk + ",size=20G"}
	for _, tc := range []struct {
		name   string
		change func(*bootingVM)
		ends   bool
		revert int
	}{
		{"the deletion is pending", func(v *bootingVM) { v.deleted["scsi1"] = true }, true, 1},
		{"it was taken back before", func(*bootingVM) {}, true, 0},
		{"the pending deletion is of another disk", func(v *bootingVM) { v.conf["scsi1"], v.deleted["scsi1"] = "nas:101/vm-101-disk-9.raw", true }, false, 0},
		{"another key is pending", func(v *bootingVM) { v.pending["memory"] = "4096" }, false, 0},
		{"another VM has the number", func(v *bootingVM) { v.conf["smbios1"], v.deleted["scsi1"] = "uuid=other", true }, false, 0},
	} {
		for _, exit := range []string{unplugFailed, "OK"} {
			t.Run(tc.name+"/"+exit, func(t *testing.T) {
				v := newBootingVM("source", exit, withDataDisk())
				tc.change(v)
				s, m := bootingCluster(t, v)
				const up = "UPID:pve1:1:0:0:qmconfig:101:u:"
				v.n, v.exits[up] = 1, exit
				m.pending = &HolderOperation{ID: "held", Scope: "pve-holders/svc/tp-p1", State: "OBSERVING", UPID: up, CreatedAt: time.Now().Add(-time.Hour),
					Proof: holderProof{Kind: "config", Pool: "tp-p1", Delete: []string{"scsi1"}, Source: holderVMIdentity{Node: "pve1", VMID: 101, UUID: "uuid=source", Disks: disks}}}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				err := s.SettleHolderOperation(ctx, "p1")
				if (err == nil) != tc.ends || (m.pending == nil) != tc.ends || len(v.writes) != tc.revert || m.begins != 0 {
					t.Fatalf("err=%v pending=%+v writes=%v", err, m.pending, v.writes)
				}
			})
		}
	}
}

func TestAttachAndCreateThatTheGuestDidNotTake(t *testing.T) {
	v := newBootingVM("source", unplugFailed, map[string]string{"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused1": sharedDisk})
	s, m := bootingCluster(t, v)
	_, err := s.AttachVolume(t.Context(), "p1", 101, sharedDisk, "")
	wantConflict(t, err, "which stays detached")
	if m.pending != nil || m.settled != "FAILED" || v.conf["unused0"] != sharedDisk { // another unused slot than before
		t.Fatalf("pending=%+v settled=%q conf=%v", m.pending, m.settled, v.conf)
	}

	_, _, err = s.AddVolumeReceipt(t.Context(), "p1", "101", 4, "nas", 0)
	wantConflict(t, err, "now a detached volume of the server")
	if m.pending != nil || m.settled != "FAILED" || v.conf["unused1"] != "nas:101/vm-101-disk-7.raw" || len(v.pending) != 0 {
		t.Fatalf("pending=%+v settled=%q conf=%v", m.pending, m.settled, v.conf)
	}
}

// Proxmox has taken the disk off the source and renamed it before the running target does not take it. The row of a
// tracked volume follows the disk to where it is.
func TestAttachToAnotherServerThatDidNotTakeIt(t *testing.T) {
	for _, exit := range []string{unplugFailed, "OK"} {
		for _, tracked := range []bool{false, true} {
			v := newBootingVM("target", "OK", map[string]string{"scsi0": "local-zfs:vm-102-disk-0,size=10G"})
			source := `{"data":{"smbios1":"uuid=source","digest":"a","scsi0":"local-zfs:vm-101-disk-0,size=10G","unused0":"` + sharedDisk + `"}}`
			routes := v.serve(102)
			routes["GET /api2/json/nodes/pve1/qemu/101/config"] = func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, source) }
			routes[movePath] = func(w http.ResponseWriter, _ *http.Request) {
				source = `{"data":{"smbios1":"uuid=source","digest":"b","scsi0":"local-zfs:vm-101-disk-0,size=10G"}}`
				v.pending["scsi1"] = "nas:102/vm-102-disk-1.raw,size=4G"
				fmt.Fprintf(w, `{"data":%q}`, volUPID)
			}
			routes["GET /api2/json/nodes/pve1/tasks/"+volUPID+"/status"] = say(`{"data":{"status":"stopped","exitstatus":"` + exit + `"}}`)
			routes["GET /api2/json/nodes/pve1/tasks/UPID:pve1:1:0:0:qmconfig:102:u:/status"] = v.tasks
			s, m, _ := refusalCluster(t, routes)
			ctx := t.Context()
			if tracked {
				ctx = WithVolumeMoves(ctx, VolumeMoves{sharedDisk: {ID: "row", UID: "uid", ServiceID: "svc", ProjectID: "p1", ExternalID: sharedDisk,
					Data: map[string]any{"volume": map[string]any{"pveUUID": "source", "vmid": 101}}}})
			}
			_, err := s.AttachVolume(ctx, "p1", 101, sharedDisk, "102")
			wantConflict(t, err, "listed as a detached volume of that server")
			if m.pending != nil || m.settled != "SUCCEEDED" || v.conf["unused0"] != "nas:102/vm-102-disk-1.raw" || len(v.writes) != 1 {
				t.Fatalf("pending=%+v settled=%q conf=%v writes=%v", m.pending, m.settled, v.conf, v.writes)
			}
			if (m.moved != nil) != tracked || tracked && (m.moved.ExternalID != "nas:102/vm-102-disk-1.raw" || m.moved.UID != "uid") {
				t.Fatalf("tracked=%v moved=%+v", tracked, m.moved)
			}
		}
	}
}

// The process ended between the revert and the settlement.
func TestMoveTakenBackBeforeSettlesInRecovery(t *testing.T) {
	for _, exit := range []string{unplugFailed, "OK"} {
		v := newBootingVM("target", "OK", map[string]string{"scsi0": "local-zfs:vm-102-disk-0,size=10G", "unused0": "nas:102/vm-102-disk-1.raw"})
		routes := v.serve(102)
		routes["GET /api2/json/nodes/pve1/qemu/101/config"] = say(`{"data":{"smbios1":"uuid=source","scsi0":"local-zfs:vm-101-disk-0,size=10G"}}`)
		routes["GET /api2/json/nodes/pve1/tasks/"+volUPID+"/status"] = say(`{"data":{"status":"stopped","exitstatus":"` + exit + `"}}`)
		s, m, _ := refusalCluster(t, routes)
		m.pending = &HolderOperation{ID: "held", Scope: "pve-holders/svc/tp-p1", State: "OBSERVING", UPID: volUPID, CreatedAt: time.Now(),
			Proof: holderProof{Kind: "move", Pool: "tp-p1", Slot: "unused0", TargetSlot: "scsi1", Disk: sharedDisk,
				Source: holderVMIdentity{Node: "pve1", VMID: 101, UUID: "uuid=source", Disks: map[string]string{"scsi0": "local-zfs:vm-101-disk-0,size=10G", "unused0": sharedDisk}},
				Target: &holderVMIdentity{Node: "pve1", VMID: 102, UUID: "uuid=target", Disks: map[string]string{"scsi0": "local-zfs:vm-102-disk-0,size=10G"}}}}
		if err := s.PollHolderOperation(t.Context(), "p1", "held"); err != nil || m.pending != nil || m.settled != "SUCCEEDED" || len(v.writes) != 0 {
			t.Fatalf("err=%v pending=%+v settled=%q writes=%v", err, m.pending, m.settled, v.writes)
		}
	}
}

func TestNetworkCardThatTheGuestDidNotRelease(t *testing.T) {
	v := newBootingVM("source", unplugFailed, map[string]string{"net1": "virtio=BC:24:11:00:00:01,bridge=vmbr1"})
	s, _ := bootingCluster(t, v)
	wantConflict(t, s.SetLiveConfig(t.Context(), "pve1", 101, nil, "net1"), "Wait until it has booted")
	if v.conf["net1"] == "" || len(v.deleted) != 0 {
		t.Fatalf("conf=%v deleted=%v", v.conf, v.deleted)
	}
	v.noRevert = true
	wantConflict(t, s.SetLiveConfig(t.Context(), "pve1", 101, nil, "net1"), "Stop the server, then try again")
}
