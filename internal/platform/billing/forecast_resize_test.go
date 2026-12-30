package billing

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

func TestForecastResizeRule(t *testing.T) {
	old, newer := openBill(), openBill()
	newer.ID, newer.ResizeRates = "b2", true
	bills := []pricing.Bill{newer, old}
	open, _ := openBillItems(bills, fcMonthStart, fcMonthEnd)
	if open.ResizeRates {
		t.Error("the oldest open bill still uses the old cap")
	}
	next, _ := openBillItems(bills, fcMonthEnd, fcMonthEnd.AddDate(0, 1, 0))
	if !next.ResizeRates || !next.PlanRates {
		t.Error("the coming month must use the new rule")
	}
}

// A floating IP does not resize. Changing the plan after 240 hours at 1
// leaves the item above a whole month at 0.30; this must not freeze it.
func TestPlanRateChange(t *testing.T) {
	for _, unit := range []string{pricing.TimeUnitHour, pricing.TimeUnitMinute} {
		t.Run(unit, func(t *testing.T) {
			step := time.Hour
			if unit == pricing.TimeUnitMinute {
				step = time.Minute
			}
			bc := pricing.BillingContext{TimeUnitLimits: map[string]int{unit: 720}}
			r := &pricing.BillingResource{ResourceID: "ip", ResourceType: "floating_ip", CreatedAt: &fcMonthStart}
			for _, current := range []bool{false, true} {
				b := openBill()
				b.ResizeRates, b.ScopedRates, b.PlanRates = true, true, current
				charge := func(rate ForecastRate, units int) {
					at := fcMonthStart.Add(time.Duration(units) * step)
					rc := pricing.RatingContext{TimeUnit: unit, CycleTimestamp: at}
					for range 2 {
						pricing.SaveChargingToBill(rc, bc, &b, r, rate.Results, at)
					}
				}
				first, cheaper := hourRate("public", "1"), hourRate("scoped", "0.30")
				for _, rate := range []*ForecastRate{&first, &cheaper} {
					rate.TimeUnit, rate.Results[0].PricePlanRule.TimeUnit = unit, unit
				}
				charge(first, 240)
				in := ForecastInput{Billing: bc, Resources: []ForecastResource{{ResourceID: r.ResourceID, ResourceType: r.ResourceType, Rates: []ForecastRate{cheaper}}}}
				f := ProjectMonthEnd([]pricing.Bill{b}, in, fcMonthStart.Add(240*step))
				charge(cheaper, 241)
				if !current {
					decEq(t, "legacy forecast", f.Projected, "0")
					decEq(t, "legacy charge", b.CalculateTotalAmount(), "240")
					continue
				}
				decEq(t, "forecast", f.Projected, "144")
				decEq(t, "first cheaper unit", b.CalculateTotalAmount(), "240.30")
				charge(cheaper, 480)
				charge(first, 721)
				decEq(t, "return to public price, capped at 720 units", b.CalculateTotalAmount(), "552")
			}
		})
	}
}

func TestResizeRates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rates []string
		want  string
	}{
		{"down", []string{"3", "1"}, "1440"},
		{"up", []string{"1", "3"}, "1440"},
		{"down then up", []string{"3", "1", "3"}, "1680"},
		{"partial cap", []string{"2", "1", "1"}, "960"},
	} {
		for _, unit := range []string{pricing.TimeUnitHour, pricing.TimeUnitMinute} {
			t.Run(tc.name+"/"+unit, func(t *testing.T) {
				b := openBill()
				b.ResizeRates = true
				r := &pricing.BillingResource{ResourceID: "disk", ResourceType: "volume", CreatedAt: &fcMonthStart}
				step := time.Hour
				if unit == pricing.TimeUnitMinute {
					step = time.Minute
				}
				bc := pricing.BillingContext{TimeUnitLimits: map[string]int{unit: 720}}
				at := fcMonthStart
				for i, price := range tc.rates {
					rate := hourRate("size", price)
					rate.TimeUnit, rate.Results[0].PricePlanRule.TimeUnit = unit, unit
					if i == len(tc.rates)-1 {
						in := ForecastInput{Billing: bc, Resources: []ForecastResource{{ResourceID: r.ResourceID, ResourceType: r.ResourceType, Rates: []ForecastRate{rate}}}}
						f := ProjectMonthEnd([]pricing.Bill{b}, in, at)
						decEq(t, "forecast", b.CalculateTotalAmount().Add(f.Projected), tc.want)
					}
					at = at.Add(time.Duration(720/len(tc.rates)) * step)
					rc := pricing.RatingContext{TimeUnit: unit, CycleTimestamp: at}
					for range 2 { // replay every pass, including the smaller size
						pricing.SaveChargingToBill(rc, bc, &b, r, rate.Results, at)
					}
				}
				decEq(t, "charged", b.CalculateTotalAmount(), tc.want)
			})
		}
	}
}

// At 720 hours the rounded unit price gives exactly 4.5 cents. The unrounded
// cap is just below it. A bill with no resize must still round to four cents.
func TestResizeRatesUnchangedPrice(t *testing.T) {
	for _, month := range []time.Month{time.February, time.November, time.December} {
		t.Run(month.String(), func(t *testing.T) {
			start := time.Date(2026, month, 1, 0, 0, 0, 0, time.UTC)
			mid, end := start.Add(360*time.Hour), start.AddDate(0, 1, 0)
			rate := hourRate("size", "0.000062499999999999")
			r := &pricing.BillingResource{ResourceID: "disk", ResourceType: "volume", CreatedAt: &start}
			in := ForecastInput{Resources: []ForecastResource{{ResourceID: r.ResourceID, ResourceType: r.ResourceType, Rates: []ForecastRate{rate}}}}
			for _, marked := range []bool{false, true} {
				b := pricing.Bill{Status: pricing.BillStatusOpen, ResizeRates: marked, BillingCycle: &pricing.BillBillingCycle{StartDate: &start, EndDate: &end}}
				for _, at := range []time.Time{mid, end, end} {
					pricing.SaveChargingToBill(pricing.RatingContext{TimeUnit: rate.TimeUnit, CycleTimestamp: at}, in.Billing, &b, r, rate.Results, at)
					if at == mid {
						f := ProjectMonthEnd([]pricing.Bill{b}, in, at)
						decEq(t, "forecast", b.CalculateTotalAmount().Add(f.Projected).Round(2), "0.04")
					}
				}
				decEq(t, "charged", b.CalculateTotalAmount().Round(2), "0.04")
				if got, want := *b.Items[0].TimeUnits.Hour, min(int64(end.Sub(start)/time.Hour), 720); got != want {
					t.Errorf("charged %d hours, want %d", got, want)
				}
			}
		})
	}
}
