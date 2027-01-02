package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type fakeRoutes = map[string]func(http.ResponseWriter, *http.Request)

const (
	sharedDisk   = "nas:101/vm-101-disk-1.raw"
	movePath     = "POST /api2/json/nodes/pve1/qemu/101/move_disk"
	carrierPath  = "/api2/json/nodes/pve1/qemu/900"
	moveUPID     = "UPID:pve1:0:0:0:qmmove2:101:u:"
	moveStatus   = "GET /api2/json/nodes/pve1/tasks/" + moveUPID + "/status"
	carrierEmpty = `{"data":{"tags":"pc-holder;pc-carrier;proxcloud"}}`
)

func say(body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, body) }
}

func refuse(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(w, `{"errors":{"x":"refused"}}`)
}

// The destroy takes whatever the carrier holds when it runs, so it must only follow a move known to have stopped.
func TestCarrierKeptUnlessTheMoveStopped(t *testing.T) {
	lostTaskWait = 50 * time.Millisecond
	t.Cleanup(func() { lostTaskWait = time.Minute })
	moveStarts := say(fmt.Sprintf(`{"data":%q}`, moveUPID))
	polls := func(answers ...func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			answers[0](w, r)
			if len(answers) > 1 {
				answers = answers[1:]
			}
		}
	}
	running := say(`{"data":{"status":"running"}}`)
	failed := say(`{"data":{"status":"stopped","exitstatus":"boom"}}`)
	done := say(`{"data":{"status":"stopped","exitstatus":"OK"}}`)
	tests := []struct {
		name       string
		move, poll func(http.ResponseWriter, *http.Request)
		carrier    string
		wantDrop   int
	}{
		{"no answer to the move request", refuse, nil, carrierEmpty, 0},
		{"PVE refused the move: the source is locked", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"errors":{"x":"VM is locked (backup)"}}`)
		}, nil, carrierEmpty, 1},
		{"status unreadable", moveStarts, refuse, carrierEmpty, 0},
		{"status lost once, task still running", moveStarts, polls(refuse, running), carrierEmpty, 0},
		{"status lost once, the disk landed", moveStarts, polls(refuse, done), `{"data":{"tags":"pc-holder;pc-carrier","unused0":"nas:900/vm-900-disk-0.raw"}}`, 0},
		{"the move failed: nothing left to wait for", moveStarts, failed, carrierEmpty, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writes := map[string][]url.Values{}
			routes := fakeRoutes{
				movePath:                         tt.move,
				"GET " + carrierPath + "/config": say(tt.carrier),
				"DELETE " + carrierPath: func(w http.ResponseWriter, _ *http.Request) {
					writes["drop"] = append(writes["drop"], nil)
					fmt.Fprintf(w, `{"data":%q}`, volUPID)
				},
			}
			if tt.poll != nil {
				routes[moveStatus] = tt.poll
			}
			s := volCluster(t, cfgSharedUnused, writes, routes)
			if _, err := s.AttachVolume(context.Background(), "p1", 101, sharedDisk, "103"); err == nil {
				t.Fatal("want the attach to fail")
			}
			if len(writes["drop"]) != tt.wantDrop {
				t.Fatalf("carrier deletes = %d, want %d", len(writes["drop"]), tt.wantDrop)
			}
		})
	}
}

// A carrier is about to leave its node, and another operation's disk would go with it.
func TestHolderOnSkipsCarrier(t *testing.T) {
	rows := func(tags string) fakeRoutes {
		return fakeRoutes{"GET /api2/json/cluster/resources": say(fmt.Sprintf(`{"data":[
			{"id":"qemu/900","type":"qemu","vmid":900,"name":"pc-holder-pve1","node":"pve1","pool":"tp-p1","tags":%q}]}`, tags))}
	}
	for tags, wantCreates := range map[string]int{"pc-holder;proxcloud": 0, "pc-holder;pc-carrier;proxcloud": 1} {
		writes := map[string][]url.Values{}
		s := volCluster(t, cfgLocalUnused, writes, rows(tags))
		if _, err := s.holderOn(context.Background(), "p1", "pve1"); err != nil {
			t.Fatal(err)
		}
		if len(writes["create"]) != wantCreates {
			t.Fatalf("tags %q: creates = %d, want %d", tags, len(writes["create"]), wantCreates)
		}
	}
}

// Untagged it would count as a server: a bill and a row the customer never asked for.
func TestNewHolderRemovesTheVMOnFailure(t *testing.T) {
	var deletes int
	writes := map[string][]url.Values{}
	s := volCluster(t, cfgSharedUnused, writes, fakeRoutes{
		"GET " + carrierPath + "/config": func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"data":{"smbios1":%q}}`, writes["create"][0].Get("smbios1"))
		},
		"POST " + carrierPath + "/config": refuse,
		"DELETE " + carrierPath: func(w http.ResponseWriter, _ *http.Request) {
			deletes++
			fmt.Fprintf(w, `{"data":%q}`, volUPID)
		},
	})
	if _, err := s.AttachVolume(context.Background(), "p1", 101, sharedDisk, "103"); err == nil {
		t.Fatal("want the attach to fail")
	}
	if deletes != 1 {
		t.Fatalf("deletes = %d, want the half-made VM gone", deletes)
	}
}

