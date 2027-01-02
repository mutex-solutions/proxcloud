//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Disconnect before the handler's deferred response recorder gets to run.
type imageResponse struct {
	*httptest.ResponseRecorder
	onAccepted func()
}

func (w imageResponse) WriteHeader(status int) {
	if status == http.StatusAccepted {
		w.onAccepted()
	}
	w.ResponseRecorder.WriteHeader(status)
}

func TestImageCreateJobFailsWithoutClone(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}}, "quota": pgdoc.M{"diskGb": 10}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, why := range []string{"forbidden", "locked", "removed"} {
		t.Run(why, func(t *testing.T) {
			fake := &buildFake{vms: map[int]*buildFakeVM{101: {name: "web", pool: "pc-p1", status: "running", uuid: "source"}}}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api2/json/nodes/pve1/qemu/101/status/current":
					_, _ = w.Write([]byte(`{"data":{"status":"running","maxdisk":10737418240}}`))
				case "/api2/json/nodes/pve1/qemu/101/clone":
					if why == "locked" {
						http.Error(w, `{"errors":{"lock":"VM is locked (backup)","config":"private-value"}}`, 500)
					} else {
						http.Error(w, `{"errors":{"config":"private-value"}}`, 403)
					}
				default:
					fake.ServeHTTP(w, r)
				}
			}))
			defer srv.Close()
			h := serverJobHandler(ctx, t, db, jobs, srv.URL)
			proj, err := h.svc.GetProjectByID(ctx, "p1")
			if err != nil {
				t.Fatal(err)
			}
			es, err := h.esSvc.Get(ctx, "svc")
			if err != nil {
				t.Fatal(err)
			}
			st, err := pve.PlanImage(&pve.ClusterResource{VMID: 101, Node: "pve1", MaxDisk: 10 << 30}, pve.VMConfig{"smbios1": "uuid=source"}, "golden")
			if err != nil {
				t.Fatal(err)
			}
			if why == "removed" {
				st.VMID, st.UUID, st.Step = 500, "clone", "template"
			}
			row, err := h.queueImage(ctx, &user.User{Sub: "alice"}, proj, es, st)
			if err != nil {
				t.Fatal(err)
			}
			jobID := row.Data["jobId"].(string)
			runner := &ServerJobRunner{Handler: h, Jobs: jobs, Lease: time.Minute}
			var log strings.Builder
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(prev)
			if did, err := runner.RunImageOnce(ctx); !did || err != nil {
				t.Fatalf("worker: %t %v", did, err)
			}
			if why == "locked" {
				if hold, err := h.pveReserved(ctx, "p1", "svc"); err != nil || hold.DiskGb != 10 {
					t.Fatalf("backup lock lost reservation: %+v %v", hold, err)
				}
				for _, field := range []string{"job=" + jobID, "project=p1", "source=101", "vmid=500", "step=clone", "locked"} {
					if !strings.Contains(log.String(), field) {
						t.Fatalf("missing log field %s", field)
					}
				}
				if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET created_at=clock_timestamp()-interval '2 hours', next_at=clock_timestamp() WHERE id=$1`, jobID); err != nil {
					t.Fatal(err)
				}
				if did, err := runner.RunImageOnce(ctx); !did || err != nil {
					t.Fatalf("retry: %t %v", did, err)
				}
			}
			if strings.Contains(log.String(), "private-value") {
				t.Fatal("logged provider config")
			}
			failed, err := h.cloud.FindByID(ctx, row.ID)
			if err != nil || failed == nil || failed.Data["image"].(map[string]any)["status"] != "error" || pendingServerErr(failed, true) != nil {
				t.Fatalf("expected a deletable failed image: %+v %v", failed, err)
			}
			if hold, err := h.pveReserved(ctx, "p1", "svc"); err != nil || hold.DiskGb != 0 {
				t.Fatalf("quota hold: %+v %v", hold, err)
			}
			if events := createEvents(ctx, t, db, row.ExternalID, 1); len(events) != 1 || !strings.HasPrefix(events[0], audit.OutcomeFailure+" ") {
				t.Fatalf("outcome: %v", events)
			}
		})
	}
}

// Copies of servers that take long hold only the image workers: the create of another project's server is claimed beside them.
func TestImageCopiesDoNotHoldUpServerCreates(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}}}, nil); err != nil {
		t.Fatal(err)
	}
	const images = 10
	fake := &buildFake{vms: map[int]*buildFakeVM{}}
	for i := range images {
		fake.vms[101+i] = &buildFakeVM{name: "web", pool: "pc-p1", status: "running", uuid: "source"}
	}
	copying := make(chan struct{}, images)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/status/current"):
			_, _ = w.Write([]byte(`{"data":{"status":"running","maxdisk":10737418240}}`))
		case strings.HasSuffix(r.URL.Path, "/clone"):
			copying <- struct{}{}
			<-ctx.Done()
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	proj, err := h.svc.GetProjectByID(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	for i := range images {
		st, err := pve.PlanImage(&pve.ClusterResource{VMID: 101 + i, Node: "pve1", MaxDisk: 10 << 30}, pve.VMConfig{"smbios1": "uuid=source"}, "golden")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.queueImage(ctx, &user.User{Sub: "alice"}, proj, es, st); err != nil {
			t.Fatal(err)
		}
	}
	payload, _ := json.Marshal(serverJobPayload{BuildID: "ended"}) // its record is gone: whoever claims it completes it
	id, err := jobs.Enqueue(ctx, durablejobs.ServerCreate, "other", payload, 1)
	if err != nil {
		t.Fatal(err)
	}
	runner := &ServerJobRunner{Handler: h, Jobs: jobs, Workers: 8, Poll: 20 * time.Millisecond, Lease: time.Minute, Log: slog.Default()}
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(ctx) }()
	defer func() { stop(); <-done }()
	select {
	case <-copying:
	case <-time.After(20 * time.Second):
		t.Fatal("no image worker took a job")
	}
	state := ""
	for end := time.Now().Add(10 * time.Second); state != "succeeded"; time.Sleep(20 * time.Millisecond) {
		if err := db.Pool.QueryRow(ctx, `SELECT state FROM durable_job WHERE id=$1`, id).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if time.Now().After(end) {
			t.Fatalf("the server create behind %d image copies is still %s", images, state)
		}
	}
}

func TestImageCreateJobResumes(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}}, "quota": pgdoc.M{"diskGb": 10}}, nil); err != nil {
		t.Fatal(err)
	}
	first, stop := context.WithCancel(ctx)
	defer stop()
	fake := &buildFake{vms: map[int]*buildFakeVM{
		101: {name: "web", pool: "pc-p1", status: "running", uuid: "source-uuid", tags: "proxcloud;pc-c-1"},
	}, tasks: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/api2/json/nodes/pve1/qemu/"
		say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		switch r.Method + " " + r.URL.Path {
		case "GET " + base + "101/status/current":
			say(map[string]any{"name": "web", "status": "running", "maxdisk": 10 << 30})
		case "POST " + base + "101/clone":
			fake.set(func(f *buildFake) {
				f.clones++
				f.vms[500] = &buildFakeVM{name: r.FormValue("name"), pool: r.FormValue("pool"), uuid: "image-uuid", status: "stopped"}
				say(f.task("qmclone", 101, false))
			})
		case "GET " + base + "500/config":
			fake.set(func(f *buildFake) {
				vm := f.vms[500]
				say(map[string]any{"name": vm.name, "smbios1": "uuid=" + vm.uuid, "scsi0": "local:vm-500-disk-0,size=10G", "ide2": "local:cloudinit,media=cdrom", "template": vm.templateFlag()})
			})
		case "POST " + base + "500/template":
			fake.set(func(f *buildFake) {
				f.vms[500].template = true
				stop() // conversion happened, but the worker never saved its receipt
				say(f.task("qmtemplate", 500, false))
			})
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	powerReadHandler(t, ctx, db, h)
	h.SetIdempotency(db.C("cloudIdempotency"), "test")
	powerServerRow(t, ctx, h, "web")
	router := chi.NewRouter()
	router.Post("/project/{id}/cloud", h.cloudCreate)
	post := func(key string, code int) cloud.CloudResource {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/project/p1/cloud", strings.NewReader(`{"type":"IMAGE","data":{"name":"golden","serverId":"101"}}`))
		r.Header.Set(IdempotencyKeyHeader, key)
		caller := &httpx.RequestContext{Sub: "alice"}
		request, disconnect := context.WithCancel(httpx.WithRC(r.Context(), caller))
		defer disconnect()
		var receipt createLookup
		w := imageResponse{httptest.NewRecorder(), func() {
			disconnect()
			var err error
			receipt, err = lookupCreate(ctx, "p1", idempotencyID("p1", caller, key), time.Now(), h.idempotency.Get, h.cloud.FindByID)
			if err != nil || receipt.State != idempotencyStateDone || receipt.Type != cloud.TypeImage {
				t.Fatalf("receipt before response: %+v %v", receipt, err)
			}
		}}
		router.ServeHTTP(w, r.WithContext(request))
		var answer httpx.Response[cloud.CloudResource]
		if w.Code != code || strings.Contains(w.Body.String(), "UPID:") {
			t.Fatalf("POST: %d %s", w.Code, w.Body.String())
		}
		if code != http.StatusAccepted {
			return cloud.CloudResource{}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer.Data == nil || answer.Data.ID != receipt.ResourceID {
			t.Fatal(w.Body.String())
		}
		return *answer.Data
	}
	pending := post("image-key", http.StatusAccepted)
	if !pending.PendingCreate() || pending.Data["image"].(map[string]any)["status"] != "pending" || post("image-key", http.StatusAccepted).ID != pending.ID {
		t.Fatalf("wrong receipt: %+v", pending)
	}
	if clones, _ := fake.counts(); clones != 0 {
		t.Fatal("request cloned the server")
	}
	if hold, err := h.pveReserved(ctx, "p1", "svc"); err != nil || hold.DiskGb != 10 {
		t.Fatalf("quota hold: %+v %v", hold, err)
	}
	post("over-quota", http.StatusConflict)
	if keep, _ := new(pve.ImageSyncProvider).KeepUnread(&pending); !keep {
		t.Fatal("sync would retire the pending row")
	}
	meter := billingresource.NewImageProvider()
	if charges, err := meter.GetBillingInformation(ctx, billingapi.BillingContext{}, &pending); err != nil || len(charges) != 0 {
		t.Fatal("charged pending image")
	}
	runner := &ServerJobRunner{Handler: h, Jobs: jobs, Lease: time.Minute}
	if did, _ := runner.RunImageOnce(first); !did || first.Err() == nil {
		t.Fatal("first worker did not reach conversion")
	}
	if inserted, err := h.cloud.InsertIfAbsent(ctx, &cloud.CloudResource{Type: cloud.TypeImage, ProjectID: "p1", ServiceID: "svc", ExternalID: "500",
		Data: map[string]any{"pveUUID": "image-uuid"}}); err != nil || inserted {
		t.Fatalf("sampler published a second image row: %v, %v", inserted, err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE durable_job SET attempts=max_attempts, lease_until=clock_timestamp() WHERE kind=$1`, durablejobs.ImageCreate); err != nil {
		t.Fatal(err)
	}
	next := &ServerJobRunner{Handler: serverJobHandler(ctx, t, db, jobs, srv.URL), Jobs: jobs, Lease: time.Minute}
	if did, err := next.RunImageOnce(ctx); did || err != nil {
		t.Fatalf("expected expired last attempt: %t %v", did, err)
	}
	if did, err := next.CleanupDead(ctx); !did || err != nil {
		t.Fatalf("recover expired lease: %t %v", did, err)
	}
	if did, err := next.RunImageOnce(ctx); !did || err != nil {
		t.Fatalf("replacement worker: %t %v", did, err)
	}
	active := post("image-key", http.StatusAccepted)
	if active.ID != pending.ID || active.ExternalID != "500" || active.CreatedAt == nil || active.Data["image"].(map[string]any)["status"] != "active" {
		t.Fatalf("wrong published row: %+v", active)
	}
	if active.Info == nil || active.Info.CreatedAt == nil || !active.Info.CreatedAt.Equal(*active.CreatedAt) {
		t.Errorf("image still shows the request time: %+v, want %v", active.Info, active.CreatedAt)
	}
	if rows, err := h.cloud.FindByProjectAndType(ctx, "p1", cloud.TypeImage); err != nil || len(rows) != 1 {
		t.Fatalf("images: %v %v", rows, err)
	}
	if clones, deletes := fake.counts(); clones != 1 || deletes != 0 {
		t.Fatalf("clones %d, deletes %d", clones, deletes)
	}
	if usage, err := h.pveQuotaUsage(ctx, "p1", "svc"); err != nil || usage.DiskGb != 10 {
		t.Fatalf("disk quota: %+v %v", usage, err)
	}
	if charges, err := meter.GetBillingInformation(ctx, billingapi.BillingContext{}, &active); err != nil || len(charges) != 1 || charges[0].ResourceID != pending.ID {
		t.Fatalf("charges: %+v %v", charges, err)
	}
	if events := createEvents(ctx, t, db, "500", 1); len(events) != 1 || events[0] != audit.OutcomeSuccess+" " {
		t.Fatalf("outcome: %v", events)
	}
	if job, err := jobs.Get(ctx, pending.Data["jobId"].(string)); err != nil || job.State != "succeeded" {
		t.Fatalf("job: %+v %v", job, err)
	}
}

