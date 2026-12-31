//go:build integration

package project

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// A pending build holds the project's last GPU everywhere, but its server slot only where it is being built.
func TestPVEGPUQuotaAcrossLocations(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, nil)
	h := &Handler{cloud: cloud.NewRepo(db)}
	h.SetPVEReservations(NewPVEReservationRepo(db))
	h.SetSDNLock(lock.New(db))
	proj := &Project{ID: "p1", Quota: map[string]any{"servers": 1, "gpu": map[string]any{"nvidia-p40": 1}}}
	first, second := &externalservice.ExternalService{ID: "east"}, &externalservice.ExternalService{ID: "west"}
	demand := pveQuotaDemand{Servers: 1}
	reserve := func(es *externalservice.ExternalService) func() {
		_, release, herr := h.reservePVEServer(ctx, proj, es, demand, "NVIDIA_P40", 1, "")
		if herr != nil && (herr.Status != http.StatusConflict || herr.Msg != "GPU quota exceeded for nvidia-p40: 1 in use, 1 requested, limit 1") {
			t.Errorf("%s: unexpected refusal: %d %s", es.ID, herr.Status, herr.Msg)
		}
		return release
	}
	for round := range 10 {
		held := reserve(first)
		if held == nil || reserve(second) != nil {
			t.Fatalf("round %d: only %s should get the GPU", round, first.ID)
		}
		if err := h.enforcePVEQuota(ctx, proj, second, demand); err != nil {
			t.Fatalf("a server without a GPU in %s: %s", second.ID, err.Msg)
		}
		held()
		retry := reserve(second)
		if retry == nil {
			t.Fatalf("round %d: %s refused after release", round, second.ID)
		}
		retry()

		start := make(chan struct{})
		var wg sync.WaitGroup
		var a, b func()
		wg.Go(func() { <-start; a = reserve(first) })
		wg.Go(func() { <-start; b = reserve(second) })
		close(start)
		wg.Wait()
		if (a == nil) == (b == nil) {
			t.Fatalf("round %d: simultaneous creates in %s and %s passed: %t, %t; want one", round, first.ID, second.ID, a != nil, b != nil)
		}
		if a != nil {
			a()
		} else {
			b()
		}
		first, second = second, first
	}
	t.Run("physical server", func(t *testing.T) { metalGPUQuota(t, db, h, first, second) })
}

