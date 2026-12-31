//go:build integration

package project

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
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
	row, reservation := queueServerJob(ctx, t, h, "p1", "g", func(p *pveServerPlan) {
		p.Req.Spec.GPUModel, p.Req.Spec.GPUCount, p.Req.GPUMappingIDs = "nvidia-p40", 1, []string{"gpu-85"}
		if ok, err := db.C("pveQuotaReservation").SetByID(ctx, p.ReservationID, pgdoc.M{"gpuModel": "nvidia-p40", "gpuCount": 1, "gpuMappings": []string{"gpu-85"}, "node": "pve1"}, nil); !ok || err != nil {
			t.Fatal(ok, err)
		}
	})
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
