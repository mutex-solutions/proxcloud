//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func rebuildAdmissionSite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api2/json/cluster/ha/resources":
			_, _ = w.Write([]byte(`{"data":[]}`))
		case "/api2/json/access/permissions":
			_, _ = w.Write([]byte(`{"data":{"/vms/101":{"VM.PowerMgmt":0}}}`))
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func TestServerRebuildAdmissionAndRecovery(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	fake := &buildFake{vms: map[int]*buildFakeVM{
		101:  {name: "web", pool: "pc-p1", status: "running", tags: "proxcloud;pc-c-100", uuid: "11111111-1111-4111-8111-111111111111"},
		9000: {name: "debian", template: true, status: "stopped"},
	}}
	var finished bool
	var denyHA atomic.Bool
	var writes atomic.Int32
	admission := rebuildAdmissionSite(fake)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes.Add(1)
		}
		switch r.URL.Path {
		case "/api2/json/nodes/pve2/qemu/9001/config":
			_, _ = w.Write([]byte(`{"data":{"template":1,"scsi0":"local:base-9001-disk-0,size=8G"}}`))
			return
		case "/api2/json/storage":
			_, _ = w.Write([]byte(`{"data":[{"storage":"local","type":"lvmthin"}]}`))
			return
		}
		if r.URL.Path == "/api2/json/cluster/ha/resources" && denyHA.Load() {
			http.Error(w, "cannot read HA", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api2/json/nodes/pve1/tasks" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/pve1/qemu/101/status/current" {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"status": "running", "name": "web", "maxdisk": int64(10) << 30}})
			return
		}
		fake.mu.Lock()
		if finished && r.Method == http.MethodGet && r.URL.Path == "/api2/json/nodes/pve1/qemu/101/config" {
			fake.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"smbios1": "uuid=11111111-1111-4111-8111-111111111111", "boot": "order=scsi0", "tags": "proxcloud;pc-c-100;img-debian", "scsi0": "local:vm-101-disk-1,size=10G"}})
			return
		}
		fake.mu.Unlock()
		admission.ServeHTTP(w, r)
	}))
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	powerReadHandler(t, ctx, db, h)
	h.sdnLock = lock.New(db)
	row := powerServerRow(t, ctx, h, "web")
	p := &Project{ID: "p1", Status: StatusEnabled}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	act := func(action string, data map[string]any, code int, shown string) {
		t.Helper()
		w := httptest.NewRecorder()
		cr, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || cr == nil {
			t.Fatalf("load server: %v", err)
		}
		if !h.pveAction(w, httptest.NewRequest(http.MethodPost, "/", nil), &user.User{Sub: "alice"}, p, es, cr, action, data) || w.Code != code || !strings.Contains(w.Body.String(), shown) {
			t.Fatalf("%s: got %d %s, want %d %s", action, w.Code, w.Body.String(), code, shown)
		}
	}
	if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", ExternalID: "9001", Type: cloud.TypeImage,
		Data: map[string]any{"image": map[string]any{"node": "pve2", "name": "captured"}}}); err != nil {
		t.Fatal(err)
	}
	act("REBUILD", map[string]any{"imageId": "9001"}, http.StatusConflict, "Create a new server from the image instead")
	var b serverRebuild
	denyHA.Store(true)
	act("REBUILD", map[string]any{"imageId": "debian"}, http.StatusConflict, "Sys.Audit on /")
	if found, err := h.serverRebuilds.Get(ctx, row.ID, &b); found || err != nil {
		t.Fatalf("denied rebuild left a journal: %t %v", found, err)
	}
	var queued int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM durable_job WHERE kind=$1`, durablejobs.ServerRebuild).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("denied rebuild queued %d jobs: %v", queued, err)
	}
	unchanged, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || unchanged == nil || unchanged.PowerTask != row.PowerTask || writes.Load() != 0 {
		t.Fatalf("denied rebuild changed the server or attempted a provider write: %+v %v, writes %d", unchanged, err, writes.Load())
	}
	denyHA.Store(false)
	act("REBUILD", map[string]any{"imageId": "debian"}, http.StatusOK, "REBUILD")
	if found, err := h.serverRebuilds.Get(ctx, row.ID, &b); !found || err != nil {
		t.Fatalf("missing journal: %v", err)
	}
	if b.State.Step != "clone" || b.State.OldDisk == "" || b.State.Slot == "" || fake.clones != 0 {
		t.Fatalf("rebuild dispatched before acceptance: %+v", b.State)
	}
	for _, action := range []string{"START", "REBUILD", "RESTORE_BACKUP"} {
		act(action, nil, http.StatusConflict, "being rebuilt")
	}
	if err := h.pveDeleteResource(ctx, es, p, row, true); err != errServerRebuilding {
		t.Fatalf("delete was not blocked: %v", err)
	}
	for _, response := range []string{powerGet(t, h, row.ID), powerList(t, h)} {
		if busy, err := h.ServerRebuilding(ctx, "svc", "101"); !busy || err != nil {
			t.Fatalf("an operator could migrate the server: %v", err)
		}
		if !strings.Contains(response, `"status":"REBUILD"`) || strings.Contains(response, b.State.DonorName) {
			t.Fatalf("unexpected response: %s", response)
		}
	}
	// A newer payload is returned without spending an attempt or touching the server.
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET payload=payload || '{"version":1}'::jsonb WHERE id=$1`, b.JobID); err != nil {
		t.Fatal(err)
	}
	r := &ServerJobRunner{Handler: h, Jobs: jobs, Lease: time.Minute}
	if did, err := r.runRebuildOnce(ctx); !did || err != nil {
		t.Fatalf("newer payload: %t %v", did, err)
	}
	j, err := jobs.Get(ctx, b.JobID)
	if err != nil || j == nil || j.LastError != "waiting_for_newer_worker" || j.Attempts != 0 {
		t.Fatalf("newer payload consumed: %+v %v", j, err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET payload=payload-'version',next_at=clock_timestamp() WHERE id=$1`, b.JobID); err != nil {
		t.Fatal(err)
	}
	stale, err := jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.ServerRebuild})
	if err != nil || stale == nil {
		t.Fatalf("stale claim: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, stale.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.runRebuildJob(ctx, stale); !errors.Is(err, durablejobs.ErrLeaseLost) {
		t.Fatalf("expired worker was not fenced: %v", err)
	}
	if fake.clones != 0 {
		t.Fatal("expired worker submitted a clone")
	}
	// The server is removed outside the portal before another replica claims the job.
	fake.mu.Lock()
	delete(fake.vms, 101)
	fake.mu.Unlock()
	r.Handler = serverJobHandler(ctx, t, db, jobs, srv.URL)
	if did, err := r.runRebuildOnce(ctx); !did || err != nil {
		t.Fatalf("resume: %t %v", did, err)
	}
	j, err = jobs.Get(ctx, b.JobID)
	if err != nil || j == nil || j.State != "succeeded" {
		t.Fatalf("not acknowledged: %+v %v", j, err)
	}
	if found, err := h.serverRebuilds.Get(ctx, row.ID, &b); found || err != nil {
		t.Fatalf("journal remained: %t %v", found, err)
	}
	if busy, err := h.ServerRebuilding(ctx, "svc", "101"); busy || err != nil {
		t.Fatalf("still held: %v", err)
	}
	var evs []audit.AuditEvent
	if err := db.C("auditEvent").Find(ctx, pgdoc.M{"projectId": "p1", "action": "CLOUD_RESOURCE_ACTION"}, &evs); err != nil || len(evs) != 1 || evs[0].Outcome != audit.OutcomeFailure || evs[0].ResourceMetadata["verb"] != "REBUILD" {
		t.Fatalf("expected exactly one rebuild failure in audit: %+v %v", evs, err)
	}
	stored, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || stored == nil || stored.Data["server"].(map[string]any)["fault"] == nil || stored.Type != cloud.TypeServer {
		t.Fatalf("missing rebuild failure: %+v %v", stored, err)
	}
	// A denied HA read holds the job without consuming an attempt or reporting a terminal fault.
	fake.mu.Lock()
	fake.vms[101] = &buildFakeVM{name: "web", pool: "pc-p1", status: "running", tags: "proxcloud;pc-c-100", uuid: "11111111-1111-4111-8111-111111111111"}
	fake.mu.Unlock()
	act("REBUILD", map[string]any{"imageId": "debian"}, http.StatusOK, "REBUILD")
	if found, err := h.serverRebuilds.Get(ctx, row.ID, &b); !found || err != nil {
		t.Fatalf("missing second journal: %v", err)
	}
	b.State.Step = "stop"
	if ok, err := h.serverRebuilds.Replace(ctx, row.ID, &b); !ok || err != nil {
		t.Fatalf("persist stop step: %v", err)
	}
	before := writes.Load()
	denyHA.Store(true)
	if did, err := r.runRebuildOnce(ctx); !did || err != nil {
		t.Fatalf("HA check: %t %v", did, err)
	}
	if j, err := jobs.Get(ctx, b.JobID); err != nil || j == nil || j.State != "pending" || j.LastError != "rebuild_ha_stop" || j.Attempts != 0 {
		t.Fatalf("HA hold not reported: %+v %v", j, err)
	}
	if writes.Load() != before {
		t.Fatal("held rebuild attempted a provider write")
	}
	if found, err := h.serverRebuilds.Get(ctx, row.ID, &b); err != nil || !found || b.State.Step != "stop" || b.State.Pending || b.State.Fault != "" {
		t.Fatalf("HA hold changed the rebuild journal: %+v %v", b.State, err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE id=$1`, b.JobID); err != nil {
		t.Fatal(err)
	}
	// Settle a proven swap while full inventory is unavailable. The old row
	// is archived and the new one is counted in the same transaction as audit.
	if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", ExternalID: "local:vm-101-disk-0", Type: cloud.TypeVolume, Data: map[string]any{"volume": map[string]any{"size": 10, "vmid": 101}}}); err != nil {
		t.Fatal(err)
	}
	b.State.Step, b.State.OldRemoved, b.State.NewDisk = "done", true, "local:vm-101-disk-1"
	if ok, err := h.serverRebuilds.Replace(ctx, row.ID, &b); !ok || err != nil {
		t.Fatalf("persist disk proof: %v", err)
	}
	fake.mu.Lock()
	finished = true
	fake.mu.Unlock()
	// The old row is written while the worker settles: it reads the rows again, and does not leave both billed.
	other, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tag, err := other.Exec(ctx, `UPDATE "cloudResource" SET doc=jsonb_set(doc,'{data,volume,name}','"named"') WHERE doc->>'externalId'='local:vm-101-disk-0'`); err != nil || tag.RowsAffected() != 1 {
		_ = other.Rollback(context.Background())
		t.Fatalf("%v %v", tag, err)
	}
	// The goroutine owns the transaction from here. Commit releases it even on error.
	go func() {
		for n := 0; n == 0 && ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
			_ = db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&n)
		}
		_ = other.Commit(ctx)
	}()
	if did, err := r.runRebuildOnce(ctx); !did || err != nil {
		t.Fatalf("finalize: %t %v", did, err)
	}
	if found, err := h.serverRebuilds.Get(ctx, row.ID, &b); !found || err != nil {
		t.Fatalf("the rebuild ended with the old disk's row still there: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp() WHERE id=$1`, b.JobID); err != nil {
		t.Fatal(err)
	}
	if did, err := r.runRebuildOnce(ctx); !did || err != nil {
		t.Fatalf("finalize: %t %v", did, err)
	}
	volumes, err := h.cloud.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume)
	if err != nil || len(volumes) != 1 || volumes[0].ExternalID != b.State.NewDisk || intAny(volumes[0].Data["volume"].(map[string]any)["size"]) != 10 {
		t.Fatalf("quota inventory after swap: %+v %v", volumes, err)
	}
	if err := db.C("auditEvent").Find(ctx, pgdoc.M{"resourceMetadata.jobId": b.JobID}, &evs); err != nil || len(evs) != 1 || evs[0].Outcome != audit.OutcomeSuccess {
		t.Fatalf("swap audit: %+v %v", evs, err)
	}
}