// A create POST with no answer may have made the VM, and only the POST's own blank VM may be removed for it.
func TestNewHolderLostCreateAnswer(t *testing.T) {
	lostTaskWait = 50 * time.Millisecond
	t.Cleanup(func() { lostTaskWait = time.Minute })
	const createPath = "POST /api2/json/nodes/pve1/qemu"
	answer := func(status int, body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			fmt.Fprint(w, body)
		}
	}
	blank := `{"data":{"boot":" ","meta":"creation-qemu=11.1.3,ctime=1","smbios1":"uuid=x","vmgenid":"x"}}` // what PVE 9.2 leaves
	tests := []struct {
		name     string
		create   func(http.ResponseWriter, *http.Request)
		cfg      string
		wantDrop int
	}{
		{"no answer, blank VM in the pool", refuse, blank, 1},
		{"no answer, the vmid went to someone's named VM", refuse, `{"data":{"name":"web"}}`, 0},
		{"no answer, the vmid went to a tagged VM", refuse, `{"data":{"tags":"proxcloud"}}`, 0},
		{"no answer, the vmid went to a VM with a disk", refuse, `{"data":{"scsi0":"local-zfs:vm-900-disk-0,size=1G"}}`, 0},
		{"refused: nothing was created", answer(http.StatusForbidden, `{"errors":{"x":"denied"}}`), blank, 0},
		{"unrelated API failure with a foreign blank VM", answer(http.StatusInternalServerError, `{"errors":{"x":"failed"}}`), strings.ReplaceAll(blank, "uuid=x", "uuid=foreign"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var deletes int
			var identity string
			s := volCluster(t, cfgLocalUnused, map[string][]url.Values{}, fakeRoutes{
				createPath: func(w http.ResponseWriter, r *http.Request) {
					_ = r.ParseForm()
					identity = r.PostForm.Get("smbios1")
					tt.create(w, r)
				},
				"GET " + carrierPath + "/config": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, strings.ReplaceAll(tt.cfg, "uuid=x", identity))
				},
				"DELETE " + carrierPath: func(w http.ResponseWriter, _ *http.Request) {
					deletes++
					fmt.Fprintf(w, `{"data":%q}`, volUPID)
				},
			})
			if _, err := s.newHolder(context.Background(), "p1", "pve1", tagHolder); err == nil {
				t.Fatal("want the create to fail")
			}
			if deletes != tt.wantDrop {
				t.Fatalf("deletes = %d, want %d", deletes, tt.wantDrop)
			}
		})
	}
}

