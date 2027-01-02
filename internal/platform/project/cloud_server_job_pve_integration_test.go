//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// buildFakeVM is one VM of buildFake.
type buildFakeVM struct {
	name, pool, lock, tags, status string
	joins                          [2]string // the name and the pool that a clone at work gets at its end
	uuid                           string    // SMBIOS UUID: PVE gives every clone its own
	template                       bool
	cores, memMiB                  int            // a clone has its template's until its config write sets them
	config                         map[string]any // of a VM made from nothing (POST /qemu); nil for a clone
	// denied: the token has no right on the VM, so its reads answer 403. dying: a destroy runs on it. Proxmox took it out of
	// its pool, and the token's rights with it, so the lists leave it out as well.
	denied, dying bool
}

func (vm *buildFakeVM) templateFlag() int {
	if vm.template {
		return 1
	}
	return 0
}

// buildFake is a Proxmox cluster with one node and template 9000, enough for CreateServer and its rollback. A clone
// made while hold is set stays locked, its task running, until release: PVE goes on with a clone whatever became of
// the process that started it. Until its end it has no name and is in no pool, where the portal's token does not see it;
// one that crash cuts off stays so.
type buildFake struct {
	mu      sync.Mutex
	vms     map[int]*buildFakeVM
	tasks   map[string]int    // UPID → the vmid of a clone still running (0: done)
	exits   map[string]string // UPID → exitstatus of a finished task when not OK (a failed power task, a clone that lost its vmid)
	n       int
	hold    bool
	clones  int
	deletes int
	// holdPower makes the power tasks the fake hands out run until the test ends them (f.finish).
	holdPower bool
	// powerExit, when set, makes every power task end at once with that exit status (not OK) instead of OK.
	powerExit string
	// taskPolls counts the task status reads served: a power action answer must not poll its task.
	taskPolls int
	// powerUPIDs records the UPIDs powerTask handed out, in order (the last one = the latest accepted task).
	powerUPIDs []string
	// nodeDown makes pve1 offline in the node list. gate, when set, sees each request before it is served, and may
	// hold it: false answers it with an error.
	nodeDown bool
	gate     func(*http.Request) bool
	// lose, when set, sees each clone's new vmid under the lock. An answer other than "" is the error the accepted
	// clone's task ends with before it made anything.
	lose func(newid int) string
	// disks are the volumes of the VMs made from nothing, by volume id. reads are answers to reads the fake has no
	// other for, by path.
	disks map[string]int
	reads map[string]any
}

var (
	fakeVMPath   = regexp.MustCompile(`^/api2/json/nodes/pve1/qemu/(\d+)(/.*)?$`)
	fakeTaskPath = regexp.MustCompile(`^/api2/json/nodes/pve1/tasks/([^/]+)/status$`)
)

func (f *buildFake) task(kind string, vmid int, running bool) string {
	f.n++
	upid := fmt.Sprintf("UPID:pve1:%08X:00000000:00000000:%s:%d:root@pam:", f.n, kind, vmid)
	f.tasks[upid] = 0
	if running {
		f.tasks[upid] = vmid
	}
	return upid
}

// powerTask makes a task UPID for a power verb; running marks a task that has not ended yet (-1), one that ends at
// once is finished by the caller through finish. PVE's power verbs return their task at once.
func (f *buildFake) powerTask(kind string, vmid int, running bool) string {
	f.n++
	upid := fmt.Sprintf("UPID:pve1:%08X:00000000:00000000:%s:%d:root@pam:", f.n, kind, vmid)
	f.powerUPIDs = append(f.powerUPIDs, upid)
	if running {
		f.tasks[upid] = -1
	} else {
		f.tasks[upid] = 0
	}
	if f.powerExit != "" {
		f.exits[upid] = f.powerExit
	}
	return upid
}

// lastPower is the latest power UPID the fake handed out.
func (f *buildFake) lastPower() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.powerUPIDs[len(f.powerUPIDs)-1]
}

// polls is how many task status reads the fake has served.
func (f *buildFake) polls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taskPolls
}

// finish ends a running power task with the given exit status ("OK" or the provider's failure).
func (f *buildFake) finish(upid, exit string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.tasks, upid)
	f.exits[upid] = exit
}

func (f *buildFake) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold = false
	for upid, vmid := range f.tasks {
		if vmid != 0 {
			vm := f.vms[vmid]
			vm.lock, vm.name, vm.pool, vm.joins = "", vm.joins[0], vm.joins[1], [2]string{}
			f.tasks[upid] = 0
		}
	}
}

// crash is the node's: it ends the clones at work where they are.
func (f *buildFake) crash() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold = false
	if f.exits == nil {
		f.exits = map[string]string{}
	}
	for upid, vmid := range f.tasks {
		if vmid > 0 {
			f.tasks[upid], f.exits[upid] = 0, "unexpected status"
		}
	}
}

// cloning are the clones at work or cut off, by vmid.
func (f *buildFake) cloning() (out []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, vm := range f.vms {
		if vm.lock == "clone" {
			out = append(out, id)
		}
	}
	return out
}

func (f *buildFake) counts() (clones, deletes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clones, f.deletes
}

func (f *buildFake) pool(pool string) map[int]buildFakeVM {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[int]buildFakeVM{}
	for id, vm := range f.vms {
		if vm.pool == pool {
			out[id] = *vm
		}
	}
	return out
}

func (f *buildFake) set(change func(f *buildFake)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

func (f *buildFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil && !gate(r) {
		http.Error(w, `{"data":null,"message":"refused"}`, http.StatusInternalServerError)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	p := r.URL.Path
	switch {
	case p == "/api2/json/cluster/nextid" && r.Form.Get("vmid") != "":
		if id, _ := strconv.Atoi(r.Form.Get("vmid")); f.vms[id] != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": map[string]string{"vmid": "VM " + r.Form.Get("vmid") + " already exists"}})
			return
		}
		say(r.Form.Get("vmid"))
	case p == "/api2/json/cluster/nextid":
		id := 500
		for f.vms[id] != nil {
			id++
		}
		say(strconv.Itoa(id))
	case p == "/api2/json/cluster/resources":
		if kind := r.Form.Get("type"); f.reads[p+"?type="+kind] != nil {
			say(f.reads[p+"?type="+kind])
			return
		}
		if r.Form.Get("type") == "node" {
			status := "online"
			if f.nodeDown {
				status = "offline"
			}
			say([]any{map[string]any{"type": "node", "node": "pve1", "status": status}})
			return
		}
		rows := []any{}
		for id, vm := range f.vms {
			if vm.joins[0] != "" {
				continue
			}
			if vm.dying {
				continue
			}
			rows = append(rows, map[string]any{"id": "qemu/" + strconv.Itoa(id), "type": "qemu", "vmid": id, "node": "pve1",
				"pool": vm.pool, "name": vm.name, "lock": vm.lock, "status": vm.status, "tags": vm.tags, "template": vm.templateFlag(),
				"maxcpu": vm.cores, "maxmem": int64(vm.memMiB) << 20})
		}
		say(rows)
	case fakeTaskPath.MatchString(p):
		f.taskPolls++
		upid := fakeTaskPath.FindStringSubmatch(p)[1]
		if f.tasks[upid] != 0 { // a clone still running, or a power task marked -1
			say(map[string]any{"status": "running"})
		} else if ex, ok := f.exits[upid]; ok {
			say(map[string]any{"status": "stopped", "exitstatus": ex})
		} else {
			say(map[string]any{"status": "stopped", "exitstatus": "OK"})
		}
	case p == "/api2/json/nodes/pve1/qemu" && r.Method == http.MethodPost:
		id, _ := strconv.Atoi(r.PostForm.Get("vmid"))
		if f.vms[id] != nil {
			http.Error(w, `{"data":null,"message":"VM `+strconv.Itoa(id)+` already exists"}`, http.StatusInternalServerError)
			return
		}
		exit := ""
		if r.PostForm.Has("tags") {
			// Proxmox VE 9 checks a create's tags on /vms/<id> without the pool, where the documented role has no rights.
			exit = fmt.Sprintf("unable to create VM %[1]d - 403 Permission check failed (/vms/%[1]d, VM.Config.Options)", id)
		} else if f.lose != nil {
			exit = f.lose(id)
		}
		if exit != "" {
			upid := f.task("qmcreate", id, false)
			if f.exits == nil {
				f.exits = map[string]string{}
			}
			f.exits[upid] = exit
			say(upid)
			return
		}
		vm := &buildFakeVM{name: r.PostForm.Get("name"), pool: r.PostForm.Get("pool"), status: "stopped",
			uuid: fmt.Sprintf("00000000-0000-4000-9000-%012d", f.n), config: map[string]any{"digest": "digest"}}
		for k := range r.PostForm {
			v := r.PostForm.Get(k)
			switch k {
			case "vmid", "name", "pool":
				continue
			case "scsi0", "sata0", "efidisk0", "tpmstate0":
				_, opts, _ := strings.Cut(v+",", ",")
				volume := fmt.Sprintf("local:vm-%d-%s", id, k)
				f.disks[volume] = id
				v = volume + "," + opts + "size=4M"
			}
			vm.config[k] = v
		}
		f.vms[id] = vm
		say(f.task("qmcreate", id, false))
	case p == "/api2/json/nodes/pve1/storage/local/content" && f.disks != nil:
		rows := []any{}
		for volume, id := range f.disks {
			rows = append(rows, map[string]any{"volid": volume, "vmid": id, "content": "images", "size": 4 << 20})
		}
		say(rows)
	case f.reads[p] != nil && (r.Method == http.MethodGet || p == "/api2/json/cluster/sdn" && r.Method == http.MethodPut):
		say(f.reads[p])
	case p == "/api2/json/nodes/pve1/dns":
		say(map[string]any{"dns1": "192.0.2.53"})
	case p == "/api2/json/nodes/pve1/qemu/9000/clone" && r.Method == http.MethodPost:
		id, _ := strconv.Atoi(r.PostForm.Get("newid"))
		if f.vms[id] != nil {
			http.Error(w, `{"data":null,"message":"VM `+strconv.Itoa(id)+` already exists"}`, http.StatusInternalServerError)
			return
		}
		f.clones++
		if f.lose != nil {
			if exit := f.lose(id); exit != "" {
				upid := f.task("qmclone", 9000, false)
				if f.exits == nil {
					f.exits = map[string]string{}
				}
				f.exits[upid] = exit
				say(upid)
				return
			}
		}
		f.vms[id] = &buildFakeVM{name: r.PostForm.Get("name"), pool: r.PostForm.Get("pool"), status: "stopped",
			uuid: fmt.Sprintf("00000000-0000-4000-8000-%012d", f.clones), cores: f.vms[9000].cores, memMiB: f.vms[9000].memMiB}
		if f.hold {
			vm := f.vms[id]
			vm.lock, vm.name, vm.pool, vm.joins = "clone", "", "", [2]string{vm.name, vm.pool}
		}
		say(f.task("qmclone", id, f.hold))
	case fakeVMPath.MatchString(p):
		m := fakeVMPath.FindStringSubmatch(p)
		id, _ := strconv.Atoi(m[1])
		vm := f.vms[id]
		if vm == nil {
			http.Error(w, `{"data":null,"message":"Configuration file 'nodes/pve1/qemu-server/`+m[1]+`.conf' does not exist"}`, http.StatusInternalServerError)
			return
		}
		if vm.joins[0] != "" {
			http.Error(w, `{"data":null,"message":"Permission check failed"}`, http.StatusForbidden)
			return
		}
		if vm.denied || vm.dying {
			http.Error(w, `{"data":null,"message":"Permission check failed (/vms/`+m[1]+`, VM.Audit)"}`, http.StatusForbidden)
			return
		}
		switch r.Method + " " + m[2] {
		case "GET /config":
			cfg := map[string]any{"name": vm.name, "lock": vm.lock, "tags": vm.tags, "template": vm.templateFlag(), "smbios1": "uuid=" + vm.uuid}
			if vm.config == nil {
				cfg["scsi0"] = "local:vm-" + m[1] + "-disk-0,size=10G"
			}
			maps.Copy(cfg, vm.config)
			say(cfg)
		case "POST /config":
			if v := r.PostForm.Get("name"); v != "" {
				vm.name = v
			}
			if v := r.PostForm.Get("tags"); v != "" {
				vm.tags = v
			}
			for k := range r.PostForm {
				if vm.config != nil && k != "name" && k != "tags" && k != "digest" && k != "delete" {
					vm.config[k] = r.PostForm.Get(k)
				}
			}
			for key := range strings.SplitSeq(r.PostForm.Get("delete"), ",") {
				delete(vm.config, key)
			}
			if v := r.PostForm.Get("cores"); v != "" {
				vm.cores, _ = strconv.Atoi(v)
				vm.memMiB, _ = strconv.Atoi(r.PostForm.Get("memory"))
			}
			say(f.task("qmconfig", id, false))
		case "GET /status/current":
			say(map[string]any{"status": vm.status, "qmpstatus": vm.status, "name": vm.name, "lock": vm.lock, "tags": vm.tags})
		case "POST /status/start":
			vm.status = "running"
			say(f.powerTask("qmstart", id, false))
		case "POST /status/stop":
			vm.status = "stopped"
			say(f.powerTask("qmstop", id, false))
		case "POST /status/shutdown", "POST /status/reboot", "POST /status/reset":
			// a soft stop, a reboot or a reset: the task runs until the test ends it (f.finish), as a soft stop does
			say(f.powerTask("qm"+strings.TrimPrefix(m[2], "/status/"), id, f.holdPower))
		case "DELETE ":
			if vm.lock != "" {
				http.Error(w, `{"data":null,"message":"VM is locked (`+vm.lock+`)"}`, http.StatusInternalServerError)
				return
			}
			for slot := range vm.config { // its own disks only: what its config names
				volume, _, _ := strings.Cut(fmt.Sprint(vm.config[slot]), ",")
				delete(f.disks, volume)
			}
			delete(f.vms, id)
			f.deletes++
			say(f.task("qmdestroy", id, false))
		case "GET /agent/network-get-interfaces":
			http.Error(w, `{"data":null,"message":"QEMU guest agent is not running"}`, http.StatusInternalServerError)
		default:
			if r.Method == http.MethodGet {
				say([]any{})
			} else {
				say(nil)
			}
		}
	case r.Method == http.MethodGet:
		say([]any{})
	default:
		say(nil)
	}
}

// buildFakeFront is one API process's way to the cluster. Once dead, it answers nothing until the test ends: the
// process is gone. dieAfter kills it right after the request it matches was served.
type buildFakeFront struct {
	f        *buildFake
	mu       sync.Mutex
	dead     bool
	gone     chan struct{}
	dieAfter func(*http.Request) bool
}

func (b *buildFakeFront) isDead() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dead
}

