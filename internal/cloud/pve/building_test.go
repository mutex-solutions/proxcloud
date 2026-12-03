package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const buildUPID = "UPID:pve1:0:0:0:qmclone:9000:u:"

// buildCluster fakes a whole create of vm 500 on pve1 and records what was written. Tests replace single routes.
type buildCluster struct {
	mu      sync.Mutex
	clone   url.Values   // the clone call's form
	configs []url.Values // every config write, in order
	deleted int
	stopped int
	started int
	name    string // the VM's name as PVE has it
	disk    string // scsi0 of the clone
	lock    string
}

func (b *buildCluster) routes() fakeRoutes {
	// The clone's task is its own: a test fails it without failing the destroy that follows.
	const opUPID = "UPID:pve1:0:0:0:qmop:500:u:"
	cloneTask, task := say(fmt.Sprintf(`{"data":%q}`, buildUPID)), say(fmt.Sprintf(`{"data":%q}`, opUPID))
	const vm = "/api2/json/nodes/pve1/qemu/500"
	return fakeRoutes{
		"GET /api2/json/nodes/pve1/tasks/" + opUPID + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
		"GET /api2/json/cluster/nextid":                         say(`{"data":"500"}`),
		"POST /api2/json/nodes/pve1/qemu/9000/clone": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			b.mu.Lock()
			b.clone, b.name = r.PostForm, r.PostForm.Get("name")
			b.mu.Unlock()
			cloneTask(w, r)
		},
		"GET /api2/json/nodes/pve1/tasks/" + buildUPID + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
		"GET " + vm + "/config": func(w http.ResponseWriter, _ *http.Request) {
			b.mu.Lock()
			defer b.mu.Unlock()
			fmt.Fprintf(w, `{"data":{"name":%q,"scsi0":%q,"lock":%q}}`, b.name, b.disk, b.lock)
		},
		"POST " + vm + "/config": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			b.mu.Lock()
			b.configs = append(b.configs, r.PostForm)
			if n := r.PostForm.Get("name"); n != "" {
				b.name = n
			}
			b.mu.Unlock()
			task(w, r)
		},
		"PUT " + vm + "/config":            task,
		"PUT " + vm + "/resize":            task,
		"GET " + vm + "/firewall/rules":    say(`{"data":[]}`),
		"PUT " + vm + "/firewall/options":  say(`{"data":null}`),
		"GET /api2/json/cluster/sdn/vnets": say(`{"data":[]}`),
		"GET /api2/json/cluster/sdn/zones": say(`{"data":[]}`),
		"GET " + vm + "/firewall/ipset":    say(`{"data":[]}`),
		"POST " + vm + "/status/start": func(w http.ResponseWriter, r *http.Request) {
			b.mu.Lock()
			b.started++
			b.mu.Unlock()
			task(w, r)
		},
		"POST " + vm + "/status/stop": func(w http.ResponseWriter, r *http.Request) {
			b.mu.Lock()
			b.stopped++
			b.mu.Unlock()
			task(w, r)
		},
		"GET " + vm + "/status/current": func(w http.ResponseWriter, _ *http.Request) {
			b.mu.Lock()
			defer b.mu.Unlock()
			fmt.Fprintf(w, `{"data":{"status":"running","name":%q}}`, b.name)
		},
		"DELETE " + vm: func(w http.ResponseWriter, r *http.Request) {
			b.mu.Lock()
			b.deleted++
			b.mu.Unlock()
			task(w, r)
		},
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, _ *http.Request) {
			b.mu.Lock()
			defer b.mu.Unlock()
			fmt.Fprintf(w, `{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","pool":"tp-p1","name":%q,"lock":%q}]}`, b.name, b.lock)
		},
	}
}

func (b *buildCluster) service(t *testing.T, overrides fakeRoutes) *Service {
	t.Helper()
	routes := b.routes()
	for k, v := range overrides {
		routes[k] = v
	}
	_, c := fakePVE(t, routes)
	return &Service{C: c, PoolPrefix: "tp-"}
}

var buildReq = CreateServerReq{ProjectID: "p1", Name: "web-1", TemplateVMID: 9000, TemplateNode: "pve1",
	Spec: ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512, DiskGb: 20}}