func TestHolderTakesAFreshVMID(t *testing.T) {
	for _, fenced := range []bool{false, true} {
		for name, tc := range map[string]struct {
			refusal string
			stuck   bool // nextid keeps returning 900 despite the collision
		}{
			"task collision":                   {},
			"held ID":                          {refusal: "VM 900 already exists on node 'pve1'"},
			"create race":                      {refusal: "unable to create VM 900 - VM 900 already exists"},
			"create lock race":                 {refusal: "unable to create VM 900 - can't lock file '/var/lock/qemu-server/lock-900.conf' - got timeout"},
			"task collision, nextid repeats":   {stuck: true},
			"create lock race, nextid repeats": {refusal: "unable to create VM 900 - can't lock file '/var/lock/qemu-server/lock-900.conf' - got timeout", stuck: true},
		} {
			t.Run(fmt.Sprintf("fenced=%t/%s", fenced, name), func(t *testing.T) {
				refusal := tc.refusal
				const first = "UPID:pve1:0:0:0:qmcreate:900:u:"
				const second = "UPID:pve1:0:0:0:qmcreate:901:u:"
				const config = "UPID:pve1:0:0:0:qmconfig:901:u:"
				const vm = "/api2/json/nodes/pve1/qemu/901"
				var tried []string
				cfg := VMConfig{}
				rows := `{"data":[{"id":"qemu/901","type":"qemu","node":"pve1","vmid":901,"pool":"tp-p1"}]}`
				_, c := fakePVE(t, fakeRoutes{
					"GET /api2/json/cluster/options": say(`{"data":{"keyboard":"de"}}`),
					"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, r *http.Request) {
						if q := r.URL.Query().Get("vmid"); q != "" {
							fmt.Fprintf(w, `{"data":%q}`, q)
							return
						}
						if tc.stuck {
							fmt.Fprint(w, `{"data":"900"}`)
							return
						}
						fmt.Fprintf(w, `{"data":"%d"}`, 900+len(tried))
					},
					"GET /api2/json/cluster/resources": say(rows),
					"GET /api2/json/pools/tp-p1":       say(`{"data":{"poolid":"tp-p1","members":[{"id":"qemu/901","type":"qemu","node":"pve1","vmid":901}]}}`),
					"POST /api2/json/nodes/pve1/qemu": func(w http.ResponseWriter, r *http.Request) {
						_ = r.ParseForm()
						id := r.PostForm.Get("vmid")
						tried = append(tried, id)
						if id == "900" {
							if refusal != "" {
								conn, buf, err := w.(http.Hijacker).Hijack()
								if err != nil {
									t.Error(err)
									return
								}
								defer conn.Close()
								fmt.Fprintf(buf, "HTTP/1.1 500 %s\r\nContent-Length: 13\r\nConnection: close\r\n\r\n{\"data\":null}", refusal)
								_ = buf.Flush()
							} else {
								fmt.Fprintf(w, `{"data":%q}`, first)
							}
							return
						}
						cfg["smbios1"] = r.PostForm.Get("smbios1")
						fmt.Fprintf(w, `{"data":%q}`, second)
					},
					"GET /api2/json/nodes/pve1/tasks/" + first + "/status":  say(`{"data":{"status":"stopped","exitstatus":"VM 900 already exists"}}`),
					"GET /api2/json/nodes/pve1/tasks/" + second + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
					"GET /api2/json/nodes/pve1/tasks/" + config + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
					"GET " + vm + "/pending":                                say(`{"data":[]}`),
					"GET " + vm + "/config": func(w http.ResponseWriter, _ *http.Request) {
						_ = json.NewEncoder(w).Encode(map[string]any{"data": cfg})
					},
					"POST " + vm + "/config": func(w http.ResponseWriter, r *http.Request) {
						_ = r.ParseForm()
						for k, v := range r.PostForm {
							cfg[k] = v[0]
						}
						fmt.Fprintf(w, `{"data":%q}`, config)
					},
					"DELETE " + carrierPath:           func(w http.ResponseWriter, _ *http.Request) { t.Error("deleted the foreign VM") },
					"POST " + carrierPath + "/config": func(w http.ResponseWriter, _ *http.Request) { t.Error("configured the foreign VM") },
				})
				s := &Service{C: c, PoolPrefix: "tp-"}
				m := newMemHolder()
				if fenced {
					s.HolderOperations, s.HolderBudgets = m, roomyHolderBudgets()
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				holder, err := s.newHolder(ctx, "p1", "pve1", tagHolder)
				if err != nil || holder.VMID != 901 || !slices.Equal(tried, []string{"900", "901"}) || m.pending != nil {
					t.Fatalf("holder %+v: %v, attempts %v, pending: %+v", holder, err, tried, m.pending)
				}
			})
		}
	}
}

