package billingresource

import (
	"strings"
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
			"start": month.Add(-10 * time.Minute).Format(time.RFC3339Nano), "finish": finish.Format(time.RFC3339Nano), "evidenceRecordedAt": finish.Format(time.RFC3339Nano)}}
	if got := RunnerJobTotal(h, "payer", month, next, finish); got != nil {
		t.Fatal("legacy no-proof history projected")
	}
	stampRunnerClock(h)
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
	negative := valid
	badValue := cpu.Neg()
	negative.Prices = []pricing.PricePlanRulePrice{{AttributeName: RunnerCPUMin, Tiers: []pricing.PriceTier{{Value: &badValue}}}, valid.Prices[1]}
	duplicateAttr := valid
	duplicateAttr.Prices = []pricing.PricePlanRulePrice{valid.Prices[0], valid.Prices[0]}
	newBill := func() *pricing.Bill {
		return &pricing.Bill{Status: pricing.BillStatusOpen, BillingCycle: &pricing.BillBillingCycle{StartDate: &month, EndDate: &next}}
	}
	for _, rules := range [][]pricing.PricePlanRule{nil, {incorrect}, {partial}, {late}, {valid, valid}, {negative}, {duplicateAttr}} {
		bill := newBill()
		rate(t, b, bill, rules, finish)
		if len(bill.Items) != 0 {
			t.Fatalf("unsupported rate created an invoice item: %+v", rules)
		}
	}
	issued := newBill()
	issued.Status = pricing.BillStatusSent
	rate(t, b, issued, []pricing.PricePlanRule{valid}, finish)
	if len(issued.Items) != 0 {
		t.Fatal("issued bill accepted a new total")
	}
	bill := newBill()
	other := pricing.BillItem{ResourceID: "another-line", ResourceType: "instance", NetAmount: decimal.NewFromInt(7)}
	bill.Items = append(bill.Items, other)
	rate(t, b, bill, []pricing.PricePlanRule{valid}, finish)
	changed := valid
	changed.Prices = []pricing.PricePlanRulePrice{{AttributeName: RunnerCPUMin, Tiers: []pricing.PriceTier{{Value: &ram}}}, {AttributeName: RunnerMemoryMin, Tiers: []pricing.PriceTier{{Value: &ram}}}}
	rate(t, b, bill, []pricing.PricePlanRule{changed}, finish.Add(time.Minute))
	if len(bill.Items) != 2 || bill.Items[0].ResourceID != other.ResourceID || !bill.Items[0].NetAmount.Equal(other.NetAmount) ||
		bill.Items[1].NetAmount.String() != "0.0856" || *bill.Items[1].TimeUnits.Minute != 0 {
		t.Fatalf("job double-counted, re-rated or capped: %+v", bill.Items)
	}
}

func TestRunnerCorrectionStaysInOriginalUTCMonth(t *testing.T) {
	end := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	// This archive was visible as zero in December. Accepting its late proof
	// must not change the attribution, even when proof has a January timestamp.
	archive := end.Add(-time.Minute)
	finish := end.Add(5 * time.Minute)
	observed := finish.Add(time.Minute)
	h := cloud.History{ID: "runner-job-slot", CloudResourceID: "runner-job-slot", ExternalID: "runner-job-slot", ProjectID: "project", ServiceID: "service", Type: cloud.TypeRunnerJob,
		DeletedAt: &archive, Data: map[string]any{"billingProfileId": "payer", "lost": false, "verifiedMinutes": 0., "vcpus": 2., "ramMiB": 8192.,
			"start": end.Add(-5 * time.Minute).Format(time.RFC3339Nano), "finish": ""}}
	stampRunnerClock(h)
	if b := RunnerJobTotal(h, "payer", end.AddDate(0, -1, 0), end, end); b != nil {
		t.Fatal("unproven archive projected before correction")
	}
	h.Data["verifiedMinutes"], h.Data["finish"] = 10., finish.Format(time.RFC3339Nano)
	h.Data["evidenceRecordedAt"] = end.Format(time.RFC3339Nano)
	if b := RunnerJobTotal(h, "payer", end.AddDate(0, -1, 0), end, observed); b != nil {
		t.Fatal("a completion from after its evidence recording was accepted")
	}
	for ahead, billed := range map[time.Duration]bool{cloud.RunnerClockSkew: true, cloud.RunnerClockSkew + 1: false} {
		h.Data["evidenceRecordedAt"] = finish.Add(-ahead).Format(time.RFC3339Nano)
		if b := RunnerJobTotal(h, "payer", end.AddDate(0, -1, 0), end, observed); (b != nil) != billed {
			t.Fatalf("finish %s ahead of the portal's clock: %+v", ahead, b)
		}
	}
	h.Data["evidenceRecordedAt"] = observed.Format(time.RFC3339Nano)
	if b := RunnerJobTotal(h, "payer", end, end.AddDate(0, 1, 0), observed); b != nil {
		t.Fatal("late proof moved to January")
	}
	if b := RunnerJobTotal(h, "payer", end.AddDate(0, -1, 0), end, finish); b != nil {
		t.Fatal("future correction leaked into earlier pass")
	}
	if b := RunnerJobTotal(h, "payer", end.AddDate(0, -1, 0), end, observed); b == nil || b.Values[RunnerCPUMin] != 20. {
		t.Fatalf("late proof did not update original December total: %+v", b)
	}
}

func stampRunnerClock(h cloud.History) {
	h.Data["clockId"] = strings.Repeat("a", 64)
	h.Data["conclusion"] = "succeeded"
	h.Data["startDelivery"], h.Data["endDelivery"] = "2", "3"
	h.Data["runnerId"], h.Data["scaleSetId"] = "4", "5"
}

func rate(t *testing.T, b *billingapi.BillingResource, bill *pricing.Bill, rules []pricing.PricePlanRule, now time.Time) {
	t.Helper()
	rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitMinute, CycleTimestamp: now}
	bc := pricing.BillingContext{TimeUnitLimits: map[string]int{pricing.TimeUnitMinute: 1}}
	if err := pricing.ChargeResource(pricing.NewEngine(nil), rc, bc, bill, rules, pricing.FromAPIResources([]*billingapi.BillingResource{b})[0]); err != nil {
		t.Fatal(err)
	}
}
