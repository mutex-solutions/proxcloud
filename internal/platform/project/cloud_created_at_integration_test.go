//go:build integration

package project

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestResourceCreationTimeSurvivesRefresh(t *testing.T) {
	ctx := t.Context()
	db, _ := serverJobDB(ctx, t, nil)
	repo := cloud.NewRepo(db)
	first := time.Now().UTC()
	later := first.Add(time.Hour)
	for _, kind := range []string{cloud.TypeServer, cloud.TypeVolume, cloud.TypeFloatingIP, cloud.TypeLoadBalancer, cloud.TypeKubernetesCluster, cloud.TypeDatabaseCluster, cloud.TypeImage} {
		t.Run(kind, func(t *testing.T) {
			row, err := repo.Insert(ctx, &cloud.CloudResource{ProjectID: kind, ServiceID: "svc", Type: kind, ExternalID: kind, CreatedAt: &first})
			if err != nil {
				t.Fatal(err)
			}
			fresh := *row
			fresh.CreatedAt, fresh.UpdatedAt, fresh.Info = &later, &later, &cloud.Info{CreatedAt: &later}
			if ok, err := repo.UpdateIfUnchanged(ctx, row, &fresh); err != nil || !ok {
				t.Fatal("refresh", err)
			}
			got, err := repo.FindByID(ctx, row.ID)
			if err != nil || got == nil || got.CreatedAt == nil || !got.CreatedAt.Equal(first) || got.Info == nil || got.Info.CreatedAt == nil || !got.Info.CreatedAt.Equal(first) {
				t.Errorf("refresh moved creation time: %+v, %v", got, err)
			}
			if err := repo.DeleteAndArchive(ctx, &fresh, later); err != nil {
				t.Fatal(err)
			}
			history, err := repo.FindArchivedSince(ctx, kind, "svc", first)
			if err != nil || len(history) != 1 || history[0].CreatedAt == nil || !history[0].CreatedAt.Equal(first) {
				t.Errorf("archive moved creation time: %+v, %v", history, err)
			}
		})
	}
	// A disk import promotes the pending row by ID, not its external name.
	pending, err := repo.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeServer, ProjectID: "p", ServiceID: "svc",
		ExternalID: cloud.BuildNamePrefix + "import", CreatedAt: &first})
	if err != nil {
		t.Fatal(err)
	}
	pending.ExternalID, pending.CreatedAt, pending.Info = "101", &later, &cloud.Info{CreatedAt: &later}
	got, err := repo.UpsertGeneration(ctx, pending, func(_, _ *cloud.CloudResource) (bool, error) { return false, nil })
	if err != nil || got.ID != pending.ID || !got.CreatedAt.Equal(first) || !got.Info.CreatedAt.Equal(first) {
		t.Fatalf("import replaced creation time: %+v, %v", got, err)
	}
}

