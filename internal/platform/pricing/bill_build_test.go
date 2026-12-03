package pricing

import (
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

var billNow = time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)

func amt(name, net string) PricePlanRuleResultAmount {
	return PricePlanRuleResultAmount{AttributeName: name, NetAmount: mustDec(net), AttributeValue: mustDec("1")}
}

func result(ruleID, applyMethod string, amounts ...PricePlanRuleResultAmount) PricePlanRuleResult {
	return PricePlanRuleResult{PricePlanRule: PricePlanRule{ID: ruleID, ApplyMethod: applyMethod}, Amounts: amounts}
}

func billRes(id string, values map[string]any) *BillingResource {
	if values == nil {
		values = map[string]any{}
	}
	return &BillingResource{ResourceID: id, ResourceType: "compute", Values: values}
}

// existing item with all counters 0 and the given hour watermark.
func itemWith(tu *BillItemTimeUnits) BillItem {
	return BillItem{ResourceID: "r", ResourceType: "compute", NetAmount: decimal.Zero, TimeUnits: tu, AppliedPricePlanRules: []BillItemAppliedPricePlanRule{}}
}

func onlyItem(t *testing.T, bill *Bill) *BillItem {
	t.Helper()
	if len(bill.Items) != 1 {
		t.Fatalf("want 1 item, got %d", len(bill.Items))
	}
	return &bill.Items[0]
}

func TestSaveChargingNewItemHourly(t *testing.T) {
	bill := &Bill{InvoiceCurrency: "USD"} // no billing cycle, res has no createdAt → nil watermark → diff 1
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill,
		billRes("r", nil), []PricePlanRuleResult{result("rule1", "", amt("vcpu", "5"))}, billNow)
	it := onlyItem(t, bill)
	if !it.NetAmount.Equal(mustDec("5")) {
		t.Errorf("netAmount = %s, want 5", it.NetAmount)
	}
	if it.Name != "r" || it.Currency != "USD" {
		t.Errorf("name/currency = %s/%s", it.Name, it.Currency)
	}
	if *it.TimeUnits.Hour != 1 || it.TimeUnits.HourLastRateTime == nil || !it.TimeUnits.HourLastRateTime.Equal(billNow) {
		t.Errorf("hour counter/watermark wrong: %d %v", *it.TimeUnits.Hour, it.TimeUnits.HourLastRateTime)
	}
	if it.TimeUnits.MonthLastRateTime != nil {
		t.Error("MonthLastRateTime must start nil on a new item")
	}
	if len(it.AppliedPricePlanRules) != 1 || !it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount.Equal(mustDec("5")) {
		t.Errorf("applied amount wrong: %+v", it.AppliedPricePlanRules)
	}
}

func TestSaveChargingDisplayNameAndMetadata(t *testing.T) {
	bill := &Bill{InvoiceCurrency: "USD"}
	vals := map[string]any{"display_name": "web-1", "region": "eu"}
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill,
		billRes("r", vals), []PricePlanRuleResult{result("rule1", "", amt("vcpu", "5"))}, billNow)
	it := onlyItem(t, bill)
	if it.Name != "web-1" {
		t.Errorf("name = %s, want web-1", it.Name)
	}
	if it.Metadata["region"] != "eu" {
		t.Errorf("metadata not round-tripped: %v", it.Metadata)
	}
}

func TestSaveChargingNotEligible(t *testing.T) {
	bill := &Bill{InvoiceCurrency: "USD"}
	res := billRes("r", nil)
	res.NotEligibleForBilling = true
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill,
		res, []PricePlanRuleResult{result("rule1", "", amt("vcpu", "5"))}, billNow)
	it := onlyItem(t, bill)
	if !it.NetAmount.IsZero() || len(it.AppliedPricePlanRules) != 0 {
		t.Errorf("ineligible resource must not be charged: net=%s applied=%d", it.NetAmount, len(it.AppliedPricePlanRules))
	}
}

