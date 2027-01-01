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

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

const (
	checksumText = "checksum mismatch (file change by other user?)"
	modifiedText = "detected modified configuration - file changed by other user? Try again."
)

// speedVM is server 101 of project p1, running, which takes a change of its cards at once.
func speedVM(t *testing.T, tags string, rates []string, over ...fakeRoutes) (*Service, *bootingVM) {
	t.Helper()
	v := newBootingVM("u1", "OK", map[string]string{"tags": tags})
	v.takes = true
	for i, rate := range rates {
		v.conf[fmt.Sprint("net", i)] = nicWithRate(speedCard, rate)
	}
	routes := v.serve(101)
	for n := range 9 {
		routes[fmt.Sprintf("GET /api2/json/nodes/pve1/tasks/UPID:pve1:%X:0:0:qmconfig:101:u:/status", n+1)] = v.tasks
	}
	routes["GET /api2/json/nodes/pve1/qemu/101/status/current"] = say(`{"data":{"status":"running","qmpstatus":"running","name":"a"}}`)
	for _, o := range over {
		for k, f := range o {
			routes[k] = f
		}
	}
	s, _, _ := refusalCluster(t, routes)
	s.NetworkSpeeds = testSpeeds
	return s, v
}

func TestApplyNetworkSpeed(t *testing.T) {
	for _, tc := range []struct {
		name, tags string
		rates      []string
		want       *int
		writes     []int // the cards written
		observed   string
	}{
		{"as wanted", "fl-s", []string{rateOf(100), rateOf(100)}, nil, nil, "100"},
		{"by the flavor", "fl-s", []string{rateOf(100), rateOf(50)}, nil, []int{1}, "100"},
		{"a card without a rate", "fl-s", []string{rateOf(100), ""}, nil, []int{1}, "100"},
		{"own speed", "fl-s", []string{rateOf(100)}, new(200), []int{0}, "200"},
		{"limit off", "fl-free", []string{rateOf(100), ""}, nil, []int{0}, "0"},
		{"almost 1 Mbps", "fl-s", []string{"0.17"}, new(1), []int{0}, "1"},
		{"almost no limit", "fl-s", []string{"0.05", "0"}, new(0), []int{0}, "0"},
		{"no card", "fl-s", nil, nil, nil, "none"},
		{"not managed", "fl-plain", []string{"8"}, nil, nil, "mixed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, v := speedVM(t, tc.tags, tc.rates)
			want := tc.want
			if want == nil {
				want = map[string]*int{"fl-s": new(100), "fl-free": new(0)}[tc.tags]
			}
			var writes []string
			for _, i := range tc.writes {
				writes = append(writes, fmt.Sprintf("net%d=%s", i, nicWithRate(nicWithRate(speedCard, tc.rates[i]), rateOf(*want))))
			}
			for range 2 { // the second pass writes nothing
				got, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", tc.want)
				if err != nil || got != tc.observed || !slices.Equal(v.writes, writes) {
					t.Fatalf("%q, %v, writes %q, want %q", got, err, v.writes, writes)
				}
			}
		})
	}
	s, v := speedVM(t, "fl-s", []string{"", ""})
	v.conf["net1"] = "virtio=02:00:00:00:00:02"
	if _, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil); !errors.Is(err, errCardUnsupported) || v.n != 0 {
		t.Fatal("a card without a bridge, or its neighbour, was written", err, v.writes)
	}
}

func TestApplyNetworkSpeedTriesAgainOnlyForTheDigest(t *testing.T) {
	for _, tc := range []struct {
		name, refused, exit string
		times, sent         int
	}{
		{"checksum, before the task", checksumText, "", 1, 2},
		{"checksum, in the task", "", checksumText, 1, 2},
		{"modified, before the task", modifiedText, "", 1, 2},
		{"modified, in the task", "", "VM 101: " + modifiedText, 1, 2},
		{"three refusals", "", checksumText, 9, 3},
		{"locked", "VM is locked (backup)", "", 1, 1},
		{"part of the text", "", "storage failed: " + checksumText, 1, 1},
		{"another task error", "", "no such bridge", 1, 1},
		{"no answer", "lost", "", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, v := speedVM(t, "fl-s", []string{""})
			v.before = func() (string, string) {
				if v.n > tc.times {
					return "", ""
				}
				v.conf["tags"] = "fl-large" // the change that Proxmox saw: a resize
				return tc.refused, tc.exit
			}
			got, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
			if v.n != tc.sent {
				t.Fatalf("%d requests, want %d (%v)", v.n, tc.sent, err)
			}
			if tc.sent == 2 && (err != nil || got != "1000" || v.conf["net0"] != nicWithRate(speedCard, rateOf(1000))) {
				t.Fatal("not the number that is wanted now", got, err, v.conf)
			} else if tc.sent != 2 && (err == nil || v.conf["net0"] != speedCard) {
				t.Fatal(got, err, v.conf)
			}
		})
	}
}

