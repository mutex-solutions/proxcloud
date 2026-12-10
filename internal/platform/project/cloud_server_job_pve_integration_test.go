//go:build integration

package project

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// buildFakeVM is one VM of buildFake.
type buildFakeVM struct {
	name, pool, lock, tags, status string
	template                       bool
}

func (vm *buildFakeVM) templateFlag() int {
	if vm.template {
		return 1
	}
	return 0
}

// buildFake is a Proxmox cluster with one node and template 9000, enough for CreateServer and its rollback. A clone
// made while hold is set stays locked, its task running, until release: PVE goes on with a clone whatever became of
// the process that started it.
type buildFake struct {
	mu      sync.Mutex
	vms     map[int]*buildFakeVM
	tasks   map[string]int // UPID → the vmid of a clone still running (0: done)
	n       int
	hold    bool
	clones  int
	deletes int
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

func (f *buildFake) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold = false
	for upid, vmid := range f.tasks {
		if vmid != 0 {
			f.vms[vmid].lock = ""
			f.tasks[upid] = 0
		}
	}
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

func (f *buildFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = r.ParseForm()
	say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	p := r.URL.Path
	switch {
	case p == "/api2/json/cluster/nextid":
		id := 500
		for f.vms[id] != nil {
			id++
		}
		say(strconv.Itoa(id))
	case p == "/api2/json/cluster/resources":
		if r.Form.Get("type") == "node" {
			say([]any{map[string]any{"type": "node", "node": "pve1", "status": "online"}})
			return
		}
		rows := []any{}
		for id, vm := range f.vms {
			rows = append(rows, map[string]any{"id": "qemu/" + strconv.Itoa(id), "type": "qemu", "vmid": id, "node": "pve1",
				"pool": vm.pool, "name": vm.name, "lock": vm.lock, "status": vm.status, "tags": vm.tags, "template": vm.templateFlag()})
		}
		say(rows)
	case fakeTaskPath.MatchString(p):
		upid := fakeTaskPath.FindStringSubmatch(p)[1]
		if f.tasks[upid] != 0 {
			say(map[string]any{"status": "running"})
		} else {
			say(map[string]any{"status": "stopped", "exitstatus": "OK"})
		}
	case p == "/api2/json/nodes/pve1/qemu/9000/clone" && r.Method == http.MethodPost:
		id, _ := strconv.Atoi(r.PostForm.Get("newid"))
		if f.vms[id] != nil {
			http.Error(w, `{"data":null,"message":"VM `+strconv.Itoa(id)+` already exists"}`, http.StatusInternalServerError)
			return
		}
		f.clones++
		f.vms[id] = &buildFakeVM{name: r.PostForm.Get("name"), pool: r.PostForm.Get("pool"), status: "stopped"}
		if f.hold {
			f.vms[id].lock = "clone"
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
		switch r.Method + " " + m[2] {
		case "GET /config":
			say(map[string]any{"name": vm.name, "lock": vm.lock, "tags": vm.tags, "template": vm.templateFlag(), "scsi0": "local:vm-" + m[1] + "-disk-0,size=10G"})
		case "POST /config":
			if v := r.PostForm.Get("name"); v != "" {
				vm.name = v
			}
			if v := r.PostForm.Get("tags"); v != "" {
				vm.tags = v
			}
			say(f.task("qmconfig", id, false))
		case "GET /status/current":
			say(map[string]any{"status": vm.status, "qmpstatus": vm.status, "name": vm.name, "lock": vm.lock, "tags": vm.tags})
		case "POST /status/start":
			vm.status = "running"
			say(f.task("qmstart", id, false))
		case "POST /status/stop":
			vm.status = "stopped"
			say(f.task("qmstop", id, false))
		case "DELETE ":
			if vm.lock != "" {
				http.Error(w, `{"data":null,"message":"VM is locked (`+vm.lock+`)"}`, http.StatusInternalServerError)
				return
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
		pveFor: func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }}
	h.SetPVEReservations(NewPVEReservationRepo(db))
	if err := h.SetServerJobs(ctx, jobs, db); err != nil {
		t.Fatal(err)
	}
	return h
}

// queueServerJob holds the quota of one server in project and queues its create, as the request does.
func queueServerJob(ctx context.Context, t *testing.T, h *Handler, project, name string) (*cloud.CloudResource, string) {
	t.Helper()
	proj, es := &Project{ID: project}, &externalservice.ExternalService{ID: "svc"}
	reservation, _, herr := h.reservePVEServer(ctx, proj, es, pveQuotaDemand{VCPUs: 1, RAMMb: 512, Servers: 1, DiskGb: 10}, "", 0)
	if herr != nil {
		t.Fatal(herr.Msg)
	}
	row, err := h.pveEnqueueServer(ctx, proj, es, &pveServerPlan{ReservationID: reservation, Req: pve.CreateServerReq{
		ProjectID: project, Region: "r1", Name: name, TemplateVMID: 9000, TemplateNode: "pve1", ImageSlug: "debian",
		Spec: pve.ServerSpec{Slug: "s1", VCPUs: 1, RAMMb: 512, DiskGb: 10}}})
	if err != nil {
		t.Fatal(err)
	}
	if !row.PendingCreate() || row.Data["server"].(map[string]any)["status"] != "BUILD" || row.Data["jobId"] == nil || row.CreatedAt != nil {
		t.Fatalf("the create answered %+v, want a BUILD row with its job", row.Data)
	}
	return row, reservation
}

// A server create answers before its build and survives the process that builds it: killed in the clone, the next
// process removes the clone, releases it and builds the server again; killed after the server got its name, the next
// process takes that server as it is, without a second clone. Either way the row the create answered with becomes the
// server's, the reservation is released and the job ends.
func TestServerCreateJobResumesAfterTheProcessStops(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	serverJobBusyWait = 200 * time.Millisecond

	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", pool: "", status: "stopped", template: true}}, tasks: map[string]int{}}
	// newProcess is one API process: its handler, its way to the cluster and its job runner.
	newProcess := func(front *buildFakeFront) (*Handler, func()) {
		srv := httptest.NewServer(front)
		h := serverJobHandler(ctx, t, db, jobs, srv.URL)
		runCtx, stop := context.WithCancel(ctx)
		runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: time.Second, Log: slog.Default()}
		go runner.Run(runCtx)
		t.Cleanup(func() {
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
	}

	// 1. Killed while PVE clones: the clone is still running when the next process takes the job.
	frontA := &buildFakeFront{f: fake, gone: make(chan struct{})}
	hA, stopA := newProcess(frontA)
	fake.mu.Lock()
	fake.hold = true
	fake.mu.Unlock()
	row, reservation := queue(hA, "web-1")
	until("the first clone", func() bool {
		var b pveServerBuild
		found, _ := hA.serverBuilds.Get(ctx, row.ExternalID, &b)
		return found && b.VMID != 0
	})
	stopA()
	frontA.kill()
	first := fake.pool(pool)
	if len(first) != 1 {
		t.Fatalf("pool before the restart: %+v", first)
	}
	frontB := &buildFakeFront{f: fake, gone: make(chan struct{})}
	hB, stopB := newProcess(frontB)
	until("the next process to wait for the clone", func() bool { _, code := jobOf(row); return code == "clone_busy" })
	if !reservationHeld(reservation) {
		t.Fatal("the reservation went while the create was not done")
	}
	fake.release()
	done(hB, row, reservation, "web-1")
	if clones, deletes := fake.counts(); clones != 2 || deletes != 1 || len(fake.pool(pool)) != 1 {
		t.Fatalf("clones %d, deletes %d, pool %+v: want the stopped run's clone removed and one server", clones, deletes, fake.pool(pool))
	}
	stopB()

	// 2. Killed after the server got its name, before it was started and had its row.
	frontC := &buildFakeFront{f: fake, gone: make(chan struct{}), dieAfter: func(r *http.Request) bool {
		return r.Method == http.MethodPost && r.PostForm.Get("name") == "web-2"
	}}
	hC, stopC := newProcess(frontC)
	row2, reservation2 := queue(hC, "web-2")
	until("the rename", frontC.isDead)
	stopC()
	clones, _ := fake.counts()
	frontD := &buildFakeFront{f: fake, gone: make(chan struct{})}
	hD, stopD := newProcess(frontD)
	defer stopD()
	done(hD, row2, reservation2, "web-2")
	if now, _ := fake.counts(); now != clones || len(fake.pool(pool)) != 2 {
		t.Fatalf("clones %d (was %d), pool %+v: want the named server taken as it is", now, clones, fake.pool(pool))
	}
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
		msg, _ := srv["fault"].(map[string]any)["message"].(string)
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
	if _, _, herr := h.reservePVEServer(ctx, proj1, es, pveQuotaDemand{VCPUs: 1, RAMMb: 512, Servers: 1, DiskGb: 10}, "", 0); herr == nil {
		t.Fatal("a second server passed a quota of one while the first is still being created")
	}

	// 2. The image's template went away while the create waited, and its vmid now holds another project's server.
	// The job clones nothing. The create's Idempotency-Key, settled only after the build failed, is free.
	body := `{"type":"SERVER"}`
	r := httptest.NewRequest("POST", "/project/p1/cloud", strings.NewReader(body))
	r.Header.Set(IdempotencyKeyHeader, "k-1")
	finish, handled := h.idempotentCreate(httptest.NewRecorder(), r, proj1, []byte(body))
	if handled {
		t.Fatal("the key was taken")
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
	answer, _ := json.Marshal(map[string]any{"data": row})
	finish(http.StatusAccepted, answer)
	if n, _ := db.C("cloudIdempotency").Count(ctx, pgdoc.M{}); n != 0 {
		t.Fatal("the key of a create whose build failed is still bound to its row")
	}
	fake.mu.Lock()
	fake.vms[9000] = &buildFakeVM{name: "debian", status: "stopped", template: true}
	fake.mu.Unlock()

	// 3. A project that no longer exists fails its create at once.
	row, reservation = queueServerJob(ctx, t, h, "p2", "web-2")
	if _, err := db.C("project").DeleteByID(ctx, "p2"); err != nil {
		t.Fatal(err)
	}
	if did, err := runner.RunOnce(ctx); !did || err != nil {
		t.Fatalf("run: %v %v", did, err)
	}
	failed(row, reservation, "project_gone", "could not be created")

	// 4. A job that died without ending its create (its last run's process stopped) is ended by the runner.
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
	if clones, _ := fake.counts(); clones != 0 {
		t.Fatalf("%d clones", clones)
	}
}