// The clone is made under a build name and only the last config write, after every other step, gives the server its
// name: a create that stops anywhere before leaves a VM no sync takes for a server.
func TestCreateServerMarksTheBuild(t *testing.T) {
	b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=10G"}
	cr, err := b.service(t, nil).CreateServer(context.Background(), buildReq)
	if err != nil {
		t.Fatal(err)
	}
	if !IsBuildName(b.clone.Get("name")) {
		t.Fatalf("the clone was made as %q, want a build name", b.clone.Get("name"))
	}
	if len(b.configs) < 2 {
		t.Fatalf("config writes = %d, want the configure step and the naming", len(b.configs))
	}
	for i, w := range b.configs[:len(b.configs)-1] {
		if w.Get("name") != "" {
			t.Fatalf("config write %d of %d names the server before its build is whole", i+1, len(b.configs))
		}
	}
	if got := b.configs[len(b.configs)-1].Get("name"); got != "web-1" {
		t.Fatalf("the last config write names it %q, want web-1", got)
	}
	if b.started != 1 || b.deleted != 0 {
		t.Fatalf("started %d, deleted %d", b.started, b.deleted)
	}
	srv := cr.Data["server"].(map[string]any)
	if srv["name"] != "web-1" || cr.Data[DataCreateWarning] != nil {
		t.Fatalf("row = %+v", cr.Data)
	}
}

// A clone whose wait fails is rolled back: only once its task is known to have stopped, and only the VM that carries
// this create's own build name.
func TestCreateServerCloneWaitFails(t *testing.T) {
	lostTaskWait = 50 * time.Millisecond
	t.Cleanup(func() { lostTaskWait = time.Minute })
	const status = "GET /api2/json/nodes/pve1/tasks/" + buildUPID + "/status"
	failed := say(`{"data":{"status":"stopped","exitstatus":"clone failed: storage full"}}`)
	running := say(`{"data":{"status":"running"}}`)
	foreign := say(`{"data":[{"id":"qemu/500","type":"qemu","vmid":500,"node":"pve1","pool":"tp-p2","name":"someone-elses"}]}`)
	for _, c := range []struct {
		name      string
		overrides fakeRoutes
		timeout   time.Duration
		deleted   int
		left      bool
	}{
		{"the task failed and left the clone: destroyed", fakeRoutes{status: failed}, 0, 1, false},
		{"the task failed, the number is another create's VM: left alone", fakeRoutes{status: failed, "GET /api2/json/cluster/resources": foreign}, 0, 0, false},
		{"the task failed and removed the clone", fakeRoutes{status: failed, "GET /api2/json/cluster/resources": say(`{"data":[]}`)}, 0, 0, false},
		{"the wait ran out, the clone still runs and does not stop: left for the sweep",
			fakeRoutes{status: running, "DELETE /api2/json/nodes/pve1/tasks/" + buildUPID: say(`{"data":null}`)}, 300 * time.Millisecond, 0, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=10G"}
			ctx := context.Background()
			if c.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, c.timeout)
				defer cancel()
			}
			_, err := b.service(t, c.overrides).CreateServer(ctx, buildReq)
			var left *VMLeftError
			if err == nil || !strings.Contains(err.Error(), "clone") || errors.As(err, &left) != c.left {
				t.Fatalf("err = %v, want a failed clone with left = %v", err, c.left)
			}
			if b.deleted != c.deleted {
				t.Fatalf("destroys = %d, want %d", b.deleted, c.deleted)
			}
			if len(b.configs) != 0 {
				t.Fatalf("a failed clone was configured: %v", b.configs)
			}
		})
	}
}