func (b *buildFakeFront) kill() {
	b.mu.Lock()
	b.dead = true
	b.mu.Unlock()
}

func (b *buildFakeFront) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if b.isDead() {
		<-b.gone
		http.Error(w, "gone", http.StatusServiceUnavailable)
		return
	}
	b.f.ServeHTTP(w, r)
	if b.dieAfter != nil && b.dieAfter(r) {
		b.kill()
	}
}

// serverJobDB starts PostgreSQL holding provider svc, whose image debian is template 9000 on pve1, and the projects
// given with their server quota.
func serverJobDB(ctx context.Context, t *testing.T, projects map[string]int) (*pgdoc.DB, *durablejobs.Store) {
	t.Helper()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("s"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(pgc) })
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })
	docs := []struct {
		coll string
		doc  pgdoc.M
	}{{"externalService", pgdoc.M{"_id": "svc", "type": "CLOUD", "config": pgdoc.M{"provider": "proxmox",
		"templates": pgdoc.M{"debian": pgdoc.M{"vmid": 9000, "node": "pve1"}}}}}}
	for id, servers := range projects {
		docs = append(docs, struct {
			coll string
			doc  pgdoc.M
		}{"project", pgdoc.M{"_id": id, "name": id, "status": StatusEnabled, "services": []any{}, "quota": pgdoc.M{"servers": servers}}})
	}
	for _, d := range docs {
		if _, err := db.C(d.coll).InsertOne(ctx, d.doc); err != nil {
			t.Fatal(err)
		}
	}
	jobs := durablejobs.New(db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	return db, jobs
}

// serverJobHandler is one API process's handler, with its way to the cluster at url.
func serverJobHandler(ctx context.Context, t *testing.T, db *pgdoc.DB, jobs *durablejobs.Store, url string) *Handler {
	t.Helper()
	ps, err := pve.NewService(pve.Config{APIURL: url, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{svc: NewService(NewRepo(db), nil, nil, nil, nil), cloud: cloud.NewRepo(db),
		esSvc:  externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")),
		pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil },
		audit:  audit.NewService(audit.NewRepo(db), slog.Default()), publicIPs: NewPublicIPRepo(db)}
	h.SetPVEReservations(NewPVEReservationRepo(db))
	if err := h.SetServerJobs(ctx, jobs, db); err != nil {
		t.Fatal(err)
	}
	return h
}

// queueServerJob holds the quota of one server in project and queues its create, as the request does. change edits
// the plan first.
func queueServerJob(ctx context.Context, t *testing.T, h *Handler, project, name string, change ...func(*pveServerPlan)) (*cloud.CloudResource, string) {
	t.Helper()
	proj, es := &Project{ID: project}, &externalservice.ExternalService{ID: "svc"}
	reservation, _, herr := h.reservePVEServer(ctx, proj, es, pveQuotaDemand{VCPUs: 1, RAMMb: 512, Servers: 1, DiskGb: 10}, "", 0, "")
	if herr != nil {
		t.Fatal(herr.Msg)
	}
	plan := &pveServerPlan{ReservationID: reservation, By: "alice", ByName: "Alice", Req: pve.CreateServerReq{
		ProjectID: project, Region: "r1", Name: name, TemplateVMID: 9000, TemplateNode: "pve1", TargetNode: "pve1", ImageSlug: "debian",
		Spec: pve.ServerSpec{Slug: "s1", VCPUs: 1, RAMMb: 512, DiskGb: 10}}}
	for _, c := range change {
		c(plan)
	}
	row, err := h.pveEnqueueServer(ctx, proj, es, plan)
	if err != nil {
		t.Fatal(err)
	}
	if !row.PendingCreate() || row.Data["server"].(map[string]any)["status"] != "BUILD" || row.Data["jobId"] == nil || row.CreatedAt != nil {
		t.Fatalf("the create answered %+v, want a BUILD row with its job", row.Data)
	}
	return row, reservation
}

// createEvents is the outcome of each CLOUD_RESOURCE_CREATE event under resourceID, once the events written
// asynchronously have landed.
func createEvents(ctx context.Context, t *testing.T, db *pgdoc.DB, resourceID string, want int) []string {
	t.Helper()
	var out []string
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var evs []audit.AuditEvent
		if err := db.C("auditEvent").Find(ctx, pgdoc.M{"action": "CLOUD_RESOURCE_CREATE", "resourceId": resourceID}, &evs); err != nil && !strings.Contains(err.Error(), "does not exist") {
			t.Fatal(err)
		}
		out = out[:0]
		for _, ev := range evs {
			out = append(out, ev.Outcome+" "+ev.ErrorMessage)
		}
		if len(out) >= want || time.Now().After(deadline) {
			return out
		}
	}
}

// processDB is one API process's own connection to the database: closing it is the process's exit, as far as the
// database can tell (its renewals fail, its lease runs out).
func processDB(ctx context.Context, t *testing.T, db *pgdoc.DB) (*pgdoc.DB, *durablejobs.Store) {
	t.Helper()
	pdb, err := pgdoc.Connect(ctx, db.Pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	return pdb, durablejobs.New(pdb)
}

// stopRestoredCreates runs the script that an operator runs on a restored dump before the API starts on it.
func stopRestoredCreates(t *testing.T, db *pgdoc.DB) {
	t.Helper()
	script, err := os.ReadFile("../../../deploy/scripts/stop-creates-of-restored-dump.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(t.Context(), string(script)); err != nil {
		t.Fatal(err)
	}
}

// A create that was queued in a dump has ended since. After the script its job ends too, and makes no server and takes no
// address.
func TestServerCreateJobOfARestoredDump(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 9})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	row, _ := queueServerJob(ctx, t, h, "p1", "web", func(p *pveServerPlan) {
		p.Pool = &externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1"}
	})
	stopRestoredCreates(t, db)
	j, err := jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.ServerCreate})
	if err != nil || j == nil || j.ID != row.Data["jobId"] {
		t.Fatalf("claim: %+v %v", j, err)
	}
	if err := h.runServerJob(ctx, jobs, j); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.Pool.QueryRow(ctx, `SELECT state FROM durable_job WHERE id::text=$1`, j.ID).Scan(&state); err != nil || state != "succeeded" {
		t.Fatalf("the job is %s, %v", state, err)
	}
	held, err := h.publicIPs.InNetwork(ctx, "svc", "vnet1")
	if err != nil || len(held) != 0 || len(fake.pool("pc-p1")) != 0 {
		t.Fatalf("addresses %+v, servers %+v, %v", held, fake.pool("pc-p1"), err)
	}
}