func TestApplyNetworkSpeedKeepsAwayFromOtherVMs(t *testing.T) {
	untouched := func(t *testing.T, v *bootingVM, sent int, err error) {
		t.Helper()
		if err == nil || v.n != sent || len(v.writes) != 0 || v.conf["net0"] != speedCard {
			t.Fatalf("err %v, %d requests, conf %v", err, v.n, v.conf)
		}
	}
	for name, exit := range map[string]string{"between read and write": "", "between two tries": checksumText} {
		t.Run(name, func(t *testing.T) {
			s, v := speedVM(t, "fl-s", []string{""})
			v.before = func() (string, string) {
				v.conf["smbios1"] = "uuid=another"
				return "", exit
			}
			_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", new(100))
			untouched(t, v, 1, err)
		})
	}
	list := func(row string) fakeRoutes {
		return fakeRoutes{"GET /api2/json/cluster/resources": say(`{"data":[` + row + `]}`)}
	}
	status := func(data string) fakeRoutes {
		return fakeRoutes{"GET /api2/json/nodes/pve1/qemu/101/status/current": say(`{"data":` + data + `}`)}
	}
	for name, over := range map[string]fakeRoutes{
		"another pool":     list(`{"type":"qemu","vmid":101,"name":"a","node":"pve1","pool":"tp-p2"}`),
		"still being made": list(`{"type":"qemu","vmid":101,"name":"` + NewBuildName() + `","node":"pve1","pool":"tp-p1"}`),
		"gone":             list(``),
		"node down":        status(`null`),
		"locked":           status(`{"status":"running","name":"a","lock":"backup"}`),
	} {
		t.Run(name, func(t *testing.T) {
			if name == "still being made" {
				over["GET /api2/json/nodes/pve1/qemu/101/status/current"] = refuse
			}
			s, v := speedVM(t, "fl-s", []string{""}, over)
			_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", new(100))
			untouched(t, v, 0, err)
		})
	}
	s, v := speedVM(t, "fl-s", []string{""})
	for _, id := range []string{"", "old"} {
		_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, id, new(100))
		untouched(t, v, 0, err)
	}
}

func TestApplyNetworkSpeedKeepsWaitingChanges(t *testing.T) {
	edit := strings.Replace(speedCard, "mtu=1400", "mtu=1300", 1)
	for _, deletes := range []bool{false, true} {
		theirs := func(v *bootingVM) {
			if deletes {
				delete(v.pending, "net0")
				v.deleted["net0"] = true
			} else {
				v.pending["net0"] = edit
			}
		}
		waits := func(v *bootingVM) bool {
			return v.deleted["net0"] == deletes && (v.pending["net0"] == edit) == !deletes
		}
		s, v := speedVM(t, "fl-s", []string{""})
		theirs(v)
		_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
		wantConflict(t, err, "waits for its next stop")
		if v.n != 0 || !waits(v) {
			t.Fatal("written over a waiting change", v.writes)
		}
		for _, takes := range []bool{true, false} {
			s, v := speedVM(t, "fl-s", []string{""})
			v.takes, v.after = takes, func() { theirs(v) }
			_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
			if (err == nil) != takes || v.n != 1 || !waits(v) {
				t.Fatalf("taken %v: %v, writes %v, pending %v, deleted %v", takes, err, v.writes, v.pending, v.deleted)
			}
		}
	}
	s, v := speedVM(t, "fl-s", []string{""})
	v.takes = false
	_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
	wantConflict(t, err, "did not take the change")
	if len(v.pending) != 0 || v.conf["net0"] != speedCard {
		t.Fatal("our own change still waits", v.pending)
	}
}

// lostPoll is speedVM whose first question for the first task's status gets a 500, which ends the wait for it.
func lostPoll(t *testing.T) (*Service, *bootingVM) {
	t.Helper()
	var s *Service
	var v *bootingVM
	lost := false
	s, v = speedVM(t, "fl-s", []string{""}, fakeRoutes{
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:1:0:0:qmconfig:101:u:/status": func(w http.ResponseWriter, r *http.Request) {
			if !lost {
				lost = true
				dies("no answer")(w, r)
				return
			}
			v.tasks(w, r)
		}})
	return s, v
}