func TestSaveChargingCapGateFrozen(t *testing.T) {
	// item already at the cap → gate (cap > net) false → no mutation at all.
	tu := &BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(7), Month: ptr64(0)}
	hw := billNow.Add(-3 * time.Hour)
	tu.HourLastRateTime = &hw
	item := itemWith(tu)
	item.NetAmount = mustDec("3600") // == cap (720 * 5)
	item.Name = "frozen"
	bill := &Bill{InvoiceCurrency: "USD", Items: []BillItem{item}}
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill,
		billRes("r", nil), []PricePlanRuleResult{result("rule1", "", amt("vcpu", "5"))}, billNow)
	it := onlyItem(t, bill)
	if !it.NetAmount.Equal(mustDec("3600")) || *it.TimeUnits.Hour != 7 || it.Name != "frozen" || len(it.AppliedPricePlanRules) != 0 {
		t.Errorf("frozen item mutated: net=%s hour=%d name=%s applied=%d", it.NetAmount, *it.TimeUnits.Hour, it.Name, len(it.AppliedPricePlanRules))
	}
}

func TestSaveChargingCapClamp(t *testing.T) {
	// MONTH limit 1 → cap = 1 * 5 = 5; a rule whose accumulated calc would exceed 5 is clamped.
	// Force calc > cap by charging MONTH twice on the same ADD rule (diff always 1).
	bill := &Bill{InvoiceCurrency: "USD"}
	rc := RatingContext{TimeUnit: TimeUnitMonth, CycleTimestamp: billNow}
	res := billRes("r", nil)
	rule := []PricePlanRuleResult{result("rule1", "", amt("vcpu", "5"))}
	SaveChargingToBill(rc, BillingContext{}, bill, res, rule, billNow) // calc 5, cap 5 → net 5
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitMonth, CycleTimestamp: billNow.Add(48 * time.Hour)}, BillingContext{}, bill, res, rule, billNow)
	it := onlyItem(t, bill)
	// second charge: gate cap(5) > net(5)? false → frozen. So net stays 5 (cap clamp already bound it).
	if !it.NetAmount.Equal(mustDec("5")) {
		t.Errorf("net = %s, want clamped 5", it.NetAmount)
	}
}