// A server create answers before its build and survives the process that builds it: killed in the clone, the next
// process removes the clone, releases it and builds the server again; killed after the server got its name, the next
// process takes that server as it is, without a second clone. Either way the row the create answered with becomes the
// server's, the reservation is released and the job ends.
func TestServerCreateJobResumesAfterTheProcessStops(t *testing.T) {
	ctx := context.Background()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 9})
	serverJobBusyWait = 200 * time.Millisecond

	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", pool: "", status: "stopped", template: true}}, tasks: map[string]int{}}
	// newProcess is one API process: its handler, its way to the cluster and its job runner.
	// Its stop is the process's exit: its builds are cancelled, the cluster and the database no longer hear from it.
	newProcess := func(front *buildFakeFront) (*Handler, func()) {
		srv := httptest.NewServer(front)
		pdb, pjobs := processDB(ctx, t, db)
		h := serverJobHandler(ctx, t, pdb, pjobs, srv.URL)
		runCtx, cancel := context.WithCancel(ctx)
		runner := &ServerJobRunner{Jobs: pjobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Second, Log: slog.Default()}
		go runner.Run(runCtx)
		var once sync.Once
		stop := func() {
			once.Do(func() {
				cancel()
				front.kill()
				pdb.Close(ctx)
			})
		}
		t.Cleanup(func() {
			stop()
			close(front.gone)
			srv.Close()
		})
		return h, stop
	}
	pool := "pc-p1"
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	jobOf := func(row *cloud.CloudResource) (state, code string) {
		t.Helper()
		if err := db.Pool.QueryRow(ctx, `SELECT state,last_error FROM durable_job WHERE kind=$1 AND id::text=$2`,
			durablejobs.ServerCreate, row.Data["jobId"]).Scan(&state, &code); err != nil {
			t.Fatal(err)
		}
		return state, code
	}
	queue := func(h *Handler, name string) (*cloud.CloudResource, string) {
		t.Helper()
		return queueServerJob(ctx, t, h, "p1", name)
	}
	reservationHeld := func(id string) bool {
		var r PVEReservation
		found, err := db.C("pveQuotaReservation").Get(ctx, id, &r)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	// done checks the end of a create: the row it answered with is the server's, the job succeeded, nothing is held.
	done := func(h *Handler, row *cloud.CloudResource, reservation, name string) {
		t.Helper()
		until("the job of "+name, func() bool { s, _ := jobOf(row); return s == "succeeded" })
		got, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || got == nil {
			t.Fatalf("the row the create answered with is gone: %v", err)
		}
		vmid, _ := strconv.Atoi(got.ExternalID)
		vm, ok := fake.pool(pool)[vmid]
		if got.PendingCreate() || !ok || vm.name != name || vm.status != "running" {
			t.Fatalf("row %s for %+v, want the server %s running", got.ExternalID, vm, name)
		}
		if srv := got.Data["server"].(map[string]any); srv["status"] != "ACTIVE" || srv["name"] != name {
			t.Fatalf("row data %+v", srv)
		}
		// The server's age starts when it exists, not when it was asked for: its bill too.
		if got.CreatedAt == nil || got.CreatedAt.Before(*row.Info.CreatedAt) {
			t.Fatalf("createdAt %v, asked at %v", got.CreatedAt, row.Info.CreatedAt)
		}
		if reservationHeld(reservation) {
			t.Fatal("the reservation was not released")
		}
		if n, _ := db.C("pveServerBuild").Count(ctx, pgdoc.M{"rowId": row.ID}); n != 0 {
			t.Fatal("the job's record is left")
		}
		// The create's event is written once, when the server exists, under its vmid.
		if evs := createEvents(ctx, t, db, got.ExternalID, 1); len(evs) != 1 || evs[0] != "SUCCESS " {
			t.Fatalf("create events under vmid %s: %q, want one SUCCESS", got.ExternalID, evs)
		}
	}

	// 1. Killed while PVE clones: the clone is still running when the next process takes the job.
	frontA := &buildFakeFront{f: fake, gone: make(chan struct{})}
	hA, stopA := newProcess(frontA)
	fake.mu.Lock()
	fake.hold = true
	fake.mu.Unlock()
	row, reservation := queueServerJob(ctx, t, hA, "p1", "web-1", func(plan *pveServerPlan) {
		plan.By, plan.ByName, plan.ByServiceAccount, plan.Credential = "machine", "Runner", true, "digest"
	})
	until("the first clone", func() bool {
		var b pveServerBuild
		found, _ := hA.serverBuilds.Get(ctx, row.ExternalID, &b)
		return found && b.VMID != 0
	})
	stopA()
	frontA.kill()
	if first := fake.cloning(); len(first) != 1 || len(fake.pool(pool)) != 0 {
		t.Fatalf("clones before the restart: %v, pool %+v", first, fake.pool(pool))
	}
	frontB := &buildFakeFront{f: fake, gone: make(chan struct{})}
	hB, stopB := newProcess(frontB)
	until("the next process to wait for the clone", func() bool { _, code := jobOf(row); return code == "clone_busy" })
	if !reservationHeld(reservation) {
		t.Fatal("the reservation went while the create was not done")
	}
	fake.release()
	done(hB, row, reservation, "web-1")
	if ok, err := db.C("auditEvent").Exists(ctx, pgdoc.M{"action": "CLOUD_RESOURCE_CREATE", "actor.type": "SERVICE_ACCOUNT", "actor.id": "machine", "actor.credential": "digest"}); err != nil || !ok {
		t.Fatalf("server job lost the service account or token: %v", err)
	}
	if clones, deletes := fake.counts(); clones != 2 || deletes != 1 || len(fake.pool(pool)) != 1 {
		t.Fatalf("clones %d, deletes %d, pool %+v: want the stopped run's clone removed and one server", clones, deletes, fake.pool(pool))
	}
	stopB()

	// 1b. The node goes down with the process that waits for its clone. The clone that was cut off never ends: the next
	// process leaves it to the operator and makes the server under another number.
	fake.set(func(f *buildFake) { f.hold = true })
	hX, stopX := newProcess(&buildFakeFront{f: fake, gone: make(chan struct{})})
	rowX, reservationX := queue(hX, "web-cut")
	until("the clone that is cut off", func() bool {
		var b pveServerBuild
		found, _ := db.C("pveServerBuild").Get(ctx, rowX.ExternalID, &b)
		return found && b.VMID != 0
	})
	stopX()
	fake.crash()
	hY, stopY := newProcess(&buildFakeFront{f: fake, gone: make(chan struct{})})
	done(hY, rowX, reservationX, "web-cut")
	cut := fake.cloning()
	if clones, deletes := fake.counts(); clones != 4 || deletes != 1 || len(cut) != 1 || len(fake.pool(pool)) != 2 {
		t.Fatalf("clones %d, deletes %d, cut off %v, pool %+v: want one more server beside the clone that was cut off", clones, deletes, cut, fake.pool(pool))
	}
	stopY()
	fake.set(func(f *buildFake) { // the operator removes it, and the next part counts from one server
		delete(f.vms, cut[0])
		for id, vm := range f.vms {
			if vm.name == "web-cut" {
				delete(f.vms, id)
			}
		}
	})

	// 2. Killed after the server got its name, before it was started and had its row; the node that runs the server is
	// down when the next process comes. It cannot tell whether the server is there, so it waits, and clones nothing.
	frontC := &buildFakeFront{f: fake, gone: make(chan struct{}), dieAfter: func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.PostForm.Get("name") == "web-2"
	}}
	hC, stopC := newProcess(frontC)
	row2, reservation2 := queue(hC, "web-2")
	until("the rename", frontC.isDead)
	stopC()
	clones, _ := fake.counts()
	fake.set(func(f *buildFake) { f.nodeDown = true })
	frontD := &buildFakeFront{f: fake, gone: make(chan struct{})}
	hD, stopD := newProcess(frontD)
	until("the next process to wait for the node", func() bool { _, code := jobOf(row2); return code == "clone_busy" })
	time.Sleep(3 * serverJobBusyWait)
	if now, _ := fake.counts(); now != clones {
		t.Fatalf("%d clones (was %d): the job cloned again while the server it made is on a node that is down", now, clones)
	}
	fake.set(func(f *buildFake) { f.nodeDown = false })
	done(hD, row2, reservation2, "web-2")
	if now, _ := fake.counts(); now != clones || len(fake.pool(pool)) != 2 {
		t.Fatalf("clones %d (was %d), pool %+v: want the named server taken as it is", now, clones, fake.pool(pool))
	}
	stopD()

	// unproven checks the end of a create that may have made its server: it takes none and builds none.
	unproven := func(h *Handler, row *cloud.CloudResource, reservation string, clones int) {
		t.Helper()
		until("the end of the job", func() bool { s, _ := jobOf(row); return s == "succeeded" || s == "dead" })
		if s, code := jobOf(row); s != "dead" || code != "build_unproven" {
			t.Fatalf("job %s %s, want dead build_unproven", s, code)
		}
		got, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || got == nil || !got.PendingCreate() || got.Data["server"].(map[string]any)["status"] != "ERROR" {
			t.Fatalf("the create's row is %+v (%v), want ERROR under its build name", got, err)
		}
		if now, _ := fake.counts(); now != clones || reservationHeld(reservation) {
			t.Fatalf("%d clones (was %d), reservation held: %v", now, clones, reservationHeld(reservation))
		}
	}

	// 3. Killed once it recorded the vmid of a clone whose task is about to find that number taken, by a create of the
	// same name in the same project. The next process makes this create's server and leaves the other one alone. An
	// earlier release's record does not say that the number was lost: the other one's server is left alone all the same.
	for name, legacy := range map[string]bool{"web-twin": false, "web-twin-old": true} {
		lost := 0
		others := len(fake.pool(pool))
		fake.set(func(f *buildFake) {
			f.lose = func(newid int) string {
				if lost != 0 {
					return ""
				}
				lost = newid
				f.vms[newid] = &buildFakeVM{name: name, pool: pool, tags: pve.TagManaged, status: "running", uuid: "11111111-1111-4111-8111-111111111111"}
				return fmt.Sprintf("can't lock file '/var/lock/qemu-server/lock-%d.conf' - got timeout", newid)
			}
		})
		frontT := &buildFakeFront{f: fake, gone: make(chan struct{}), dieAfter: func(r *http.Request) bool {
			return lost != 0 && r.URL.Path == "/api2/json/nodes/pve1/qemu/9000/clone"
		}}
		hT, stopT := newProcess(frontT)
		rowT, reservationT := queue(hT, name)
		until("the lost vmid on the record", func() bool {
			var b pveServerBuild
			found, _ := db.C("pveServerBuild").Get(ctx, rowT.ExternalID, &b)
			return found && b.VMID != 0
		})
		stopT()
		if legacy {
			if _, err := db.Pool.Exec(ctx, `UPDATE "pveServerBuild" SET doc=doc-'uuid'-'uuidBuild' WHERE id=$1`, rowT.ExternalID); err != nil {
				t.Fatal(err)
			}
		}
		clones, _ := fake.counts()
		theirs, err := cloud.NewRepo(db).Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: strconv.Itoa(lost),
			Data: map[string]any{"server": map[string]any{"name": name}}})
		if err != nil {
			t.Fatal(err)
		}
		hU, stopU := newProcess(&buildFakeFront{f: fake, gone: make(chan struct{})})
		if legacy {
			unproven(hU, rowT, reservationT, clones)
		} else {
			done(hU, rowT, reservationT, name)
			if got, err := hU.cloud.FindByID(ctx, rowT.ID); err != nil || got.ExternalID == strconv.Itoa(lost) || len(fake.pool(pool)) != others+2 {
				t.Fatalf("the create took vmid %s (%v), pool %+v: want a server of its own next to the other create's %d", got.ExternalID, err, fake.pool(pool), lost)
			}
		}
		if vm := fake.pool(pool)[lost]; vm.name != name || vm.status != "running" || vm.uuid != "11111111-1111-4111-8111-111111111111" {
			t.Fatalf("the other create's server is %+v", vm)
		}
		if got, err := hU.cloud.FindByID(ctx, theirs.ID); err != nil || got == nil || got.ExternalID != strconv.Itoa(lost) {
			t.Fatalf("the other create's row is %+v (%v), want it as it was", got, err)
		}
		stopU()
	}

	// 4. Killed after the rename again, and the project is disabled before the next process comes: the server it made
	// is taken, but not started. When the run was an earlier release's, which records no uuid, the record has none, or still
	// has the one of a run before it (an upgrade that was rolled back). Nothing tells that server from another create's of
	// the same name then: it is left as it is, for the sync to give a row.
	for name, record := range map[string]string{
		"web-5": "",
		"web-3": `UPDATE "pveServerBuild" SET doc=doc-'uuid'-'uuidBuild' WHERE id=$1`,
		"web-4": `UPDATE "pveServerBuild" SET doc=doc||'{"uuid":"22222222-2222-4222-8222-222222222222","uuidBuild":"pc-build-1700000000-0123456789ab"}' WHERE id=$1`,
	} {
		if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": StatusEnabled}, nil); err != nil {
			t.Fatal(err)
		}
		frontE := &buildFakeFront{f: fake, gone: make(chan struct{}), dieAfter: func(r *http.Request) bool {
			return r.Method == http.MethodPost && r.PostForm.Get("name") == name
		}}
		hE, stopE := newProcess(frontE)
		row3, reservation3 := queue(hE, name)
		until("the rename", frontE.isDead)
		stopE()
		if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": StatusDisabled}, nil); err != nil {
			t.Fatal(err)
		}
		if record != "" {
			if _, err := db.Pool.Exec(ctx, record, row3.ExternalID); err != nil {
				t.Fatal(err)
			}
		}
		clones, _ := fake.counts()
		hF, stopF := newProcess(&buildFakeFront{f: fake, gone: make(chan struct{})})
		if record != "" {
			unproven(hF, row3, reservation3, clones)
			made := 0
			for _, vm := range fake.pool(pool) {
				if vm.name == name && vm.status == "stopped" {
					made++
				}
			}
			if made != 1 {
				t.Fatalf("pool %+v, want the server %s as the stopped run left it", fake.pool(pool), name)
			}
			stopF()
			continue
		}
		until("the job of "+name, func() bool { s, _ := jobOf(row3); return s == "succeeded" || s == "dead" })
		got, err := hF.cloud.FindByID(ctx, row3.ID)
		if err != nil || got == nil {
			t.Fatal(err)
		}
		vmid, _ := strconv.Atoi(got.ExternalID)
		if vm := fake.pool(pool)[vmid]; vm.name != name || vm.status != "stopped" {
			t.Fatalf("%s: row %s for %+v, want the server that was made, not started", name, got.ExternalID, vm)
		}
		stopF()
	}
}

