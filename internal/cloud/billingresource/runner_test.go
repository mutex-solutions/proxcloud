package billingresource

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestRunnerInvoiceTotalAndRateGuard(t *testing.T) {
	month := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	next := month.AddDate(0, 1, 0)
	finish := month.Add(10 * time.Minute)
	h := cloud.History{ID: "runner-job-slot", CloudResourceID: "runner-job-slot", ExternalID: "runner-job-slot", ProjectID: "project", ServiceID: "service", Type: cloud.TypeRunnerJob,
		DeletedAt: &finish, Data: map[string]any{"billingProfileId": "payer", "lost": false, "verifiedMinutes": 20., "vcpus": 2., "ramMiB": 8192.,
			"start": month.Add(-10 * time.Minute).Format(time.RFC3339Nano), "finish": finish.Format(time.RFC3339Nano)}}
	if got := RunnerJobTotal(h, "payer", month.AddDate(0, -1, 0), month, month); got != nil {
		t.Fatal("cross-month job leaked onto previous bill")
	}
	if got := RunnerJobTotal(h, "other payer", month, next, finish); got != nil {
		t.Fatal("payer move duplicated job")
	}
	if got := RunnerJobTotal(h, "payer", month, next, month); got != nil {
		t.Fatal("future archive leaked into an earlier pass")
	}
	b := RunnerJobTotal(h, "payer", month, next, finish)
	if b == nil || b.Values[RunnerCPUMin] != 40. || b.Values[RunnerMemoryMin] != 160. {
		t.Fatalf("expected 20 whole minutes on the end month's bill: %+v", b)
	}
	h.Data["lost"] = true
	if got := RunnerJobTotal(h, "payer", month, next, finish); got != nil {
		t.Fatal("LOST projected")
	}
	h.Data["lost"], h.Data["verifiedMinutes"] = false, 0.
	if got := RunnerJobTotal(h, "payer", month, next, finish); got != nil {
		t.Fatal("incomplete projected")
	}
	h.Data["verifiedMinutes"], h.Data["finish"] = 20., ""
	if got := RunnerJobTotal(h, "payer", month, next, finish); got != nil {
		t.Fatal("missing timestamp accepted")
	}
	cpu := decimal.RequireFromString("0.00142")
	ram := decimal.RequireFromString("0.00018")
	valid := pricing.PricePlanRule{ID: "rate", ResourceType: RunnerType, TimeUnit: pricing.TimeUnitMinute, ApplyMethod: pricing.ApplyOverwriteTotal,
		Prices: []pricing.PricePlanRulePrice{{AttributeName: RunnerCPUMin, Tiers: []pricing.PriceTier{{Value: &cpu}}}, {AttributeName: RunnerMemoryMin, Tiers: []pricing.PriceTier{{Value: &ram}}}}}
	incorrect := valid
	incorrect.ApplyMethod = pricing.ApplyAddToTotal
	partial := valid
	partial.Prices = partial.Prices[:1]
	late := valid
	late.AssignedSince = finish.Add(time.Minute)
	for _, rules := range [][]pricing.PricePlanRule{nil, {incorrect}, {partial}, {late}, {valid, valid}} {
		bill := &pricing.Bill{}
		rate(t, b, bill, rules, finish)
		if len(bill.Items) != 0 {
			t.Fatalf("unsupported rate created an invoice item: %+v", rules)
		}
	}
	bill := &pricing.Bill{}
	rate(t, b, bill, []pricing.PricePlanRule{valid}, finish)
	changed := valid
	changed.Prices = []pricing.PricePlanRulePrice{{AttributeName: RunnerCPUMin, Tiers: []pricing.PriceTier{{Value: &ram}}}, {AttributeName: RunnerMemoryMin, Tiers: []pricing.PriceTier{{Value: &ram}}}}
	rate(t, b, bill, []pricing.PricePlanRule{changed}, finish.Add(time.Minute))
	if len(bill.Items) != 1 || bill.Items[0].NetAmount.String() != "0.0856" || *bill.Items[0].TimeUnits.Minute != 0 {
		t.Fatalf("job double-counted, re-rated or capped: %+v", bill.Items)
	}
}

func rate(t *testing.T, b *billingapi.BillingResource, bill *pricing.Bill, rules []pricing.PricePlanRule, now time.Time) {
	t.Helper()
	rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitMinute, CycleTimestamp: now}
	bc := pricing.BillingContext{TimeUnitLimits: map[string]int{pricing.TimeUnitMinute: 1}}
	if err := pricing.ChargeResource(pricing.NewEngine(nil), rc, bc, bill, rules, pricing.FromAPIResources([]*billingapi.BillingResource{b})[0]); err != nil {
		t.Fatal(err)
	}
}
