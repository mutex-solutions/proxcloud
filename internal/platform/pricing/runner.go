package pricing

import "strings"

// rateRunner accepts one explicit minute rule covering both total attributes.
// Generic existence, hourly, accumulating, partial, or overlapping rules
// cannot silently become a runner price. Do not invent a site/currency rate.
func rateRunner(eng *Engine, rc RatingContext, bill *Bill, rules []PricePlanRule, res *BillingResource) error {
	if rc.TimeUnit != TimeUnitMinute || bill.Status != BillStatusOpen || bill.BillingCycle == nil || bill.BillingCycle.StartDate == nil || bill.BillingCycle.EndDate == nil ||
		res.NotEligibleForBilling || res.DeletedAt == nil || res.CreatedAt == nil || !res.CreatedAt.Equal(*res.DeletedAt) || res.CreatedAt.After(rc.CycleTimestamp) ||
		res.CreatedAt.Before(*bill.BillingCycle.StartDate) || !res.CreatedAt.Before(*bill.BillingCycle.EndDate) {
		return nil
	}
	for _, item := range bill.Items {
		if item.ResourceID == res.ResourceID && item.ResourceType == res.ResourceType {
			return nil // a proven job is priced once, including a configured free rate
		}
	}
	var rate *PricePlanRule
	for i := range rules {
		r := &rules[i]
		if !strings.EqualFold(r.ResourceType, "runner") || !strings.EqualFold(r.TimeUnit, TimeUnitMinute) || r.AssignedSince.After(*res.CreatedAt) {
			continue
		}
		matches, err := eng.applyFilters(*r, res)
		if err != nil {
			return nil // ambiguous eligibility cannot authorize a charge
		}
		if !matches {
			continue
		}
		if rate != nil || !runnerRate(*r) {
			return nil
		}
		rate = r
	}
	if rate == nil {
		return nil
	}
	result, err := eng.At(rc.CycleTimestamp).ApplyPricePlanRules([]PricePlanRule{*rate}, res, rc.TimeUnit)
	if err != nil || len(result) != 1 || len(result[0].Amounts) != 2 {
		return err
	}
	for _, amount := range result[0].Amounts {
		if !amount.AttributeValue.IsPositive() || amount.NetAmount.IsNegative() {
			return nil
		}
	}
	// Assignment was checked against this job's original archive time above;
	// do not segment or prorate an already measured usage total.
	// Do not let time-unit limits, caps or watermarks alter this measured
	// total, including zero-price evidence, which must stay settled.
	item := BillItem{Name: getBillItemName(res), ProjectID: res.ProjectID, ResourceID: res.ResourceID,
		ResourceType: res.ResourceType, Currency: bill.InvoiceCurrency, Metadata: res.Values,
		CreatedAt: &rc.CycleTimestamp, UpdatedAt: &rc.CycleTimestamp,
		TimeUnits: &BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), Month: ptr64(0)},
	}
	createAppliedPricePlanRule(&item, rc.TimeUnit, result[0], rate.ID, 0)
	item.NetAmount = calculateBillItemAppliedAmounts(&item)
	bill.Items = append(bill.Items, item)
	return nil
}

func runnerRate(r PricePlanRule) bool {
	if r.ID == "" || r.ApplyMethod != ApplyOverwriteTotal || len(r.Prices) != 2 || len(r.Modifiers) != 0 {
		return false
	}
	seen := map[string]bool{}
	for _, p := range r.Prices {
		if (p.AttributeName != "vcpu_minutes" && p.AttributeName != "gib_minutes") || seen[p.AttributeName] || len(p.Tiers) != 1 {
			return false
		}
		t := p.Tiers[0]
		if t.From != nil || t.To != nil || t.Value == nil || t.Value.IsNegative() {
			return false
		}
		seen[p.AttributeName] = true
	}
	return true
}