// The node goes away once a server has its name, and the process lives on: the create waits for the node, takes the server
// that it made, and never tells its customer to create it again. One whose node stays away says to look in the list first.
func TestServerCreateJobWhoseNodeGoesAwayAfterTheName(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 9})
	var away atomic.Bool
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	fake.gate = func(r *http.Request) bool {
		m := fakeVMPath.FindStringSubmatch(r.URL.Path)
		if m == nil || m[1] == "9000" {
			return true
		}
		if m[2] == "/status/start" {
			away.Store(true)
		}
		return !away.Load()
	}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Lease: time.Minute, Log: slog.Default()}
	// run is the job's next run, and how it left the job and its row.
	run := func(row *cloud.CloudResource, state, code, status, fault string) *cloud.CloudResource {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE id::text=$1`, row.Data["jobId"]); err != nil {
			t.Fatal(err)
		}
		if did, err := runner.RunOnce(ctx); !did || err != nil {
			t.Fatalf("run: %v %v", did, err)
		}
		var gotState, gotCode string
		if err := db.Pool.QueryRow(ctx, `SELECT state,coalesce(last_error,'') FROM durable_job WHERE id::text=$1`, row.Data["jobId"]).Scan(&gotState, &gotCode); err != nil {
			t.Fatal(err)
		}
		got, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || got == nil {
			t.Fatalf("row: %v", err)
		}
		server := got.Data["server"].(map[string]any)
		shown, _ := server["fault"].(map[string]any)
		if msg, _ := shown["message"].(string); gotState != state || code != "" && gotCode != code || server["status"] != status || msg != fault {
			t.Fatalf("job %s %s, row %v; want %s %s, %s %q", gotState, gotCode, server, state, code, status, fault)
		}
		return got
	}
	down := func(is bool) { fake.set(func(f *buildFake) { f.nodeDown = is }) }

	row, _ := queueServerJob(ctx, t, h, "p1", "web-1")
	run(row, "pending", "server_left", "BUILD", "")
	down(true)
	run(row, "pending", "clone_busy", "BUILD", "")
	down(false)
	fake.set(func(f *buildFake) { f.gate = nil })
	got := run(row, "succeeded", "", "ACTIVE", "")
	if clones, deletes := fake.counts(); clones != 1 || deletes != 0 || got.ExternalID != "500" || len(fake.pool("pc-p1")) != 1 {
		t.Fatalf("server %s after %d clones and %d destroys, pool %+v: want the one server that was made", got.ExternalID, clones, deletes, fake.pool("pc-p1"))
	}

	// The waits end: the node stays away for longer than a create waits, or each run meets the same end.
	gone := func(r *http.Request) bool {
		m := fakeVMPath.FindStringSubmatch(r.URL.Path)
		if m == nil || m[1] == "9000" || m[1] == "500" {
			return true
		}
		if m[2] == "/status/start" {
			away.Store(true)
		}
		return !away.Load()
	}
	fake.set(func(f *buildFake) { f.gate = gone })
	away.Store(false)
	row2, _ := queueServerJob(ctx, t, h, "p1", "web-2")
	run(row2, "pending", "server_left", "BUILD", "")
	down(true)
	if _, err := db.C("pveServerBuild").SetByID(ctx, row2.ExternalID, pgdoc.M{"started": time.Now().UTC().Add(-serverJobGiveUp)}, nil); err != nil {
		t.Fatal(err)
	}
	run(row2, "dead", "clone_left_busy", "ERROR", serverCreateUnproven)
	down(false)
	away.Store(false)
	row3, _ := queueServerJob(ctx, t, h, "p1", "web-3")
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET attempts=max_attempts-1 WHERE id::text=$1`, row3.Data["jobId"]); err != nil {
		t.Fatal(err)
	}
	run(row3, "dead", "build_failed", "ERROR", serverCreateUnproven)
}

// A create that does not make its server, for any reason, ends the same way: its row shows ERROR, its reservation,
// record and Idempotency-Key are released. Until then its reservation holds the quota, however long it waits; and it
// clones nothing but its image's template.
func TestServerCreateJobFailures(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 1, "p2": 1})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.SetIdempotency(db.C("cloudIdempotency"), "k")
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Second, Log: slog.Default()}
	es := &externalservice.ExternalService{ID: "svc"}
	proj1, err := h.svc.GetProjectByID(ctx, "p1") // with its quota: one server
	if err != nil {
		t.Fatal(err)
	}
	jobOf := func(row *cloud.CloudResource) (state, code string) {
		t.Helper()
		if err := db.Pool.QueryRow(ctx, `SELECT state,coalesce(last_error,'') FROM durable_job WHERE id::text=$1`, row.Data["jobId"]).Scan(&state, &code); err != nil {
			t.Fatal(err)
		}
		return state, code
	}
	// failed checks the end of a create that made nothing: the job is dead with code, the row shows ERROR, nothing held.
	failed := func(row *cloud.CloudResource, reservation, code, fault string) {
		t.Helper()
		if state, got := jobOf(row); state != "dead" || got != code {
			t.Fatalf("job %s %s, want dead %s", state, got, code)
		}
		got, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || got == nil {
			t.Fatalf("row: %v", err)
		}
		srv := got.Data["server"].(map[string]any)
		shown, _ := srv["fault"].(map[string]any)
		msg, _ := shown["message"].(string)
		if srv["status"] != "ERROR" || !strings.Contains(msg, fault) {
			t.Fatalf("row %+v, want ERROR with %q", srv, fault)
		}
		if n, _ := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); n != 0 {
			t.Fatal("the reservation was not released")
		}
		if n, _ := db.C("pveServerBuild").Count(ctx, pgdoc.M{"rowId": row.ID}); n != 0 {
			t.Fatal("the job's record is left")
		}
	}

	// 1. The quota stays held while the create waits, past the 25 minutes a create in a request needs: the queue, a
	// busy clone or a restart may keep it waiting that long. Moving the hold's end back is the clock moving forward.
	row, reservation := queueServerJob(ctx, t, h, "p1", "web-1")
	var res PVEReservation
	if _, err := db.C("pveQuotaReservation").Get(ctx, reservation, &res); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("pveQuotaReservation").SetByID(ctx, reservation, pgdoc.M{"expiresAt": res.ExpiresAt.Add(-pve.BuildingGrace() - time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, herr := h.reservePVEServer(ctx, proj1, es, pveQuotaDemand{VCPUs: 1, RAMMb: 512, Servers: 1, DiskGb: 10}, "", 0, ""); herr == nil {
		t.Fatal("a second server passed a quota of one while the first is still being created")
	}

	// The queued create counts on its node: the next create is placed on the other one, a strict spread group of the
	// two never on the same node.
	nodes := []pve.Node{{Node: "pve1", Status: "online", MaxCPU: 8, MaxMem: 4 << 30}, {Node: "pve2", Status: "online", MaxCPU: 8, MaxMem: 4 << 30}}
	big := pve.SchedReq{VCPUs: 1, RAMMb: 3 << 10}
	count := func(vms []pve.ClusterResource) []pve.ClusterResource {
		t.Helper()
		pending, err := h.pveQueuedServers(ctx, es)
		if err != nil {
			t.Fatal(err)
		}
		return pending(vms)
	}
	queued := count(nil)
	if len(queued) != 1 {
		t.Fatalf("the queued create counts once, by its job or by its reservation: %v", queued)
	}
	// Its clone has the image's size until it is configured.
	if _, err := db.C("pveServerBuild").SetByID(ctx, row.ExternalID, pgdoc.M{"buildName": row.ExternalID, "vmid": 777}, nil); err != nil {
		t.Fatal(err)
	}
	for mib, rest := range map[int64]int64{128: 384, 512: 0} {
		var left int64
		for _, vm := range count([]pve.ClusterResource{{Type: "qemu", VMID: 777, Name: row.ExternalID, Node: "pve1", MaxMem: mib << 20}}) {
			left += vm.MaxMem >> 20
		}
		if left != rest {
			t.Fatalf("a clone of %d MiB for a server of 512 counts for %d more, want %d", mib, left, rest)
		}
	}
	// Its memory and its vCPUs count each by themselves: a clone with all of the one lacks the other.
	if _, err := db.C("pveServerBuild").SetByID(ctx, row.ExternalID, pgdoc.M{"plan.req.Spec.VCPUs": 4}, nil); err != nil {
		t.Fatal(err)
	}
	four := []pve.Node{{Node: "pve1", Status: "online", MaxCPU: 4, MaxMem: 16 << 30}}
	for _, mib := range []int64{128, 512, 1024} {
		clone := []pve.ClusterResource{{Type: "qemu", VMID: 777, Name: row.ExternalID, Node: "pve1", MaxCPU: 1, MaxMem: mib << 20}}
		if node, err := pve.PickNode(four, append(clone, count(clone)...), pve.SchedReq{VCPUs: 2, RAMMb: 512, OvercommitCPU: 1}); err == nil {
			t.Fatalf("2 vCPUs on %s beside a server of 4 of 4, whose clone has 1 and %d MiB", node, mib)
		}
	}
	if _, err := db.C("pveServerBuild").SetByID(ctx, row.ExternalID, pgdoc.M{"buildName": "", "vmid": 0}, nil); err != nil {
		t.Fatal(err)
	}
	if node, err := pve.PickNode(nodes, queued, big); err != nil || node != "pve2" {
		t.Fatalf("placed on %q (%v): the node of the queued create was taken again", node, err)
	}
	// It comes on top of what the node reports as used, which may all be VMs this token does not see.
	used := []pve.Node{{Node: "pve1", Status: "online", MaxCPU: 8, MaxMem: 4 << 30, Mem: 3 << 30}}
	if node, err := pve.PickNode(used, queued, pve.SchedReq{VCPUs: 1, RAMMb: 768}); err == nil {
		t.Fatalf("768 MiB on %q, where 3 GiB of 4 are used and 512 MiB are promised", node)
	}
	// A server named by the row of a create still building answers 409, as it will exist, not 404.
	if _, herr := h.pveServerRef(httptest.NewRequest("POST", "/", nil), proj1, es, row.ID); herr == nil || herr.Status != http.StatusConflict || herr.Msg != errServerBuilding.Msg {
		t.Fatalf("a volume, an image or an attach naming a server in BUILD: %v", herr)
	}

	// 2. The image's template went away while the create waited, and its vmid now holds another project's server.
	// The job clones nothing. The create's Idempotency-Key, settled only after the build failed, is free. The row was
	// stamped by a process whose clock runs ahead: it shows ERROR all the same.
	if _, err := db.C("cloudResource").SetByID(ctx, row.ID, pgdoc.M{"updatedAt": time.Now().UTC().Add(5 * time.Second)}, nil); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"SERVER"}`
	alice := &httpx.RequestContext{Issuer: "https://id.example.test/realms/proxcloud", Sub: "alice"}
	r := httptest.NewRequest("POST", "/project/p1/cloud", strings.NewReader(body))
	r = r.WithContext(httpx.WithRC(r.Context(), alice))
	r.Header.Set(IdempotencyKeyHeader, "k-1")
	finish, handled := h.idempotentCreate(httptest.NewRecorder(), r, proj1, []byte(body))
	if n, _ := db.C("cloudIdempotency").Count(ctx, pgdoc.M{}); handled || n != 1 {
		t.Fatalf("the key was not taken: handled %v, %d keys", handled, n)
	}
	fake.mu.Lock()
	fake.vms[9000] = &buildFakeVM{name: "their-db", pool: "pc-p2", status: "running"}
	fake.mu.Unlock()
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	if clones, _ := fake.counts(); clones != 0 {
		t.Fatalf("%d clones of a VM that is not the image's template", clones)
	}
	failed(row, reservation, "image_gone", `Image "debian" is no longer available`)
	if evs := createEvents(ctx, t, db, row.ExternalID, 1); len(evs) != 1 || !strings.HasPrefix(evs[0], `FAILURE Image "debian" is no longer available`) {
		t.Fatalf("create events of the failed create: %q, want one FAILURE with its reason", evs)
	}
	if _, herr := h.pveServerRef(httptest.NewRequest("POST", "/", nil), proj1, es, row.ID); herr == nil || herr.Status != http.StatusConflict {
		t.Fatalf("a server named by the row of a failed create: %v", herr)
	}
	answer, _ := json.Marshal(map[string]any{"data": row})
	finish(http.StatusAccepted, answer)
	if n, _ := db.C("cloudIdempotency").Count(ctx, pgdoc.M{}); n != 0 {
		t.Fatal("the key of a create whose build failed is still bound to its row")
	}
	fake.mu.Lock()
	fake.vms[9000] = &buildFakeVM{name: "debian", status: "stopped", template: true}
	fake.mu.Unlock()

	// 3. A create whose key the request settled before its build failed: the job frees the key.
	row, reservation = queueServerJob(ctx, t, h, "p1", "web-4")
	r = httptest.NewRequest("POST", "/project/p1/cloud", strings.NewReader(body))
	r = r.WithContext(httpx.WithRC(r.Context(), alice))
	r.Header.Set(IdempotencyKeyHeader, "k-2")
	finish, handled = h.idempotentCreate(httptest.NewRecorder(), r, proj1, []byte(body))
	if handled {
		t.Fatal("the key was taken")
	}
	answer, _ = json.Marshal(map[string]any{"data": row})
	finish(http.StatusAccepted, answer)
	if n, _ := db.C("cloudIdempotency").Count(ctx, pgdoc.M{"jobId": row.Data["jobId"]}); n != 1 {
		t.Fatal("the key of an accepted create does not name its job")
	}
	fake.mu.Lock()
	fake.vms[9000] = &buildFakeVM{name: "their-db", pool: "pc-p2", status: "running"}
	fake.mu.Unlock()
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	failed(row, reservation, "image_gone", "is no longer available")
	if n, _ := db.C("cloudIdempotency").Count(ctx, pgdoc.M{}); n != 0 {
		t.Fatal("the key of a create whose build failed is still bound to its row")
	}
	fake.mu.Lock()
	fake.vms[9000] = &buildFakeVM{name: "debian", status: "stopped", template: true}
	fake.mu.Unlock()

	// 4. A clone that fails while it copies ends the create, also when its error names something that exists.
	row, reservation = queueServerJob(ctx, t, h, "p1", "web-5")
	fake.set(func(f *buildFake) {
		f.lose = func(newid int) string {
			return fmt.Sprintf("clone failed: unable to create image: '/mnt/pve/nfs/images/%d/vm-%d-disk-0.qcow2' already exists", newid, newid)
		}
	})
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	fake.set(func(f *buildFake) { f.lose = nil })
	failed(row, reservation, "build_failed", "could not be created")
	clonesMade, _ := fake.counts()
	if clonesMade != 1 {
		t.Fatalf("%d clones, want the one that failed", clonesMade)
	}

	// The template goes while a clone that lost its vmid waits to be made again, and its vmid holds another project's
	// server: no second clone is made.
	row, reservation = queueServerJob(ctx, t, h, "p1", "web-6")
	asked := 0
	fake.set(func(f *buildFake) {
		f.lose = func(newid int) string {
			return fmt.Sprintf("can't lock file '/var/lock/qemu-server/lock-%d.conf' - got timeout", newid)
		}
		f.gate = func(r *http.Request) bool {
			if r.URL.Path == "/api2/json/cluster/nextid" {
				if asked++; asked == 2 {
					fake.set(func(f *buildFake) {
						f.lose = nil
						f.vms[9000] = &buildFakeVM{name: "their-db", pool: "pc-p2", status: "running"}
					})
				}
			}
			return true
		}
	})
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	fake.set(func(f *buildFake) {
		f.gate = nil
		f.vms[9000] = &buildFakeVM{name: "debian", status: "stopped", template: true}
	})
	failed(row, reservation, "image_gone", `Image "debian" is no longer available`)
	clonesMade++
	if now, _ := fake.counts(); now != clonesMade || asked != 2 {
		t.Fatalf("%d clones (want %d) after %d vmids: a VM that is not the image's template was cloned", now, clonesMade, asked)
	}

	// A cluster that does not list its VMs for a moment says nothing about the image: try again, not "no longer available".
	es, err = h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := h.pveFor(es)
	fake.set(func(f *buildFake) {
		f.gate = func(r *http.Request) bool { return r.URL.Path != "/api2/json/cluster/resources" }
	})
	for _, image := range []string{"debian", "found-in-the-cluster"} {
		herr := h.pveCloneSourceErr(ctx, ps, es, &Project{ID: "p1"}, pve.CreateServerReq{ImageSlug: image, TemplateVMID: 9000, TemplateNode: "pve1", TargetNode: "pve1"})
		if herr == nil || herr.Status != http.StatusServiceUnavailable {
			t.Fatalf("image %s of a cluster that does not answer: %v, want a 503", image, herr)
		}
	}
	fake.set(func(f *buildFake) { f.gate = nil })

	// 5. A project that no longer exists fails its create at once.
	row, reservation = queueServerJob(ctx, t, h, "p2", "web-2")
	if _, err := db.C("project").DeleteByID(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	failed(row, reservation, "project_gone", "could not be created")

	// A read of a pinned template that fails after one that did not is no word that the image is gone: the job tries again.
	source := pve.CreateServerReq{TemplateVMID: 9000, TemplateNode: "pve1", TargetNode: "pve1", ImageSlug: "debian"}
	if herr := h.pveCloneSourceErr(ctx, ps, es, proj1, source); herr != nil {
		t.Fatalf("the image's own template: %v", herr)
	}
	var reads atomic.Int32
	fake.set(func(f *buildFake) {
		f.gate = func(r *http.Request) bool { return !strings.HasSuffix(r.URL.Path, "/9000/config") || reads.Add(1) == 1 }
	})
	if herr := h.pveCloneSourceErr(ctx, ps, es, proj1, source); herr == nil || herr.Status != http.StatusServiceUnavailable || reads.Load() < 2 {
		t.Fatalf("after %d reads of the template: %v, want 503", reads.Load(), herr)
	}
	fake.set(func(f *buildFake) { f.gate = nil })

	// 6. A job that died without ending its create (its last run's process stopped) is ended by the runner.
	row, reservation = queueServerJob(ctx, t, h, "p1", "web-3")
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET state='dead',attempts=max_attempts,last_error='lease_expired',finished_at=clock_timestamp() WHERE id::text=$1`, row.Data["jobId"]); err != nil {
		t.Fatal(err)
	}
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	go runner.Run(runCtx)
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, code := jobOf(row); code == "cleaned_up" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the dead job's create to be ended")
		}
	}
	failed(row, reservation, "cleaned_up", "could not be created")
	if clones, _ := fake.counts(); clones != clonesMade {
		t.Fatalf("%d clones", clones)
	}
}

