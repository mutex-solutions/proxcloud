package pve

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const (
	busyVM       = "/api2/json/nodes/pve1/qemu/500"
	busyLockFile = "can't lock file '/var/lock/qemu-server/lock-500.conf' - got timeout"
	busyNoTask   = "got no worker upid - start worker failed"
	busyUPID     = "UPID:pve1:0:0:9:qmop:500:u:"
)

// busySite is a create whose chosen request finds something busy the first n times.
type busySite struct {
	*buildCluster
	t    *testing.T
	uuid string // of VM 500
	tags string
	hits int
	s    *Service
}

func newBusySite(t *testing.T, route string, matches func(url.Values) bool, n int, text string, inTask bool) *busySite {
	t.Helper()
	shortCloneBackoff(t)
	f := &busySite{buildCluster: &buildCluster{disk: "local-zfs:vm-500-disk-0,size=10G"}, t: t, uuid: "ours"}
	routes := f.routes()
	routes["GET "+busyVM+"/config"] = func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		fmt.Fprintf(w, `{"data":{"name":%q,"scsi0":%q,"smbios1":"uuid=%s","tags":%q}}`, f.name, f.disk, f.uuid, f.tags)
	}
	routes["GET "+busyVM+"/status/current"] = func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		status := "stopped"
		if f.started > 0 {
			status = "running"
		}
		fmt.Fprintf(w, `{"data":{"status":%q,"name":%q}}`, status, f.name)
	}
	routes["GET /api2/json/nodes/pve1/tasks/"+busyUPID+"/status"] = say(fmt.Sprintf(`{"data":{"status":"stopped","exitstatus":%q}}`, text))
	if next := routes[route]; next != nil {
		routes[route] = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			f.mu.Lock()
			busy := (matches == nil || matches(r.PostForm)) && f.hits < n
			if busy {
				f.hits++
			}
			f.mu.Unlock()
			switch {
			case !busy:
				next(w, r)
			case inTask:
				fmt.Fprintf(w, `{"data":%q}`, busyUPID)
			case text == "595" || text == "596":
				w.WriteHeader(map[string]int{"595": 595, "596": 596}[text])
			default:
				dies(text)(w, r)
			}
		}
	}
	_, c := fakePVE(t, routes)
	f.s = &Service{C: c, PoolPrefix: "tp-"}
	return f
}

// counts answers what was done to the VM.
func (f *busySite) counts() (hits, named, started, deleted int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.configs {
		if w.Has("name") {
			named++
		}
	}
	return f.hits, named, f.started, f.deleted
}

func naming(form url.Values) bool { return form.Has("name") }

func configuring(form url.Values) bool { return !form.Has("name") }

// busySteps is every step of a create that a busy VM, storage, firewall file or node can refuse once the clone is there.
var busySteps = []struct {
	name, route string
	matches     func(url.Values) bool
	text        string
	inTask      bool
}{
	{"read the config, no connection to the node", "GET " + busyVM + "/config", nil, "595", false},
	{"read the config, the node went away", "GET " + busyVM + "/config", nil, "596", false},
	{"configure", "POST " + busyVM + "/config", configuring, busyLockFile, false},
	{"configure, in its task", "POST " + busyVM + "/config", configuring, busyLockFile, true},
	{"configure, a backup", "POST " + busyVM + "/config", configuring, "VM is locked (backup)", true},
	{"configure, the storage", "POST " + busyVM + "/config", configuring, "cfs-lock 'storage-nas' error: got lock request timeout", true},
	{"configure, no connection to the node", "POST " + busyVM + "/config", configuring, "595", false},
	{"grow", "PUT " + busyVM + "/resize", nil, busyLockFile, false},
	{"grow, in its task", "PUT " + busyVM + "/resize", nil, busyLockFile, true},
	{"grow, the storage", "PUT " + busyVM + "/resize", nil, "can't lock file '/var/lock/pve-manager/pve-storage-local-zfs' - got timeout", true},
	{"firewall", "PUT " + busyVM + "/firewall/options", nil, "cfs-lock 'firewall-vm-500' error: got lock request timeout", false},
	{"rename", "POST " + busyVM + "/config", naming, busyLockFile, false},
	{"rename, in its task", "POST " + busyVM + "/config", naming, busyLockFile, true},
	{"start", "POST " + busyVM + "/status/start", nil, busyLockFile, false},
	{"start, in its task", "POST " + busyVM + "/status/start", nil, busyLockFile, true},
	{"start, no task", "POST " + busyVM + "/status/start", nil, busyNoTask, false},
}