// A burst of creates queues on the template's clone lock for as long as the clones ahead of it run: a create keeps
// retrying until its own clock ends, not for a fixed three tries.
func TestCreateServerWaitsForTheCloneLock(t *testing.T) {
	shortCloneBackoff(t)
	locked := func(n int) (fakeRoutes, *int) {
		b := &buildCluster{}
		clone := b.routes()["POST /api2/json/nodes/pve1/qemu/9000/clone"]
		calls := 0
		return fakeRoutes{"POST /api2/json/nodes/pve1/qemu/9000/clone": func(w http.ResponseWriter, r *http.Request) {
			if calls++; calls <= n {
				w.WriteHeader(http.StatusInternalServerError)
				fmt.Fprint(w, `{"errors":{"lock":"can't lock file '/var/lock/qemu-server/lock-9000.conf' - got timeout"}}`)
				return
			}
			clone(w, r)
		}}, &calls
	}
	t.Run("free after five refusals", func(t *testing.T) {
		b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=20G"}
		routes, calls := locked(5)
		cr, err := b.service(t, routes).CreateServer(context.Background(), buildReq)
		if err != nil || cr == nil {
			t.Fatalf("create = %v after %d clone calls, want it made once the lock frees", err, *calls)
		}
		if *calls != 6 || b.started != 1 {
			t.Fatalf("clone calls %d, started %d", *calls, b.started)
		}
	})
	t.Run("never free: ends with the create's clock", func(t *testing.T) {
		b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=20G"}
		routes, calls := locked(1 << 30)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, err := b.service(t, routes).CreateServer(ctx, buildReq)
		if err == nil || ctx.Err() == nil || *calls < 10 {
			t.Fatalf("err = %v after %d clone calls, want retries until the clock ran out", err, *calls)
		}
		if b.deleted != 0 || len(b.configs) != 0 {
			t.Fatalf("no clone was made, yet deleted %d, configs %d", b.deleted, len(b.configs))
		}
	})
	for attempt := range 30 {
		d := min(cloneBackoffBase<<min(attempt, 20), cloneBackoffMax)
		if got := cloneBackoff(attempt); got < d/2 || got > d {
			t.Fatalf("wait %d = %v, want between %v and %v", attempt, got, d/2, d)
		}
	}
}

// shortCloneBackoff makes the clone retries wait milliseconds for the test, and puts the real waits back after it.
func shortCloneBackoff(t *testing.T) {
	base, most := cloneBackoffBase, cloneBackoffMax
	cloneBackoffBase, cloneBackoffMax = time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { cloneBackoffBase, cloneBackoffMax = base, most })
}

// A project whose deletion starts while its create runs: the create is undone before the build gets its name, and
// answers no row.
func TestCreateServerUndoneWhenNoLongerWanted(t *testing.T) {
	b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=20G"}
	deleting := errors.New("This project is being deleted")
	req := buildReq
	req.StillWanted = func(context.Context) error { return deleting }
	cr, err := b.service(t, nil).CreateServer(context.Background(), req)
	if !errors.Is(err, deleting) || cr != nil {
		t.Fatalf("create = %v, %v; want no row and the refusal", cr, err)
	}
	var left *VMLeftError
	if errors.As(err, &left) || b.deleted != 1 || b.started != 0 || !IsBuildName(b.name) {
		t.Fatalf("deleted %d, started %d, name %q, left %v: want the build destroyed, never named or started", b.deleted, b.started, b.name, left)
	}
}

// A root disk that cannot be grown fails the create and takes the VM with it; a disk that is already as large is not
// touched; a server that does not start stays and the answer says so.
func TestCreateServerGrowAndStart(t *testing.T) {
	const vm = "/api2/json/nodes/pve1/qemu/500"
	t.Run("grow refused", func(t *testing.T) {
		b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=10G"}
		_, err := b.service(t, fakeRoutes{"PUT " + vm + "/resize": refuse}).CreateServer(context.Background(), buildReq)
		if err == nil || !strings.Contains(err.Error(), "grow root disk") {
			t.Fatalf("err = %v, want the failed grow", err)
		}
		if b.deleted != 1 || b.started != 0 || IsBuildName(b.name) == false {
			t.Fatalf("deleted %d, started %d, name %q: want the unfinished VM destroyed, never started or named", b.deleted, b.started, b.name)
		}
	})
	t.Run("already as large", func(t *testing.T) {
		b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=40G"}
		if _, err := b.service(t, fakeRoutes{"PUT " + vm + "/resize": refuse}).CreateServer(context.Background(), buildReq); err != nil {
			t.Fatalf("a disk larger than the flavor's was resized: %v", err)
		}
	})
	t.Run("start refused", func(t *testing.T) {
		b := &buildCluster{disk: "local-zfs:vm-500-disk-0,size=20G"}
		cr, err := b.service(t, fakeRoutes{"POST " + vm + "/status/start": refuse}).CreateServer(context.Background(), buildReq)
		if err != nil {
			t.Fatalf("a server that did not start is still created: %v", err)
		}
		if w, _ := cr.Data[DataCreateWarning].(string); !strings.Contains(w, "could not be started") {
			t.Fatalf("no warning on the row: %+v", cr.Data)
		}
		if b.deleted != 0 || b.name != "web-1" {
			t.Fatalf("deleted %d, name %q", b.deleted, b.name)
		}
	})
}