// Another writer was first with the very value we send. Our task wrote nothing, and theirs is not taken back.
func TestApplyNetworkSpeedKeepsTheSameChangeOfAnother(t *testing.T) {
	const lockTimeout = "can't lock file '/var/lock/qemu-server/lock-101.conf' - got timeout"
	same := nicWithRate(speedCard, rateOf(100))
	for _, tc := range []struct{ exit, want string }{
		{checksumText, "waits for its next stop"}, // from the second try, which reads the configuration again
		{"VM 101: " + modifiedText, "waits for its next stop"},
		{lockTimeout, lockTimeout},
		{"VM is locked (backup)", "VM is locked (backup)"},
	} {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, first poll lost %v", tc.exit, lost), func(t *testing.T) {
				s, v := speedVM(t, "fl-s", []string{""})
				if lost {
					s, v = lostPoll(t)
				}
				v.before = func() (string, string) {
					v.pending["net0"] = same
					return "", tc.exit
				}
				_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
				if err == nil || !strings.Contains(err.Error(), tc.want) || v.n != 1 || len(v.writes) != 0 || v.pending["net0"] != same {
					t.Fatalf("%v, %d requests, writes %v, pending %v", err, v.n, v.writes, v.pending)
				}
			})
		}
	}
}

func TestApplyNetworkSpeedAfterALostPoll(t *testing.T) {
	s, v := lostPoll(t)
	if got, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil); err != nil || got != "100" || v.n != 1 {
		t.Fatalf("a task that ended well: %q, %v, writes %v", got, err, v.writes)
	}
	s, v = lostPoll(t)
	v.takes, v.exit = false, unplugFailed
	_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
	wantConflict(t, err, "did not take the change")
	if len(v.pending) != 0 {
		t.Fatal("our own change still waits", v.pending)
	}
}

func TestApplyNetworkSpeedTellsCardsApart(t *testing.T) {
	sent := nicWithRate(strings.Replace(speedCard, "02:00:00:00:00:01", "02:00:00:00:00:AB", 1), rateOf(100))
	for _, tc := range []struct {
		name, waits string
		kept        bool
	}{
		{"another bridge", strings.Replace(sent, "bridge=v1", "bridge=V1", 1), true},
		{"the MAC address in lower case", strings.Replace(sent, ":AB", ":ab", 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, v := speedVM(t, "fl-s", []string{""})
			v.conf["net0"] = nicWithRate(sent, "")
			v.takes, v.after = false, func() { v.pending["net0"] = tc.waits }
			_, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
			if _, kept := v.pending["net0"]; err == nil || v.conf["net0"] != nicWithRate(sent, "") || kept != tc.kept {
				t.Fatalf("%v, writes %v, pending %v", err, v.writes, v.pending)
			}
		})
	}
}

// A worker that has stopped since the inventory, or between two tries, is not written.
func TestApplyNetworkSpeedLeavesAStoppedWorker(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		stops        bool
		sent         int
		observed     string
	}{
		{"running", "running", false, 1, "100"},
		{"stopped", "stopped", false, 0, "0"},
		{"stops between two tries", "running", true, 1, "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := tc.status
			s, v := speedVM(t, "fl-s;pc-k8s-abc", []string{""}, fakeRoutes{
				"GET /api2/json/nodes/pve1/qemu/101/status/current": func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprintf(w, `{"data":{"status":%q,"qmpstatus":%q,"name":"a"}}`, status, status)
				}})
			if tc.stops {
				v.before = func() (string, string) {
					status = "stopped"
					return "", checksumText
				}
			}
			got, err := s.ApplyNetworkSpeed(t.Context(), "p1", 101, "u1", nil)
			if err != nil || got != tc.observed || v.n != tc.sent {
				t.Fatalf("%q, %v, %d requests, writes %v", got, err, v.n, v.writes)
			}
		})
	}
}

func shortSpeedTimeout(t *testing.T) {
	old := speedStartTimeout
	speedStartTimeout = 300 * time.Millisecond
	t.Cleanup(func() { speedStartTimeout = old })
}