func TestServerCreateBillingClock(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p": 2})
	srv := httptest.NewServer(&buildFake{})
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	row, _ := queueServerJob(ctx, t, h, "p", "web")
	job, err := jobs.ClaimKinds(ctx, time.Minute, []string{durablejobs.ServerCreate})
	if err != nil || job == nil {
		t.Fatal("claim create", err)
	}
	var build pveServerBuild
	if ok, err := h.serverBuilds.Get(ctx, row.ExternalID, &build); err != nil || !ok {
		t.Fatal("read build", err)
	}
	// The request and the successful VM readback straddle both billing boundaries.
	boundary := row.Info.CreatedAt.Truncate(time.Hour).Add(time.Hour)
	created := boundary.Add(500*time.Millisecond + time.Nanosecond)
	start, end := boundary.Add(-time.Hour), boundary.Add(24*time.Hour)
	usage := metrics.NewRepo(db)
	reg := map[string]billingresource.Provider{cloud.TypeServer: billingresource.NewServerProvider(usage)}
	prices, engine := pricing.NewRepo(db), pricing.NewEngine(pricing.SystemClock())
	one := decimal.NewFromInt(1)
	charge := func(unit string, at time.Time) *pricing.Bill {
		t.Helper()
		bc := billingapi.BillingContext{CycleStart: start, At: at}
		live, err := billingresource.GetBillingResources(ctx, h.cloud, reg, "p", "svc", bc)
		if err != nil {
			t.Fatal(err)
		}
		past, err := billingresource.GetArchivedBillingResources(ctx, h.cloud, reg, "p", "svc", start, bc)
		if err != nil {
			t.Fatal(err)
		}
		rules := []pricing.PricePlanRule{{ID: unit, TimeUnit: unit, ResourceType: "instance",
			Prices: []pricing.PricePlanRulePrice{{AttributeName: "vcpus", Tiers: []pricing.PriceTier{{Value: &one}}}}}}
		rc := pricing.RatingContext{TimeUnit: unit, CycleTimestamp: at}
		bill, err := pricing.ChargeBillingResources(ctx, prices, engine, rc, pricing.BillingContext{}, "payer", rules,
			pricing.FromAPIResources(append(live, past...)), start, end, at, "USD", nil)
		if err != nil {
			t.Fatal(err)
		}
		return bill
	}
	// The sampler sees the named VM before the worker finishes its readback.
	build.VMID, build.UUID, build.UUIDBuild, build.BuildName = 101, "vm-uuid", "attempt", "attempt"
	if ok, err := h.serverBuilds.Replace(ctx, build.ID, &build); err != nil || !ok {
		t.Fatal("checkpoint clone", err)
	}
	if inserted, err := h.cloud.InsertIfAbsent(ctx, &cloud.CloudResource{Type: cloud.TypeServer, ProjectID: "p", ServiceID: "svc", ExternalID: "101",
		CreatedAt: &boundary, Data: map[string]any{"pveUUID": build.UUID, "server": map[string]any{"status": "ACTIVE"}}}); err != nil || inserted {
		t.Errorf("sampler published a second row: %v, %v", inserted, err)
	}
	for _, unit := range []string{pricing.TimeUnitMinute, pricing.TimeUnitHour} {
		if bill := charge(unit, boundary); len(bill.Items) != 0 {
			t.Fatalf("%s charge opened a line for a pending VM", unit)
		}
	}
	vm := &cloud.CloudResource{Type: cloud.TypeServer, ProjectID: "p", ServiceID: "svc", ExternalID: "101",
		CreatedAt: &created, UpdatedAt: &created, Info: &cloud.Info{CreatedAt: &created, UpdatedAt: &created},
		Data: map[string]any{"server": map[string]any{"status": "ACTIVE", "flavor": map[string]any{"vcpus": 1}}}}
	if err := h.finishServerJob(ctx, jobs, job, &build, row, vm, &externalservice.ExternalService{ID: "svc"}, &Project{ID: "p"}); err != nil {
		t.Fatal(err)
	}
	got, err := h.cloud.FindByID(ctx, row.ID)
	if err != nil || got == nil || got.CreatedAt == nil || !got.CreatedAt.Equal(created) {
		t.Fatalf("published row: %+v, %v; want creation at %s", got, err, created)
	}
	if _, err := usage.GetMetric(ctx, got, start, end); err != nil {
		t.Fatal(err)
	}
	first := charge(pricing.TimeUnitMinute, boundary.Add(time.Minute))
	if len(first.Items) != 2 {
		t.Fatalf("got %d items, want instance and traffic", len(first.Items))
	}
	for _, item := range first.Items {
		if !item.TimeUnits.HourLastRateTime.Equal(created) {
			t.Fatalf("%s first watermark: %v", item.ResourceType, item.TimeUnits.HourLastRateTime)
		}
	}
	// A refresh may supply a different info timestamp; neither it nor deletion resets the clock.
	got.Info = &cloud.Info{CreatedAt: row.Info.CreatedAt}
	if got, err = h.cloud.Insert(ctx, got); err != nil {
		t.Fatal(err)
	}
	if got.Info == nil || got.Info.CreatedAt == nil || !got.Info.CreatedAt.Equal(created) {
		t.Fatalf("refreshed info: %+v", got.Info)
	}
	if err := h.cloud.DeleteAndArchive(ctx, got, boundary.Add(10*time.Minute+21*time.Second)); err != nil {
		t.Fatal(err)
	}
	charge(pricing.TimeUnitMinute, boundary.Add(11*time.Minute))
	id := charge(pricing.TimeUnitHour, boundary.Add(time.Hour)).ID
	var bill pricing.Bill
	if ok, err := db.C("bill").Get(ctx, id, &bill); err != nil || !ok || len(bill.Items) != 2 {
		t.Fatal("read bill", err)
	}
	for _, item := range bill.Items {
		if item.Metadata["createdAt"] != created.Format(time.RFC3339Nano) {
			t.Errorf("%s metadata: %v", item.ResourceType, item.Metadata["createdAt"])
		}
		if item.ResourceType == "instance" && (*item.TimeUnits.Minute != 11 || *item.TimeUnits.Hour != 1 || !item.NetAmount.Equal(decimal.NewFromInt(12))) {
			t.Errorf("got %d minutes and %d hours, net %s", *item.TimeUnits.Minute, *item.TimeUnits.Hour, item.NetAmount)
		}
	}
}