func TestGetTimeUnitsDiff(t *testing.T) {
	rule := []PricePlanRuleResult{result("rule1", "", amt("vcpu", "5"))}
	run := func(tu *BillItemTimeUnits, rc RatingContext, res *BillingResource) *BillItem {
		item := itemWith(tu)
		bill := &Bill{InvoiceCurrency: "USD", Items: []BillItem{item}}
		SaveChargingToBill(rc, BillingContext{}, bill, res, rule, billNow)
		return &bill.Items[0]
	}
	t.Run("minute_elapsed_130", func(t *testing.T) {
		w := billNow.Add(-130 * time.Minute)
		it := run(&BillItemTimeUnits{Minute: ptr64(0), MinuteLastRateTime: &w, Hour: ptr64(0), Month: ptr64(0)},
			RatingContext{TimeUnit: TimeUnitMinute, CycleTimestamp: billNow}, billRes("r", nil))
		if *it.TimeUnits.Minute != 130 || !it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount.Equal(mustDec("650")) {
			t.Errorf("minute=%d applied=%s, want 130 / 650", *it.TimeUnits.Minute, it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount)
		}
	})
	t.Run("clamp_to_headroom", func(t *testing.T) {
		w := billNow.Add(-5 * time.Hour)
		it := run(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(719), HourLastRateTime: &w, Month: ptr64(0)},
			RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, billRes("r", nil))
		if *it.TimeUnits.Hour != 720 { // 719 + min(5, 720-719)=1
			t.Errorf("hour = %d, want 720", *it.TimeUnits.Hour)
		}
	})
	t.Run("negative_floored_at_zero", func(t *testing.T) {
		w := billNow.Add(2 * time.Hour) // watermark AFTER charge → no units, never a refund
		it := run(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(719), HourLastRateTime: &w, Month: ptr64(0)},
			RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, billRes("r", nil))
		if *it.TimeUnits.Hour != 719 || !it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount.IsZero() {
			t.Errorf("hour=%d applied=%s, want 719 / 0", *it.TimeUnits.Hour, it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount)
		}
	})
	t.Run("started_hour_counts", func(t *testing.T) {
		w := billNow.Add(-40 * time.Minute) // created 40 min ago: the first partial hour bills
		it := run(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), HourLastRateTime: &w, Month: ptr64(0)},
			RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, billRes("r", nil))
		if *it.TimeUnits.Hour != 1 {
			t.Errorf("hour = %d, want 1", *it.TimeUnits.Hour)
		}
	})
	t.Run("month_always_one", func(t *testing.T) {
		w := billNow.Add(-1000 * time.Hour)
		it := run(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), Month: ptr64(900), MonthLastRateTime: &w},
			RatingContext{TimeUnit: TimeUnitMonth, CycleTimestamp: billNow}, billRes("r", nil))
		if *it.TimeUnits.Month != 901 {
			t.Errorf("month = %d, want 901 (diff always 1)", *it.TimeUnits.Month)
		}
	})
	t.Run("deleted_at_overrides_charge_time", func(t *testing.T) {
		w := billNow.Add(-5 * time.Hour)
		res := billRes("r", nil)
		del := billNow.Add(-3 * time.Hour)
		res.DeletedAt = &del // chargeTime = -3h → elapsed (−3h − −5h)=2h → diff 2
		it := run(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), HourLastRateTime: &w, Month: ptr64(0)},
			RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, res)
		if *it.TimeUnits.Hour != 2 {
			t.Errorf("hour = %d, want 2 (deletedAt charge time)", *it.TimeUnits.Hour)
		}
	})
}

// A resource's whole life on an hourly rule: created 10:20, archived 12:50 → the clock hours
// 10, 11 and 12. Re-feeding the archived row afterwards changes nothing.
func TestPartialHoursLifecycle(t *testing.T) {
	day := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	cycle := day.AddDate(0, 0, -4)
	bill := &Bill{InvoiceCurrency: "USD", BillingCycle: &BillBillingCycle{StartDate: &cycle}}
	rule := []PricePlanRuleResult{result("rule1", ApplyAddToTotal, amt("vcpu", "5"))}
	res := billRes("r", nil)
	created := at(10, 20)
	res.CreatedAt = &created
	charge := func(ct time.Time, r *BillingResource) {
		SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: ct}, BillingContext{}, bill, r, rule, ct)
	}
	charge(at(11, 0), res)
	charge(at(12, 0), res)
	archived := *res
	deleted := at(12, 50)
	archived.DeletedAt = &deleted
	charge(at(13, 0), &archived)
	charge(at(14, 0), &archived)
	charge(at(15, 0), &archived)
	it := onlyItem(t, bill)
	if *it.TimeUnits.Hour != 3 || !it.NetAmount.Equal(mustDec("15")) {
		t.Errorf("hour=%d net=%s, want 3 / 15", *it.TimeUnits.Hour, it.NetAmount)
	}
}

// A usage total first rated long after the resource was created is stored bare: not multiplied by
// the hours elapsed. Later charges replace it.
func TestOverwriteTotalFirstChargeNotMultiplied(t *testing.T) {
	cycle := billNow.Add(-200 * time.Hour)
	bill := &Bill{InvoiceCurrency: "USD", BillingCycle: &BillBillingCycle{StartDate: &cycle}}
	res := billRes("r", nil)
	res.CreatedAt = &cycle
	rc := RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}
	SaveChargingToBill(rc, BillingContext{}, bill, res, []PricePlanRuleResult{result("t", ApplyOverwriteTotal, amt("mb", "2"))}, billNow)
	rc.CycleTimestamp = billNow.Add(time.Hour)
	SaveChargingToBill(rc, BillingContext{}, bill, res, []PricePlanRuleResult{result("t", ApplyOverwriteTotal, amt("mb", "3"))}, billNow)
	if it := onlyItem(t, bill); !it.NetAmount.Equal(mustDec("3")) {
		t.Errorf("net = %s, want 3", it.NetAmount)
	}
}

