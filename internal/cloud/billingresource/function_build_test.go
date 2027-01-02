package billingresource

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func buildUsageRow(start time.Time, elapsed time.Duration) *cloud.CloudResource {
	id := strings.Repeat("a", 24)
	created := start.Add(-3 * time.Minute)
	return &cloud.CloudResource{ID: "row", Type: cloud.TypeSandbox, ServiceID: "sb", ProjectID: "p", ExternalID: "build-" + id, CreatedAt: &created,
		Data: map[string]any{"kind": "function-build", "attemptId": id, "status": "RUNNING", "template": "function-build:fn", "cpu": 1, "memoryGiB": 2, "diskGiB": 10,
			"runningSince": start.Format(time.RFC3339Nano), "verifiedThrough": start.Add(elapsed).Format(time.RFC3339Nano)}}
}

func TestFunctionBuildUsageRequiresEvidence(t *testing.T) {
	start := time.Date(2026, 10, 1, 12, 3, 40, 0, time.UTC)
	for _, patch := range []map[string]any{
		{"status": "PENDING"}, {"status": "DELETED"}, {"attemptId": "bad"}, {"runningSinceAssumed": true},
		{"attemptId": strings.Repeat("b", 24)}, {"verifiedThrough": nil}, {"runningSince": nil}, {"cpu": 2}, {"memoryGiB": 1}, {"gpuCount": 1},
		{"verifiedThrough": start.Add(-time.Second).Format(time.RFC3339)}, {"runningSince": start.Add(-time.Hour).Format(time.RFC3339)},
		{"status": "DELETED", "endedAt": "bad"}, {"status": "DELETED", "endedAt": start.Add(-time.Second).Format(time.RFC3339)},
	} {
		row := buildUsageRow(start, time.Minute)
		maps.Copy(row.Data, patch)
		out, err := NewSandboxProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{At: start.Add(time.Hour)}, row)
		if err != nil || len(out) != 0 {
			t.Fatalf("unsupported evidence %v: %+v %v", patch, out, err)
		}
	}
}

func TestFunctionBuildMinuteCharge(t *testing.T) {
	start := time.Date(2026, 10, 1, 12, 3, 40, 500000000, time.UTC)
	cycle := start.Truncate(24 * time.Hour)
	for _, tc := range []struct {
		elapsed time.Duration
		minutes int64
		net     string
	}{
		{0, 1, "0.00178"}, {time.Second, 1, "0.00178"}, {time.Minute, 1, "0.00178"}, {time.Minute + time.Nanosecond, 2, "0.00356"},
		{30 * time.Minute, 30, "0.0534"}, {7 * 24 * time.Hour, 30, "0.0534"},
	} {
		bill := &pricing.Bill{BillingCycle: &pricing.BillBillingCycle{StartDate: &cycle}, InvoiceCurrency: "USD"}
		row := buildUsageRow(start, tc.elapsed)
		chargeBuild(t, bill, row, start.Add(8*24*time.Hour), false)
		// Archive and re-read the same attempt after a restart. A second
		// cache ID for the same external attempt must not open another item.
		body, err := json.Marshal(bill)
		if err != nil {
			t.Fatal(err)
		}
		bill = &pricing.Bill{}
		if err = json.Unmarshal(body, bill); err != nil {
			t.Fatal(err)
		}
		row.ID = "another-row"
		row.Data["status"], row.Data["endedAt"] = "DELETED", row.Data["verifiedThrough"]
		chargeBuild(t, bill, row, start.Add(9*24*time.Hour), false)
		if len(bill.Items) != 1 || *bill.Items[0].TimeUnits.Minute != tc.minutes || bill.Items[0].NetAmount.String() != tc.net {
			t.Fatalf("%+v: %+v", tc, bill.Items)
		}
	}
}