// A create that was accepted goes on with the VM it has when a step finds it busy for a moment.
func TestCreateServerWaitsForABusyVM(t *testing.T) {
	for _, step := range busySteps {
		t.Run(step.name, func(t *testing.T) {
			f := newBusySite(t, step.route, step.matches, 2, step.text, step.inTask)
			clones := 0
			req := buildReq
			req.Cloned = func(_ context.Context, _ int, uuid string) error {
				if uuid == "" {
					clones++
				}
				return nil
			}
			cr, err := f.s.CreateServer(t.Context(), req)
			if err != nil || cr.ExternalID != "500" || cr.Data[DataCreateWarning] != nil {
				t.Fatalf("create = %+v, %v; want the server, started", cr, err)
			}
			if hits, named, started, deleted := f.counts(); hits != 2 || clones != 1 || named != 1 || started != 1 || deleted != 0 {
				t.Fatalf("busy %d times, %d clones, named %d, started %d, deleted %d; want one server, made once", hits, clones, named, started, deleted)
			}
		})
	}
}

// Busy until the create's own time ends: the build is undone, and the answer says what the customer can do.
func TestCreateServerBusyUntilItsTimeEnds(t *testing.T) {
	for _, step := range busySteps {
		if strings.HasPrefix(step.name, "start") || strings.HasPrefix(step.name, "read") {
			continue // the start has a limit of its own; a VM that cannot be read is left to the sweep
		}
		t.Run(step.name, func(t *testing.T) {
			f := newBusySite(t, step.route, step.matches, 1<<30, step.text, step.inTask)
			ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
			defer cancel()
			_, err := f.s.CreateServer(ctx, buildReq)
			var left *VMLeftError
			if !errors.Is(err, ErrStayedBusy) || errors.As(err, &left) {
				t.Fatalf("err = %v, want ErrStayedBusy and nothing left", err)
			}
			if hits, named, started, deleted := f.counts(); hits < 2 || named != 0 || started != 0 || deleted != 1 {
				t.Fatalf("busy %d times, named %d, started %d, deleted %d; want the build undone once", hits, named, started, deleted)
			}
		})
	}
}

// A node that has died does not come back in the time of a create, whose worker other locations need.
func TestCreateServerGivesUpOnANodeThatIsGone(t *testing.T) {
	was := nodeGoneFor
	nodeGoneFor = 100 * time.Millisecond
	t.Cleanup(func() { nodeGoneFor = was })
	for name, tc := range map[string]struct {
		route   string
		deleted int
	}{"clone": {"POST /api2/json/nodes/pve1/qemu/9000/clone", 0}, "configure": {"POST " + busyVM + "/config", 1}} {
		t.Run(name, func(t *testing.T) {
			f := newBusySite(t, tc.route, nil, 1<<30, "595", false)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			_, err := f.s.CreateServer(ctx, buildReq)
			if !errors.Is(err, ErrStayedBusy) || !errors.Is(err, ErrNodeGone) || ctx.Err() != nil {
				t.Fatalf("err = %v, the create's time is over: %v; want ErrStayedBusy for a node that is gone, before its end", err, ctx.Err())
			}
			if hits, named, started, deleted := f.counts(); hits < 2 || named != 0 || started != 0 || deleted != tc.deleted {
				t.Fatalf("asked %d times, named %d, started %d, deleted %d", hits, named, started, deleted)
			}
		})
	}
	var gone nodeGone // only an absence without a break counts
	if gone.tooLong(true) {
		t.Fatal("the first missing answer is too long")
	}
	time.Sleep(nodeGoneFor)
	if gone.tooLong(false) || gone.tooLong(true) {
		t.Fatal("an answer in between does not count")
	}
}