// Protection of a server waits for the place lock like a create, and says so when another placement keeps it: 409, to try
// again, and not a backend that is down.
func TestProtectionBesideAnotherPlacement(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 1})
	h := serverJobHandler(ctx, t, db, jobs, "http://127.0.0.1:1")
	h.SetSDNLock(lock.New(db))
	wait := placeLockWait
	defer func() { placeLockWait = wait }()
	placeLockWait = 200 * time.Millisecond
	release, ok, err := h.PlaceLock(ctx, "svc")
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	defer release()
	w := httptest.NewRecorder()
	h.pveProtectionAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{}, &Project{ID: "p1"}, &externalservice.ExternalService{ID: "svc"}, &cloud.CloudResource{ExternalID: "500"}, "ENABLE_PROTECTION")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Another change is being placed on this provider") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// Two creates asked Proxmox for the next vmid before either had its VM: both clones are accepted under the same number,
// and the task of the one that comes second ends on the other's lock, or, when the other clone runs on another node
// (the lock is a node's own), on its config. That create is made under the next number: its
// row stays in BUILD until it is the server's, and the other create's VM is left as it is.
func TestServerCreateJobTakesAFreshVMIDWhenAnotherCreateTookIt(t *testing.T) {
	t.Run("on the same node", func(t *testing.T) {
		serverJobLosesItsVMID(t, "can't lock file '/var/lock/qemu-server/lock-%d.conf' - got timeout")
	})
	t.Run("on another node", func(t *testing.T) {
		serverJobLosesItsVMID(t, "close (rename) atomic file '/etc/pve/nodes/pve1/qemu-server/%d.conf' failed: File exists")
	})
}

func serverJobLosesItsVMID(t *testing.T, exit string) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 1, "p2": 1})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true, cores: 1, memMiB: 512}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: 5 * time.Second, Log: slog.Default()}

	theirs := buildFakeVM{name: pve.NewBuildName(), pool: "pc-p2", lock: "clone", status: "stopped", cores: 1, memMiB: 512}
	var asked []int
	fake.lose = func(newid int) string {
		if asked = append(asked, newid); len(asked) > 1 {
			return ""
		}
		vm := theirs
		fake.vms[newid] = &vm
		return fmt.Sprintf(exit, newid)
	}
	row, reservation := queueServerJob(ctx, t, h, "p1", "web-1", func(p *pveServerPlan) { p.Req.SpreadGroup = "db" })
	// queued is what stands for this create when another one is placed, next to the VMs the cluster lists.
	ps, _ := h.pveFor(nil)
	queued := func() (vms, standins []pve.ClusterResource) {
		count, err := h.pveQueuedServers(ctx, &externalservice.ExternalService{ID: "svc"})
		if err != nil {
			t.Error(err)
			return nil, nil
		}
		if vms, err = ps.C.ClusterResources(ctx, "vm"); err != nil {
			t.Error(err)
		}
		return vms, count(vms)
	}
	// otherMember places the other member of its strict spread group now: it belongs on the other node.
	otherMember := func(when string) {
		vms, standins := queued()
		nodes := []pve.Node{{Node: "pve1", Status: "online", MaxCPU: 8, MaxMem: 8 << 30}, {Node: "pve2", Status: "online", MaxCPU: 8, MaxMem: 4 << 30}}
		member := pve.SchedReq{VCPUs: 1, RAMMb: 512, SpreadPool: "pc-p1", SpreadGroup: "db", SpreadStrict: true}
		if node, err := pve.PickNode(nodes, append(vms, standins...), member); err != nil || node != "pve2" {
			t.Errorf("%s: the group's other member was placed on %q (%v), next to this create", when, node, err)
		}
	}
	configured, named := false, false
	var between []any // the row's status each time a vmid is asked for
	fake.gate = func(r *http.Request) bool {
		if r.URL.Path == "/api2/json/cluster/nextid" {
			got, err := h.cloud.FindByID(ctx, row.ID)
			if err != nil || got == nil {
				t.Errorf("the row while its server is built: %v", err)
				return true
			}
			between = append(between, got.Data["server"].(map[string]any)["status"])
			// The VM listed under the lost number is not this create's.
			if len(between) == 2 {
				otherMember("while it asks for a fresh vmid")
				if _, standins := queued(); len(standins) != 1 || standins[0].MaxCPU != 1 || standins[0].MaxMem != 512<<20 {
					t.Errorf("the create counts as %+v beside the VM that took its vmid, want all of its own size", standins)
				}
			}
		}
		// Its clone is done and still has the template's size (here the server's own) and no group: the write that gives
		// it both comes now.
		if r.Method == http.MethodPost && r.PostForm.Get("cores") != "" {
			configured = true
			otherMember("before its VM is configured")
		}
		// From then on its VM counts for itself.
		if r.Method == http.MethodPost && r.PostForm.Get("name") == "web-1" {
			named = true
			otherMember("once its VM is configured")
			if _, standins := queued(); len(standins) != 0 {
				t.Errorf("the create is counted next to its own VM: %+v", standins)
			}
		}
		return true
	}
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}

	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil {
		t.Fatalf("row: %v", err)
	}
	if srv := got.Data["server"].(map[string]any); srv["status"] != "ACTIVE" || got.ExternalID != "501" {
		t.Fatalf("row %s %+v, want the server ACTIVE under vmid 501", got.ExternalID, srv)
	}
	if len(asked) != 2 || asked[0] != 500 || asked[1] != 501 || len(between) != 2 || between[1] != "BUILD" {
		t.Fatalf("clones asked for %v with the row in %v, want 500, then 501 with the row still in BUILD", asked, between)
	}
	if !configured || !named {
		t.Fatalf("configured %v, named %v", configured, named)
	}
	if vm := fake.pool("pc-p2")[500]; !reflect.DeepEqual(vm, theirs) {
		t.Fatalf("the other create's VM is %+v, was %+v", vm, theirs)
	}
	if _, deletes := fake.counts(); deletes != 0 || len(fake.pool("pc-p1")) != 1 {
		t.Fatalf("%d destroys, pool %+v: want one server and nothing destroyed", deletes, fake.pool("pc-p1"))
	}
	// One server, one row to bill, one event, nothing held.
	if n, _ := db.C("cloudResource").Count(ctx, pgdoc.M{"type": cloud.TypeServer}); n != 1 {
		t.Fatalf("%d rows, want one", n)
	}
	if n, _ := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); n != 0 {
		t.Fatal("the reservation was not released")
	}
	if evs := createEvents(ctx, t, db, "501", 1); len(evs) != 1 || evs[0] != "SUCCESS " {
		t.Fatalf("create events: %q, want one SUCCESS", evs)
	}
	if evs := createEvents(ctx, t, db, row.ExternalID, 0); len(evs) != 0 {
		t.Fatalf("create events under the build name: %q, want none", evs)
	}
}