// A physical server with eight cards and a virtual one with one card are ordered at the same time against a quota of eight.
func metalGPUQuota(t *testing.T, db *pgdoc.DB, h *Handler, here, there *externalservice.ExternalService) {
	ctx := t.Context()
	s := metal.New(db)
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	h.SetMetalNetwork(s)
	proj := &Project{ID: "p2", Quota: map[string]any{"gpu": map[string]any{"*": 8}}}
	if _, err := db.C("project").InsertOne(ctx, pgdoc.M{"_id": proj.ID, "status": StatusEnabled}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetProjectLimit(ctx, proj.ID, 9); err != nil {
		t.Fatal(err)
	}
	m, err := s.Enroll(ctx, metal.Enrollment{QualificationRef: "q", Identity: metal.Identity{Site: "site", Serial: "chassis", SystemID: "s", DataMAC: "02:00:00:00:00:01",
		DiskSerials: []string{"disk"}, Switch: "sw", SwitchPort: "port", WireVLAN: 2001, ProxmoxNode: "node"}}, "operator")
	if err != nil {
		t.Fatal(err)
	}
	zero, cards := 0, []metal.GPUCard{}
	for n := range 8 {
		cards = append(cards, metal.GPUCard{Serial: fmt.Sprint("card-", n), Model: "Test_H100", PCIID: "10de:2330", Bus: fmt.Sprintf("0000:0%d:00.0", n), NUMA: &zero, Firmware: "fw"})
	}
	if _, _, err := s.RecordGPUInventory(ctx, m.ID, metal.GPUInventory{Identity: m.Identity, Cards: cards, BIOSInterface: "none", EvidenceRef: "inventory",
		Platform: metal.GPUPlatform{Manufacturer: "Example", Model: "Rack", BIOSVersion: "1", BMCVersion: "1", CPUGeneration: "1", Sockets: 2}}, "operator"); err != nil {
		t.Fatal(err)
	}
	s.SetClasses([]metal.Class{{Slug: "eight", GPUModel: "test-h100", GPUCount: 8}})
	won := map[string]int{}
	for round := range 100 {
		if _, err := db.Pool.Exec(ctx, `UPDATE metal_machines SET class='eight',stock_state='available',node_uuid='21259988-4acf-4321-84c3-d364c4ef8054'`); err != nil {
			t.Fatal(err)
		}
		var machine, server bool
		var undo func()
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Go(func() {
			<-start
			work, unlock, herr := h.admitGPUs(ctx, proj, here, "test-h100", 8)
			if herr != nil {
				return
			}
			defer unlock()
			if _, _, err := s.ReserveClass(work, proj.ID, metal.RentalSelection{Site: "site", Class: "eight"}, fmt.Sprint("order-", round), "customer"); err != nil {
				t.Errorf("round %d: %v", round, err)
				return
			}
			machine = true
		})
		wg.Go(func() {
			<-start
			_, release, herr := h.reservePVEServer(ctx, proj, there, pveQuotaDemand{Servers: 1}, "test-h100", 1, "")
			server, undo = herr == nil, release
		})
		close(start)
		wg.Wait()
		used, _, err := h.gpusUsed(ctx, proj.ID, "")
		if want := map[bool]int{true: 8, false: 1}[machine]; err != nil || machine == server || used["test-h100"] != want {
			t.Fatalf("round %d: machine %t, server %t, %v in use, %v", round, machine, server, used, err)
		}
		if server {
			won["server"]++
			undo()
			continue
		}
		won["machine"]++
		if _, err := db.Pool.Exec(ctx, `UPDATE metal_leases SET assignment_state='returned'`); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("won: %v", won)
}

// Fifty server creates sent together against a quota of three servers: each one's row exists only minutes later, so
// the rows alone let all fifty pass. With the reservation exactly three pass, whatever the order, and the three that
// are released make room again. Before all that, a first create that could not make the tables does not leave them
// missing for the creates after it.
func TestPVEQuotaReservationHoldsParallelCreates(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("q"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	h := &Handler{cloud: cloud.NewRepo(db)}
	h.SetPVEReservations(NewPVEReservationRepo(db))
	proj := &Project{ID: "p1", Quota: map[string]any{"servers": 3, "vcpus": 6, "gpu": map[string]any{"nvidia-p40": 2}}}
	other := &Project{ID: "p2", Quota: map[string]any{"servers": 1}}
	es := &externalservice.ExternalService{ID: "svc1"}
	demand := pveQuotaDemand{VCPUs: 2, RAMMb: 1024, Servers: 1, DiskGb: 10}

	// The database is empty: the first create of a pod makes the tables, outside its transaction. One that could not
	// (here its context had already ended; a short database outage does the same) answers 503, and the next one, with
	// the database there, must make them and reserve: before, the first attempt was the only one.
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, herr := h.reservePVEServer(gone, proj, es, demand, "", 0, ""); herr == nil || herr.Status != http.StatusServiceUnavailable {
		t.Fatalf("a create without a database answered %v, want 503", herr)
	}
	if _, release, herr := h.reservePVEServer(ctx, proj, es, demand, "", 0, ""); herr != nil {
		t.Fatalf("the create after a failed first one answered %d: %s", herr.Status, herr.Msg)
	} else {
		release()
	}
	// The same for the row a create writes once its server is built: the cache makes its tables before its first
	// write, and one that failed must not fail every later write of the process.
	row := &cloud.CloudResource{ServiceID: es.ID, ExternalID: "100", Type: cloud.TypeNetwork, ProjectID: "p0"}
	if _, err := h.cloud.Insert(gone, row); err == nil {
		t.Fatal("a row write without a database succeeded")
	}
	if _, err := h.cloud.Insert(ctx, row); err != nil {
		t.Fatalf("the row write after a failed first one: %v", err)
	}

	// What the platform builds by itself it tries again by itself: attempts whose process died before the release
	// hold one server between them, not one each (issue #1195). Another holder's, and a tenant's create, count.
	for range 5 {
		if _, _, herr := h.reservePVEServer(ctx, other, es, demand, "", 0, "lb1"); herr != nil {
			t.Fatalf("the next attempt was refused for the ones before: %s", herr.Msg)
		}
	}
	for _, holder := range []string{"lb2", ""} {
		if _, _, herr := h.reservePVEServer(ctx, other, es, demand, "", 0, holder); herr == nil {
			t.Fatalf("holder %q passed a quota of 1 server that another build holds", holder)
		}
	}
	if _, release, herr := h.reservePVEServer(ctx, other, es, demand, "", 0, "lb1"); herr != nil {
		t.Fatal(herr.Msg)
	} else {
		release()
	}

	run := func(n int) (passed int64, releases []func()) {
		var mu sync.Mutex
		var wg sync.WaitGroup
		for range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, release, herr := h.reservePVEServer(ctx, proj, es, demand, "", 0, "")
				if herr != nil {
					if herr.Status != http.StatusConflict {
						t.Errorf("a refused create answered %d: %s", herr.Status, herr.Msg)
					}
					return
				}
				atomic.AddInt64(&passed, 1)
				mu.Lock()
				releases = append(releases, release)
				mu.Unlock()
			}()
		}
		wg.Wait()
		return passed, releases
	}
	passed, releases := run(50)
	if passed != 3 {
		t.Fatalf("%d of 50 parallel creates passed a quota of 3 servers", passed)
	}
	// Another project's quota is its own: the three reservations are not counted against it.
	if _, release, herr := h.reservePVEServer(ctx, other, es, demand, "", 0, ""); herr != nil {
		t.Fatalf("another project was refused: %s", herr.Msg)
	} else {
		release()
	}
	// Every other check of the project's quota sees the building servers too.
	if herr := h.enforcePVEQuota(ctx, proj, es, pveQuotaDemand{VCPUs: 1}); herr == nil {
		t.Fatal("a resize passed while three building servers hold all 6 vCPUs")
	}
	// A create that ended gives its hold back: one release, one more create.
	releases[0]()
	if passed, more := run(10); passed != 1 {
		t.Fatalf("%d creates passed after one release", passed)
	} else {
		releases = append(releases[1:], more...)
	}
	for _, release := range releases {
		release()
	}
	if passed, _ := run(3); passed != 3 {
		t.Fatalf("%d of 3 creates passed an empty project", passed)
	}

	// A reservation whose create died with its pod runs out by itself.
	col := db.C("pveQuotaReservation")
	if _, err := col.SetFields(ctx, pgdoc.M{"projectId": "p1"}, pgdoc.M{"expiresAt": time.Now().UTC().Add(-time.Minute)}, nil); err != nil {
		t.Fatal(err)
	}
	if passed, releases := run(50); passed != 3 {
		t.Fatalf("%d creates passed once the old reservations ran out", passed)
	} else {
		for _, release := range releases {
			release()
		}
	}

	// GPUs: the count is held with the rest, over the project's locations.
	h.SetSDNLock(lock.New(db))
	elsewhere := *es
	elsewhere.ID = "elsewhere"
	var gpuPassed int64
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, herr := h.reservePVEServer(ctx, proj, []*externalservice.ExternalService{es, &elsewhere}[i%2], pveQuotaDemand{}, "nvidia-p40", 1, ""); herr == nil {
				atomic.AddInt64(&gpuPassed, 1)
			}
		}()
	}
	wg.Wait()
	if gpuPassed != 2 {
		t.Fatalf("%d of 20 parallel GPU creates passed a quota of 2", gpuPassed)
	}
}
