//go:build integration

package integration

import (
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// A function build runs on through a suspension of 0:40 to 4:50, and the cluster cannot be read from its first finished step
// until after the resume. It is billed for the minutes its project was up, also when the month ends in between.
func TestFunctionBuildAcrossASuspensionIsBilledForTheTimeUp(t *testing.T) {
	for name, base := range map[string]time.Time{
		"inside a month":     time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC),
		"over the month end": time.Date(2026, 11, 30, 23, 59, 0, 0, time.UTC),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			f := newSbxFixture(t, gatesHold)
			mustInsert(t, f.db, "billingConfiguration", pgdoc.M{"baseCurrency": "USD"})
			mustInsert(t, f.db, "pricePlan", pricing.PricePlan{ID: "pp", Enabled: true, AccessMode: pricing.AccessPublic})
			mustInsert(t, f.db, "pricePlanRule", pricing.PricePlanRule{ID: "r", PricePlanID: "pp", TimeUnit: pricing.TimeUnitMinute,
				ResourceType: "sandbox", Prices: []pricing.PricePlanRulePrice{{AttributeName: "vcpus", Tiers: []pricing.PriceTier{{Value: dptr("1")}}}}})
			set := func(col, id string, fields pgdoc.M) {
				t.Helper()
				if ok, err := f.db.C(col).SetByID(ctx, id, fields, nil); err != nil || !ok {
					t.Fatal(ok, err)
				}
			}
			set("billingProfile", "bpa", pgdoc.M{"currency": "USD", "pricePlanConfig": pgdoc.M{"includePublicPricePlans": true}})
			if err := project.EnsureStopPayer(ctx, f.db); err != nil {
				t.Fatal(err)
			}
			var now time.Time
			driver := billingjob.New(billingjob.Deps{DB: f.db, Billing: billing.NewRepo(f.db), ExternalServices: f.es, Projects: f.projs,
				Orgs: org.NewRepo(f.db), Pricing: pricing.NewRepo(f.db), Engine: pricing.NewEngine(pricing.SystemClock()), Cloud: f.rows,
				Registry: map[string]billingresource.Provider{cloud.TypeSandbox: billingresource.NewSandboxProvider()},
				Now:      func() time.Time { return now }})
			at := func(m, s int) time.Time { return base.Add(time.Duration(m)*time.Minute + time.Duration(s)*time.Second) }
			id, created := strings.Repeat("a", 24), at(-1, 0)
			seen := func(through time.Time) { // as the build's worker saves each observation
				t.Helper()
				if _, err := f.rows.UpsertOwn(ctx, &cloud.CloudResource{ServiceID: "sbx", Region: "az1", ProjectID: "pa", Type: cloud.TypeSandbox,
					ExternalID: sandbox.BuildResourceID(id), CreatedAt: &created, UpdatedAt: &through,
					Data: map[string]any{"kind": "function-build", "attemptId": id, "status": sandbox.StatusRunning, "cpu": 1, "memoryGiB": 2, "diskGiB": 10,
						"runningSince": at(0, 5).Format(time.RFC3339Nano), "verifiedThrough": through.Format(time.RFC3339Nano)}}, nil); err != nil {
					t.Fatal(err)
				}
			}
			pass := func(m int) {
				t.Helper()
				now = at(m, 30)
				if err := driver.Charge(ctx, pricing.TimeUnitMinute, now); err != nil {
					t.Fatal(err)
				}
			}

			seen(at(0, 20))
			pass(0) // opens the month's bill, as the passes before it would have
			set("billingProfile", "bpa", pgdoc.M{"status": billing.StatusSuspended})
			set("project", "pa", pgdoc.M{"status": project.StatusDisabled, "billingStoppedAt": at(0, 40)})
			p, err := f.projs.FindByID(ctx, "pa")
			if err != nil {
				t.Fatal(err)
			}
			if n, err := f.h.DeleteProjectSandboxes(ctx, p); err != nil || n != 0 {
				t.Fatal(n, err)
			}
			for m := 1; m <= 4; m++ {
				pass(m)
			}
			set("billingProfile", "bpa", pgdoc.M{"status": billing.StatusActive})
			set("project", "pa", pgdoc.M{"status": project.StatusEnabled, "billingStoppedAt": nil})
			for m := 5; m <= 6; m++ {
				seen(at(m, 20))
				pass(m)
			}

			var bills []pricing.Bill
			if err := f.db.C("bill").Find(ctx, pgdoc.M{"billingProfileId": "bpa"}, &bills); err != nil {
				t.Fatal(err)
			}
			minutes := int64(0)
			for _, b := range bills {
				for _, it := range b.Items {
					minutes += *it.TimeUnits.Minute
				}
			}
			if minutes != 3 { // 0, then 4 and 5
				t.Fatalf("billed %d minutes, want 3", minutes)
			}
		})
	}
}
