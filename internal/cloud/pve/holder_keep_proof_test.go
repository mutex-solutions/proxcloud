package pve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
)

func TestKeepServerVolumeSlotProof(t *testing.T) {
	const data = "nas:101/vm-101-data.raw"
	const boot = "nas:101/vm-101-root.raw"
	const other = "nas:101/vm-101-other.raw"
	const vm = "/api2/json/nodes/pve1/qemu/101"
	const holder = "/api2/json/nodes/pve1/qemu/900"
	const detachUPID = "UPID:pve1:0:0:0:qmconfig:101:u:"
	const moveUPID = "UPID:pve1:0:0:0:qmmove:101:u:"
	for _, journal := range []bool{true, false} {
		mode := "legacy"
		if journal {
			mode = "journal"
		}
		t.Run(mode, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				// Groups of source reads after initial selection: 1 and 2 for detach,
				// 3 after detach (park), 4 and 5 for move. Journal groups each use
				// current+merged+pending, and have a config effect read after dispatch.
				faultGroup int
				fault      string
				wantWrites []string
			}{
				{"healthy attach park move", 0, "", []string{"detach scsi1", "move unused7"}},
				{"first detach proof swaps boot and data", 1, "swap boot", nil},
				{"second detach proof swaps boot and data", 2, "swap boot", nil},
				{"first detach proof disk becomes boot", 1, "promote", nil},
				{"second detach proof disk becomes boot", 2, "promote", nil},
				{"first detach proof unreadable config", 1, "read error", nil},
				{"second detach proof unreadable config", 2, "read error", nil},
				{"detach does not park the expected disk", 3, "still attached", []string{"detach scsi1"}},
				{"first move proof swaps unused disks", 4, "swap data", []string{"detach scsi1"}},
				{"second move proof swaps unused disks", 5, "swap data", []string{"detach scsi1"}},
				{"first move proof unreadable config", 4, "read error", []string{"detach scsi1"}},
				{"second move proof unreadable config", 5, "read error", []string{"detach scsi1"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var mu sync.Mutex
					var writes []string
					detached, moved := false, false
					group := 0
					m := newMemHolder()
					routes := fakeRoutes{
						"GET /api2/json/cluster/resources":                          say(`{"data":[{"id":"qemu/101","type":"qemu","node":"pve1","vmid":101,"pool":"tp-p1","status":"stopped"},{"id":"qemu/900","type":"qemu","node":"pve1","vmid":900,"pool":"tp-p1","status":"stopped","tags":"pc-holder;proxcloud"}]}`),
						"GET /api2/json/pools/tp-p1":                                say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/101","type":"qemu","vmid":101,"node":"pve1"},{"id":"qemu/900","type":"qemu","vmid":900,"node":"pve1"}]}}`),
						"GET " + vm + "/status/current":                             say(`{"data":{"status":"stopped"}}`),
						"GET " + vm + "/pending":                                    say(`{"data":[]}`),
						"GET " + holder + "/pending":                                say(`{"data":[]}`),
						"GET /api2/json/nodes/pve1/tasks/" + detachUPID + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
						"GET /api2/json/nodes/pve1/tasks/" + moveUPID + "/status":   say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
						"GET " + vm + "/snapshot":                                   say(`{"data":[{"name":"current","description":"You are here!"}]}`),
						"GET " + vm + "/config": func(w http.ResponseWriter, r *http.Request) {
							mu.Lock()
							defer mu.Unlock()
							// The journal checks detach and move effects using current=1
							// after each write. Skip counting the detach observation and
							// its merged read so logical stages match the legacy path.
							read := r.URL.Query().Get("current")
							if read != "0" && !(journal && detached && !moved && group == 3 && read == "1") {
								group++
							}
							stage := group - 1 // first request is the initial data selection
							cfg := VMConfig{"smbios1": "uuid=source", "boot": "order=scsi0", "scsi0": boot}
							if !detached {
								cfg["scsi1"] = data
							} else if !moved {
								cfg["unused7"] = data
								if tc.fault == "swap data" {
									cfg["unused8"] = other
								}
							}
							if stage == tc.faultGroup {
								switch tc.fault {
								case "swap boot":
									cfg["boot"], cfg["scsi0"], cfg["scsi1"] = "order=scsi1", data, boot
								case "promote":
									cfg["boot"] = "order=scsi1"
								case "still attached":
									delete(cfg, "unused7")
									cfg["scsi1"] = data
								case "swap data":
									cfg["unused7"], cfg["unused8"] = other, data
								case "read error":
									w.WriteHeader(http.StatusServiceUnavailable)
									return
								}
							}
							_ = json.NewEncoder(w).Encode(map[string]VMConfig{"data": cfg})
						},
						"GET " + holder + "/config": func(w http.ResponseWriter, _ *http.Request) {
							mu.Lock()
							defer mu.Unlock()
							cfg := VMConfig{"smbios1": "uuid=holder", "tags": "pc-holder;proxcloud"}
							if moved {
								cfg["unused0"] = "nas:900/vm-900-disk-0.raw"
							}
							_ = json.NewEncoder(w).Encode(map[string]VMConfig{"data": cfg})
						},
						"POST " + vm + "/config": func(w http.ResponseWriter, r *http.Request) {
							mu.Lock()
							defer mu.Unlock()
							_ = r.ParseForm()
							writes = append(writes, "detach "+r.PostForm.Get("delete"))
							detached = true
							fmt.Fprintf(w, `{"data":%q}`, detachUPID)
						},
						"POST " + vm + "/move_disk": func(w http.ResponseWriter, r *http.Request) {
							mu.Lock()
							defer mu.Unlock()
							_ = r.ParseForm()
							writes = append(writes, "move "+r.PostForm.Get("disk"))
							moved = true
							if journal {
								m.mu.Lock()
								if m.pending == nil || m.pending.Proof.Disk != data || diskVol(m.pending.Proof.Source.Disks["unused7"]) != data {
									t.Error("move did not journal the expected source identity")
								}
								m.mu.Unlock()
							}
							fmt.Fprintf(w, `{"data":%q}`, moveUPID)
						},
					}
					_, c := fakePVE(t, routes)
					s := &Service{C: c, PoolPrefix: "tp-", HolderBudgets: roomyHolderBudgets()}
					if journal {
						s.HolderOperations = m
					}
					kept, err := s.KeepServerVolumes(t.Context(), "p1", "101")
					var wantKept []KeptVolume
					if tc.fault == "" {
						wantKept = []KeptVolume{{VolID: data, Holder: 900, Slot: "unused0"}}
					}
					if (err != nil) != (tc.fault != "") || !slices.Equal(writes, tc.wantWrites) || !slices.Equal(kept, wantKept) {
						t.Fatalf("stage=%d writes=%v want=%v kept=%v want=%v err=%v", group-1, writes, tc.wantWrites, kept, wantKept, err)
					}
					if journal && (m.begins != len(writes) || m.pending != nil) {
						t.Fatalf("refusal began a journal operation or a proved task stayed pending: begins=%d writes=%v pending=%v", m.begins, writes, m.pending)
					}
				})
			}
		})
	}
}