// The wait for a newer worker ends after a day. A rebuild that changed nothing ends then, with its fault; one that has
// begun holds its server until a worker that reads the job takes it.
func TestServerRebuildOfANewerRelease(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	fake := &buildFake{tasks: map[string]int{}, vms: map[int]*buildFakeVM{9000: {name: "debian", template: true, status: "stopped"},
		101: {name: "web", pool: "pc-p1", status: "running", tags: "proxcloud;pc-c-100", uuid: "11111111-1111-4111-8111-111111111111"}}}
	srv := httptest.NewServer(rebuildAdmissionSite(fake))
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	row := powerServerRow(t, ctx, h, "web")
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	r := &ServerJobRunner{Handler: h, Jobs: jobs, Lease: time.Minute}
	run := func(id, sql string) *durablejobs.Job {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET next_at=clock_timestamp(),`+sql+` WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		if did, err := r.runRebuildOnce(ctx); !did || err != nil {
			t.Fatalf("%t %v", did, err)
		}
		j, err := jobs.Get(ctx, id)
		if err != nil || j == nil {
			t.Fatal(err)
		}
		return j
	}
	const newer = `payload=payload || '{"version":1}'::jsonb,created_at=clock_timestamp()-interval '25 hours'`
	queue := func() (b serverRebuild) {
		t.Helper()
		ps, _ := h.pveFor(es)
		vm, err := ps.ResolveVM(ctx, "p1", "101")
		if err != nil || vm == nil {
			t.Fatal(err)
		}
		if err := h.queueServerRebuild(ctx, ps, es, &Project{ID: "p1"}, &user.User{Sub: "alice"}, row, vm, externalservice.PVETemplate{Slug: "debian"}, "pve1", 9000); err != nil {
			t.Fatal(err)
		}
		if found, err := h.serverRebuilds.Get(ctx, row.ID, &b); !found || err != nil {
			t.Fatal(err)
		}
		return b
	}

	b := queue()
	if j := run(b.JobID, newer); j.State != "dead" || j.LastError != durablejobs.PayloadTimeout {
		t.Fatalf("%+v", j)
	}
	if busy, err := h.ServerRebuilding(ctx, "svc", "101"); busy || err != nil {
		t.Fatalf("the untouched server is still held: %v", err)
	}
	stored, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || stored.Data["server"].(map[string]any)["fault"] == nil {
		t.Fatalf("no fault: %+v %v", stored, err)
	}
	var evs []audit.AuditEvent
	if err := db.C("auditEvent").Find(ctx, pgdoc.M{"resourceMetadata.jobId": b.JobID}, &evs); err != nil || len(evs) != 1 || evs[0].Outcome != audit.OutcomeFailure {
		t.Fatalf("%+v %v", evs, err)
	}

	b = queue()
	b.State.Step, b.State.Pending = "detach", true
	if ok, err := h.serverRebuilds.Replace(ctx, row.ID, &b); !ok || err != nil {
		t.Fatal(err)
	}
	if j := run(b.JobID, newer); j.State != "pending" || j.LastError != "rebuild_pending" || j.Attempts != 0 {
		t.Fatalf("%+v", j)
	}
	if busy, err := h.ServerRebuilding(ctx, "svc", "101"); !busy || err != nil {
		t.Fatalf("a server without its disk was let go: %v", err)
	}
	fake.set(func(f *buildFake) { delete(f.vms, 101) })
	h.seeds = NewSeedRepo(db, textcrypt.New("k"))
	if err := db.C("pveSeedOperation").Upsert(ctx, "svc", pgdoc.M{"claim": "dead", "owner": "rebuild:" + b.JobID, "serviceId": "svc"}); err != nil {
		t.Fatal(err)
	}
	if j := run(b.JobID, `payload=payload-'version'`); j.State != "succeeded" {
		t.Fatalf("the worker that reads it did not take it: %+v", j)
	}
	if n, err := db.C("pveSeedOperation").Count(ctx, pgdoc.M{}); n != 0 || err != nil {
		t.Fatalf("the ended rebuild left %d claims on the seed writes, %v", n, err)
	}
}