func TestRollbackSetsTheSpeedBeforeTheStart(t *testing.T) {
	shortSpeedTimeout(t)
	archive := func(rate string) string {
		return fmt.Sprintf(`{"name":"a","digest":"d","smbios1":"uuid=u1","tags":"fl-s","scsi0":"zfs:vm-101-disk-0,size=10G","net0":%q}`, nicWithRate(speedCard, rate))
	}
	for _, tc := range []struct {
		name, was, rate string
		speeds          func(context.Context) (SpeedLookup, error)
		hangs           bool
	}{
		{"an old rate", "keep rollback config start served", rateOf(100), testSpeeds, false},
		{"nothing managed", "keep rollback start served", "5", func(context.Context) (SpeedLookup, error) { return nil, nil }, false},
		{"no database", "keep rollback start served", "5", func(context.Context) (SpeedLookup, error) { return nil, errors.New("down") }, false},
		{"a task that never ends", "keep rollback config start served", "5", testSpeeds, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, ctx := newOffOn(t)
			v.cfg, v.s.NetworkSpeeds, v.hangs = archive("5"), tc.speeds, tc.hangs
			err := v.s.RollbackServerSnapshot(ctx, "p1", "101", "s1", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
			if got := strings.Join(v.calls, " "); err != nil || got != tc.was || !strings.Contains(v.cfg, `bridge=v1`) || !strings.Contains(v.cfg, "rate="+tc.rate+`"`) {
				t.Fatalf("%v, calls %q, config %s", err, got, v.cfg)
			}
		})
	}
}

func TestRestoreSetsTheSpeedBeforeTheStart(t *testing.T) {
	shortSpeedTimeout(t)
	for _, tc := range []struct {
		name   string
		speeds func(context.Context) (SpeedLookup, error)
		hangs  bool
		writes int
	}{
		{"an old rate", testSpeeds, false, 1},
		{"no database", func(context.Context) (SpeedLookup, error) { return nil, errors.New("down") }, false, 0},
		{"a task that never ends", testSpeeds, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBackupCluster(t)
			b.s.NetworkSpeeds = tc.speeds
			b.afterCfg = fmt.Sprintf(`{"digest":"d","smbios1":"uuid=u1","tags":"fl-s","scsi0":"z:vm-101-disk-0,size=8G","net0":%q}`, speedCard+",rate=5")
			wrote := func() int {
				n := 0
				for _, o := range b.order {
					if strings.HasPrefix(o, "config ") && strings.Contains(o, "rate%3D"+rateOf(100)) {
						n++
					}
				}
				return n
			}
			const slow = "UPID:pve1:9:0:0:x:101:u:"
			b.requestHook = func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case strings.HasSuffix(r.URL.Path, "/status/start") && wrote() != tc.writes:
					t.Errorf("started after %v", b.order)
				case tc.hangs && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/qemu/101/config"):
					_ = r.ParseForm()
					b.order = append(b.order, "config "+r.PostForm.Encode())
					fmt.Fprintf(w, `{"data":%q}`, slow)
					return true
				case strings.HasSuffix(r.URL.Path, slow+"/status"):
					fmt.Fprint(w, `{"data":{"status":"running"}}`)
					return true
				}
				return false
			}
			if _, err := b.s.RestoreServerBackup(t.Context(), "p1", "101", "nas-backup", "nas-backup:backup/old", heldVolumes); err != nil || b.started != 1 || wrote() != tc.writes {
				t.Fatalf("%v, started %d, %v", err, b.started, b.order)
			}
		})
	}
}

// The disc of an ISO server is put right after its speed, and it starts as before.
func TestRollbackOfAnISOServerSetsTheSpeed(t *testing.T) {
	cfg := mediaConfigFixture()
	cfg["net0"], cfg["tags"] = speedCard+",rate=5", addTag(cfg.Str("tags"), "fl-s")
	running, b := true, &buildCluster{}
	s, f := mediaLifecycleFake(t, b, cfg, &running, 0)
	f.row.State = media.Deleting
	s.NetworkSpeeds = testSpeeds
	err := s.RollbackServerSnapshot(t.Context(), "p1", "500", "old", func(string) bool { return false }, func(context.Context, VMConfig, VMConfig) error { return nil })
	if err != nil || b.started != 1 || cfg.Str("net0") != nicWithRate(speedCard, rateOf(100)) || cfg.Str("sata4") != "" || cfg.Str("boot") != "order=sata0" || len(f.row.UsedBy) != 0 {
		t.Fatalf("%v, starts %d, %v, used %v", err, b.started, cfg, f.row.UsedBy)
	}
}

func TestHoldServer(t *testing.T) {
	s := &Service{ServiceID: "svc"}
	if _, _, held, err := s.HoldServer(t.Context(), 7, 0); err == nil || held {
		t.Fatal("no lock is no free pass")
	}
	s.FirewallLock = func(ctx context.Context, name string, lease, wait time.Duration) (context.Context, func(), bool, error) {
		if name != "pve-rebuild-admission/svc/7" || lease != time.Minute || wait != 0 {
			t.Error(name, lease, wait)
		}
		return nil, nil, false, nil
	}
	if _, _, held, err := s.HoldServer(t.Context(), 7, 0); err != nil || held {
		t.Fatal(held, err)
	}
}