// The server exists when it is started: a start that stays busy leaves it stopped, and says so.
func TestCreateServerWhoseStartStaysBusy(t *testing.T) {
	was := startBusyFor
	startBusyFor = 200 * time.Millisecond
	t.Cleanup(func() { startBusyFor = was })
	for _, text := range []string{busyLockFile, busyNoTask} {
		t.Run(text, func(t *testing.T) {
			f := newBusySite(t, "POST "+busyVM+"/status/start", nil, 1<<30, text, text == busyLockFile)
			cr, err := f.s.CreateServer(t.Context(), buildReq)
			if err != nil || cr.Data[DataCreateWarning] == nil {
				t.Fatalf("create = %+v, %v; want the server with a warning", cr, err)
			}
			srv := cr.Data["server"].(map[string]any)
			if fault, _ := srv["fault"].(map[string]any); srv["status"] != "SHUTOFF" || fault["message"] != createNotStarted {
				t.Fatalf("row %+v; want it off, with the reason", srv)
			}
			if hits, named, started, deleted := f.counts(); hits < 2 || named != 1 || started != 0 || deleted != 0 {
				t.Fatalf("busy %d times, named %d, started %d, deleted %d", hits, named, started, deleted)
			}
		})
	}
}

// A node that answered that it began no task may have begun it: the VM runs, and is not started a second time.
func TestCreateServerStartedAfterAllIsNotStartedAgain(t *testing.T) {
	var f *busySite
	f = newBusySite(t, "POST "+busyVM+"/status/start", func(url.Values) bool { f.started = 1; return true }, 1<<30, busyNoTask, false)
	cr, err := f.s.CreateServer(t.Context(), buildReq)
	if err != nil || cr.Data[DataCreateWarning] != nil {
		t.Fatalf("create = %+v, %v", cr, err)
	}
	if srv := cr.Data["server"].(map[string]any); srv["status"] != "ACTIVE" || srv["fault"] != nil || f.hits != 1 {
		t.Fatalf("row %+v after %d starts", srv, f.hits)
	}
}

// The number can go to another VM while the start waits: no row stands for that one, and it is not started or removed. A
// swap that no wait noticed shows when the server is read back.
func TestCreateServerStartDoesNotTakeAnotherVM(t *testing.T) {
	for _, hits := range []int{1, 0} {
		for _, resumed := range []bool{false, true} {
			t.Run(fmt.Sprintf("refused=%d/resumed=%t", hits, resumed), func(t *testing.T) {
				var f *busySite
				f = newBusySite(t, "POST "+busyVM+"/status/start", func(url.Values) bool {
					f.name, f.uuid = "replacement", "theirs"
					return true
				}, hits, busyNoTask, false)
				create := func() (*cloud.CloudResource, error) { return f.s.CreateServer(t.Context(), buildReq) }
				if resumed {
					f.name, f.tags = buildReq.Name, TagManaged
					create = func() (*cloud.CloudResource, error) { return f.s.ResumedServer(t.Context(), buildReq, 500, "ours") }
				}
				cr, err := create()
				if cr != nil || !errors.Is(err, ErrOtherVM) {
					t.Fatalf("row %+v, %v; want ErrOtherVM", cr, err)
				}
				if _, _, started, deleted := f.counts(); started != 1-hits || f.stopped != 0 || deleted != 0 {
					t.Fatalf("started %d, stopped %d, deleted %d", started, f.stopped, deleted)
				}
			})
		}
	}
}

// A refused request that is made again must not reach a VM that got the number meanwhile.
func TestCreateServerDoesNotWriteToAnotherVMAfterItsWait(t *testing.T) {
	f := newBusySite(t, "POST "+busyVM+"/config", naming, 1, busyLockFile, false)
	req := buildReq
	req.StillWanted = func(context.Context) error { // the last thing before the rename
		f.mu.Lock()
		defer f.mu.Unlock()
		f.uuid = "theirs"
		return nil
	}
	_, err := f.s.CreateServer(t.Context(), req)
	if !errors.Is(err, ErrOtherVM) {
		t.Fatalf("err = %v, want ErrOtherVM", err)
	}
	if hits, named, started, deleted := f.counts(); hits != 1 || named != 0 || started != 0 || deleted != 0 {
		t.Fatalf("busy %d times, named %d, started %d, deleted %d; want the other VM untouched", hits, named, started, deleted)
	}
}

