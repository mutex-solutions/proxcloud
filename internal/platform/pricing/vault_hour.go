package pricing

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const (
	VaultType       = "vault"
	VaultSecretAttr = "secret_count"
	VaultKeyAttr    = "key_count"
)

// VaultTariff chooses a single flat hourly rule from already-selected plans.
// A scoped plan requires an entry in starts; a zero clock means its start is
// unknown. Only matching observations can prove a billable hour.
// Decline both partial and overlapping rates, including generic existence.
func VaultTariff(plans []PricePlan, rules []PricePlanRule, starts map[string]time.Time, latest time.Time) (*PricePlanRule, string) {
	var result *PricePlanRule
	for i := range rules {
		r := &rules[i]
		if !strings.EqualFold(r.ResourceType, VaultType) || !strings.EqualFold(r.TimeUnit, TimeUnitHour) {
			continue
		}
		if result != nil || !validVaultRule(*r) {
			return nil, ""
		}
		result = r
	}
	if result == nil {
		return nil, ""
	}
	for _, p := range plans {
		if p.ID != result.PricePlanID || !p.Enabled {
			continue
		}
		start, assigned := starts[p.ID]
		switch p.AccessMode {
		case AccessPublic:
			start = starts[""]
		case AccessScoped:
			if !assigned {
				return nil, ""
			}
		default:
			return nil, ""
		}
		if start.After(latest) || p.ActiveSince.After(latest) {
			return nil, ""
		}
		// Include both uninterrupted clocks so remove/re-add with exactly the
		// same rule cannot bridge an unassigned period or reprice an hour.
		body, err := json.Marshal(struct {
			Rule              PricePlanRule
			Assigned, Enabled time.Time
		}{*result, start.UTC(), p.ActiveSince.UTC()})
		if err != nil {
			return nil, ""
		}
		return result, fmt.Sprintf("%x", sha256.Sum256(body))
	}
	return nil, ""
}

func validVaultRule(r PricePlanRule) bool {
	if r.ID == "" || r.PricePlanID == "" || r.ResourceType != VaultType || r.TimeUnit != TimeUnitHour ||
		r.ApplyMethod != ApplyAddToTotal || len(r.Prices) != 2 || len(r.Filters) != 0 || len(r.Modifiers) != 0 {
		return false
	}
	used := map[string]bool{}
	for _, p := range r.Prices {
		if (p.AttributeName != VaultSecretAttr && p.AttributeName != VaultKeyAttr) || used[p.AttributeName] || len(p.Tiers) != 1 {
			return false
		}
		t := p.Tiers[0]
		if t.From != nil || t.To != nil || t.Value == nil || t.Value.IsNegative() {
			return false
		}
		used[p.AttributeName] = true
	}
	return true
}