// A volume that a failed clone left has the lowest free vmid. The create goes on under the next one: its job's record
// follows, its address, seed and egress record are made under the server's own vmid only, and the volume is not touched.
func TestServerCreateJobGoesPastALeftVolume(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 2})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true, cores: 1, memMiB: 512}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.SetSeeds(NewSeedRepo(db, textcrypt.New("k")))
	h.apiBaseURL = "https://portal.example.test"
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: 5 * time.Second, Log: slog.Default()}
	var asked []int
	fake.lose = func(newid int) string {
		if asked = append(asked, newid); newid == 500 {
			return "clone failed: disk image '/mnt/pve/nas/images/500/vm-500-cloudinit.qcow2' already exists"
		}
		return ""
	}
	var recorded []int // the vmid on the job's record each time Proxmox is asked whether a number is free, and at the last write
	record := func() {
		var b []pveServerBuild
		if err := h.serverBuilds.Find(ctx, pgdoc.M{}, &b); err != nil || len(b) != 1 {
			t.Errorf("the job's record: %+v %v", b, err)
			return
		}
		if len(recorded) == 0 || recorded[len(recorded)-1] != b[0].VMID {
			recorded = append(recorded, b[0].VMID)
		}
	}
	fake.gate = func(r *http.Request) bool {
		if r.URL.Path == "/api2/json/cluster/nextid" && r.Form.Get("vmid") != "" || r.PostForm.Get("name") == "web-1" {
			record()
		}
		return true
	}
	row, reservation := queueServerJob(ctx, t, h, "p1", "web-1", func(p *pveServerPlan) {
		p.Pool = &externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.20"}}
		p.Seed, p.Req.EgressDeny = &pveSeedInput{Name: "web-1"}, true
	})
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil || got.ExternalID != "501" || got.Data["server"].(map[string]any)["status"] != "ACTIVE" {
		t.Fatalf("row %+v %v after clones under %v, want the server ACTIVE under 501", got, err, asked)
	}
	if !slices.Equal(asked, []int{500, 501}) || !slices.Equal(recorded, []int{500, 501}) {
		t.Errorf("clones under %v, recorded %v, want 500 and then 501", asked, recorded)
	}
	for _, coll := range []string{"pvePublicIp", "pveServerSeed", egressStore(db).Name()} {
		under := func(id string) int64 {
			n, err := db.C(coll).Count(ctx, pgdoc.M{"serverId": id})
			if err != nil {
				t.Fatal(coll, err)
			}
			return n
		}
		if under("500") != 0 || under("501") != 1 {
			t.Errorf("%s: %d under 500 and %d under 501, want the server's alone", coll, under("500"), under("501"))
		}
	}
	if n, _ := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); n != 0 {
		t.Error("the reservation was not released")
	}
	// The next create does not try 500 first.
	queueServerJob(ctx, t, h, "p1", "web-2")
	if did, err := runner.RunOnce(ctx); !did || err != nil || !slices.Equal(asked, []int{500, 501, 502}) {
		t.Errorf("the next create: %v %v, clones under %v", did, err, asked)
	}
	if _, deletes := fake.counts(); deletes != 0 {
		t.Errorf("%d destroys", deletes)
	}
}

// A create compares its address with those of all the VMs of the cluster. Another customer's server that is destroyed
// meanwhile does not fail it, one that cannot be read for a moment makes it try again, and one that the token may not read
// ends it: its address would count as free. A create from an ISO tries again too, once its VM is proven gone.
func TestServerCreateWhileAnotherServerCannotBeRead(t *testing.T) {
	const other, nodes = "/api2/json/nodes/pve1/qemu/117/config", "/api2/json/nodes"
	never := func(string) bool { return false }
	otherOnly := func(path string) bool { return path == other }
	for name, tc := range map[string]struct {
		iso         bool
		theirs      func(vm *buildFakeVM)  // at the first read of the other server
		fails       func(path string) bool // from that read on, until the first run ended
		first, last string                 // the job's state and code after its first run, and at its end
	}{
		"its destroy runs":                    {false, func(vm *buildFakeVM) { vm.dying = true }, never, "succeeded ", "succeeded "},
		"a read fails once":                   {false, nil, otherOnly, "pending addresses_unread", "succeeded "},
		"no read works any more":              {false, nil, otherOnly, "pending addresses_unread", "dead addresses_unread"},
		"nothing answers, the undo neither":   {false, nil, func(string) bool { return true }, "pending addresses_unread", "succeeded "},
		"the token has no rights":             {false, func(vm *buildFakeVM) { vm.denied = true }, never, "dead build_failed", "dead build_failed"},
		"from an ISO, a read fails once":      {true, nil, otherOnly, "pending addresses_unread", "succeeded "},
		"from an ISO, no read works any more": {true, nil, otherOnly, "pending addresses_unread", "dead addresses_unread"},
		"from an ISO, its source is not read": {true, nil, func(path string) bool { return path == nodes }, "pending provider_unavailable", "succeeded "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			var db *pgdoc.DB
			var jobs *durablejobs.Store
			var fake *buildFake
			var h *Handler
			if tc.iso {
				db, jobs, fake, h, _ = newServerJobISO(t, 1)
			} else {
				db, jobs = serverJobDB(ctx, t, map[string]int{"p1": 1})
				fake = &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
				srv := httptest.NewServer(fake)
				defer srv.Close()
				h = serverJobHandler(ctx, t, db, jobs, srv.URL)
			}
			theirs := &buildFakeVM{name: "theirs", pool: "pc-p2", status: "running", uuid: "22222222-2222-4222-8222-222222222222",
				config: map[string]any{"net0": "virtio=BC:24:11:00:00:01,bridge=vnet1", "ipconfig0": "ip=10.9.0.10/24"}}
			var failing, healed atomic.Bool
			var once sync.Once
			fake.set(func(f *buildFake) {
				f.vms[117] = theirs
				f.gate = func(r *http.Request) bool {
					if r.URL.Path == other {
						once.Do(func() {
							failing.Store(true)
							if tc.theirs != nil {
								fake.set(func(*buildFake) { tc.theirs(theirs) })
							}
						})
					}
					return !failing.Load() || healed.Load() || !tc.fails(r.URL.Path)
				}
			})
			h.publicIPs.shown = h.shownAddresses
			runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Second, Log: slog.Default()}
			row, reservation := queueServerJob(ctx, t, h, "p1", "web-1", func(p *pveServerPlan) {
				p.Pool = &externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.20"}}
				if tc.iso {
					planFromISO(ctx, t, db, p)
				}
			})
			run := func(want string) {
				t.Helper()
				if did, err := runner.RunOnce(ctx); !did || err != nil {
					t.Fatalf("run: %v %v", did, err)
				}
				var state, code string
				if err := db.Pool.QueryRow(ctx, `SELECT state,coalesce(last_error,'') FROM durable_job WHERE id::text=$1`, row.Data["jobId"]).Scan(&state, &code); err != nil {
					t.Fatal(err)
				}
				if got := state + " " + code; got != want {
					t.Fatalf("job %q, want %q", got, want)
				}
			}
			ends := strings.HasPrefix(tc.last, "dead")
			run(tc.first)
			healed.Store(!ends)
			if tc.first != tc.last {
				if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=now(), attempts=CASE WHEN $2 THEN max_attempts-1 ELSE attempts END WHERE id::text=$1`,
					row.Data["jobId"], ends); err != nil {
					t.Fatal(err)
				}
				run(tc.last)
			}
			got, err := h.cloud.FindByID(ctx, row.ID)
			if err != nil || got == nil {
				t.Fatal(got, err)
			}
			server := got.Data["server"].(map[string]any)
			var ips []PublicIP
			if err := db.C("pvePublicIp").Find(ctx, pgdoc.M{}, &ips); err != nil {
				t.Fatal(err)
			}
			if n, err := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); err != nil || n != 0 {
				t.Fatalf("%d quota holds are left: %v", n, err)
			}
			vms := fake.pool("pc-p1")
			if ends {
				if fault, _ := server["fault"].(map[string]any); server["status"] != "ERROR" || fault["message"] != serverCreateFailed || len(ips) != 0 || len(vms) != 0 {
					t.Fatalf("row %+v with addresses %+v and VMs %+v, want ERROR without one", got.Data, ips, vms)
				}
				if tc.iso {
					if disc, err := h.mediaRepo.Get(ctx, "svc", "p1", serverJobDisc); err != nil || disc.HasClaims() || len(disc.BuildClaims) != 0 {
						t.Fatalf("the ISO stays claimed: %+v %v", disc, err)
					}
				}
				return
			}
			want := "10.9.0.10" // free once the other server is gone
			if !theirs.dying {
				want = "10.9.0.11"
			}
			if server["status"] != "ACTIVE" || len(ips) != 1 || ips[0].IP != want {
				t.Fatalf("row %+v with addresses %+v, want ACTIVE with %s", got.Data, ips, want)
			}
			if len(vms) != 1 {
				t.Fatalf("the project has %+v, want its one server", vms)
			}
		})
	}
}

// A create that fails destroys its VM and then gives back what it held under the vmid. A second create that waits for a
// free vmid gets the number between the two, and keeps its address, its seed and its egress record.
func TestServerCreateThatFailsLeavesTheNextServerOfItsVMIDAlone(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 2})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	h.SetSeeds(NewSeedRepo(db, textcrypt.New("k")))
	h.apiBaseURL = "https://portal.example.test"
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := h.pveFor(es)
	create := func(name string) (*cloud.CloudResource, error) {
		return h.pveRunPlan(ctx, ps, es, &Project{ID: "p1"}, &pveServerPlan{By: "alice",
			Pool: &externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.20"}},
			Seed: &pveSeedInput{Name: name, UserData: "#cloud-config"},
			Req: pve.CreateServerReq{ProjectID: "p1", Region: "r1", Name: name, TemplateVMID: 9000, TemplateNode: "pve1", TargetNode: "pve1",
				ImageSlug: "debian", EgressDeny: true, Spec: pve.ServerSpec{Slug: "s1", VCPUs: 1, RAMMb: 512, DiskGb: 10}}}, nil)
	}
	type holding struct {
		ips    []PublicIP
		seeds  []ServerSeed
		egress []serverEgress
	}
	held := func() (v holding) {
		for coll, out := range map[string]any{"pvePublicIp": &v.ips, "pveServerSeed": &v.seeds, egressStore(db).Name(): &v.egress} {
			if err := db.C(coll).Find(ctx, pgdoc.M{"serverId": "500"}, out); err != nil {
				t.Error(err)
			}
		}
		return v
	}

	var once sync.Once
	var first, second holding
	fake.gate = func(r *http.Request) bool {
		if r.Method == http.MethodPost && r.PostForm.Get("name") == "web-1" { // the last write of the first create's build
			first = held()
			return false
		}
		if m := fakeTaskPath.FindStringSubmatch(r.URL.Path); m != nil && strings.Contains(m[1], ":qmdestroy:") {
			once.Do(func() { // its VM is gone, and it has not heard yet
				cr, err := create("web-2")
				if err != nil || cr.ExternalID != "500" {
					t.Errorf("the second create: %+v %v, want a server under the freed vmid 500", cr, err)
				}
				second = held()
			})
		}
		return true
	}
	if cr, err := create("web-1"); err == nil {
		t.Fatalf("the first create made %+v, want it to fail", cr)
	}
	if len(first.ips) != 1 || len(first.seeds) != 1 || len(first.egress) != 1 {
		t.Fatalf("the first create held %+v before it failed, want an address, a seed and an egress record", first)
	}
	if len(second.ips) != 2 || len(second.seeds) != 2 || len(second.egress) != 1 {
		t.Fatalf("under the vmid before the first create gave back: %+v, want what both creates hold", second)
	}
	left := held()
	if len(left.ips) != 1 || left.ips[0].IP == first.ips[0].IP {
		t.Errorf("addresses left %+v, want the second server's only (the first had %s)", left.ips, first.ips[0].IP)
	}
	if len(left.seeds) != 1 || left.seeds[0].ID == first.seeds[0].ID {
		t.Errorf("seeds left %+v, want the second server's only", left.seeds)
	}
	if len(left.egress) != 1 || left.egress[0].VMUUID == first.egress[0].VMUUID {
		t.Errorf("egress records left %+v, want the second server's", left.egress)
	}
}

// The seed of a server is written after a wait for the provider's seed lock, and goes on past the end of its build. A
// build that is over starts none, and one whose vmid went to another server meanwhile writes nothing to that server,
// leaves no seed under its number, and gives back only what is its own.
func TestServerCreateSeedStaysOffTheNextServerOfItsVMID(t *testing.T) {
	const theirUUID = "11111111-1111-4111-8111-111111111111"
	for _, c := range []struct {
		name string
		when string // the lease or the number goes: "before" the seed, in its "wait" for the lock, or once it is "stored"
		lost bool   // the lease is lost
		swap bool   // another create's server has the number
	}{
		{"the lease is lost before it", "before", true, false},
		{"the lease is lost in its wait", "wait", true, false},
		{"the number changes hands in its wait", "wait", false, true},
		{"the number changes hands and the lease is lost in its wait", "wait", true, true},
		{"the number changes hands once it is stored", "stored", false, true},
		{"the number changes hands and the lease is lost once it is stored", "stored", true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 2})
			fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
			srv := httptest.NewServer(fake)
			defer srv.Close()
			h := serverJobHandler(ctx, t, db, jobs, srv.URL)
			h.SetSeeds(NewSeedRepo(db, textcrypt.New("k")))
			h.apiBaseURL = "https://portal.example.test"
			es, err := h.esSvc.Get(ctx, "svc")
			if err != nil {
				t.Fatal(err)
			}
			ps, _ := h.pveFor(es)
			pool := externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.20"}}
			proj := &Project{ID: "p1"}
			build, lost, done := durablejobs.LeaseContext(ctx)
			defer done()

			var over atomic.Bool
			var theirIP string
			change := sync.OnceFunc(func() {
				if c.swap {
					fake.set(func(f *buildFake) {
						f.vms[500] = &buildFakeVM{name: "web-2", pool: "pc-p1", tags: pve.TagManaged, status: "running", uuid: theirUUID}
					})
					a, err := h.publicIPs.Allocate(ctx, "svc", "p1", "500", "net0", pool)
					if err != nil {
						t.Error(err)
						return
					}
					theirIP = a.IP
					now := time.Now().UTC()
					if err := h.seeds.put(ctx, &ServerSeed{ID: "theirs", ServiceID: "svc", ProjectID: "p1", ServerID: "500", Mode: seedModeURL, InstanceID: "iid-theirs", CreatedAt: &now}); err != nil {
						t.Error(err)
					}
					if err := h.egressCreateStep(es, proj, &user.User{Sub: "bob"})(ctx, 500, theirUUID); err != nil {
						t.Error(err)
					}
				}
				if c.lost {
					lost()
				}
				over.Store(true)
			})
			reached, released := make(chan struct{}), make(chan struct{})
			if c.when == "wait" {
				held := make(chan struct{})
				go func() {
					defer close(released)
					if err := h.seeds.artifacts.Locked(ctx, "svc", func(context.Context) error {
						close(held)
						<-reached
						for { // until the build's seed waits for this lock
							var n int
							if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted`).Scan(&n); err != nil || n > 0 {
								break
							}
							time.Sleep(5 * time.Millisecond)
						}
						change()
						return nil
					}); err != nil {
						t.Error(err)
					}
				}()
				<-held
			} else {
				close(released)
			}
			var writes []string // to the VM under the number, after the change
			var mu sync.Mutex
			fake.set(func(f *buildFake) {
				f.gate = func(r *http.Request) bool {
					vm := fakeVMPath.FindStringSubmatch(r.URL.Path)
					if vm == nil || vm[1] != "500" {
						return true
					}
					if r.Method != http.MethodGet {
						if over.Load() {
							mu.Lock()
							writes = append(writes, r.Method+" "+vm[2]+" "+r.PostForm.Encode())
							mu.Unlock()
						}
						return true
					}
					if c.when == "stored" && !over.Load() {
						if n, _ := db.C("pveServerSeed").Count(ctx, pgdoc.M{"serverId": "500"}); n > 0 {
							change()
						}
					}
					return true
				}
			})
			_, err = h.pveRunPlan(build, ps, es, proj, &pveServerPlan{By: "alice", Pool: &pool, Seed: &pveSeedInput{Name: "web-1", UserData: "#cloud-config"},
				Req: pve.CreateServerReq{ProjectID: "p1", Region: "r1", Name: "web-1", TemplateVMID: 9000, TemplateNode: "pve1", TargetNode: "pve1",
					ImageSlug: "debian", EgressDeny: true, Spec: pve.ServerSpec{Slug: "s1", VCPUs: 1, RAMMb: 512, DiskGb: 10}}},
				&pveAppliance{beforeBoot: func(context.Context, *pve.Service, string, int, string) error { // the step right before the seed
					if c.when == "before" {
						change()
					}
					close(reached)
					return nil
				}})
			<-released
			if err == nil || !over.Load() {
				t.Fatalf("the build ended with %v, changed: %v; want it to fail after the change", err, over.Load())
			}
			mu.Lock()
			defer mu.Unlock()
			if len(writes) != 0 {
				t.Fatalf("writes after the change: %q, want none", writes)
			}
			var seeds []ServerSeed
			if err := db.C("pveServerSeed").Find(ctx, pgdoc.M{"serverId": "500"}, &seeds); err != nil {
				t.Fatal(err)
			}
			if !c.swap {
				if vm := fake.pool("pc-p1")[500]; len(seeds) != 0 || !pve.IsBuildName(vm.name) {
					t.Fatalf("seeds %+v, VM %+v: want no seed and the VM left to the next run", seeds, vm)
				}
				return
			}
			if vm := fake.pool("pc-p1")[500]; vm.name != "web-2" || vm.status != "running" {
				t.Fatalf("the other create's server is %+v", vm)
			}
			if len(seeds) != 1 || seeds[0].ID != "theirs" {
				t.Fatalf("seeds under the number %+v, want the other server's only", seeds)
			}
			var egress serverEgress
			if found, err := egressStore(db).Get(ctx, egressID("svc", "500"), &egress); err != nil || !found || egress.VMUUID != theirUUID {
				t.Fatalf("egress record %+v (%v), want the other server's", egress, err)
			}
			ips, err := h.publicIPs.ForServer(ctx, "svc", "500")
			if err != nil || !slices.ContainsFunc(ips, func(a PublicIP) bool { return a.IP == theirIP }) {
				t.Fatalf("addresses %+v (%v), want the other server's %s", ips, err, theirIP)
			}
			if want := map[bool]int{false: 1, true: 2}[c.lost]; len(ips) != want { // a lost lease leaves its own to the next run
				t.Fatalf("addresses %+v, want %d", ips, want)
			}
		})
	}
}