// What an open build is known to have run before the month is not on the month's bill, nor missing from it.
func TestFunctionBuildSeenOnlyBeforeTheCycle(t *testing.T) {
	cycle := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	row := buildUsageRow(cycle.Add(-55*time.Second), 15*time.Second)
	bill := &pricing.Bill{BillingCycle: &pricing.BillBillingCycle{StartDate: &cycle}, InvoiceCurrency: "USD"}
	at := cycle.Add(time.Minute)
	chargeBuild(t, bill, row, at, false)
	if len(bill.Items) != 0 {
		t.Fatalf("billed in the month after it: %+v", bill.Items)
	}
	bc := billingapi.BillingContext{At: at, CycleStart: cycle}
	brs, err := NewSandboxProvider().GetBillingInformation(t.Context(), bc, row)
	if err != nil || !pricing.ChargedUpTo(bill, pricing.FromAPIResources(brs), pricing.TimeUnitMinute, at) {
		t.Fatalf("something is left to charge: %v %v", brs, err)
	}
	row.Data["status"], row.Data["endedAt"] = "DELETED", row.Data["verifiedThrough"]
	if brs, err = NewSandboxProvider().GetBillingInformation(t.Context(), bc, row); err != nil || len(brs) != 0 {
		t.Fatalf("an ended build of the month before: %v %v", brs, err)
	}
}

func TestFunctionBuildFreeAndDelayedEvidence(t *testing.T) {
	start := time.Date(2026, 10, 1, 12, 3, 40, 0, time.UTC)
	cycle := start.Truncate(24 * time.Hour)
	bill := &pricing.Bill{BillingCycle: &pricing.BillBillingCycle{StartDate: &cycle}, InvoiceCurrency: "USD"}
	row := buildUsageRow(start, time.Minute)
	chargeBuild(t, bill, row, start.Add(time.Hour), true)
	chargeBuild(t, bill, row, start.Add(2*time.Hour), false)
	if len(bill.Items) != 1 || !bill.Items[0].NetAmount.IsZero() {
		t.Fatal("zero rate was billed retroactively")
	}
	row.Data["verifiedThrough"] = start.Add(3 * time.Minute).Format(time.RFC3339)
	chargeBuild(t, bill, row, start.Add(3*time.Hour), false)
	if bill.Items[0].NetAmount.String() != "0.00356" {
		t.Fatal(bill.Items)
	}
	row.Data["attemptId"] = strings.Repeat("b", 24)
	row.ExternalID = "build-" + str(row.Data["attemptId"])
	chargeBuild(t, bill, row, start.Add(4*time.Hour), false)
	if len(bill.Items) != 2 || bill.Items[1].NetAmount.String() != "0.00534" {
		t.Fatal("distinct retry was not billed independently", bill.Items)
	}
}

func chargeBuild(t *testing.T, bill *pricing.Bill, row *cloud.CloudResource, at time.Time, free bool) {
	t.Helper()
	at = at.Truncate(time.Minute)
	brs, err := NewSandboxProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{At: at, CycleStart: *bill.BillingCycle.StartDate}, row)
	if err != nil || len(brs) != 1 {
		t.Fatal(err, brs)
	}
	stampResourceValues(brs, row)
	if brs[0].DeletedAt == nil || brs[0].ChargeFrom == nil || brs[0].Values["service_id"] != "sb" {
		t.Fatal(brs[0])
	}
	for _, unit := range []string{pricing.TimeUnitHour, pricing.TimeUnitMonth, pricing.TimeUnitMinute} {
		cpu, ram := "0.00142", "0.00018"
		if free {
			cpu, ram = "0", "0"
		}
		rules := []pricing.PricePlanRule{minuteRule("vcpus", cpu), minuteRule("ram_gb", ram)}
		for i := range rules {
			rules[i].ResourceType = "sandbox"
			rules[i].TimeUnit = unit
		}
		rc := pricing.RatingContext{TimeUnit: unit, CycleTimestamp: at}
		if err := pricing.ChargeResource(pricing.NewEngine(nil), rc, pricing.BillingContext{}, bill, rules, pricing.FromAPIResource(brs[0])); err != nil {
			t.Fatal(err)
		}
	}
}