func rateVaultHour(eng *Engine, rc RatingContext, bill *Bill, rules []PricePlanRule, res *BillingResource) error {
	if rc.TimeUnit != TimeUnitHour || bill.Status != BillStatusOpen || res.NotEligibleForBilling || res.CreatedAt == nil || res.DeletedAt == nil ||
		!res.CreatedAt.Equal(res.CreatedAt.UTC().Truncate(time.Hour)) || !res.DeletedAt.Equal(res.CreatedAt.Add(time.Hour)) || res.DeletedAt.After(rc.CycleTimestamp) ||
		bill.BillingCycle == nil || bill.BillingCycle.StartDate == nil || bill.BillingCycle.EndDate == nil || res.CreatedAt.Before(*bill.BillingCycle.StartDate) || res.DeletedAt.After(*bill.BillingCycle.EndDate) {
		return nil
	}
	if len(rules) != 1 || !validVaultRule(rules[0]) || rules[0].AssignedSince.After(*res.CreatedAt) {
		return nil
	}
	for _, attr := range []struct {
		name string
		max  int64
	}{{VaultSecretAttr, 100}, {VaultKeyAttr, 10}} {
		n, ok := toDecimal(res.Values[attr.name])
		if !ok || n.IsNegative() || n.GreaterThan(decimal.NewFromInt(attr.max)) || !n.Equal(n.Truncate(0)) {
			return nil
		}
	}
	results, err := eng.At(rc.CycleTimestamp).ApplyPricePlanRules(rules, res, TimeUnitHour)
	if err != nil || len(results) != 1 || len(results[0].Amounts) != 2 {
		return err
	}
	if !hasPricedQuantity(results) {
		return nil // a verified zero interval does not create a bill item
	}
	service, _ := res.Values["service_id"].(string)
	if service == "" || res.ProjectID == "" || res.ResourceID != fmt.Sprintf("vault-hour:%s:%s:%d", res.ProjectID, service, res.CreatedAt.Unix()) {
		return nil
	}
	// One monthly line per project+service prevents per-hour cent rounding.
	// A bounded bitmap records every applied UTC hour independent of retry
	// order; hours arrive out of order and need no cumulative watermark.
	hour := int(res.CreatedAt.Sub(*bill.BillingCycle.StartDate) / time.Hour)
	if hour < 0 || hour >= 744 {
		return nil
	}
	id := "vault-month:" + res.ProjectID + ":" + service
	var item *BillItem
	var hours [744]byte
	for i := range hours {
		hours[i] = '0'
	}
	for i := range bill.Items {
		found := &bill.Items[i]
		if found.ResourceType == VaultType && found.ResourceID == id {
			seen, _ := found.Metadata["metered_hours"].(string)
			if len(seen) != len(hours) || found.ProjectID != res.ProjectID || found.Metadata["service_id"] != service {
				return nil // malformed prior item cannot authorize a second charge
			}
			for i := range len(seen) {
				if seen[i] != '0' && seen[i] != '1' {
					return nil
				}
			}
			copy(hours[:], seen)
			item = found
			break
		}
	}
	if hours[hour] != '0' {
		return nil
	}
	if item == nil {
		bill.Items = append(bill.Items, BillItem{Name: "Managed Vault", ResourceID: id, ProjectID: res.ProjectID, ResourceType: VaultType,
			Currency: bill.InvoiceCurrency, CreatedAt: &rc.CycleTimestamp, Metadata: map[string]any{"service_id": service, "region": res.Values["region"]}})
		item = &bill.Items[len(bill.Items)-1]
	}
	result := results[0]
	if applied := findAppliedRule(item, rules[0].ID); applied == nil {
		createAppliedPricePlanRule(item, TimeUnitHour, result, rules[0].ID, 1)
	} else {
		for _, a := range result.Amounts {
			p := findAppliedAmount(applied, a.AttributeName)
			if p == nil {
				return nil
			}
			prev, known := toDecimal(p.LastAttributeValue)
			if !known || prev.IsNegative() {
				return nil
			}
		}
		for _, a := range result.Amounts {
			p := findAppliedAmount(applied, a.AttributeName)
			prev, _ := toDecimal(p.LastAttributeValue)
			p.LastAttributeValue = prev.Add(a.AttributeValue)
			p.NetAmount = p.NetAmount.Add(round16(a.NetAmount))
		}
	}
	item.NetAmount = calculateBillItemAppliedAmounts(item)
	item.UpdatedAt = &rc.CycleTimestamp
	hours[hour] = '1'
	item.Metadata["metered_hours"] = string(hours[:])
	for _, attr := range []string{VaultSecretAttr, VaultKeyAttr} {
		total := decimal.Zero
		for i := range item.AppliedPricePlanRules {
			if a := findAppliedAmount(&item.AppliedPricePlanRules[i], attr); a != nil {
				q, _ := toDecimal(a.LastAttributeValue)
				total = total.Add(q)
			}
		}
		item.Metadata[attr+"_hours"] = total
	}
	return nil
}
