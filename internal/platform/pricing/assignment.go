package pricing

import (
	"slices"
	"time"

	"github.com/shopspring/decimal"
)

// RuleStart is the first clock unit fully inside this assignment. Never round a new
// hour back over minutes that were already charged. A month fee and a month-to-date
// usage total have no meter at the switch; neither is apportioned from today's value.
func (r PricePlanRule) RuleStart() time.Time {
	t := r.AssignedSince.UTC()
	if t.IsZero() {
		return t
	}
	unit := time.Minute
	switch {
	case r.TimeUnit == TimeUnitMonth || applyOverwriteTotal(r):
		start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		if start.Equal(t) {
			return t
		}
		return start.AddDate(0, 1, 0)
	case r.TimeUnit == TimeUnitHour:
		unit = time.Hour
	}
	if floor := t.Truncate(unit); floor.Before(t) {
		return floor.Add(unit)
	}
	return t
}

// assignmentSegments visits each interval with the rules that covered it. Each segment
// uses the item's normal cap, unit counters and watermark, not one counter per rule.
// In particular two overlapping plans share one hour of headroom, not two hours.
func assignmentSegments(results []PricePlanRuleResult, end time.Time, visit func(from, until time.Time, rates []PricePlanRuleResult)) {
	var boundaries []time.Time
	for _, r := range results {
		if start := r.PricePlanRule.RuleStart(); !start.IsZero() && start.Before(end) {
			boundaries = append(boundaries, start)
		}
	}
	slices.SortFunc(boundaries, time.Time.Compare)
	boundaries = slices.CompactFunc(boundaries, time.Time.Equal)
	from := time.Time{}
	for _, until := range append(boundaries, end) {
		var active []PricePlanRuleResult
		for _, r := range results {
			if !r.PricePlanRule.RuleStart().After(from) {
				active = append(active, r)
			}
		}
		if len(active) != 0 {
			visit(from, until, active)
		}
		from = until
	}
}

func HasAssignmentStart(results []PricePlanRuleResult) bool {
	return slices.ContainsFunc(results, func(r PricePlanRuleResult) bool { return !r.PricePlanRule.AssignedSince.IsZero() })
}

// ProjectAssignedAccrual rates the same segments on a private copy of the item. A fresh item
// without a creation date starts at the current unit, as in the ordinary forecast. A usage total
// is held at the recorded amount: no projection invents future usage or reprices the past.
func (bill *Bill) ProjectAssignedAccrual(bc BillingContext, unit string, rates []PricePlanRuleResult, item *BillItem, res *BillingResource, now, end time.Time) (decimal.Decimal, bool) {
	if unit == TimeUnitMonth {
		active := slices.DeleteFunc(slices.Clone(rates), func(r PricePlanRuleResult) bool { return !r.PricePlanRule.RuleStart().Before(end) })
		if !end.After(now) {
			return decimal.Zero, false
		}
		return ProjectedAccrual(bc, unit, active, item, 1, false)
	}
	duration := time.Hour
	if unit == TimeUnitMinute {
		duration = time.Minute
	}
	start := now.UTC().Truncate(duration)
	if created := getLastRateTime(bill, res); created != nil {
		start = *created
	}
	times := BillItemTimeUnits{Hour: ptr64(0), Minute: ptr64(0), Month: ptr64(0), HourLastRateTime: &start, MinuteLastRateTime: &start}
	copyItem := BillItem{ResourceType: res.ResourceType}
	if item != nil {
		copyItem = *item
		copyItem.AppliedPricePlanRules = slices.Clone(item.AppliedPricePlanRules)
		for i, a := range copyItem.AppliedPricePlanRules {
			copyItem.AppliedPricePlanRules[i].AppliedAmounts = slices.Clone(a.AppliedAmounts)
		}
		if it := item.TimeUnits; it != nil {
			times.Minute, times.Hour, times.Month = ptr64(item.chargedUnits(TimeUnitMinute)), ptr64(item.chargedUnits(TimeUnitHour)), ptr64(item.chargedUnits(TimeUnitMonth))
			if it.HourLastRateTime != nil {
				times.HourLastRateTime = it.HourLastRateTime
			}
			if it.MinuteLastRateTime != nil {
				times.MinuteLastRateTime = it.MinuteLastRateTime
			}
		}
	}
	copyItem.TimeUnits = &times
	held := false
	rates = slices.Clone(rates)
	for i, r := range rates {
		if !applyOverwriteTotal(r.PricePlanRule) {
			continue
		}
		stored := findAppliedRule(&copyItem, r.PricePlanRule.ID)
		rates[i].Amounts = slices.Clone(r.Amounts)
		for j, a := range rates[i].Amounts {
			held = held || !a.NetAmount.IsZero()
			rates[i].Amounts[j].NetAmount = decimal.Zero
			if stored != nil {
				if prev := findAppliedAmount(stored, a.AttributeName); prev != nil {
					rates[i].Amounts[j].NetAmount = prev.NetAmount
				}
			}
		}
	}
	before := copyItem.NetAmount
	bill.rateAssigned(RatingContext{TimeUnit: unit, CycleTimestamp: end}, bc, res, rates, &copyItem)
	return copyItem.NetAmount.Sub(before), held
}

// rateAssigned updates a single item's cadence; no other cadence's watermark moves.
func (bill *Bill) rateAssigned(rc RatingContext, bc BillingContext, res *BillingResource, results []PricePlanRuleResult, item *BillItem) {
	if rc.TimeUnit == TimeUnitMonth {
		active := slices.DeleteFunc(slices.Clone(results), func(r PricePlanRuleResult) bool { return r.PricePlanRule.RuleStart().After(rc.CycleTimestamp) })
		if len(active) > 0 {
			bill.updateBillItems(rc, bc, res, active, item)
		}
		return
	}
	end := rc.CycleTimestamp
	if res.DeletedAt != nil && res.DeletedAt.Before(end) {
		end = *res.DeletedAt
	}
	assignmentSegments(results, end, func(from, until time.Time, active []PricePlanRuleResult) {
		last := item.TimeUnits.HourLastRateTime
		if rc.TimeUnit == TimeUnitMinute {
			last = item.TimeUnits.MinuteLastRateTime
		}
		if last != nil && !until.After(*last) {
			return
		}
		// Move the mark across unassigned time, but never invent a creation time for
		// an undated resource (its first ordinary charge counts just the latest unit).
		if !from.IsZero() && last != nil && from.After(*last) {
			rc.CycleTimestamp = from
			advanceWatermark(rc, item, res)
		}
		if last == nil && until.Before(end) {
			return
		}
		rc.CycleTimestamp = until
		bill.updateBillItems(rc, bc, res, active, item)
	})
}
