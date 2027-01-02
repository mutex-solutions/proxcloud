//go:build integration

package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// A server with a GPU is published by its first run, with the uuid of its VM, and gives its reservation back.
func TestServerCreateGPUJob(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 9})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: 5 * time.Second, Log: slog.Default()}
	row, reservation := queueGPUJob(ctx, t, h, "g")
	if _, err := runner.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil || got.PendingCreate() || got.Data["pveUUID"] == nil {
		t.Fatalf("row %+v, error %v: want a finished server with a uuid", got, err)
	}
	if n, err := db.C("pveQuotaReservation").Count(ctx, pgdoc.M{"_id": reservation}); n != 0 || err != nil {
		t.Errorf("%d reservations left, error %v", n, err)
	}
}

// queueGPUJob queues a create with one card.
func queueGPUJob(ctx context.Context, t *testing.T, h *Handler, name string) (*cloud.CloudResource, string) {
	t.Helper()
	return queueServerJob(ctx, t, h, "p1", name, func(p *pveServerPlan) {
		p.Req.Spec.GPUModel, p.Req.Spec.GPUCount, p.Req.GPUMappingIDs = "nvidia-p40", 1, []string{"gpu-85"}
		if ok, err := h.pveReservations.col.SetByID(ctx, p.ReservationID, pgdoc.M{"gpuModel": "nvidia-p40", "gpuCount": 1, "gpuMappings": []string{"gpu-85"}, "node": "pve1"}, nil); !ok || err != nil {
			t.Fatal(ok, err)
		}
	})
}