// A build stops changing what its job owns once the lease is lost, and the next run gives back what it allocated: the
// server that run builds holds one address. By then the vmid can be a third create's, whose server stays. A process
// that stops cancels its builds and returns once they undid what they made; the next process builds the server. When the
// lease is lost during that undo, the next run may have taken the VM as its server, which then stays.
func TestServerCreateJobLeaseAndStop(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Second, Log: slog.Default()}
	jobState := func(row *cloud.CloudResource) string {
		t.Helper()
		var state string
		if err := db.Pool.QueryRow(ctx, `SELECT state FROM durable_job WHERE id::text=$1`, row.Data["jobId"]).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	// holdConfigure holds the next build's configure write until its request is given up: configuring says it is held.
	configuring := make(chan struct{}, 1)
	holdConfigure := func() {
		var once sync.Once
		fake.set(func(f *buildFake) {
			f.gate = func(r *http.Request) bool {
				held := false
				if r.Method == http.MethodPost && r.PostForm.Get("cores") != "" {
					once.Do(func() { held = true })
				}
				if !held {
					return true
				}
				configuring <- struct{}{}
				<-r.Context().Done()
				return false
			}
		})
	}
	held := func() {
		t.Helper()
		select {
		case <-configuring:
		case <-time.After(30 * time.Second):
			t.Fatal("no build reached its configure write")
		}
	}

	// 1. The lease runs out while the build waits on Proxmox.
	pool := &externalservice.PVEPublicNetwork{ID: "vnet1", CIDR: "10.9.0.0/24", Gateway: "10.9.0.1", Ranges: []string{"10.9.0.10-10.9.0.20"}}
	row, _ := queueServerJob(ctx, t, h, "p1", "web-1", func(p *pveServerPlan) { p.Pool = pool })
	holdConfigure()
	runCtx, stop := context.WithCancel(ctx)
	go runner.Run(runCtx)
	held()
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE id::text=$1`, row.Data["jobId"]); err != nil {
		t.Fatal(err)
	}
	until("the server", func() bool { return jobState(row) == "succeeded" })
	stop()
	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil {
		t.Fatal(err)
	}
	var ips []PublicIP
	if err := db.C("pvePublicIp").Find(ctx, pgdoc.M{"projectId": "p1"}, &ips); err != nil {
		t.Fatal(err)
	}
	if len(ips) != 1 || ips[0].ServerID != got.ExternalID {
		t.Fatalf("addresses %+v: want one, the server %s's", ips, got.ExternalID)
	}

	// 2. The process stops while a build waits on Proxmox: Run returns once the build undid its clone.
	row2, reservation2 := queueServerJob(ctx, t, h, "p1", "web-2")
	holdConfigure()
	runCtx, stop = context.WithCancel(ctx)
	ran := make(chan struct{})
	go func() { defer close(ran); runner.Run(runCtx) }()
	held()
	_, deletes := fake.counts()
	stop()
	select {
	case <-ran:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its stop")
	}
	if _, now := fake.counts(); now != deletes+1 || jobState(row2) != "running" {
		t.Fatalf("Run returned with %d destroys (was %d), job %s: want the build's clone undone and the job left for the next process", now, deletes, jobState(row2))
	}
	if n, _ := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation2}); n != 1 {
		t.Fatal("a stop released the quota of a create that goes on")
	}
	runCtx, stop = context.WithCancel(ctx)
	defer stop()
	go runner.Run(runCtx)
	until("the next process's server", func() bool { return jobState(row2) == "succeeded" })
	stop()

	// 3. A run hangs on the first read of its clone's config and loses its lease unseen. The next run removes the clone,
	// and another create gets the vmid before that run asks for one. The first run then reads the other create's config,
	// finds its lease lost and must leave that server alone.
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := h.pveFor(es)
	reading, read := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(read) })
	defer resume()       // before the server's Close, which waits for the held request
	var hung atomic.Bool // not a Once: the next run's read must not wait for the first one's
	var take sync.Once
	taken := ""
	fake.set(func(f *buildFake) {
		f.gate = func(r *http.Request) bool {
			if m := fakeVMPath.FindStringSubmatch(r.URL.Path); m != nil && m[1] != "9000" && m[2] == "/config" && r.Method == http.MethodGet && hung.CompareAndSwap(false, true) {
				close(reading)
				<-read
			}
			if m := fakeTaskPath.FindStringSubmatch(r.URL.Path); m != nil && strings.Contains(m[1], ":qmdestroy:") {
				take.Do(func() {
					cr, err := h.pveRunPlan(ctx, ps, es, &Project{ID: "p1"}, &pveServerPlan{By: "alice", Pool: pool, Req: pve.CreateServerReq{
						ProjectID: "p1", Region: "r1", Name: "web-4", TemplateVMID: 9000, TemplateNode: "pve1", TargetNode: "pve1", ImageSlug: "debian",
						Spec: pve.ServerSpec{Slug: "s1", VCPUs: 1, RAMMb: 512, DiskGb: 10}}}, nil)
					if err != nil {
						t.Errorf("the other create: %v", err)
						return
					}
					taken = cr.ExternalID
				})
			}
			return true
		}
	})
	row3, _ := queueServerJob(ctx, t, h, "p1", "web-3", func(p *pveServerPlan) { p.Pool = pool })
	unseen := &ServerJobRunner{Jobs: jobs, Handler: h, Lease: time.Hour, Log: slog.Default()}
	first := make(chan error, 1)
	go func() {
		_, err := unseen.RunOnce(ctx)
		first <- err
	}()
	select {
	case <-reading:
	case <-time.After(30 * time.Second):
		t.Fatal("the first run did not read its clone's config")
	}
	var lostRun pveServerBuild
	if _, err := h.serverBuilds.Get(ctx, row3.ExternalID, &lostRun); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE id::text=$1`, row3.Data["jobId"]); err != nil {
		t.Fatal(err)
	}
	if did, err := runner.RunOnce(ctx); !did || err != nil || jobState(row3) != "succeeded" {
		t.Fatalf("the next run: %v %v, job %s", did, err, jobState(row3))
	}
	if taken != strconv.Itoa(lostRun.VMID) {
		t.Fatalf("the other create has vmid %q, want the first run's %d", taken, lostRun.VMID)
	}
	_, deletes = fake.counts()
	resume()
	if err := <-first; !errors.Is(err, durablejobs.ErrLeaseLost) {
		t.Fatalf("the first run ended with %v, want its lease lost", err)
	}
	if vm, _ := fake.pool("pc-p1")[lostRun.VMID]; vm.name != "web-4" || vm.status != "running" {
		t.Fatalf("the other create's server is %+v, want it running", vm)
	}
	if _, now := fake.counts(); now != deletes {
		t.Fatalf("%d destroys (was %d) by a run that lost its lease", now, deletes)
	}
	for _, id := range []string{taken, func() string { r, _ := h.cloud.FindByID(ctx, row3.ID); return r.ExternalID }()} {
		if held, err := h.publicIPs.ForServer(ctx, "svc", id); err != nil || len(held) != 1 {
			t.Fatalf("server %s holds %+v (%v), want its one address", id, held, err)
		}
	}

	// 4. The process stops as a build starts its named server. While the undo waits for the VM's stop the lease is lost,
	// and the next run takes the server by its uuid. The undo must leave it, with its address.
	runCtx, stop = context.WithCancel(ctx)
	defer stop()
	stopping, goOn := make(chan struct{}), make(chan struct{})
	resume4 := sync.OnceFunc(func() { close(goOn) })
	defer resume4()
	var started, polled atomic.Bool
	fake.set(func(f *buildFake) {
		f.gate = func(r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/status/start") && started.CompareAndSwap(false, true) {
				stop()
				return false
			}
			if m := fakeTaskPath.FindStringSubmatch(r.URL.Path); m != nil && strings.Contains(m[1], ":qmstop:") && polled.CompareAndSwap(false, true) {
				close(stopping)
				<-goOn
			}
			return true
		}
	})
	row4, _ := queueServerJob(ctx, t, h, "p1", "web-5", func(p *pveServerPlan) { p.Pool = pool })
	go func() {
		_, err := runner.RunOnce(runCtx)
		first <- err
	}()
	select {
	case <-stopping:
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped run did not undo its server")
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE id::text=$1`, row4.Data["jobId"]); err != nil {
		t.Fatal(err)
	}
	if did, err := runner.RunOnce(ctx); !did || err != nil || jobState(row4) != "succeeded" {
		t.Fatalf("the next run: %v %v, job %s", did, err, jobState(row4))
	}
	time.Sleep(runner.Lease) // the first run renews every third of it, and hears that the lease is gone
	_, deletes = fake.counts()
	resume4()
	if err := <-first; err == nil {
		t.Fatal("the stopped run ended well")
	}
	got, err = h.cloud.FindByID(ctx, row4.ID)
	if err != nil || got == nil || got.Data["server"].(map[string]any)["status"] != "ACTIVE" {
		t.Fatalf("row %+v (%v), want the next run's ACTIVE server", got, err)
	}
	id, _ := strconv.Atoi(got.ExternalID)
	vm, there := fake.pool("pc-p1")[id]
	if _, now := fake.counts(); !there || vm.name != "web-5" || vm.status != "running" || now != deletes {
		t.Fatalf("server %d is %+v after %d destroys (was %d), want it running", id, vm, now, deletes)
	}
	if held, err := h.publicIPs.ForServer(ctx, "svc", got.ExternalID); err != nil || len(held) != 1 {
		t.Fatalf("server %d holds %+v (%v), want its one address", id, held, err)
	}
}

// The sweep freed a waiting create's disc and the project removed it: the create ends at once and gives back the other
// disc and its quota, instead of running until its attempts are used up.
func TestServerCreateJobEndsWhenItsDiscIsGone(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 1})
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}}}, nil); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(&buildFake{vms: map[int]*buildFakeVM{}, tasks: map[string]int{}})
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	lib := media.NewRepo(db)
	if err := lib.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h.SetPVEMedia(lib, "")
	for _, id := range []string{"drivers", "installer"} {
		if err := lib.Insert(ctx, &media.Row{ID: id, ProjectID: "p1", ServiceID: "svc", State: media.Ready}); err != nil {
			t.Fatal(err)
		}
	}
	row, reservation := queueServerJob(ctx, t, h, "p1", "web-1", func(p *pveServerPlan) {
		p.Req.TemplateVMID, p.Req.TemplateNode, p.Req.ImageSlug = 0, "", ""
		p.Req.Install = &pve.MediaInstall{Profile: pve.MediaBIOS, Discs: []pve.InstallDisc{{ID: "installer", Owner: "p1"}, {ID: "drivers", Owner: "p1"}}}
		if _, err := db.C("pveQuotaReservation").SetByID(ctx, p.ReservationID, pgdoc.M{"node": "pve1"}, nil); err != nil {
			t.Fatal(err)
		}
	})
	if disc, err := lib.Get(ctx, "svc", "p1", "drivers"); err != nil || len(disc.UsedBy) != 1 || disc.UsedBy[0] != row.ID {
		t.Fatalf("the queued create holds its discs: %+v %v", disc, err)
	}
	if _, err := db.C("pveCustomerMedia").DeleteByID(ctx, "installer"); err != nil {
		t.Fatal(err)
	}
	job, err := jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.ServerCreate})
	if err != nil || job == nil {
		t.Fatalf("claim: %v %v", job, err)
	}
	if err := h.runServerJob(ctx, jobs, job); err != nil {
		t.Fatal(err)
	}
	var state, code string
	if err := db.Pool.QueryRow(ctx, `SELECT state,coalesce(last_error,'') FROM durable_job WHERE id::text=$1`, row.Data["jobId"]).Scan(&state, &code); err != nil || state != "dead" || code != "media_gone" {
		t.Fatalf("job %s %s: %v", state, code, err)
	}
	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil || got.Data["server"].(map[string]any)["status"] != "ERROR" {
		t.Fatalf("row %+v: %v", got, err)
	}
	if disc, err := lib.Get(ctx, "svc", "p1", "drivers"); err != nil || disc.HasClaims() || len(disc.BuildClaims) != 0 {
		t.Fatalf("the other disc stays claimed: %+v %v", disc, err)
	}
	if n, _ := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); n != 0 {
		t.Fatal("the quota stays held")
	}
}

const serverJobDisc = "0123456789abcdef01234567"
const serverJobDiscVolume = "media:iso/pc-" + serverJobDisc + "-1.iso"

func newServerJobISO(t *testing.T, quota int) (*pgdoc.DB, *durablejobs.Store, *buildFake, *Handler, string) {
	t.Helper()
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": quota})
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.storageProfiles": pgdoc.M{"fast": pgdoc.M{"storages": pgdoc.M{"pve1": "local"}}}}, nil); err != nil {
		t.Fatal(err)
	}
	const file = "pc-" + serverJobDisc + "-1.iso"
	const disc, volume = serverJobDisc, serverJobDiscVolume
	ca := strings.Repeat("a", 64)
	fake := &buildFake{vms: map[int]*buildFakeVM{}, tasks: map[string]int{}, disks: map[string]int{}, reads: map[string]any{
		"/api2/json/storage":            []any{map[string]any{"storage": "media", "content": "iso", "type": "dir", "nodes": "pve1", "path": "/mnt/iso"}},
		"/api2/json/nodes":              []any{map[string]any{"node": "pve1", "status": "online"}},
		"/api2/json/nodes/pve1/version": map[string]any{"version": "9.3.1", "release": "9.3", "repoid": "4cbab754a7da645d"},
		"/api2/json/nodes/pve1/apt/versions": []any{
			map[string]any{"Package": "qemu-server", "CurrentState": "Installed", "OldVersion": "9.2.24", "Version": "9.2.24"},
			map[string]any{"Package": "libpve-storage-perl", "CurrentState": "Installed", "OldVersion": "9.1.26", "Version": "9.1.26"}},
		"/api2/json/nodes/pve1/storage": []any{
			map[string]any{"storage": "media", "content": "iso", "active": 1, "enabled": 1},
			map[string]any{"storage": "local", "content": "images", "active": 1, "enabled": 1, "total": 1 << 40, "avail": 1 << 39}},
		"/api2/json/nodes/pve1/certificates/info":     []any{map[string]any{"filename": "pve-root-ca.pem", "fingerprint": ca}},
		"/api2/json/nodes/pve1/storage/media/content": []any{map[string]any{"volid": volume, "content": "iso", "size": 65536, "ctime": 1000}},
	}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	lib := media.NewRepo(db)
	if err := lib.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h.SetPVEMedia(lib, "")
	ps, err := h.pveFor(nil)
	if err != nil {
		t.Fatal(err)
	}
	ps.Media, ps.MediaStore, ps.MediaProfiles = lib, "media", pve.MediaProfiles{UEFI: true}
	ps.MediaOpen = func(context.Context) bool { return true }
	backing, err := ps.C.MediaBacking(ctx, "pve1", "media")
	if err != nil {
		t.Fatal(err)
	}
	if err := lib.Insert(ctx, &media.Row{ID: disc, ProjectID: "p1", ServiceID: "svc", State: media.Ready, Size: 65536, SHA256: ca, Volume: volume, ClusterKey: ca,
		Attempts: []media.Attempt{{Name: file, Node: "pve1", Storage: "media", Size: 65536, CTime: 1000, Backing: backing, Settled: true}}}); err != nil {
		t.Fatal(err)
	}
	return db, jobs, fake, h, srv.URL
}

// planFromISO makes p the plan of a UEFI server from newServerJobISO's disc.
func planFromISO(ctx context.Context, t *testing.T, db *pgdoc.DB, p *pveServerPlan) {
	t.Helper()
	p.Req.TemplateVMID, p.Req.TemplateNode, p.Req.ImageSlug = 0, "", ""
	p.Req.Storage, p.Req.Spec.StorageProfile, p.Req.Bridge = "local", "fast", "private"
	p.Req.Install = &pve.MediaInstall{Profile: pve.MediaUEFI, Discs: []pve.InstallDisc{{ID: serverJobDisc, Owner: "p1", Volume: serverJobDiscVolume}}}
	if _, err := db.C("pveQuotaReservation").SetByID(ctx, p.ReservationID, pgdoc.M{"node": "pve1", "diskGb": 11}, nil); err != nil {
		t.Fatal(err)
	}
}

// A UEFI server from the project's own ISO, on a cluster that gives the portal the documented rights only. A create
// Proxmox refuses says why in the log and not to the tenant. A run cut off between the create and the first write
// leaves an untagged VM with a firmware disk: its quota stays held, and the next run removes it with its disks and
// builds the server, which has its tags.
func TestServerCreateJobFromAnISOWithUEFI(t *testing.T) {
	ctx := t.Context()
	db, jobs, fake, h, _ := newServerJobISO(t, 1)
	queue := func() (*cloud.CloudResource, string) {
		t.Helper()
		return queueServerJob(ctx, t, h, "p1", "web-1", func(p *pveServerPlan) { planFromISO(ctx, t, db, p) })
	}
	run := func(ctx context.Context, lease time.Duration) error {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			job, err := jobs.ClaimKinds(t.Context(), lease, []string{durablejobs.ServerCreate})
			if err != nil || job == nil && time.Now().After(end) {
				t.Fatalf("claim: %v %v", job, err)
			}
			if job != nil {
				return h.runServerJob(ctx, jobs, job)
			}
		}
	}
	held := func(reservation string) bool {
		t.Helper()
		var r PVEReservation
		found, err := db.C("pveQuotaReservation").Get(ctx, reservation, &r)
		if err != nil {
			t.Fatal(err)
		}
		return found && r.DiskGb == 11
	}

	// 1. Proxmox refuses the create.
	row, reservation := queue()
	const denied = "403 Permission check failed (/vms/500, VM.Config.Options)"
	fake.set(func(f *buildFake) { f.lose = func(int) string { return "unable to create VM 500 - " + denied } })
	var log strings.Builder
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	err := run(ctx, time.Minute)
	slog.SetDefault(was)
	if err != nil {
		t.Fatal(err)
	}
	line := ""
	for l := range strings.Lines(log.String()) {
		if strings.Contains(l, "the build failed") {
			line = l
		}
	}
	if !strings.Contains(line, denied) {
		t.Fatalf("the log does not say why: %q in\n%s", line, log.String())
	}
	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil {
		t.Fatalf("row: %v", err)
	}
	if server := got.Data["server"].(map[string]any); server["status"] != "ERROR" || server["fault"].(map[string]any)["message"] != serverCreateFailed || held(reservation) {
		t.Fatalf("the refused create: %+v, quota held %t", server, held(reservation))
	}

	// 2. The process ends after the create, before its first write: nothing it sends reaches the cluster any more.
	row, reservation = queue()
	cut, stop := context.WithCancel(ctx)
	defer stop()
	fake.set(func(f *buildFake) {
		f.lose = nil
		f.gate = func(r *http.Request) bool {
			if r.URL.Path == "/api2/json/nodes/pve1/qemu/500/config" {
				stop()
			}
			return cut.Err() == nil
		}
	})
	if err := run(cut, 2*time.Second); err == nil {
		t.Fatal("the cut run ended well")
	}
	vm := fake.pool("pc-p1")[500]
	if !pve.IsBuildName(vm.name) || vm.tags != "" || len(fake.disks) != 2 || !held(reservation) {
		t.Fatalf("after the cut: %+v, disks %v, quota held %t", vm, fake.disks, held(reservation))
	}

	// 3. The next run.
	fake.set(func(f *buildFake) { f.gate = nil })
	if err := run(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	vms := fake.pool("pc-p1")
	if _, deletes := fake.counts(); deletes != 1 || len(vms) != 1 || len(fake.disks) != 2 {
		t.Fatalf("deletes %d, VMs %v, disks %v", deletes, vms, fake.disks)
	}
	vm = vms[500]
	if vm.name != "web-1" || vm.status != "running" || pve.MediaServerID(vm.tags) != row.ID || !pve.HasTag(vm.tags, "pc-ovmf") || !pve.HasTag(vm.tags, pve.TagManaged) {
		t.Fatalf("the server: %+v", vm)
	}
	if got, err := h.cloud.FindByID(ctx, row.ID); err != nil || got == nil || got.ExternalID != "500" || held(reservation) {
		t.Fatalf("its row: %+v %v, quota held %t", got, err, held(reservation))
	}
}
