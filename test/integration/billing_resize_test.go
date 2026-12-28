//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A first charge inside a transaction must see the bill table it just created.
// If the transaction rolls back, the next charge still needs the table and its guard.
func TestBillResizeGuardAfterAbortedPrepare(t *testing.T) {
	ctx := t.Context()
	db := freshPG(t)
	repo := pricing.NewRepo(db)
	abort := errors.New("abort first charge")
	err := db.WithTx(ctx, func(tc context.Context) error {
		if err := repo.PrepareCharges(tc); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("prepare in transaction: %v", err)
	}
	if err := repo.PrepareCharges(ctx); err != nil {
		t.Fatal(err)
	}
	id := mustInsertID(t, db, "bill", pricing.Bill{ResizeRates: true, ScopedRates: true})
	if _, err := db.C("bill").Replace(ctx, id, pricing.Bill{}); err != nil {
		t.Fatal(err)
	}
	var bill pricing.Bill
	if ok, err := db.C("bill").Get(ctx, id, &bill); err != nil || !ok || !bill.ResizeRates || !bill.ScopedRates {
		t.Fatalf("missing rate rules after retry: resize=%v scoped=%v err=%v", bill.ResizeRates, bill.ScopedRates, err)
	}
}

// The last five hours of the month: two paid, two on another flavor, one paid.
func TestBillingFreeFlavor(t *testing.T) {
	for _, tc := range []struct {
		name, flavor, freeUnit string
		old                    bool
		hours                  int64
	}{
		{"zero price", "free", pricing.TimeUnitHour, false, 3},
		{"zero per minute", "free", pricing.TimeUnitMinute, false, 3},
		{"no matching rule", "unknown", pricing.TimeUnitHour, false, 5},
		{"already open", "free", pricing.TimeUnitHour, true, 5},
		{"already open mixed units", "free", pricing.TimeUnitMinute, true, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newUnratedFixture(t, nil)
			profile := f.profile(billing.StatusActive)
			projectID := mustInsertID(t, f.db, "project", pgdoc.M{"status": project.StatusEnabled, "billingProfileId": profile,
				"services": []any{pgdoc.M{"serviceId": "svc-x"}}})
			start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
			end := start.AddDate(0, 1, 0)
			if tc.old {
				mustInsert(t, f.db, "bill", pricing.Bill{Status: pricing.BillStatusOpen, BillingProfileID: profile, ResizeRates: true,
					BillingCycle: &pricing.BillBillingCycle{StartDate: &start, EndDate: &end}})
			}
			filter := func(flavor string) []pricing.PricePlanRuleFilter {
				return []pricing.PricePlanRuleFilter{{AttributeName: "instance_type", Operator: "eq", Value: flavor}}
			}
			f.set("pricePlanRule", "vcpu-hour", pgdoc.M{"filters": filter("paid")})
			free := priceOf(tc.freeUnit, "existence", "0")
			free.PricePlanID, free.ResourceType, free.Filters = "pp", "instance", filter("free")
			mustInsert(t, f.db, "pricePlanRule", free)
			created := end.Add(-5 * time.Hour)
			vm, err := f.cloud.Insert(ctx, &cloud.CloudResource{ExternalID: "vm", Type: cloud.TypeServer, ProjectID: projectID,
				ServiceID: "svc-x", CreatedAt: &created, Data: map[string]any{"flavorName": "paid",
					"server": map[string]any{"flavor": map[string]any{"vcpus": 3}}}})
			if err != nil {
				t.Fatal(err)
			}
			f.hourly(created.Add(2 * time.Hour))
			f.wantBilled("paid", profile, created, "6")
			f.set("cloudResource", vm.ID, pgdoc.M{"data.flavorName": tc.flavor})
			last := end.Add(-time.Hour)
			f.hourly(end.Add(-2*time.Hour), last, last)
			bills := billsOf(t, f.db, profile)
			item := bills[0].Items[0]
			mark := created.Add(2 * time.Hour)
			if tc.flavor == "free" && !tc.old {
				mark = last
			}
			if !item.NetAmount.Equal(*dptr("6")) || *item.TimeUnits.Hour != 2 || !item.TimeUnits.HourLastRateTime.Equal(mark) {
				t.Errorf("after resize: net %s, hours %d, last %v, want 6 for 2 hours through %v", item.NetAmount, *item.TimeUnits.Hour, item.TimeUnits.HourLastRateTime, mark)
			}
			if got := billing.MonthEndForecast(ctx, f.driver, profile, bills, last).Projected; !got.IsZero() {
				t.Errorf("projected another %s on %s", got, tc.flavor)
			}
			f.set("cloudResource", vm.ID, pgdoc.M{"data.flavorName": "paid"})
			want := decimal.NewFromInt(3 * tc.hours)
			if got := item.NetAmount.Add(billing.MonthEndForecast(ctx, f.driver, profile, bills, last).Projected); !got.Equal(want) {
				t.Errorf("forecast %s, want %s", got, want)
			}
			f.hourly(end, end)
			if net, hours := f.billed(profile, created); !net.Equal(want) || hours != tc.hours {
				t.Errorf("billed %s for %d hours, want %s for %d", net, hours, want, tc.hours)
			}
		})
	}
}