// A node goes down while it copies a server for an image, or an image for a rebuild. The token does not see the unfinished
// VM, so its number stays on record after the job and holds the project's security groups until the operator removed it.
func TestACutOffCloneStaysOnRecordUntilItIsGone(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 5})
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []any{pgdoc.M{"serviceId": "svc"}}, "quota": pgdoc.M{"diskGb": 10}}, nil); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	gone, groupGone := false, false // root removed the VM; the group was deleted
	fake := &buildFake{vms: map[int]*buildFakeVM{101: {name: "web", pool: "pc-p1", status: "running", uuid: "source"}}, tasks: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		say := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
		mu.Lock()
		defer mu.Unlock()
		p := strings.TrimPrefix(r.URL.Path, "/api2/json")
		switch {
		case p == "/nodes/pve1/qemu/101/status/current":
			say(map[string]any{"status": "running", "maxdisk": 10 << 30})
		case p == "/nodes/pve1/qemu/101/clone":
			fake.set(func(f *buildFake) {
				up := f.task("qmclone", 101, false)
				f.exits = map[string]string{up: "unexpected status"}
				say(up)
			})
		case p == "/cluster/nextid" && r.FormValue("vmid") == "500" && !gone && fake.n > 0:
			http.Error(w, `{"errors":{"vmid":"guest ID 500 is already in use"}}`, http.StatusBadRequest)
		case strings.HasPrefix(p, "/nodes/pve1/qemu/500"):
			http.Error(w, `{"message":"Permission check failed (/vms/500, VM.Audit)"}`, http.StatusForbidden)
		case p == "/nodes/pve1/tasks", p == "/nodes/pve1/qemu/101/firewall/rules", p == "/cluster/firewall/ipset":
			say([]any{})
		case p == "/cluster/firewall/groups":
			if groupGone {
				say([]any{})
				return
			}
			say([]any{map[string]any{"group": "gwebwebw", "comment": "st:p1:web"}})
		case p == "/cluster/firewall/groups/gwebwebw":
			groupGone = groupGone || r.Method == http.MethodDelete
			say([]any{})
		default:
			fake.ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	ps, _ := h.pveFor(nil)
	ps.CutClones = h.CutClones("svc")
	proj, err := h.svc.GetProjectByID(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	st, err := pve.PlanImage(&pve.ClusterResource{VMID: 101, Node: "pve1", MaxDisk: 10 << 30}, pve.VMConfig{"smbios1": "uuid=source"}, "golden")
	if err != nil {
		t.Fatal(err)
	}
	row, err := h.queueImage(ctx, &user.User{Sub: "alice"}, proj, es, st)
	if err != nil {
		t.Fatal(err)
	}
	refused := func(want string) {
		t.Helper()
		var conflict *pve.ConflictError
		if err := ps.DeleteSecurityGroup(ctx, "p1", "gwebwebw"); !errors.As(err, &conflict) || !strings.Contains(conflict.Msg, want) || groupGone {
			t.Fatalf("delete of the group: %v, gone %v; want %q", err, groupGone, want)
		}
	}
	runner := &ServerJobRunner{Handler: h, Jobs: jobs, Lease: time.Minute}
	if did, err := runner.RunImageOnce(ctx); !did || err != nil {
		t.Fatalf("worker: %t %v", did, err)
	}
	failed, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || failed == nil || failed.Data["image"].(map[string]any)["status"] != "error" {
		t.Fatalf("the image did not end: %+v %v", failed, err)
	}
	if n, err := h.imageBuilds.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("%d journals left, %v", n, err)
	}
	refused("unfinished VM 500")

	// The journal of a job that did not run since the crash holds too.
	if _, err := h.cutClones.DeleteMany(ctx, pgdoc.M{}); err != nil {
		t.Fatal(err)
	}
	st.VMID, st.Step = 500, "clone"
	b := imageBuild{ID: "build", ProjectID: "p1", ServiceID: "svc", State: st}
	if _, err := h.imageBuilds.InsertOne(ctx, b); err != nil {
		t.Fatal(err)
	}
	refused("is being copied")
	if _, err := h.imageBuilds.DeleteByID(ctx, "build"); err != nil {
		t.Fatal(err)
	}

	// A rebuild: pending, then ended.
	rb := serverRebuild{ID: "web-row", ServiceID: "svc", ProjectID: "p1", ExternalID: "101", TemplateNode: "pve1", State: pve.RebuildState{DonorID: 500, DonorName: "donor"}}
	if _, err := h.serverRebuilds.InsertOne(ctx, rb); err != nil {
		t.Fatal(err)
	}
	refused("is being copied")
	rb.State.CutOff = true
	if err := db.WithTx(ctx, func(tc context.Context) error { return h.endRebuild(tc, &rb, proj, nil) }); err != nil {
		t.Fatal(err)
	}
	refused("unfinished VM 500")
	if text, err := ps.UnfinishedClones(ctx); err != nil || !strings.Contains(text, "VM 500 (donor) on node pve1") {
		t.Fatalf("the operator reads %q, %v", text, err)
	}

	mu.Lock()
	gone = true
	mu.Unlock()
	if err := ps.DeleteSecurityGroup(ctx, "p1", "gwebwebw"); err != nil || !groupGone {
		t.Fatalf("after the operator removed the VM: %v, group gone %v", err, groupGone)
	}
	if n, err := h.cutClones.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("%d records left, %v", n, err)
	}
}