// Nobody knows the VM's uuid before the first look at it: a VM that got the number before that look is told by its name.
func TestCreateServerDoesNotTakeAVMThatGotItsNumber(t *testing.T) {
	var f *busySite
	f = newBusySite(t, "GET "+busyVM+"/config", func(url.Values) bool { // while the node does not answer
		f.name, f.uuid = "web-other", "theirs"
		return true
	}, 1, "595", false)
	recorded := ""
	req := buildReq
	req.Cloned = func(_ context.Context, _ int, uuid string) error {
		recorded += uuid
		return nil
	}
	_, err := f.s.CreateServer(t.Context(), req)
	if !errors.Is(err, ErrOtherVM) || recorded != "" {
		t.Fatalf("err = %v, recorded %q; want ErrOtherVM and no uuid", err, recorded)
	}
	if hits, _, started, deleted := f.counts(); hits != 1 || len(f.configs) != 0 || started != 0 || f.stopped != 0 || deleted != 0 {
		t.Fatalf("busy %d times, writes %v, started %d, stopped %d, deleted %d; want the other VM untouched", hits, f.configs, started, f.stopped, deleted)
	}
}

// Without a uuid nothing tells the VM from the next one under its number: a write is not made again.
func TestWhenFreeNeedsAnIdentity(t *testing.T) {
	shortCloneBackoff(t)
	tries := 0
	err := (&Service{}).WhenFree(t.Context(), "pve1", 500, "", func() error { tries++; return &APIError{Status: 595} })
	if !errors.Is(err, ErrOtherVM) || tries != 1 {
		t.Fatalf("%v after %d tries", err, tries)
	}
}

// Proxmox answers with a text per field: a lock is one of them, and the others are the customer's.
func TestBusyLogsKeepProxmoxsAnswerOut(t *testing.T) {
	shortCloneBackoff(t)
	var log bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	_, c := fakePVE(t, fakeRoutes{"GET " + busyVM + "/config": say(`{"data":{"smbios1":"uuid=ours"}}`)})
	answer := &APIError{Status: 500, Errors: map[string]string{"lock": "VM is locked (backup)", "config": "private-value"}}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	err := (&Service{C: c}).WhenFree(ctx, "pve1", 500, "ours", func() error { return answer })
	if !errors.Is(err, ErrStayedBusy) || strings.Contains(err.Error(), "private-value") {
		t.Fatalf("err = %v", err)
	}
	cloneAgain(t.Context(), 0, CloneOpts{NewID: 500}, answer)
	if got := log.String(); strings.Contains(got, "private-value") || strings.Count(got, "the VM is locked (HTTP 500)") < 3 {
		t.Fatalf("log: %s", got)
	}
}

// The wait for the rename can be long: a project that was suspended or deleted during it gets no server.
func TestCreateServerAsksAgainAfterItsWait(t *testing.T) {
	gone := errors.New("the project was suspended")
	f := newBusySite(t, "POST "+busyVM+"/config", naming, 1, busyLockFile, false)
	asked := 0
	req := buildReq
	req.StillWanted = func(context.Context) error {
		if asked++; asked > 1 {
			return gone
		}
		return nil
	}
	_, err := f.s.CreateServer(t.Context(), req)
	if _, named, started, deleted := f.counts(); !errors.Is(err, gone) || named != 0 || started != 0 || deleted != 1 {
		t.Fatalf("err %v, named %d, started %d, deleted %d; want the build undone", err, named, started, deleted)
	}
}