// Another operation could see the holder empty and destroy it as the disk lands, so a move in doubt keeps the lock.
func TestKeepServerVolumesHoldsTheLockWhileAMoveIsInDoubt(t *testing.T) {
	lostTaskWait = 50 * time.Millisecond
	t.Cleanup(func() { lostTaskWait = time.Minute })
	moveStarts := say(fmt.Sprintf(`{"data":%q}`, moveUPID))
	tests := []struct {
		name        string
		move, poll  func(http.ResponseWriter, *http.Request)
		wantRelease bool
	}{
		{"no answer to the move request", refuse, nil, false},
		{"PVE refused the move: the source is locked", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"errors":{"x":"VM is locked (backup)"}}`)
		}, nil, true},
		{"status unreadable", moveStarts, refuse, false},
		{"task still running at the deadline", moveStarts, say(`{"data":{"status":"running"}}`), false},
		{"the move failed: nothing left to wait for", moveStarts, say(`{"data":{"status":"stopped","exitstatus":"boom"}}`), true},
		{"the move worked", moveStarts, say(`{"data":{"status":"stopped","exitstatus":"OK"}}`), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes := fakeRoutes{
				movePath:                         tt.move,
				"GET " + carrierPath + "/config": say(`{"data":{"tags":"pc-holder;proxcloud"}}`),
			}
			if tt.poll != nil {
				routes[moveStatus] = tt.poll
			}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			s := volCluster(t, cfgLocalUnused, map[string][]url.Values{}, routes)
			released := false
			s.HolderLock = func(context.Context, string, time.Duration, time.Duration) (func(), bool, error) {
				return func() { released = true }, true, nil
			}
			_, err := s.KeepServerVolumes(ctx, "p1", "101")
			if released != tt.wantRelease {
				t.Fatalf("released = %v, want %v (err %v)", released, tt.wantRelease, err)
			}
		})
	}
}

// The reassign names the disk after the holder (and a holder takes the lowest free vmid, so the volid can be one a
// deleted volume had). The caller is told where each disk went, so that the volume's row follows it there.
func TestKeepServerVolumesAnswersWhereEachDiskWent(t *testing.T) {
	holder := fakeRoutes{"GET " + carrierPath + "/config": say(`{"data":{"tags":"pc-holder;proxcloud","unused0":"local-zfs:vm-900-disk-0"}}`)}
	writes := map[string][]url.Values{}
	s := volCluster(t, cfgLocalUnused, writes, holder)
	kept, err := s.KeepServerVolumes(context.Background(), "p1", "101")
	want := []KeptVolume{{VolID: "local-zfs:vm-101-disk-1", Holder: 900, Slot: "unused1"}}
	if err != nil || !slices.Equal(kept, want) {
		t.Fatalf("kept = %+v, err = %v; want %+v", kept, err, want)
	}
	if f := writes["move"]; len(f) != 1 || f[0].Get("target-vmid") != "900" || f[0].Get("target-disk") != "unused1" {
		t.Fatalf("move onto the holder = %v", f)
	}

	// A move that did not happen left the disk on the server: there is nothing to follow.
	s = volCluster(t, cfgLocalUnused, map[string][]url.Values{}, holder, fakeRoutes{movePath: refuse})
	if kept, err := s.KeepServerVolumes(context.Background(), "p1", "101"); err == nil || len(kept) != 0 {
		t.Fatalf("kept = %+v, err = %v; want an error and no disk reported", kept, err)
	}

	// Iteration order is irrelevant: return the first disk moved, not the one refused, even with an error.
	const two = `{"scsi0":"local-zfs:vm-101-disk-0","unused0":"local-zfs:vm-101-disk-1","unused1":"local-zfs:vm-101-disk-2"}`
	var first string
	moves := 0
	s = volCluster(t, two, map[string][]url.Values{}, holder, fakeRoutes{movePath: func(w http.ResponseWriter, r *http.Request) {
		moves++
		if moves != 1 {
			refuse(w, r)
			return
		}
		_ = r.ParseForm()
		first = r.PostForm.Get("disk")
		fmt.Fprintf(w, `{"data":%q}`, volUPID)
	}})
	kept, err = s.KeepServerVolumes(t.Context(), "p1", "101")
	wantedID := map[string]string{"unused0": "local-zfs:vm-101-disk-1", "unused1": "local-zfs:vm-101-disk-2"}[first]
	if err == nil || moves != 2 || wantedID == "" || !slices.Equal(kept, []KeptVolume{{VolID: wantedID, Holder: 900, Slot: "unused1"}}) {
		t.Fatalf("first=%q moves=%d kept=%+v err=%v; want only the successful move", first, moves, kept, err)
	}
}

func TestKeepServerVolumesMedia(t *testing.T) {
	for _, tc := range []struct {
		name, disk string
		refuse     bool
	}{
		{"storage name", "cloudinit-fast:vm-101-disk-1", false},
		{"path not media", "nas:101/vm-101-cloudinit.raw,media=disk", false},
		{"unknown media", "nas:101/vm-101-disk-1.raw,media=unknown", true},
		{"conflicting media", "nas:101/vm-101-disk-1.raw,media=disk,media=cdrom", true},
		{"unknown disk", "cloudinit-fast:", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fmt.Sprintf(`{"boot":"order=ide2;ide3;scsi0","ide2":"nas:vm-101-cloudinit,media=cdrom","ide3":"iso:iso/pcseed-101-example.iso,media=cdrom","scsi0":"nas:vm-101-disk-0,size=10G","unused0":%q}`, tc.disk)
			writes := map[string][]url.Values{}
			s := volCluster(t, cfg, writes, fakeRoutes{"GET " + carrierPath + "/config": say(`{"data":{"tags":"pc-holder;proxcloud"}}`)})
			kept, err := s.KeepServerVolumes(t.Context(), "p1", "101")
			if tc.refuse {
				if err == nil || len(writes) != 0 || len(kept) != 0 {
					t.Fatalf("ambiguous media: kept=%v writes=%v err=%v", kept, writes, err)
				}
				return
			}
			id, _, _ := strings.Cut(tc.disk, ",")
			if err != nil || len(kept) != 1 || kept[0].VolID != id || len(writes["move"]) != 1 || writes["move"][0].Get("disk") != "unused0" || len(writes["config"]) != 0 {
				t.Fatalf("expected only the data disk to move: kept=%v writes=%v err=%v", kept, writes, err)
			}
		})
	}
}

// Everything that picks, fills or drops a holder runs under the lock, and refuses when it is busy.
func TestHolderOperationsTakeTheLock(t *testing.T) {
	ops := []struct {
		name, cfg string
		run       func(*Service) error
	}{
		{"attach", cfgSharedUnused, func(s *Service) error {
			_, err := s.AttachVolume(context.Background(), "p1", 101, sharedDisk, "103")
			return err
		}},
		{"delete", cfgLocalUnused, func(s *Service) error {
			return s.DeleteVolume(context.Background(), "p1", 101, "local-zfs:vm-101-disk-1")
		}},
		{"create detached", cfgLocalUnused, func(s *Service) error {
			_, _, err := s.CreateDetachedVolume(context.Background(), "p1", "pve1", "local-zfs", 1, 0)
			return err
		}},
		{"keep", cfgLocalUnused, func(s *Service) error {
			_, err := s.KeepServerVolumes(context.Background(), "p1", "101")
			return err
		}},
	}
	holderCfg := fakeRoutes{"GET " + carrierPath + "/config": say(`{"data":{"tags":"pc-holder;proxcloud"}}`)}
	count := func(w map[string][]url.Values) (n int) {
		for _, v := range w {
			n += len(v)
		}
		return n
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			writes := map[string][]url.Values{}
			s := volCluster(t, op.cfg, writes, holderCfg)
			s.HolderLock = func(context.Context, string, time.Duration, time.Duration) (func(), bool, error) {
				return nil, false, nil
			}
			var ce *ConflictError
			if err := op.run(s); !errors.As(err, &ce) || count(writes) != 0 {
				t.Fatalf("busy lock: err = %v, writes = %v", err, writes)
			}

			atRelease := -1
			s.HolderLock = func(_ context.Context, name string, _, _ time.Duration) (func(), bool, error) {
				if name != "pve-holders-p1" || count(writes) != 0 {
					t.Errorf("lock %q taken after %d writes", name, count(writes))
				}
				return func() { atRelease = count(writes) }, true, nil
			}
			if err := op.run(s); err != nil {
				t.Fatal(err)
			}
			if atRelease != count(writes) || atRelease == 0 {
				t.Fatalf("writes at release = %d, total = %d", atRelease, count(writes))
			}
		})
	}
}

// A dropped holder stays listed for a moment, and its rows go. Any other VM that cannot be read keeps its rows, because
// Reconcile archives what the list leaves out.
func TestVolumeListWithVMsGone(t *testing.T) {
	gone := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403) }
	s := volCluster(t, cfgLocalUnused, map[string][]url.Values{}, fakeRoutes{"GET " + carrierPath + "/config": gone})
	if _, err := s.VolumeSyncProvider("r", "p1", nil).List(context.Background()); err == nil {
		t.Fatal("holder gone/403 or migration must not authorize partial volume writes")
	}
}

func volIDs(rows []cloud.CloudResource) (out []string) {
	for _, r := range rows {
		out = append(out, r.ExternalID)
	}
	return out
}
