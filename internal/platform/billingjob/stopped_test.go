package billingjob

import (
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// A build is known to have run only up to its last finished step. The project is down from 10:00:40 to 10:04:50, while the
// next step pulls its image: once that step is seen, the minutes the project was down are not billed.
func TestBuildAcrossASuspensionIsNotBilledForIt(t *testing.T) {
	day := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	at := func(m, s int) time.Time { return day.Add(time.Duration(m)*time.Minute + time.Duration(s)*time.Second) }
	cycle := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	price := decimal.NewFromInt(1)
	rule := pricing.PricePlanRule{ID: "r", PricePlanID: "pp", TimeUnit: pricing.TimeUnitMinute, ResourceType: "sandbox",
		Prices: []pricing.PricePlanRulePrice{{AttributeName: "vcpus", Tiers: []pricing.PriceTier{{Value: &price}}}}}
	for _, tc := range []struct {
		status string
		want   int64
	}{
		{"RUNNING", 3}, // 10:00, then 10:04 and 10:05
		{"DELETED", 1}, // its end is an end
	} {
		id, created, stop := strings.Repeat("a", 24), at(-1, 0), at(0, 40)
		bill := &pricing.Bill{BillingCycle: &pricing.BillBillingCycle{StartDate: &cycle}, InvoiceCurrency: "USD"}
		for m := 1; m <= 6; m++ {
			cutoff, seen := at(m, 0), at(0, 20)
			if m >= 5 && tc.status == "RUNNING" {
				seen = at(m, 20)
			}
			row := &cloud.CloudResource{ID: "row", Type: cloud.TypeSandbox, ServiceID: "sb", ProjectID: "p", ExternalID: "build-" + id, CreatedAt: &created,
				Data: map[string]any{"kind": "function-build", "attemptId": id, "status": tc.status, "cpu": 1, "memoryGiB": 2, "diskGiB": 10,
					"runningSince": at(0, 5).Format(time.RFC3339Nano), "verifiedThrough": seen.Format(time.RFC3339Nano)}}
			if tc.status == "DELETED" {
				row.Data["endedAt"] = seen.Format(time.RFC3339Nano)
			}
			brs, err := billingresource.NewSandboxProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{At: cutoff, CycleStart: cycle}, row)
			if err != nil || len(brs) != 1 {
				t.Fatal(brs, err)
			}
			if m <= 4 { // the passes at 10:01:30 to 10:04:30
				brs = held(brs, &stop, pricing.TimeUnitMinute, cycle, cutoff)
			}
			for _, res := range pricing.FromAPIResources(brs) {
				rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitMinute, CycleTimestamp: cutoff}
				if err := pricing.ChargeResource(pricing.NewEngine(nil), rc, pricing.BillingContext{}, bill, []pricing.PricePlanRule{rule}, res); err != nil {
					t.Fatal(err)
				}
			}
		}
		if len(bill.Items) != 1 || *bill.Items[0].TimeUnits.Minute != tc.want {
			t.Errorf("%s: billed %d minutes, want %d", tc.status, *bill.Items[0].TimeUnits.Minute, tc.want)
		}
	}
}