// The clone itself: the lock of the template, a backup of it, a busy storage and a node out of reach all end by themselves.
func TestCreateServerClonesAgainWhenItsSourceIsBusy(t *testing.T) {
	for name, exit := range map[string]string{
		"the template's lock":           "can't lock file '/var/lock/qemu-server/lock-9000.conf' - got timeout",
		"a backup of the template":      "VM is locked (backup)",
		"the lock of a local storage":   "clone failed: can't lock file '/var/lock/pve-manager/pve-storage-local-lvm' - got timeout",
		"the lock of a shared storage":  "clone failed: cfs-lock 'storage-nas' error: got lock request timeout",
		"a storage's lock, at its head": "cfs-lock 'storage-nas' error: got lock request timeout",
	} {
		t.Run(name, func(t *testing.T) {
			shortCloneBackoff(t)
			b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=20G"}
			var asked askedVMIDs
			cr, err := b.service(t, loseClones(b.routes(), 1, 499, exit, &asked)).CreateServer(t.Context(), buildReq)
			if err != nil || cr.ExternalID != "500" || len(asked.list()) != 2 || b.started != 1 || b.deleted != 0 {
				t.Fatalf("create = %+v, %v after clones under %v, started %d, deleted %d", cr, err, asked.list(), b.started, b.deleted)
			}
		})
		t.Run(name+", until its time ends", func(t *testing.T) {
			shortCloneBackoff(t)
			b := &buildCluster{}
			var asked askedVMIDs
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, err := b.service(t, loseClones(b.routes(), 1<<30, 499, exit, &asked)).CreateServer(ctx, buildReq)
			var left *VMLeftError
			if err == nil || ctx.Err() == nil || errors.As(err, &left) || len(asked.list()) < 2 || b.deleted != 0 {
				t.Fatalf("err = %v after %d clones, deleted %d; want tries until the clock ran out", err, len(asked.list()), b.deleted)
			}
		})
	}
	t.Run("no connection to the node", func(t *testing.T) {
		f := newBusySite(t, "POST /api2/json/nodes/pve1/qemu/9000/clone", nil, 2, "595", false)
		if cr, err := f.s.CreateServer(t.Context(), buildReq); err != nil || cr.ExternalID != "500" || f.hits != 2 {
			t.Fatalf("create = %+v, %v after %d refusals", cr, err, f.hits)
		}
	})
	// The node may have begun that one: a second clone could be a second VM.
	t.Run("the node went away with the request", func(t *testing.T) {
		f := newBusySite(t, "POST /api2/json/nodes/pve1/qemu/9000/clone", nil, 1, "596", false)
		if _, err := f.s.CreateServer(t.Context(), buildReq); err == nil || f.hits != 1 || f.clone != nil {
			t.Fatalf("err = %v after %d answers; want no second clone", err, f.hits)
		}
	})
}

