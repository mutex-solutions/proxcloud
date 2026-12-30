package pricing

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

func TestVaultExplicitHourlyTariff(t *testing.T) {
	from := time.Date(2026, time.November, 30, 23, 0, 0, 0, time.UTC)
	until := from.Add(time.Hour)
	start := time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC)
	old := from.Add(-2 * time.Hour)
	plan := PricePlan{ID: "plan", Enabled: true, AccessMode: AccessScoped, ActiveSince: old}
	secret := divDecimal128(decimal.RequireFromString("0.40"), decimal.NewFromInt(730))
	key := divDecimal128(decimal.NewFromInt(1), decimal.NewFromInt(730))
	rule := PricePlanRule{ID: "rule", PricePlanID: "plan", ResourceType: VaultType, TimeUnit: TimeUnitHour, ApplyMethod: ApplyAddToTotal,
		Prices: []PricePlanRulePrice{{AttributeName: VaultSecretAttr, Tiers: []PriceTier{{Value: &secret}}}, {AttributeName: VaultKeyAttr, Tiers: []PriceTier{{Value: &key}}}}}
	selected, tariff := VaultTariff([]PricePlan{plan}, []PricePlanRule{rule}, map[string]time.Time{"plan": old}, from)
	if selected == nil || len(tariff) != 64 {
		t.Fatalf("valid tariff denied: %v", selected)
	}
	for _, rules := range [][]PricePlanRule{nil, {rule, rule}, {{ID: "unsupported", ResourceType: VaultType, TimeUnit: TimeUnitHour}}} {
		if chosen, _ := VaultTariff([]PricePlan{plan}, rules, map[string]time.Time{"plan": old}, from); chosen != nil {
			t.Fatal("ambiguous or unsupported tariff selected")
		}
	}
	if chosen, _ := VaultTariff([]PricePlan{plan}, []PricePlanRule{rule}, nil, from); chosen != nil {
		t.Fatal("unassigned rate selected")
	}
	if _, changed := VaultTariff([]PricePlan{plan}, []PricePlanRule{rule}, map[string]time.Time{"plan": old.Add(time.Minute)}, from); tariff == changed {
		t.Fatal("changed assignment is the same tariff")
	}
	res := &BillingResource{ResourceID: fmt.Sprintf("vault-hour:project:service:%d", from.Unix()), ProjectID: "project", ResourceType: VaultType, CreatedAt: &from, DeletedAt: &until,
		BillingResourceType: &BillingResourceType{ResourceType: VaultType, Attributes: []ResourceAttribute{{Name: VaultSecretAttr, Type: "number"}, {Name: VaultKeyAttr, Type: "number"}}},
		Values:              map[string]any{VaultSecretAttr: 10, VaultKeyAttr: 2, "service_id": "service"}}
	b := &Bill{Status: BillStatusOpen, BillingCycle: &BillBillingCycle{StartDate: &start, EndDate: &until}}
	for i := 0; i < 2; i++ {
		if err := ChargeResource(NewEngine(nil), RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: until}, BillingContext{}, b, []PricePlanRule{rule}, res); err != nil {
			t.Fatal(err)
		}
	}
	if len(b.Items) != 1 || b.Items[0].NetAmount.Mul(decimal.NewFromInt(730)).Round(2).String() != "6" {
		t.Fatalf("wrong or duplicate charge: %+v", b.Items)
	}
	// A late prior hour adds to the same already-created monthly line.
	prior := *res
	earlier := from.Add(-time.Hour)
	prior.ResourceID, prior.CreatedAt, prior.DeletedAt = fmt.Sprintf("vault-hour:project:service:%d", earlier.Unix()), &earlier, &from
	if err := ChargeResource(NewEngine(nil), RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: until}, BillingContext{}, b, []PricePlanRule{rule}, &prior); err != nil {
		t.Fatal(err)
	}
	if len(b.Items) != 1 || b.Items[0].NetAmount.Round(6).String() != "0.016438" {
		t.Fatalf("late hour regressed total: %+v", b.Items)
	}
	body, err := json.Marshal(b.Items[0].Metadata)
	if err != nil || strings.Contains(string(body), `\u0000`) || strings.Count(b.Items[0].Metadata["metered_hours"].(string), "1") != 2 {
		t.Fatal("hour bits are not JSONB-safe or did not deduplicate")
	}
	ScaleUpItems(b)
	if b.Items[0].NetAmount.String() != "0.02" {
		t.Fatal("wrong invoice rounding")
	}
	b.Items, b.Status = nil, BillStatusSent
	if err := ChargeResource(NewEngine(nil), RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: until}, BillingContext{}, b, []PricePlanRule{rule}, res); err != nil || len(b.Items) != 0 {
		t.Fatal("issued bill changed")
	}
}
