package pricing

import (
	"testing"
	"time"
)

func assignmentRate(id, unit, net string, from time.Time) PricePlanRuleResult {
	r := result(id, ApplyAddToTotal, amt("vcpus", net))
	r.PricePlanRule.TimeUnit, r.PricePlanRule.AssignedSince = unit, from
	return r
}

func TestAssignmentLegacyMinuteToHour(t *testing.T) {
	b := newIntervalBill(t) // legacy open bill: no newer cap flags or assignment metadata
	created := hms(0, 0, 0)
	res := billRes("fixed", nil)
	res.CreatedAt = &created
	b.charge(res, TimeUnitMinute, hms(10, 0, 0), []PricePlanRuleResult{assignmentRate("scoped", TimeUnitMinute, "0.01", time.Time{})})
	it := onlyItem(t, b.bill)
	if !it.NetAmount.Equal(mustDec("6")) || !it.TimeUnits.HourLastRateTime.Equal(created) {
		t.Fatal("invalid legacy fixture", it)
	}
	rates := []PricePlanRuleResult{assignmentRate("public", TimeUnitHour, "1", hms(10, 0, 0))}
	for _, h := range []int{9, 10, 11, 11} {
		b.charge(res, TimeUnitHour, hms(h, 0, 0), rates)
	}
	if !it.NetAmount.Equal(mustDec("7")) || *it.TimeUnits.Hour != 1 || *it.TimeUnits.Minute != 600 {
		t.Fatalf("got %v", it)
	}
}

func TestAssignmentOverlappingRates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		end   time.Time
		want  string
		hours int64
	}{
		{"missed passes", 720, hms(14, 0, 0), "18", 4}, // A:4x1, B:3x2, C:2x4
		{"same cap", 3, hms(14, 0, 0), "11", 3},        // A:3x1, B:2x2, C:1x4
		{"deleted before C starts", 720, hms(11, 45, 0), "4", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newIntervalBill(t)
			b.bill.PlanRates = true
			b.bc.TimeUnitLimits = map[string]int{TimeUnitHour: tc.limit}
			created := hms(10, 0, 0)
			res := billRes("r", nil)
			res.CreatedAt = &created
			res.DeletedAt = &tc.end
			rates := []PricePlanRuleResult{assignmentRate("C", TimeUnitHour, "4", hms(11, 0, 1)), assignmentRate("A", TimeUnitHour, "1", time.Time{}), assignmentRate("B", TimeUnitHour, "2", hms(11, 0, 0))}
			projected, _ := b.bill.ProjectAssignedAccrual(b.bc, TimeUnitHour, rates, nil, res, hms(12, 0, 0), tc.end)
			for range 2 {
				b.charge(res, TimeUnitHour, hms(14, 0, 0), rates)
			}
			it := onlyItem(t, b.bill)
			if !it.NetAmount.Equal(mustDec(tc.want)) || !projected.Equal(it.NetAmount) || *it.TimeUnits.Hour != tc.hours {
				t.Fatalf("charge %s forecast %s hours %d, want %s/%d", it.NetAmount, projected, *it.TimeUnits.Hour, tc.want, tc.hours)
			}
		})
	}
}

func TestAssignmentLeavesMonthAndUsagePolicyUnchanged(t *testing.T) {
	for _, unit := range []string{TimeUnitMonth, TimeUnitHour} {
		b := newIntervalBill(t)
		res := interval(hms(10, 0, 0))
		r := assignmentRate("plan", unit, "1000", hms(11, 0, 0))
		if unit == TimeUnitHour {
			r.PricePlanRule.ApplyMethod = ApplyOverwriteTotal
		}
		b.charge(res, unit, hms(23, 0, 0), []PricePlanRuleResult{r})
		if !onlyItem(t, b.bill).NetAmount.Equal(mustDec("1000")) {
			t.Fatal("changed original non-interval policy")
		}
	}
}