// A stale interval is written off: the watermark moves, nothing accrues, and the next eligible
// charge bills only what came after it. A plain ineligible resource keeps its watermark.
func TestSkipIntervalAdvancesWatermark(t *testing.T) {
	w := billNow.Add(-5 * time.Hour)
	item := itemWith(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), HourLastRateTime: &w, Month: ptr64(0)})
	bill := &Bill{InvoiceCurrency: "USD", Items: []BillItem{item}}
	rule := []PricePlanRuleResult{result("rule1", ApplyAddToTotal, amt("vcpu", "5"))}
	stale := billRes("r", nil)
	stale.NotEligibleForBilling, stale.SkipInterval = true, true
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill, stale, rule, billNow)
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow.Add(time.Hour)}, BillingContext{}, bill, billRes("r", nil), rule, billNow)
	if it := onlyItem(t, bill); *it.TimeUnits.Hour != 1 || !it.NetAmount.Equal(mustDec("5")) {
		t.Errorf("hour=%d net=%s, want 1 / 5 (the 5 stale hours written off)", *it.TimeUnits.Hour, it.NetAmount)
	}
}

func TestAccumulateAddToTotal(t *testing.T) {
	w := billNow.Add(-2 * time.Hour)
	item := itemWith(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), HourLastRateTime: &w, Month: ptr64(0)})
	bill := &Bill{InvoiceCurrency: "USD", Items: []BillItem{item}}
	rule := []PricePlanRuleResult{result("rule1", ApplyAddToTotal, amt("vcpu", "5"))}
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill, billRes("r", nil), rule, billNow)                    // diff 2 → 10
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow.Add(3 * time.Hour)}, BillingContext{}, bill, billRes("r", nil), rule, billNow) // diff 3 → +15
	it := onlyItem(t, bill)
	if !it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount.Equal(mustDec("25")) || !it.NetAmount.Equal(mustDec("25")) {
		t.Errorf("accumulated applied=%s net=%s, want 25", it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount, it.NetAmount)
	}
}

func TestOverwriteTotal(t *testing.T) {
	w := billNow.Add(-2 * time.Hour)
	item := itemWith(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), HourLastRateTime: &w, Month: ptr64(0)})
	bill := &Bill{InvoiceCurrency: "USD", Items: []BillItem{item}}
	rule := []PricePlanRuleResult{result("rule1", ApplyOverwriteTotal, amt("vcpu", "7"))}
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill, billRes("r", nil), rule, billNow)                    // create: 7*2=14
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow.Add(5 * time.Hour)}, BillingContext{}, bill, billRes("r", nil), rule, billNow) // overwrite: bare 7
	it := onlyItem(t, bill)
	if !it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount.Equal(mustDec("7")) {
		t.Errorf("overwrite applied = %s, want bare 7 (no ×diff, no add)", it.AppliedPricePlanRules[0].AppliedAmounts[0].NetAmount)
	}
}