func TestBuildNames(t *testing.T) {
	now := time.Unix(1764554400, 0)
	name := newBuildName(now)
	if !IsBuildName(name) || !ValidVMName(name) || name == newBuildName(now) {
		t.Fatalf("build name %q", name)
	}
	if since, ok := buildingSince(name); !ok || !since.Equal(now) {
		t.Fatalf("since = %v %v", since, ok)
	}
	for _, n := range []string{"web-1", "pc-build", "pc-build-1", "pc-build-server", "pc-build-1764554400-xyz", "pc-img-build-x", "a-" + name, name + "-b"} {
		if IsBuildName(n) {
			t.Errorf("%q is a tenant's name, not a build name", n)
		}
	}
}

// What the sync lists: no SERVER and no VOLUME row for a VM under a build name, whatever its tags; and with the
// portal's rows at hand, no row for a VM without the proxcloud tag unless it already has one.
func TestSyncAdoptionRules(t *testing.T) {
	building := newBuildName(time.Now())
	page := func() []ClusterResource {
		return []ClusterResource{
			{Type: "qemu", VMID: 101, Name: "server", Node: "n1", Pool: "pc-p1", Tags: "proxcloud;fl-s", MaxDisk: 10 << 30},
			{Type: "qemu", VMID: 102, Name: building, Node: "n1", Pool: "pc-p1", Tags: "proxcloud;fl-s", MaxDisk: 10 << 30},
			{Type: "qemu", VMID: 103, Name: "legacy-untagged", Node: "n1", Pool: "pc-p1", MaxDisk: 10 << 30},
			{Type: "qemu", VMID: 104, Name: "put-there-by-hand", Node: "n1", Pool: "pc-p1", MaxDisk: 10 << 30},
		}
	}
	configs := func() map[int]VMConfig {
		out := map[int]VMConfig{}
		for id := 101; id <= 104; id++ {
			out[id] = VMConfig{"scsi0": fmt.Sprintf("local-zfs:vm-%d-disk-0,size=10G", id)}
		}
		return out
	}
	ids := func(t *testing.T, s *Service) (servers, volumeVMs string, skipped []SkippedVM) {
		t.Helper()
		sp := s.ServerSyncProvider("r", "p1", nil)
		rows, err := sp.List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var a, b []string
		for _, r := range rows {
			a = append(a, r.ExternalID)
		}
		vols, err := s.VolumeSyncProvider("r", "p1", nil).List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range vols {
			b = append(b, strconv.Itoa(v.Data["volume"].(map[string]any)["vmid"].(int)))
		}
		return strings.Join(a, ","), strings.Join(b, ","), sp.Skipped()
	}
	t.Run("without the portal's rows only the build name decides", func(t *testing.T) {
		s, _ := fakeVMInventoryService(t, page(), configs())
		servers, vols, skipped := ids(t, s)
		if servers != "101,103,104" || vols != "101,103,104" {
			t.Fatalf("servers %s, volumes of %s", servers, vols)
		}
		if len(skipped) != 1 || skipped[0].VMID != 102 || skipped[0].Reason != SkipBuilding {
			t.Fatalf("skipped = %+v", skipped)
		}
	})
	t.Run("an untagged VM keeps the row it has and gets none it does not have", func(t *testing.T) {
		s, _ := fakeVMInventoryService(t, page(), configs())
		s.KnownServers = func(context.Context, string) (map[string]bool, error) {
			return map[string]bool{"101": true, "103": true}, nil
		}
		servers, vols, skipped := ids(t, s)
		if servers != "101,103" || vols != "101,103" {
			t.Fatalf("servers %s, volumes of %s", servers, vols)
		}
		if len(skipped) != 2 || skipped[0].Reason != SkipBuilding || skipped[1].VMID != 104 || skipped[1].Reason != SkipUnmanaged {
			t.Fatalf("skipped = %+v", skipped)
		}
	})
	t.Run("the sampled sync follows the rows it was given", func(t *testing.T) {
		s, p := fakeVMInventoryService(t, page(), configs())
		rows, err := s.SampledServerProvider("r", "p1", p, map[string]*cloud.CloudResource{"103": {}}).List(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ExternalID != "101" || rows[1].ExternalID != "103" {
			t.Fatalf("rows = %+v", rows)
		}
	})
	t.Run("rows that cannot be read fail the list, they do not drop servers", func(t *testing.T) {
		s, _ := fakeVMInventoryService(t, page(), configs())
		s.KnownServers = func(context.Context, string) (map[string]bool, error) { return nil, errors.New("db down") }
		if _, err := s.ServerSyncProvider("r", "p1", nil).List(context.Background()); err == nil {
			t.Fatal("the list went on without knowing the portal's rows")
		}
	})
}

// ResolveVM is every tenant operation's way to a VM: it refuses one whose create has not finished.
func TestResolveVMRefusesABuild(t *testing.T) {
	b := &buildCluster{name: newBuildName(time.Now())}
	s := b.service(t, nil)
	_, err := s.ResolveVM(context.Background(), "p1", "500")
	if !errors.Is(err, ErrBuilding) || !errors.Is(err, ErrNotInProject) {
		t.Fatalf("err = %v, want ErrBuilding (a missing server to the tenant)", err)
	}
	if err := s.PowerAction(context.Background(), "p1", "500", "START"); !errors.Is(err, ErrBuilding) || b.started != 0 {
		t.Fatalf("PowerAction: err = %v, starts = %d", err, b.started)
	}
	b.name = "web-1"
	if vm, err := s.ResolveVM(context.Background(), "p1", "500"); err != nil || vm == nil {
		t.Fatalf("a finished server: %v %v", vm, err)
	}
}

// The sweep destroys what a create left unfinished once no create can still be at work on it, and nothing else.
func TestRemoveStaleBuilds(t *testing.T) {
	old := newBuildName(time.Now().Add(-buildingGrace - time.Minute))
	for _, c := range []struct {
		name    string
		vmName  string
		lock    string
		removed bool
	}{
		{"older than any create", old, "", true},
		{"a create may still be at work", newBuildName(time.Now().Add(-buildingGrace + time.Minute)), "", false},
		{"locked: a task is at work on it", old, "clone", false},
		{"a finished server", "web-1", "", false},
		{"a tenant's name that only looks alike", "pc-build-server", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := &buildCluster{name: c.vmName, lock: c.lock}
			removed, err := b.service(t, nil).RemoveStaleBuilds(context.Background(), "p1")
			if err != nil {
				t.Fatal(err)
			}
			if c.removed != (len(removed) == 1 && removed[0] == 500) || c.removed != (b.deleted == 1) {
				t.Fatalf("removed = %v, destroys = %d, want removed = %v", removed, b.deleted, c.removed)
			}
		})
	}
	t.Run("renamed while the sweep looked: the create finished", func(t *testing.T) {
		b := &buildCluster{name: old}
		s := b.service(t, fakeRoutes{"GET /api2/json/nodes/pve1/qemu/500/config": say(`{"data":{"name":"web-1"}}`)})
		if removed, _ := s.RemoveStaleBuilds(context.Background(), "p1"); len(removed) != 0 || b.deleted != 0 {
			t.Fatalf("removed = %v, destroys = %d", removed, b.deleted)
		}
	})
	t.Run("another project's pool", func(t *testing.T) {
		b := &buildCluster{name: old}
		if removed, _ := b.service(t, nil).RemoveStaleBuilds(context.Background(), "p2"); len(removed) != 0 || b.deleted != 0 {
			t.Fatalf("removed = %v, destroys = %d", removed, b.deleted)
		}
	})
	t.Run("a destroy that is not confirmed is reported and tried again", func(t *testing.T) {
		b := &buildCluster{name: old}
		removed, err := b.service(t, fakeRoutes{"DELETE /api2/json/nodes/pve1/qemu/500": refuse}).RemoveStaleBuilds(context.Background(), "p1")
		if err == nil || len(removed) != 0 {
			t.Fatalf("removed = %v, err = %v", removed, err)
		}
	})
}
