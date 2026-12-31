package billing

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

func TestVaultPriceOnDefaultPublicPlan(t *testing.T) {
	// The profile default and seeded plan record neither start clock.
	cfg := PricePlanConfiguration{PricePlanIDs: []string{}, IncludePublicPricePlans: true}
	profile := BillingProfile{PricePlanConfig: &cfg}
	plans := []pricing.PricePlan{{ID: "public", Enabled: true, AccessMode: pricing.AccessPublic}}
	var rules []pricing.PricePlanRule
	if err := json.Unmarshal([]byte(`[{
		"id":"vault-rate","pricePlanId":"public","resourceType":"vault","timeUnit":"hour","applyMethod":"ADD_TO_TOTAL",
		"prices":[{"attributeName":"secret_count","tiers":[{"value":"0.000547945"}]},
		          {"attributeName":"key_count","tiers":[{"value":"0.001369863"}]}]
	}]`), &rules); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, time.December, 31, 12, 0, 0, 0, time.UTC)
	rule, tariff := profile.VaultPrice(plans, rules, at)
	if rule == nil || tariff == "" {
		t.Fatal("the default profile could not use the seeded public plan's Vault rate")
	}

	// Restarting either clock must not match receipts from the legacy period.
	later := at.Add(time.Hour)
	plans[0].ActiveSince = later
	if rule, next := profile.VaultPrice(plans, rules, later); rule == nil || next == "" || next == tariff {
		t.Fatal("reactivating the public plan did not start a new tariff")
	}
	plans[0].ActiveSince = time.Time{}
	cfg = cfg.AssignPlans([]string{"scoped"}, false, at)
	cfg = cfg.AssignPlans([]string{"scoped"}, true, later)
	if rule, next := profile.VaultPrice(plans, rules, later); rule == nil || next == "" || next == tariff {
		t.Fatal("restoring public inclusion did not start a new tariff")
	}
}