// A clone that failed for its storage is made again only when it left no VM.
func TestCloneThatLeftItsVMIsNotMadeAgain(t *testing.T) {
	shortCloneBackoff(t)
	b := &buildCluster{}
	var asked askedVMIDs
	routes := loseClones(b.routes(), 1, 499, "clone failed: cfs-lock 'storage-nas' error: got lock request timeout", &asked)
	clone := routes["POST /api2/json/nodes/pve1/qemu/9000/clone"]
	name := ""
	var mu sync.Mutex
	routes["POST /api2/json/nodes/pve1/qemu/9000/clone"] = func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		name = r.PostForm.Get("name")
		mu.Unlock()
		clone(w, r)
	}
	nextID := routes["GET /api2/json/cluster/nextid"]
	routes["GET /api2/json/cluster/nextid"] = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("vmid") == "499" {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"errors":{"vmid":"VM 499 already exists"}}`)
			return
		}
		nextID(w, r)
	}
	wait := LeftVolumeWait
	LeftVolumeWait = 0
	t.Cleanup(func() { LeftVolumeWait = wait })
	routes["GET /api2/json/cluster/resources"] = func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(w, `{"data":[{"id":"qemu/499","type":"qemu","vmid":499,"node":"pve1","pool":"tp-p1","name":%q}]}`, name)
	}
	if _, err := b.service(t, routes).CreateServer(t.Context(), buildReq); err == nil || len(asked.list()) != 1 {
		t.Fatalf("err = %v after clones under %v; want one clone", err, asked.list())
	}
}

// A volume that did not get the lock of its VM or its storage is asked for again, a few times since a request waits for it.
// One that stays busy is known not to be made, with and without the journal.
func TestAddVolumeWaitsForABusyVM(t *testing.T) {
	shortCloneBackoff(t)
	const config = "POST /api2/json/nodes/pve1/qemu/102/config"
	for _, text := range []string{"can't lock file '/var/lock/qemu-server/lock-102.conf' - got timeout", "cfs-lock 'storage-nas' error: got lock request timeout"} {
		for _, inTask := range []bool{false, true} {
			if !inTask && strings.HasPrefix(text, "cfs-lock") {
				continue // a disk is allocated in the task
			}
			for busy, want := range map[int]int{1: 2, 1 << 30: snapshotLockAttempts} {
				for _, journal := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/task=%t/busy=%d/journal=%t", text, inTask, busy, journal), func(t *testing.T) {
						const lost, done = "UPID:pve1:0:0:1:qmconfig:102:u:", "UPID:pve1:0:0:2:qmconfig:102:u:"
						asked, made := 0, 0
						disks := `"scsi0":"local-zfs:vm-102-disk-0,size=10G"`
						s, m, _ := refusalCluster(t, fakeRoutes{
							config: func(w http.ResponseWriter, r *http.Request) {
								_ = r.ParseForm()
								switch asked++; {
								case asked > busy:
									made++
									disks += `,"scsi1":"nas:102/vm-102-disk-1.raw,size=` + strings.TrimPrefix(r.PostForm.Get("scsi1"), "nas:") + `G"`
									fmt.Fprintf(w, `{"data":%q}`, done)
								case inTask:
									fmt.Fprintf(w, `{"data":%q}`, lost)
								default:
									dies(text)(w, r)
								}
							},
							"GET /api2/json/nodes/pve1/qemu/102/config": func(w http.ResponseWriter, _ *http.Request) {
								fmt.Fprintf(w, `{"data":{"smbios1":"uuid=target",%s}}`, disks)
							},
							"GET /api2/json/nodes/pve1/tasks/" + lost + "/status": say(fmt.Sprintf(`{"data":{"status":"stopped","exitstatus":%q}}`, text)),
							"GET /api2/json/nodes/pve1/tasks/" + done + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
						})
						if !journal {
							s.HolderOperations = nil
						}
						slot, _, err := s.AddVolumeReceipt(t.Context(), "p1", "102", 5, "nas", 0)
						if asked != want || m.pending != nil {
							t.Fatalf("asked %d times, want %d; journal %+v, %v", asked, want, m.pending, err)
						}
						if busy == 1 && (err != nil || slot != "scsi1" || made != 1) {
							t.Fatalf("slot %q, %v, made %d; want one disk", slot, err, made)
						}
						if busy > 1 && (!errors.Is(err, ErrVolumeNotMade) || made != 0) {
							t.Fatalf("%v, made %d; want ErrVolumeNotMade", err, made)
						}
					})
				}
			}
		}
	}
}

// With the journal the config is read before the write. A lock that it names is the same "try again" as Proxmox's own.
func TestAddVolumeWaitsForALockInTheConfig(t *testing.T) {
	shortCloneBackoff(t)
	for locked, want := range map[int]int{1: 1, 1 << 30: 0} {
		t.Run(fmt.Sprint(locked), func(t *testing.T) {
			const done = "UPID:pve1:0:0:2:qmconfig:102:u:"
			looks, made := 0, 0
			disks := `"scsi0":"local-zfs:vm-102-disk-0,size=10G"`
			s, m, _ := refusalCluster(t, fakeRoutes{
				"POST /api2/json/nodes/pve1/qemu/102/config": func(w http.ResponseWriter, _ *http.Request) {
					made++
					disks += `,"scsi1":"nas:102/vm-102-disk-1.raw,size=5G"`
					fmt.Fprintf(w, `{"data":%q}`, done)
				},
				"GET /api2/json/nodes/pve1/qemu/102/config": func(w http.ResponseWriter, r *http.Request) {
					lock := ""
					if r.URL.Query().Get("current") == "1" {
						if looks++; looks <= locked {
							lock = `"lock":"backup",`
						}
					}
					fmt.Fprintf(w, `{"data":{"smbios1":"uuid=target",%s%s}}`, lock, disks)
				},
				"GET /api2/json/nodes/pve1/tasks/" + done + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
			})
			_, _, err := s.AddVolumeReceipt(t.Context(), "p1", "102", 5, "nas", 0)
			if made != want || m.pending != nil || (want == 1) != (err == nil) || (want == 0) != errors.Is(err, ErrVolumeNotMade) {
				t.Fatalf("made %d, want %d; journal %+v, %v", made, want, m.pending, err)
			}
			// The handler's "try again" goes by these words.
			if want == 0 && (looks != snapshotLockAttempts || !strings.Contains(err.Error(), "VM is locked")) {
				t.Fatalf("looked %d times: %v", looks, err)
			}
		})
	}
}

// A task that ended on the lock of the storage can have made the disk before: that one is the customer's now, and neither a
// second one is made nor the create said to have made nothing.
func TestAddVolumeThatLeftItsDiskIsNotMadeAgain(t *testing.T) {
	shortCloneBackoff(t)
	const lost, done = "UPID:pve1:0:0:1:qmconfig:102:u:", "UPID:pve1:0:0:2:qmconfig:102:u:"
	for _, journal := range []bool{false, true} {
		for _, then := range []string{lost, done} {
			t.Run(fmt.Sprintf("journal=%t/%s", journal, then), func(t *testing.T) {
				asked, disks := 0, `"scsi0":"local-zfs:vm-102-disk-0,size=10G"`
				s, m, _ := refusalCluster(t, fakeRoutes{
					"POST /api2/json/nodes/pve1/qemu/102/config": func(w http.ResponseWriter, _ *http.Request) {
						if asked++; asked == 1 {
							disks += `,"unused0":"nas:102/vm-102-disk-1.raw"`
							fmt.Fprintf(w, `{"data":%q}`, lost)
							return
						}
						disks += fmt.Sprintf(`,"scsi%d":"nas:102/vm-102-disk-%d.raw,size=5G"`, asked, asked)
						fmt.Fprintf(w, `{"data":%q}`, then)
					},
					"GET /api2/json/nodes/pve1/qemu/102/config": func(w http.ResponseWriter, _ *http.Request) {
						fmt.Fprintf(w, `{"data":{"smbios1":"uuid=target",%s}}`, disks)
					},
					"GET /api2/json/nodes/pve1/tasks/" + lost + "/status": say(`{"data":{"status":"stopped","exitstatus":"cfs-lock 'storage-nas' error: got lock request timeout"}}`),
					"GET /api2/json/nodes/pve1/tasks/" + done + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
				})
				if !journal {
					s.HolderOperations = nil
				}
				_, _, err := s.AddVolumeReceipt(t.Context(), "p1", "102", 5, "nas", 0)
				wantConflict(t, err, "now a detached volume")
				if asked != 1 || m.pending != nil || errors.Is(err, ErrVolumeNotMade) {
					t.Fatalf("asked %d times, journal %+v, %v", asked, m.pending, err)
				}
			})
		}
	}
}

func TestBusyIsOnlyALockThatWasNotHad(t *testing.T) {
	for text, want := range map[string]bool{
		busyLockFile:            true,
		"VM is locked":          true,
		"VM is locked (backup)": true,
		"cfs-lock 'storage-nas' error: got lock request timeout":                               true,
		"cfs-lock 'firewall-vm-500' error: got lock request timeout":                           true,
		"unable to create VM 500 - cfs-lock 'storage-nas' error: got lock request timeout":     true,
		"can't lock file '/var/lock/qemu-server/lock-500.conf' - Permission denied":            false,
		"clone failed: " + busyLockFile:                                                        false,
		"storage 'nas' is full":                                                                false,
		busyNoTask:                                                                             false,
		"cfs-lock 'storage-nas' error: no quorum!":                                             false,
		"clone failed: cfs-lock 'storage-nas' error: got lock request timeout, disk left":      false,
		"403 Permission check failed (/vms/500, VM.Config.Options) VM is locked (backup) text": false,
	} {
		for kind, err := range map[string]error{"task": &TaskFailedError{ExitStatus: text}, "answer": &APIError{Status: 500, Message: text}} {
			if got := Busy(fmt.Errorf("step: %w", err)); got != want {
				t.Errorf("Busy(%s %q) = %v, want %v", kind, text, got, want)
			}
		}
	}
	if Busy(context.DeadlineExceeded) || Busy(nil) || !Busy(ErrFirewallLockBusy) || !Busy(ErrSeedOperationPending) || Busy(fmt.Errorf("seed: %w", errSeedClaimLeft)) {
		t.Error("Busy is wrong about an error of our own")
	}
}