func TestNewAttributeOnExistingRuleNoDiff(t *testing.T) {
	w := billNow.Add(-3 * time.Hour)
	item := itemWith(&BillItemTimeUnits{Minute: ptr64(0), Hour: ptr64(0), HourLastRateTime: &w, Month: ptr64(0)})
	bill := &Bill{InvoiceCurrency: "USD", Items: []BillItem{item}}
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow}, BillingContext{}, bill, billRes("r", nil),
		[]PricePlanRuleResult{result("rule1", ApplyAddToTotal, amt("vcpu", "5"))}, billNow) // diff 3 → vcpu 15
	SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: billNow.Add(2 * time.Hour)}, BillingContext{}, bill, billRes("r", nil),
		[]PricePlanRuleResult{result("rule1", ApplyAddToTotal, amt("vcpu", "5"), amt("storage", "9"))}, billNow) // diff 2: vcpu +10=25; storage NEW bare 9
	it := onlyItem(t, bill)
	amts := it.AppliedPricePlanRules[0].AppliedAmounts
	got := map[string]decimal.Decimal{}
	for _, a := range amts {
		got[a.AttributeName] = a.NetAmount
	}
	if !got["vcpu"].Equal(mustDec("25")) {
		t.Errorf("vcpu = %s, want accumulated 25", got["vcpu"])
	}
	if !got["storage"].Equal(mustDec("9")) {
		t.Errorf("storage = %s, want bare 9 (new attr, NO ×diff)", got["storage"])
	}
}

func TestScaleUpItems(t *testing.T) {
	bill := &Bill{Items: []BillItem{{NetAmount: mustDec("12.3456789012345678")}, {NetAmount: mustDec("0.005")}}}
	ScaleUpItems(bill)
	if !bill.Items[0].NetAmount.Equal(mustDec("12.35")) {
		t.Errorf("[0] = %s, want 12.35", bill.Items[0].NetAmount)
	}
	if !bill.Items[1].NetAmount.Equal(mustDec("0.01")) { // .005 half away from zero → .01
		t.Errorf("[1] = %s, want 0.01", bill.Items[1].NetAmount)
	}
}

// A resource type priced on two time units: each time unit is capped against its own rules (#596).
// The charge job runs the month and the hour pass every hour; over a whole 30-day month an hour rule
// of 0.064 and a month rule of 10 bill 10 + 720 × 0.064 = 56.08, in either order. A month rule above
// a month of hours (100) does not stop the hours either.
func TestTwoTimeUnitsEachCappedOnTheirOwnRules(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	hour := []PricePlanRuleResult{result("r-hour", "", amt("existence", "0.064"))}
	for _, tc := range []struct {
		month, want string
		monthFirst  bool
	}{
		{"10", "56.08", true}, {"10", "56.08", false}, {"100", "146.08", true}, {"100", "146.08", false},
	} {
		month := []PricePlanRuleResult{result("r-month", "", amt("existence", tc.month))}
		bill := &Bill{InvoiceCurrency: "USD", BillingCycle: &BillBillingCycle{StartDate: &start}}
		res := &BillingResource{ResourceID: "lb", ResourceType: "compute", CreatedAt: &start, Values: map[string]any{}}
		units := []string{TimeUnitMonth, TimeUnitHour}
		if !tc.monthFirst {
			units = []string{TimeUnitHour, TimeUnitMonth}
		}
		for h := 1; h <= 720; h++ {
			at := start.Add(time.Duration(h) * time.Hour)
			for _, unit := range units {
				results := hour
				if unit == TimeUnitMonth {
					results = month
				}
				SaveChargingToBill(RatingContext{TimeUnit: unit, CycleTimestamp: at}, BillingContext{}, bill, res, results, at)
			}
		}
		it := onlyItem(t, bill)
		if !it.NetAmount.Equal(mustDec(tc.want)) || *it.TimeUnits.Hour != 720 || *it.TimeUnits.Month != 1 {
			t.Errorf("month rule %s, month pass first %v: net %s, %d hours, %d months; want %s, 720, 1",
				tc.month, tc.monthFirst, it.NetAmount, *it.TimeUnits.Hour, *it.TimeUnits.Month, tc.want)
		}
	}

	// A month amount of more than 16 decimals (a prorated one) is stored rounded and capped unrounded, so its
	// month pass charges it once more, as on main. The hour passes keep the month at its cap: one month.
	month := []PricePlanRuleResult{result("r-month", "", amt("existence", "0.42043010752688172043"))}
	bill := &Bill{InvoiceCurrency: "USD", BillingCycle: &BillBillingCycle{StartDate: &start}}
	res := &BillingResource{ResourceID: "lb", ResourceType: "compute", CreatedAt: &start, Values: map[string]any{}}
	for h := 1; h <= 720; h++ {
		at := start.Add(time.Duration(h) * time.Hour)
		SaveChargingToBill(RatingContext{TimeUnit: TimeUnitMonth, CycleTimestamp: at}, BillingContext{}, bill, res, month, at)
		SaveChargingToBill(RatingContext{TimeUnit: TimeUnitHour, CycleTimestamp: at}, BillingContext{}, bill, res, hour, at)
	}
	if it := onlyItem(t, bill); !it.NetAmount.Equal(mustDec("46.5004301075268817")) {
		t.Errorf("a prorated month rule: net %s, want 46.08 + one month (0.4204301075268817)", it.NetAmount)
	}
}