// Each line costs 0.0685 per unit-hour. The database runs three machines for 360 hours,
// then one for 360 hours. Other meters make the same change, including a disk retype.
func TestBillingResize(t *testing.T) {
	for _, tc := range []struct {
		name             string
		marked, rollback bool
		hours            int64
		want             string
	}{
		{"open before upgrade", false, false, 360, "73.98"},
		{"new bill", true, false, 720, "98.64"},
		{"rollback and upgrade", true, true, 720, "98.64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := freshPG(t)
			start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
			mid, end := start.Add(360*time.Hour), start.AddDate(0, 1, 0)
			mustInsert(t, db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
			profile := mustInsertID(t, db, "billingProfile", pgdoc.M{"status": billing.StatusActive, "currency": "USD",
				"pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}})
			projectID := mustInsertID(t, db, "project", pgdoc.M{"status": project.StatusEnabled, "billingProfileId": profile,
				"memberships": []any{}, "services": []any{pgdoc.M{"serviceId": "svc"}}})
			mustInsert(t, db, "externalService", pgdoc.M{"_id": "svc", "type": externalservice.TypeCloud, "config": pgdoc.M{}})
			if !tc.marked {
				mustInsert(t, db, "bill", pricing.Bill{Status: pricing.BillStatusOpen, BillingProfileID: profile,
					BillingCycle: &pricing.BillBillingCycle{StartDate: &start, EndDate: &end}})
			}
			mustInsert(t, db, "pricePlan", pricing.PricePlan{ID: "pp", Enabled: true, AccessMode: pricing.AccessPublic})
			for typ, attr := range map[string]string{"instance": "vcpus", "server_snapshot": "size_gb", "server_protection": "size_gb",
				"volume": "size", "image": "size_gb", "share": "size_gb", "database_cluster": "vcpus_total", "kubernetes_cluster": "cp_replicas"} {
				rule := priceOf(pricing.TimeUnitHour, attr, "0.0685")
				rule.PricePlanID, rule.ResourceType = "pp", typ
				if typ == "kubernetes_cluster" {
					rule.Prices[0].Tiers[0].Value = dptr("0.03")
					rule.Prices = append(rule.Prices, priceOf(pricing.TimeUnitHour, "node_groups", "0.0385").Prices...)
				}
				mustInsert(t, db, "pricePlanRule", rule)
			}
			for typ, filter := range map[string]string{"volume": "profile", "instance": "instance_type"} {
				rule := priceOf(pricing.TimeUnitHour, "existence", "0.137")
				rule.PricePlanID, rule.ResourceType = "pp", typ
				rule.Filters = []pricing.PricePlanRuleFilter{{AttributeName: filter, Operator: "eq", Value: "fast"}}
				mustInsert(t, db, "pricePlanRule", rule)
			}
			rows := cloud.NewRepo(db)
			driver := billingjob.New(billingjob.Deps{
				Billing: billing.NewRepo(db), ExternalServices: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("k")),
				Projects: project.NewRepo(db), Orgs: org.NewRepo(db), Pricing: pricing.NewRepo(db), Engine: pricing.NewEngine(nil), Cloud: rows,
				Registry: map[string]billingresource.Provider{
					cloud.TypeServer: billingresource.NewServerProvider(metrics.NewRepo(db)), cloud.TypeVolume: billingresource.NewVolumeProvider(),
					cloud.TypeImage: billingresource.NewImageProvider(), cloud.TypeShare: billingresource.NewShareProvider(),
					cloud.TypeDatabaseCluster: billingresource.NewDatabaseClusterProvider(), cloud.TypeKubernetesCluster: billingresource.NewKubernetesClusterProvider(),
				},
			})
			resize := func(n int, plan string) {
				put := func(id, typ string, data map[string]any) {
					if _, err := rows.Insert(ctx, &cloud.CloudResource{ExternalID: id, Type: typ, ProjectID: projectID, ServiceID: "svc",
						Data: data, CreatedAt: &start, UpdatedAt: &mid}); err != nil {
						t.Fatal(err)
					}
				}
				stamp := start.Format(time.RFC3339)
				put("vm", cloud.TypeServer, map[string]any{"server": map[string]any{
					"flavor": map[string]any{"vcpus": n}, "protection": map[string]any{"since": stamp, "diskGb": n, "state": "active"},
					"snapshots": map[string]any{"diskGb": n, "items": []any{map[string]any{"name": "snap", "createdAt": stamp}}},
				}})
				put("flavor", cloud.TypeServer, map[string]any{"flavorName": plan, "server": map[string]any{"flavor": map[string]any{"vcpus": 1}}})
				put("disk", cloud.TypeVolume, map[string]any{"volume": map[string]any{"size": n}})
				put("retype", cloud.TypeVolume, map[string]any{"volume": map[string]any{"size": 1, "profile": plan}})
				put("img", cloud.TypeImage, map[string]any{"image": map[string]any{"size": int64(n) << 30}})
				put("share", cloud.TypeShare, map[string]any{"share": map[string]any{"usedBytes": int64(n) << 30}})
				put("cp", cloud.TypeKubernetesCluster, map[string]any{"cluster": map[string]any{"endpoint": "ready", "cp_replicas": 3, "cp_replicas_live": n, "node_groups": make([]any, n)}})
				put("db", cloud.TypeDatabaseCluster, map[string]any{"database": map[string]any{"endpoint": "ready", "engine": "postgresql", "replicas": n, "cpu": 1}})
			}
			charge := func(at time.Time) pricing.Bill {
				t.Helper()
				if err := driver.ChargeProfileByID(ctx, profile, pricing.TimeUnitHour, at); err != nil {
					t.Fatal(err)
				}
				bills := billsOf(t, db, profile)
				if len(bills) != 1 || len(bills[0].Items) != 10 {
					t.Fatalf("want one bill with ten lines, got %+v", bills)
				}
				if bills[0].ResizeRates != tc.marked || bills[0].ScopedRates != tc.marked {
					t.Fatalf("rules after charge: resize=%v scoped=%v, want %v", bills[0].ResizeRates, bills[0].ScopedRates, tc.marked)
				}
				return bills[0]
			}
			resize(3, "fast")
			b := charge(mid)
			for _, item := range b.Items {
				if item.NetAmount.String() != "73.98" {
					t.Fatalf("%s first half: %s", item.ResourceType, item.NetAmount)
				}
			}
			if !tc.marked {
				// Even a replacement carrying the new fields cannot opt an old bill in.
				b.ResizeRates, b.ScopedRates = true, true
				if ok, err := db.C("bill").Replace(ctx, b.ID, &b); err != nil || !ok {
					t.Fatalf("replace old bill: %v", err)
				}
			}
			if tc.rollback {
				// An older portal decodes only the fields it knows and replaces the whole bill.
				var old pgdoc.M
				if ok, err := db.C("bill").Get(ctx, b.ID, &old); err != nil || !ok {
					t.Fatalf("read for rollback: %v", err)
				}
				delete(old, "resizeRates")
				delete(old, "scopedRates")
				if ok, err := db.C("bill").Replace(ctx, b.ID, old); err != nil || !ok {
					t.Fatalf("old portal save: %v", err)
				}
			}
			resize(1, "standard")
			bills := billsOf(t, db, profile)
			forecast := billing.MonthEndForecast(ctx, driver, profile, bills, mid)
			if got := b.CalculateTotalAmount().Add(forecast.Projected); !got.Equal(dptr(tc.want).Mul(decimal.NewFromInt(10))) {
				t.Errorf("forecast %s, want ten times %s", got, tc.want)
			}
			charge(end)
			b = charge(end) // retry the closing pass
			for _, item := range b.Items {
				if item.NetAmount.String() != tc.want || *item.TimeUnits.Hour != tc.hours {
					t.Errorf("%s: %s for %d hours, want %s for %d", item.ResourceType, item.NetAmount, *item.TimeUnits.Hour, tc.want, tc.hours)
				}
			}
		})
	}
}