// Actions on one server wait for each other and for its rebuild; those on another server of the project do not.
func TestRebuildAdmissionIsPerServer(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	h := serverJobHandler(ctx, t, db, jobs, "http://127.0.0.1:1")
	h.sdnLock = lock.New(db)
	_, release, err := h.admitRebuild(ctx, "p1", "svc", "101")
	if err != nil {
		t.Fatal(err)
	}
	try := func(vms ...string) error {
		short, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		_, done, err := h.admitRebuild(short, "p1", "svc", vms...)
		if err == nil {
			done()
		}
		return err
	}
	if err := try("102"); err != nil {
		t.Fatalf("another server: %v", err)
	}
	if try("101") == nil || try("102", "101") == nil {
		t.Fatal("two actions had one server")
	}
	if err := try("102"); err != nil {
		t.Fatalf("a refused volume move kept its other server: %v", err)
	}
	// An attach names the server by any spelling of its number, and still waits for what runs on it, such as a snapshot.
	volume := &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeVolume, Data: map[string]any{"volume": map[string]any{"vmid": 102}}}
	if vms := h.rebuildVMs(ctx, volume, "0101"); try(vms...) == nil {
		t.Fatalf("an attach to %v had the server too", vms)
	}
	release()
	if err := try("102", "101", "101"); err != nil {
		t.Fatal(err)
	}
}

