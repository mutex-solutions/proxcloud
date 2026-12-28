package pricing_test

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/deploy/seed"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// The autoscale fee matches every engine. With autoscale off it prices no units,
// so it must not waive the hours before the operator adds the MySQL rule.
func TestSeedMissingDatabasePrice(t *testing.T) {
	var card struct{ Rules []pricing.PricePlanRule }
	if err := json.Unmarshal(seed.PricePlan, &card); err != nil {
		t.Fatal(err)
	}
	withoutMySQL := slices.DeleteFunc(slices.Clone(card.Rules), func(r pricing.PricePlanRule) bool {
		return r.ResourceType == "database_cluster" && slices.ContainsFunc(r.Filters, func(f pricing.PricePlanRuleFilter) bool {
			return f.AttributeName == "engine" && f.Value == "mysql"
		})
	})
	out, err := billingresource.NewDatabaseClusterProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{}, &cloud.CloudResource{
		ID: "db", Data: map[string]any{"database": map[string]any{"engine": "mysql", "endpoint": "ready", "replicas": 1, "cpu": 2, "memory_gib": 4, "storage_gib": 20}},
	})
	if err != nil || len(out) != 1 {
		t.Fatalf("database resource: %v, %v", out, err)
	}
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	res := pricing.FromAPIResource(out[0])
	res.CreatedAt = &start
	eng := pricing.NewEngine(nil)
	bill := &pricing.Bill{ResizeRates: true, ScopedRates: true, BillingCycle: &pricing.BillBillingCycle{StartDate: &start}}
	for h := 1; h <= 4; h++ {
		rules := withoutMySQL
		if h == 4 {
			rules = card.Rules
		}
		rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitHour, CycleTimestamp: start.Add(time.Duration(h) * time.Hour)}
		if err := pricing.ChargeResource(eng, rc, pricing.BillingContext{}, bill, rules, res); err != nil {
			t.Fatal(err)
		}
	}
	item := bill.Items[0]
	if *item.TimeUnits.Hour != 4 || item.NetAmount.String() != "0.286608" {
		t.Fatalf("billed %d hours for %s, want 4 at 0.071652 = 0.286608", *item.TimeUnits.Hour, item.NetAmount)
	}
}