// A month rule replaced mid-month (a plan change, a resize onto a rule with another filter) on an item that an
// hour rule charges too: the replaced rule's amount stays the month's share, so the month is charged again only
// by what the new rule is above it, as on an item one time unit charges. Hours 1-360 rate r-month-1 = 10 and the
// rest r-month-2: at 10 the bill is 10 + 720 × 0.064 = 56.08, at 20 it is 66.08. upgradeAt rewrites the applied
// rules as a build without time unit tags wrote them: at hour 180 the next passes tag them while they still rate;
// at hour 361 r-month-1 no longer rates, its time unit is unknown, and the item keeps the old cap for the month
// (46.08 with the hours stopped at 564, what the older build bills) rather than charge r-month-2 on top of it.
func TestReplacedMonthRuleIsChargedOnceOnTwoTimeUnits(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	hour := []PricePlanRuleResult{result("r-hour", "", amt("existence", "0.064"))}
	month1 := []PricePlanRuleResult{result("r-month-1", "", amt("existence", "10"))}
	for _, tc := range []struct {
		month2, want         string
		upgradeAt, wantHours int64
	}{
		{"10", "56.08", 0, 720}, {"10", "56.08", 180, 720}, {"10", "46.08", 361, 564},
		{"20", "66.08", 0, 720}, {"20", "66.08", 180, 720}, {"20", "46.08", 361, 564},
	} {
		month2 := []PricePlanRuleResult{result("r-month-2", "", amt("existence", tc.month2))}
		for _, monthFirst := range []bool{true, false} {
			bill := &Bill{InvoiceCurrency: "USD", BillingCycle: &BillBillingCycle{StartDate: &start}}
			res := &BillingResource{ResourceID: "lb", ResourceType: "compute", CreatedAt: &start, Values: map[string]any{}}
			for h := int64(1); h <= 720; h++ {
				at := start.Add(time.Duration(h) * time.Hour)
				if h == tc.upgradeAt {
					rules := bill.Items[0].AppliedPricePlanRules
					for i, r := range rules {
						rules[i] = BillItemAppliedPricePlanRule{PricePlanRuleID: r.PricePlanRuleID, AppliedAmounts: r.AppliedAmounts}
					}
				}
				month := month1
				if h > 360 {
					month = month2
				}
				charge := func(unit string, results []PricePlanRuleResult) {
					SaveChargingToBill(RatingContext{TimeUnit: unit, CycleTimestamp: at}, BillingContext{}, bill, res, results, at)
				}
				if monthFirst {
					charge(TimeUnitMonth, month)
				}
				charge(TimeUnitHour, hour)
				if !monthFirst {
					charge(TimeUnitMonth, month)
				}
			}
			if it := onlyItem(t, bill); !it.NetAmount.Equal(mustDec(tc.want)) || *it.TimeUnits.Hour != tc.wantHours {
				t.Errorf("r-month-2 = %s, month pass first %v, upgrade at hour %d: net %s, %d hours; want %s, %d",
					tc.month2, monthFirst, tc.upgradeAt, it.NetAmount, *it.TimeUnits.Hour, tc.want, tc.wantHours)
			}
		}
	}
}