// seedSite is a Proxmox whose server 101 has its seed on a CD.
type seedSite struct {
	mu      sync.Mutex
	cfg     pve.VMConfig
	isos    []pve.StorageContent
	uploads int
	lose    string // the answer to this write is lost once: "upload" or "attach"
	cut     context.CancelFunc
}

func (f *seedSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	lost := func(what string) {
		if f.lose == what {
			f.lose = ""
			f.cut()
			panic(http.ErrAbortHandler)
		}
	}
	switch p := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
	case p == "/cluster/resources":
		say([]map[string]any{{"vmid": 101, "type": "qemu", "pool": "pc-p1", "node": "pve1", "name": "web"}})
	case p == "/nodes/pve1/qemu/101/status/current":
		say(map[string]any{"status": "stopped", "name": "web"})
	case p == "/nodes/pve1/dns":
		say(map[string]any{"dns1": "192.0.2.53"})
	case p == "/nodes/pve1/qemu/101/config" && r.Method == http.MethodGet:
		say(f.cfg)
	case p == "/nodes/pve1/qemu/101/config":
		_ = r.ParseForm()
		for k := range r.PostForm {
			f.cfg[k] = r.PostForm.Get(k)
		}
		if r.PostForm.Has("ide2") && f.cfg.Str("boot") == "order=scsi0" {
			f.cfg["boot"] = "order=scsi0;ide2"
		}
		lost("attach")
		say("UPID:pve1:0:0:0:qmconfig:101:t:")
	case p == "/cluster/status":
		say([]map[string]any{{"type": "node", "name": "pve1", "local": 1, "online": 1, "ip": "192.0.2.10"}})
	case p == "/nodes/pve1/certificates/info":
		say([]map[string]string{{"filename": "pve-root-ca.pem", "fingerprint": strings.Repeat("a", 64)}})
	case p == "/nodes":
		say([]pve.Node{{Node: "pve1", Status: "online"}})
	case p == "/storage/iso":
		say(map[string]any{"type": "dir", "path": "/test"})
	case p == "/storage":
		say([]map[string]any{{"storage": "iso", "type": "dir", "content": "iso"}})
	case p == "/access/permissions":
		say(map[string]any{})
	case p == "/nodes/pve1/storage/iso/upload":
		file, part, err := r.FormFile("filename")
		if err != nil {
			panic(err)
		}
		file.Close()
		f.uploads++
		f.isos = append(f.isos, pve.StorageContent{VolID: "iso:iso/" + part.Filename, Size: part.Size, Content: "iso", CTime: 1000})
		lost("upload")
		say("UPID:pve1:0:0:0:imgcopy::t:")
	case p == "/nodes/pve1/storage/iso/content":
		say(f.isos)
	case strings.HasPrefix(p, "/nodes/pve1/tasks/"):
		say(map[string]any{"status": "stopped", "exitstatus": "OK"})
	default:
		say([]any{})
	}
}