// A GPU create that fails gives its cards and its GPU quota back at once when no VM can have them, and otherwise once the VM is
// proven gone, also when the project is gone by then.
func TestFailedGPUCreateReleasesItsCards(t *testing.T) {
	ctx := context.Background()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 99})
	fake := &buildFake{vms: map[int]*buildFakeVM{9000: {name: "debian", status: "stopped", template: true}}, tasks: map[string]int{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	runner := &ServerJobRunner{Jobs: jobs, Handler: h, Workers: 1, Poll: 50 * time.Millisecond, Lease: 5 * time.Second, Log: slog.Default()}
	es := &externalservice.ExternalService{ID: "svc"}
	cards := func() int {
		t.Helper()
		held, err := h.GPUHolds(ctx, es)
		if err != nil {
			t.Fatal(err)
		}
		return len(held)
	}
	// fail runs a create that fails with code.
	fail := func(t *testing.T, name, code string) string {
		t.Helper()
		row, reservation := queueGPUJob(ctx, t, h, name)
		if _, err := runner.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		got, err := h.cloud.FindByID(ctx, row.ID)
		if err != nil || got == nil || got.Data["createFailure"] != code {
			t.Fatalf("row %+v, error %v: want %s", got, err, code)
		}
		return reservation
	}
	noConfig := func(r *http.Request) bool {
		return r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/config")
	}

	t.Run("the clone failed", func(t *testing.T) {
		fake.set(func(f *buildFake) { f.lose = func(int) string { return "clone failed: no space left on device" } })
		defer fake.set(func(f *buildFake) { f.lose = nil })
		fail(t, "full", "build_failed")
		if n := cards(); n != 0 {
			t.Fatalf("%d holds left", n)
		}
	})
	t.Run("the VM was undone", func(t *testing.T) {
		fake.set(func(f *buildFake) { f.gate = noConfig })
		defer fake.set(func(f *buildFake) { f.gate = nil })
		fail(t, "undone", "build_failed")
		if vms := fake.pool("pc-p1"); len(vms) != 0 {
			t.Fatalf("VMs left: %v", vms)
		}
		if n := cards(); n != 0 {
			t.Fatalf("%d holds left", n)
		}
	})
	t.Run("the image is gone", func(t *testing.T) {
		fake.set(func(f *buildFake) { f.vms[9000].template = false })
		defer fake.set(func(f *buildFake) { f.vms[9000].template = true })
		fail(t, "no-image", "image_gone")
		if n := cards(); n != 0 {
			t.Fatalf("%d holds left", n)
		}
	})

	// left is a create whose VM could not be destroyed, as if it had run long ago.
	left := func(t *testing.T, name string) int {
		t.Helper()
		fake.set(func(f *buildFake) {
			f.gate = func(r *http.Request) bool { return noConfig(r) && r.Method != http.MethodDelete }
		})
		defer fake.set(func(f *buildFake) { f.gate = nil })
		id := fail(t, name, "build_failed")
		var hold PVEReservation
		if found, err := h.pveReservations.col.Get(ctx, id, &hold); !found || err != nil {
			t.Fatalf("the hold of a VM that is left is gone: %v", err)
		}
		if c := hold.GPUClaim; c == nil || c.VMID == 0 || c.UUID == "" || hold.Servers != 0 || hold.VCPUs != 0 {
			t.Fatalf("hold %+v", hold)
		}
		h.SweepGPUClaims(ctx)
		if n := cards(); n != 1 {
			t.Fatalf("%d holds: one within its grace was released", n)
		}
		old := fmt.Sprintf("pc-build-%d-0123456789ab", time.Now().Add(-pve.BuildingGrace()-time.Minute).Unix())
		if _, err := h.pveReservations.col.SetByID(ctx, id, pgdoc.M{"gpuClaim.attempt": old}, nil); err != nil {
			t.Fatal(err)
		}
		fake.set(func(f *buildFake) { f.vms[hold.GPUClaim.VMID].name = old })
		h.SweepGPUClaims(ctx)
		if n := cards(); n != 1 {
			t.Fatalf("%d holds: one of a VM that is there was released", n)
		}
		return hold.GPUClaim.VMID
	}
	for name, settle := range map[string]func(t *testing.T, vmid int){
		"the VM is gone": func(t *testing.T, vmid int) {
			fake.set(func(f *buildFake) { delete(f.vms, vmid) })
			if _, err := db.C("project").DeleteByID(ctx, "p1"); err != nil {
				t.Fatal(err)
			}
		},
		"another VM has the number": func(t *testing.T, vmid int) {
			fake.set(func(f *buildFake) {
				f.vms[vmid] = &buildFakeVM{name: "db", pool: "pc-p1", status: "running", uuid: "00000000-0000-4000-9000-000000000001"}
			})
		},
		"the VM is a server with a row": func(t *testing.T, vmid int) {
			uuid := ""
			fake.set(func(f *buildFake) { f.vms[vmid].name, uuid = "web", f.vms[vmid].uuid })
			h.SweepGPUClaims(ctx)
			if n := cards(); n != 1 {
				t.Fatalf("%d holds: one of a VM without a row was released", n)
			}
			if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: strconv.Itoa(vmid),
				Data: map[string]any{"pveUUID": uuid}}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := db.Pool.Exec(ctx, `INSERT INTO project(id,doc) VALUES('p1','{"_id":"p1","name":"p1","status":"ENABLED","services":[],"quota":{"servers":99}}') ON CONFLICT DO NOTHING`); err != nil {
				t.Fatal(err)
			}
			vmid := left(t, "left")
			settle(t, vmid)
			h.SweepGPUClaims(ctx)
			if n := cards(); n != 0 {
				t.Fatalf("%d holds left", n)
			}
			fake.set(func(f *buildFake) { delete(f.vms, vmid) })
		})
	}
	t.Run("the create ended after the sweep had read its hold", func(t *testing.T) {
		_, id := queueGPUJob(ctx, t, h, "late")
		read := func() *PVEReservation {
			t.Helper()
			var r PVEReservation
			if found, err := h.pveReservations.col.Get(ctx, id, &r); !found || err != nil || r.GPUClaim == nil {
				t.Fatalf("hold %+v, found %v, error %v", r, found, err)
			}
			return &r
		}
		queued, earlierRun := read(), read()
		earlierRun.GPUClaim.Attempt = "pc-build-1700000000-0123456789ab"
		fake.set(func(f *buildFake) {
			f.gate = func(r *http.Request) bool { return noConfig(r) && r.Method != http.MethodDelete }
		})
		defer fake.set(func(f *buildFake) { f.gate = nil })
		if _, err := runner.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		vmid := read().GPUClaim.VMID
		if vmid == 0 {
			t.Fatal("the create left no VM")
		}
		for name, r := range map[string]*PVEReservation{"before the first run": queued, "of an earlier run": earlierRun} {
			released, err := h.sweepVMGPUClaim(ctx, r, map[string][]pve.ClusterResource{})
			if n := cards(); released || n != 1 || !errors.Is(err, pve.ErrBuildBusy) {
				t.Errorf("a copy %s: released %v, %d holds, error %v", name, released, n, err)
			}
		}
		fake.set(func(f *buildFake) { delete(f.vms, vmid) })
		if _, err := h.pveReservations.col.DeleteByID(ctx, id); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a create at work", func(t *testing.T) {
		_, id := queueGPUJob(ctx, t, h, "queued")
		if _, err := h.pveReservations.col.SetByID(ctx, id, pgdoc.M{"gpuClaim.attempt": "pc-build-1700000000-0123456789ab"}, nil); err != nil {
			t.Fatal(err)
		}
		h.SweepGPUClaims(ctx)
		if n := cards(); n != 1 {
			t.Fatalf("%d holds: that of a create that has not ended was released", n)
		}
	})
}