// The new disk boots with a new instance-id and the old one, put back, with the one it had: another one runs the
// tenant's user-data on it again. A run that died in between does not stop the next one, nor any other seed's writer.
func TestRebuildSeedGenerations(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 5})
	const uuid = "11111111-1111-4111-8111-111111111111"
	es := &externalservice.ExternalService{ID: "svc", Config: pgdoc.M{"metadata": map[string]any{"isoStorage": "iso"}}}
	var newSite func(t *testing.T, mode string) (*Handler, *pve.Service, *seedSite, *serverRebuild)
	setup := func(t *testing.T, mode string) (*Handler, *pve.Service, *seedSite, *serverRebuild) {
		t.Helper()
		for _, table := range []string{"pveServerSeed", "pveSeedArtifact", "pveSeedOperation"} {
			if err := db.C(table).Ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Pool.Exec(ctx, `DELETE FROM "`+table+`"`); err != nil {
				t.Fatal(err)
			}
		}
		return newSite(t, mode)
	}
	newSite = func(t *testing.T, mode string) (*Handler, *pve.Service, *seedSite, *serverRebuild) {
		t.Helper()
		site := &seedSite{cfg: pve.VMConfig{"smbios1": "uuid=" + uuid, "digest": "d", "net0": "virtio=BC:24:11:00:00:01,bridge=v1", "ipconfig0": "ip=10.0.0.5/24,gw=10.0.0.1"}}
		srv := httptest.NewServer(site)
		t.Cleanup(srv.Close)
		ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
		if err != nil {
			t.Fatal(err)
		}
		h := &Handler{seeds: NewSeedRepo(db, textcrypt.New("k"))}
		b := &serverRebuild{JobID: "job-1", ProjectID: "p1", ExternalID: "101", SeedInstance: "iid-new", State: pve.RebuildState{UUID: uuid}}
		if mode != "" {
			seed := &ServerSeed{ServiceID: "svc", ProjectID: "p1", ServerID: "101", Node: "pve1", Mode: mode, InstanceID: "iid-old", Hostname: "web", UserData: "#cloud-config"}
			if err := h.pveWriteSeed(ctx, ps, es, seed, "https://portal.example.com"); err != nil {
				t.Fatal(err)
			}
			b.OldSeedInstance, b.OldSeedVolume = seed.InstanceID, seed.ISO
		}
		return h, ps, site, b
	}
	// deadClaim is what a process leaves that is killed right after it took the provider's seed writes.
	deadClaim := func(t *testing.T, owner string) {
		t.Helper()
		if err := db.C("pveSeedOperation").Upsert(ctx, "svc", pgdoc.M{"claim": "dead", "owner": owner, "serviceId": "svc"}); err != nil {
			t.Fatal(err)
		}
	}
	generation := func(t *testing.T, h *Handler, site *seedSite, want string) {
		t.Helper()
		seed, err := h.seeds.ForServer(ctx, "svc", "p1", "101")
		if err != nil || seed == nil || seed.InstanceID != want || seed.UserData != "#cloud-config" {
			t.Fatalf("seed %+v, %v; want %s", seed, err, want)
		}
		if seed.Mode == seedModeURL {
			return
		}
		cds, err := h.seeds.artifacts.ForSeed(ctx, "svc", seed.ID)
		if err != nil {
			t.Fatal(err)
		}
		site.mu.Lock()
		defer site.mu.Unlock()
		for _, cd := range cds {
			for v := range maps.Values(site.cfg) {
				if s, _ := v.(string); strings.HasPrefix(s, cd.Volume+",") {
					if cd.InstanceID != want || seed.ISO != cd.Volume || cd.MutationPending {
						t.Fatalf("CD %+v, seed %+v; want %s", cd, seed, want)
					}
					return
				}
			}
		}
		t.Fatalf("no CD in %v", site.cfg)
	}

	for _, mode := range []string{seedModeURL, seedModeISO} {
		t.Run(mode, func(t *testing.T) {
			h, ps, site, b := setup(t, mode)
			for _, restore := range []bool{false, false, true, true} { // each twice: a run repeats what it could not record
				if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, restore); err != nil {
					t.Fatal(err)
				}
				generation(t, h, site, map[bool]string{false: "iid-new", true: "iid-old"}[restore])
			}
			if want := map[string]int{seedModeURL: 0, seedModeISO: 3}[mode]; site.uploads != want {
				t.Fatalf("%d uploads, want %d", site.uploads, want)
			}
		})
	}
	t.Run("an unrecognized CD does not prove the original seed", func(t *testing.T) {
		h, ps, site, b := setup(t, seedModeISO)
		if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, false); err != nil {
			t.Fatal(err)
		}
		site.mu.Lock()
		site.cfg["ide2"] = "iso:iso/other.iso,media=cdrom"
		site.mu.Unlock()
		if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, true); !errors.Is(err, pve.ErrRebuildUnsettled) {
			t.Fatalf("restore should wait for seed proof, got %v", err)
		}
		seed, err := h.seeds.ForServer(ctx, es.ID, b.ProjectID, b.ExternalID)
		if err != nil || seed == nil || seed.InstanceID != b.SeedInstance || site.uploads != 2 {
			t.Fatal("restore changed the seed without proving the current attachment")
		}
	})
	t.Run("legacy CD uses the recorded original volume", func(t *testing.T) {
		h, ps, site, b := setup(t, seedModeISO)
		if _, err := db.Pool.Exec(ctx, `DELETE FROM "pveSeedArtifact"`); err != nil {
			t.Fatal(err)
		}
		if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, true); err != nil || site.uploads != 1 {
			t.Fatalf("restore did not recognize the original volume: %v", err)
		}
	})
	t.Run("another process died in its seed write", func(t *testing.T) {
		for _, mode := range []string{"", seedModeURL} {
			h, ps, _, b := setup(t, mode)
			deadClaim(t, "")
			if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, false); err != nil {
				t.Fatalf("mode %q waits for a claim it does not need: %v", mode, err)
			}
		}
		h, ps, site, b := setup(t, seedModeISO)
		deadClaim(t, "rebuild:another")
		if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, false); !errors.Is(err, pve.ErrRebuildSeedFailed) {
			t.Fatalf("got %v, want the rebuild to go back", err)
		}
		if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, true); err != nil {
			t.Fatal(err)
		}
		generation(t, h, site, "iid-old")
	})
	t.Run("this rebuild's run died with the claim", func(t *testing.T) {
		h, ps, site, b := setup(t, seedModeISO)
		deadClaim(t, "rebuild:job-1")
		if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, false); err != nil {
			t.Fatal(err)
		}
		generation(t, h, site, "iid-new")
		if n, err := db.C("pveSeedOperation").Count(ctx, pgdoc.M{}); n != 0 || err != nil {
			t.Fatalf("%d claims left, %v", n, err)
		}
	})
	t.Run("this rebuild's run died after its seed write, with the claim", func(t *testing.T) {
		h, ps, site, b := setup(t, seedModeISO)
		for _, restore := range []bool{false, true} {
			if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, restore); err != nil {
				t.Fatal(err)
			}
			deadClaim(t, "rebuild:job-1")
			if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, restore); err != nil {
				t.Fatal(err)
			}
			generation(t, h, site, map[bool]string{false: "iid-new", true: "iid-old"}[restore])
			if err := h.seeds.artifacts.Locked(ctx, "svc", func(context.Context) error { return nil }); err != nil {
				t.Fatalf("the provider's next seed write: %v", err)
			}
		}
	})
	t.Run("the write of an earlier VM of the number has no known end", func(t *testing.T) {
		setup(t, "")
		left := pgdoc.M{"_id": "left", "serviceId": "svc", "serverId": "101", "projectId": "p2", "vmUuid": "99999999-9999-4999-8999-999999999999", "mutationPending": true, "state": "prepared"}
		if err := db.C("pveSeedArtifact").Upsert(ctx, "left", left); err != nil {
			t.Fatal(err)
		}
		h, ps, site, b := newSite(t, seedModeISO) // the create of this server
		for _, restore := range []bool{false, true} {
			if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, restore); err != nil {
				t.Fatal(err)
			}
			generation(t, h, site, map[bool]string{false: "iid-new", true: "iid-old"}[restore])
		}
		if _, err := db.C("pveSeedArtifact").SetByID(ctx, "left", nil, []string{"vmUuid"}); err != nil {
			t.Fatal(err)
		}
		if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, false); !errors.Is(err, pve.ErrRebuildSeedFailed) {
			t.Fatalf("an entry that names no VM holds them all, got %v", err)
		}
	})
	for _, lose := range []string{"upload", "attach"} {
		t.Run("the answer to the "+lose+" is lost", func(t *testing.T) {
			h, ps, site, b := setup(t, seedModeISO)
			cut, cancel := context.WithCancel(ctx)
			site.mu.Lock()
			site.lose, site.cut = lose, cancel
			const disk = "local:vm-101-disk-2"
			site.cfg["scsi0"], site.cfg["boot"], site.cfg["tags"] = disk+",size=8G", "order=scsi0", "proxcloud;img-new"
			site.mu.Unlock()
			if err := h.reseedRebuild(cut, ps, es, b, "pve1", 101, false); err == nil || cut.Err() == nil {
				t.Fatal("expected a lost reply")
			}
			if open, err := db.C("pveSeedArtifact").Count(ctx, pgdoc.M{"mutationPending": true, "vmUuid": uuid}); open != 1 || err != nil {
				t.Fatalf("the journal does not name the VM of the open write: %d, %v", open, err)
			}
			deadClaim(t, "rebuild:job-1")
			if lose == "attach" {
				// Resume through the worker's boot guard, not just the seed callback.
				b.State = pve.RebuildState{UUID: uuid, VMID: 101, Node: "pve1", Slot: "scsi0", NewDisk: disk, Step: "seed", Pending: true,
					MoveDisks: map[string]string{"unused0": "local:vm-101-disk-0"}}
				req := pve.RebuildReq{ProjectID: "p1", ServerID: "101", ImageSlug: "new", Reseed: func(ctx context.Context, node string, id int, restore bool) error {
					return h.reseedRebuild(ctx, ps, es, b, node, id, restore)
				}}
				ready := errors.New("ready to start")
				err := ps.ResumeRebuild(ctx, req, &b.State, func(context.Context) error {
					if b.State.Step == "start" && b.State.Pending {
						return ready
					}
					return nil
				})
				if !errors.Is(err, ready) || site.cfg.Str("boot") != "order=scsi0;ide2" || site.uploads != 2 {
					t.Fatalf("step %s, boot %s, uploads %d: %v", b.State.Step, site.cfg.Str("boot"), site.uploads, err)
				}
				generation(t, h, site, "iid-new")
				if err := h.seeds.artifacts.Locked(ctx, "svc", func(context.Context) error { return nil }); err != nil {
					t.Fatalf("next seed writer blocked: %v", err)
				}
				return
			}
			err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, false)
			// Nobody can say whether that upload still runs: the rebuild goes back to the CD that never left.
			if !errors.Is(err, pve.ErrRebuildSeedFailed) {
				t.Fatal(err)
			}
			if err := h.reseedRebuild(ctx, ps, es, b, "pve1", 101, true); err != nil {
				t.Fatal(err)
			}
			generation(t, h, site, "iid-old")
			if site.uploads != 2 {
				t.Fatalf("%d uploads", site.uploads)
			}
		})
	}
}
