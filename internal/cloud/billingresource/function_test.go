package billingresource

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

// fnBilling runs a FUNCTION row through the real charge path, one minute pass at a time: the provider, the value
// stamping of GetBillingResources, the wire contract, the rating engine and the bill builder. The row changes as the
// platform writes it (internal/platform/project, functionRowData and writeInstances).
type fnBilling struct {
	t     *testing.T
	row   *cloud.CloudResource
	bill  *pricing.Bill
	rules []pricing.PricePlanRule
	day   time.Time
	cycle time.Time
}

func newFnBilling(t *testing.T, rules ...pricing.PricePlanRule) *fnBilling {
	day := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	cycle := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	created := day.Add(10*time.Hour + 20*time.Second) // 10:00:20
	return &fnBilling{t: t, day: day, cycle: cycle, rules: rules,
		bill: &pricing.Bill{InvoiceCurrency: "USD", BillingCycle: &pricing.BillBillingCycle{StartDate: &cycle}},
		row: &cloud.CloudResource{ID: "row1", ProjectID: "p1", ServiceID: "svc", Type: cloud.TypeFunction, ExternalID: "fn-1", CreatedAt: &created,
			Data: map[string]any{"name": "api", "cpuMillis": 250, "memoryMi": 512, "instances": 0, "billedInstances": 1, "status": "IDLE"}}}
}

func (b *fnBilling) at(clock string) time.Time {
	d, err := time.ParseDuration(clock)
	if err != nil {
		b.t.Fatal(err)
	}
	return b.day.Add(d)
}

func (b *fnBilling) stamp(clock string) string { return b.at(clock).Format(time.RFC3339) }

// endedKeep is the platform's functionEndedKeep: how long the row keeps an interval that ended.
const endedKeep = 10 * time.Minute

// starting starts one instance at `from` that has not been seen serving yet: a start removes readyAt.
func (b *fnBilling) starting(from string) {
	d := b.row.Data
	d["instances"], d["billedInstances"], d["status"], d["runningSince"] = 1, 1, "RUNNING", b.stamp(from)
	delete(d, "stoppedAt")
	delete(d, "readyAt")
}

// start starts one instance at `from` that serves at once (the rollout poller stamps readyAt).
func (b *fnBilling) start(from string) {
	b.starting(from)
	b.ready(from)
}

func (b *fnBilling) ready(at string) { b.row.Data["readyAt"] = b.stamp(at) }

// kept is what the row still carries of the intervals that ended, at `now`.
func (b *fnBilling) kept(now time.Time) []any {
	var out []any
	ended, _ := b.row.Data["endedIntervals"].([]any)
	for _, e := range ended {
		if t, _ := time.Parse(time.RFC3339, str(e.(map[string]any)["to"])); now.Sub(t) <= endedKeep {
			out = append(out, e)
		}
	}
	return out
}

// stop scales it to zero at `to`: the interval that ends joins the ones the row keeps, with the count and size it ran
// with.
func (b *fnBilling) stop(to string) {
	d, end := b.row.Data, b.at(to)
	iv := map[string]any{"from": d["runningSince"], "to": end.Format(time.RFC3339), "instances": max(num(d["billedInstances"]), 1),
		"cpuMillis": d["cpuMillis"], "memoryMi": d["memoryMi"]}
	d["endedIntervals"] = append(b.kept(end), iv)
	d["instances"], d["status"], d["stoppedAt"] = 0, "IDLE", end.Format(time.RFC3339)
}

// voidStop ends a start that never served: no interval, no bound of it on the row.
func (b *fnBilling) voidStop(at string) {
	d := b.row.Data
	d["endedIntervals"] = b.kept(b.at(at))
	d["instances"], d["status"] = 0, "IDLE"
	for _, k := range []string{"runningSince", "stoppedAt", "readyAt"} {
		delete(d, k)
	}
}

// scale changes the count of the running function: the count it runs with is also the one it is billed at once it
// stops.
func (b *fnBilling) scale(n int) { b.row.Data["instances"], b.row.Data["billedInstances"] = n, n }

// ticks charges every whole minute in (from, to].
func (b *fnBilling) ticks(from, to string) {
	b.t.Helper()
	for ts := b.at(from).Add(time.Minute); !ts.After(b.at(to)); ts = ts.Add(time.Minute) {
		b.tick(ts)
	}
}

// tick charges the row as it is now with the minute pass ts, as the charge job does: what the provider returns
// crosses the wire, and every resource is rated onto the bill in the order returned.
func (b *fnBilling) tick(ts time.Time) {
	b.t.Helper()
	brs, err := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{CycleStart: b.cycle}, b.row)
	if err != nil {
		b.t.Fatal(err)
	}
	stampResourceValues(brs, b.row)
	raw, err := json.Marshal(brs)
	if err != nil {
		b.t.Fatal(err)
	}
	if brs, err = billingapi.UnmarshalResources(raw); err != nil {
		b.t.Fatal(err)
	}
	eng := pricing.NewEngine(nil)
	for _, res := range pricing.FromAPIResources(brs) {
		if res.CreatedAt != nil && res.CreatedAt.After(ts) { // as ChargeBillingResources
			continue
		}
		results, err := eng.ApplyPricePlanRules(b.rules, res, pricing.TimeUnitMinute)
		if err != nil {
			b.t.Fatal(err)
		}
		pricing.SaveChargingToBill(pricing.RatingContext{TimeUnit: pricing.TimeUnitMinute, CycleTimestamp: ts}, pricing.BillingContext{}, b.bill, res, results, ts)
	}
}

// restartJob is a restart of the charge job: all it has is the bill as it was stored.
func (b *fnBilling) restartJob() {
	b.t.Helper()
	raw, err := json.Marshal(b.bill)
	if err != nil {
		b.t.Fatal(err)
	}
	b.bill = &pricing.Bill{}
	if err := json.Unmarshal(raw, b.bill); err != nil {
		b.t.Fatal(err)
	}
}

func (b *fnBilling) net() string {
	b.t.Helper()
	b.minutes()
	return b.bill.Items[0].NetAmount.String()
}

func (b *fnBilling) minutes() int64 {
	b.t.Helper()
	if len(b.bill.Items) != 1 {
		b.t.Fatalf("want ONE bill item for the function, got %d", len(b.bill.Items))
	}
	return *b.bill.Items[0].TimeUnits.Minute
}

func minuteRule(attr, perUnit string) pricing.PricePlanRule {
	v := decimal.RequireFromString(perUnit)
	return pricing.PricePlanRule{ID: "r-" + attr, TimeUnit: "minute", ResourceType: "function",
		Prices: []pricing.PricePlanRulePrice{{AttributeName: attr, Tiers: []pricing.PriceTier{{Value: &v}}}}}
}

// The contract: one item per function, idle time between running intervals is never charged, and short intervals add
// up on that one item, each rounded up to whole minutes from the minute it started.
func TestFunctionBillingIntermittent(t *testing.T) {
	b := newFnBilling(t, minuteRule("vcpus", "0.004"), minuteRule("ram_gb", "0.002"))
	// Interval 1: 10:00:20 → 10:05:30 (5m10s): 6 minutes, 10:00 to 10:06.
	b.start("10h0m20s")
	b.ticks("10h", "10h5m")
	b.stop("10h5m30s")
	b.ticks("10h5m", "10h7m")
	if got := b.minutes(); got != 6 {
		t.Fatalf("interval 1: %d minutes, want 6", got)
	}
	// Idle 10:07 → 10:30: nothing charged. The watermark stays at the end of the interval; the next start counts
	// from its own runningSince, not from there.
	b.ticks("10h7m", "10h30m")
	if got := b.minutes(); got != 6 {
		t.Fatalf("idle time was charged: %d minutes, want 6", got)
	}
	if wm := b.bill.Items[0].TimeUnits.MinuteLastRateTime; wm == nil || !wm.Equal(b.at("10h6m")) {
		t.Fatalf("watermark %v, want the end of the interval, 10:06", wm)
	}
	// Interval 2: 10:30:20 → 10:32:40 (2m20s → 3 minutes).
	b.start("10h30m20s")
	b.ticks("10h30m", "10h32m")
	b.stop("10h32m40s")
	b.ticks("10h32m", "10h40m")
	if got := b.minutes(); got != 9 {
		t.Fatalf("interval 2: %d minutes, want 6+3", got)
	}
	// Interval 3 starts and ends between two passes: 10:40:10 → 10:40:50 (40 s → 1 minute).
	b.start("10h40m10s")
	b.stop("10h40m50s")
	b.ticks("10h40m", "11h40m")
	if got := b.minutes(); got != 10 {
		t.Fatalf("interval 3: %d minutes, want 6+3+1", got)
	}
	// 10 minutes × (0.25 vCPU × 0.004 + 0.5 GB × 0.002) on the one item.
	if net := b.bill.Items[0].NetAmount; !net.Equal(decimal.RequireFromString("0.02")) {
		t.Fatalf("net amount = %s, want 0.02", net)
	}
	if it := b.bill.Items[0]; it.Name != "api" || it.ResourceType != "function" || it.ResourceID != "row1" {
		t.Errorf("item = %+v", it)
	}
}

// The first running interval of a new item is charged like every other: its runtime rounded up, at least one minute,
// however the passes fell.
func TestFunctionBillingFirstInterval(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(b *fnBilling) // up to the stop
		then string             // the last pass before the stop: the passes go on from there
		want int64
	}{
		{"stopped before the first pass (20 s)", func(b *fnBilling) { b.stop("10h0m50s") }, "10h", 1},
		{"one pass while running, 40 s", func(b *fnBilling) { b.ticks("10h", "10h1m"); b.stop("10h1m10s") }, "10h1m", 1},
		{"two passes while running, 100 s", func(b *fnBilling) { b.ticks("10h", "10h2m"); b.stop("10h2m10s") }, "10h2m", 2},
		{"no pass until long after it stopped (3m10s)", func(b *fnBilling) { b.stop("10h3m40s") }, "11h", 4},
		{"the charge job stops while it runs (5m30s)", func(b *fnBilling) { b.ticks("10h", "10h2m"); b.stop("10h6m0s") }, "10h9m", 6},
	} {
		b := newFnBilling(t, minuteRule("vcpus", "0.004")) // created 10:00:20
		b.start("10h0m30s")
		c.run(b)
		b.ticks(c.then, "11h30m")
		if got := b.minutes(); got != c.want {
			t.Errorf("%s: %d minutes, want %d", c.name, got, c.want)
		}
	}
}

// A gap in the passes (the billing profile was suspended and paid again, the project was disabled, the charge job was
// down) leaves the watermark where the last pass put it. The next running interval is charged from its own start,
// not from that watermark: the gap, during which the function did not run, costs nothing.
func TestFunctionBillingTickGap(t *testing.T) {
	b := newFnBilling(t, minuteRule("vcpus", "0.004"))
	b.start("10h0m20s")
	b.ticks("10h", "10h5m")
	b.stop("10h5m30s")
	b.ticks("10h5m", "10h7m")
	if got := b.minutes(); got != 6 {
		t.Fatalf("before the gap: %d minutes, want 6", got)
	}
	// No pass from 10:07 to 15:00. The function wakes at 15:00:20 and runs 2m20s.
	b.start("15h0m20s")
	b.ticks("15h", "15h2m")
	b.stop("15h2m40s")
	b.ticks("15h2m", "15h10m")
	if got := b.minutes(); got != 9 {
		t.Fatalf("after a gap of five hours: %d minutes, want 6+3", got)
	}
	// An interval that began and ended inside a gap: its own length, no more.
	b.start("18h0m10s")
	b.stop("18h0m50s")
	b.ticks("20h", "20h5m")
	if got := b.minutes(); got != 10 {
		t.Fatalf("an interval inside a gap: %d minutes, want 6+3+1", got)
	}
	// And a function that is running when the passes come back: from its start, 23:00, to the pass.
	b.start("23h0m20s")
	b.ticks("23h3m", "23h5m")
	if got := b.minutes(); got != 15 {
		t.Fatalf("running when the passes resume: %d minutes, want 10+5", got)
	}
}

// A function that never got an instance has no bill item at all, also with an `existence` price; a suspended one is
// just a stopped one.
func TestFunctionBillingNeverRan(t *testing.T) {
	b := newFnBilling(t, minuteRule("existence", "1"))
	b.ticks("10h", "12h")
	if len(b.bill.Items) != 0 {
		t.Fatalf("never ran: %d bill items, want none", len(b.bill.Items))
	}
	b.start("12h0m30s")
	b.ticks("12h", "12h10m")
	b.row.Data["status"] = "SUSPENDED"
	b.stop("12h10m0s")
	b.ticks("12h10m", "13h")
	if got := b.minutes(); got != 10 {
		t.Fatalf("after one 9m30s interval: %d minutes, want 10", got)
	}
}

func TestFunctionBillingResource(t *testing.T) {
	cr := &cloud.CloudResource{ID: "r1", ProjectID: "p1", ExternalID: "fn-1", Data: map[string]any{
		"name": "api", "cpuMillis": float64(250), "memoryMi": float64(512), "instances": float64(1), "status": "RUNNING",
		"runningSince": "2026-11-16T10:00:20Z", "readyAt": "2026-11-16T10:00:23Z",
	}}
	out, err := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if err != nil || len(out) != 1 {
		t.Fatalf("out=%v err=%v", out, err)
	}
	r := out[0]
	if r.ChargeFrom == nil || !r.ChargeFrom.Equal(time.Date(2026, 11, 16, 10, 0, 20, 0, time.UTC)) || !r.VariableRate || r.NotEligibleForBilling {
		t.Errorf("a charge counts from the running interval, at a variable rate: %+v", r)
	}
	if r.ResourceType != "function" || r.ResourceID != "r1" || r.DeletedAt != nil || r.Values["vcpus"] != 0.25 ||
		r.Values["ram_gb"] != 0.5 || r.Values["instances"] != float64(1) || r.Values["display_name"] != "api" ||
		r.Values["gpu_count"] != 0 || r.Values["gpu_model"] != "" || r.Values["status"] != "RUNNING" {
		t.Errorf("running: %+v", r)
	}
	// Stopped: the same priced values (never zero), and an end on a minute boundary: the minute it started plus the
	// runtime rounded up, 10:00 + 3 minutes.
	cr.Data["instances"], cr.Data["billedInstances"], cr.Data["stoppedAt"] = float64(0), float64(1), "2026-11-16T10:02:30Z"
	out, _ = NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	r = out[0]
	if want := time.Date(2026, 11, 16, 10, 3, 0, 0, time.UTC); r.DeletedAt == nil || !r.DeletedAt.Equal(want) || r.NotEligibleForBilling {
		t.Errorf("stopped: end = %v, want %v", r.DeletedAt, want)
	}
	if r.Values["vcpus"] != 0.25 || r.Values["instances"] != float64(1) {
		t.Errorf("priced values must not drop to zero while stopped: %+v", r.Values)
	}
	// stoppedAt before runningSince (a row written out of order): one minute, never a negative or open end.
	cr.Data["stoppedAt"] = "2026-11-16T10:00:05Z"
	out, _ = NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if want := time.Date(2026, 11, 16, 10, 1, 0, 0, time.UTC); len(out) != 1 || out[0].DeletedAt == nil || !out[0].DeletedAt.Equal(want) {
		t.Errorf("stoppedAt before runningSince: %+v, want one minute to %v", out, want)
	}
	found := false
	for _, typ := range Catalog() {
		found = found || typ.ResourceType == "function"
	}
	if !found {
		t.Error("function missing from Catalog()")
	}
}

// A start nobody has seen serving (no readyAt) is held: not eligible, the watermark stays. Once it is ready it is
// billed back from runningSince; a start that is ended as void instead is billed nothing at all.
func TestFunctionBillingNotReady(t *testing.T) {
	served := newFnBilling(t, minuteRule("vcpus", "0.004")) // 0.001 per instance-minute
	void := newFnBilling(t, minuteRule("vcpus", "0.004"))
	for _, b := range []*fnBilling{served, void} {
		b.start("10h0m20s") // a served interval first: 10:00:20 → 10:02:10, 2 minutes
		b.ticks("10h", "10h1m")
		b.stop("10h2m10s")
		b.ticks("10h1m", "10h30m")
		b.starting("10h30m15s")
		b.scale(3)
		b.ticks("10h30m", "10h32m")
		if b.minutes() != 2 || b.net() != "0.002" {
			t.Fatalf("held: %d minutes, net %s; want 2, 0.002", b.minutes(), b.net())
		}
	}
	served.ready("10h32m40s")
	served.ticks("10h32m", "10h34m")
	if served.minutes() != 6 || served.net() != "0.014" {
		t.Errorf("ready at 10:32:40: %d minutes, net %s; want 2 + 4 at three (from 10:30, not from 10:02), 0.014", served.minutes(), served.net())
	}
	void.voidStop("10h32m20s")
	void.ticks("10h32m", "11h")
	if void.minutes() != 2 || void.net() != "0.002" {
		t.Errorf("void: %d minutes, net %s; want the served interval only, 2, 0.002", void.minutes(), void.net())
	}
}

// A function that did not run in a cycle has no item on its bill: an interval that ended before the cycle began is
// not returned, neither the row's own nor an earlier one; one that ends after the cycle began is.
func TestFunctionBillingOtherCycle(t *testing.T) {
	cycle := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	cr := &cloud.CloudResource{ID: "r1", Data: map[string]any{"cpuMillis": float64(250), "memoryMi": float64(256), "instances": float64(0),
		"billedInstances": float64(1), "status": "SUSPENDED", "runningSince": "2026-10-20T10:00:00Z", "stoppedAt": "2026-10-20T11:00:00Z",
		"endedIntervals": []any{map[string]any{"from": "2026-10-20T09:00:00Z", "to": "2026-10-20T09:30:00Z", "instances": float64(1)}}}}
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{CycleStart: cycle}, cr); len(out) != 0 {
		t.Errorf("stopped in October, November's cycle: %+v, want nothing", out)
	}
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{CycleStart: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}, cr); len(out) != 2 {
		t.Errorf("October's cycle: %d resources, want the earlier interval and its own", len(out))
	}
	// Ending exactly at the cycle start: the closing pass of October billed it, November owes nothing.
	cr.Data["runningSince"], cr.Data["stoppedAt"], cr.Data["endedIntervals"] = "2026-10-31T23:57:30Z", "2026-10-31T23:59:30Z", nil
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{CycleStart: cycle}, cr); len(out) != 0 {
		t.Errorf("an interval billed to 00:00 on the 1st: %+v, want nothing in November", out)
	}
	cr.Data["stoppedAt"] = "2026-11-01T00:00:10Z" // 2m40s: billed from 23:57 to 00:00, still October's
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{CycleStart: cycle}, cr); len(out) != 0 {
		t.Errorf("2m40s from 23:57:30 is billed to 00:00: %+v, want nothing in November", out)
	}
	cr.Data["stoppedAt"] = "2026-11-01T00:00:40Z" // 3m10s: billed to 00:01
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{CycleStart: cycle}, cr); len(out) != 1 {
		t.Errorf("an interval billed into November: %d resources, want 1", len(out))
	}
}

// A function that runs several instances is billed instance-minutes on its one item: 1 → 3 → 1 → 3 and stop. Its
// minute count stays the minutes it ran; the end of the interval is billed at the count that ran last, and the idle
// time after it is free.
func TestFunctionBillingInstances(t *testing.T) {
	b := newFnBilling(t, minuteRule("vcpus", "0.004")) // 0.25 vCPU: 0.001 per instance-minute
	b.start("10h0m20s")
	b.scale(1)
	b.ticks("10h", "10h5m") // minutes 10:00-10:04 × 1
	b.scale(3)
	b.ticks("10h5m", "10h10m") // 5 × 3
	b.scale(1)
	b.ticks("10h10m", "10h15m") // 5 × 1
	b.scale(3)
	b.ticks("10h15m", "10h17m") // 2 × 3
	b.stop("10h17m30s")         // 17m10s: billed to 10:18, the minute 10:17 at three
	b.ticks("10h17m", "10h40m") // and the idle time after it costs nothing
	if got := b.minutes(); got != 18 {
		t.Fatalf("%d minutes on the item, want 18 (17m10s rounded up)", got)
	}
	if net := b.bill.Items[0].NetAmount; !net.Equal(decimal.RequireFromString("0.034")) {
		t.Fatalf("net amount = %s, want 0.034: 34 instance-minutes", net)
	}
	// The next wake runs one instance: nothing of the idle time is billed, at no count.
	b.start("10h40m20s")
	b.scale(1)
	b.ticks("10h40m", "10h45m")
	b.stop("10h45m0s")
	b.ticks("10h45m", "11h")
	if net := b.bill.Items[0].NetAmount; !net.Equal(decimal.RequireFromString("0.039")) || b.minutes() != 23 {
		t.Fatalf("after a second interval of 4m40s at one instance: %s, %d minutes; want 0.039, 23", net, b.minutes())
	}
	// A stopped row without billedInstances is billed at one.
	out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, &cloud.CloudResource{
		Data: map[string]any{"cpuMillis": float64(500), "memoryMi": float64(1024), "instances": float64(0),
			"runningSince": "2026-11-16T10:00:20Z", "stoppedAt": "2026-11-16T10:02:30Z"}})
	if v := out[0].Values; v["instances"] != float64(1) || v["vcpus"] != 0.5 || v["ram_gb"] != float64(1) {
		t.Errorf("a stopped row without billedInstances: %+v", v)
	}
	// Three running instances are three times the size.
	out, _ = NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, &cloud.CloudResource{
		Data: map[string]any{"cpuMillis": float64(250), "memoryMi": float64(512), "instances": float64(3),
			"runningSince": "2026-11-16T10:00:20Z", "readyAt": "2026-11-16T10:00:21Z"}})
	if v := out[0].Values; v["instances"] != float64(3) || v["vcpus"] != 0.75 || v["ram_gb"] != 1.5 || v["gpu_count"] != 0 {
		t.Errorf("three instances: %+v", v)
	}
}

// The engine caps an item at a month of the rate it has now, and a function's rate changes with its count: without
// VariableRate an item that had reached a month of instance-minutes at its current count (five instances for six
// days, then one) is frozen, nothing charged and the watermark stuck, and the first pass at a higher count bills all
// of that time at that count. Every minute is billed at the count it ran with, before and after a stop.
func TestFunctionBillingInstancesPastCap(t *testing.T) {
	b := newFnBilling(t, minuteRule("vcpus", "0.004")) // 0.001 per instance-minute: a month at one instance is 43.2
	net := func(want, why string) {
		t.Helper()
		if got := b.bill.Items[0].NetAmount; !got.Equal(decimal.RequireFromString(want)) {
			t.Fatalf("%s: net amount = %s, want %s", why, got, want)
		}
	}
	b.start("10h0m20s")
	b.scale(5)
	b.ticks("10h", "160h") // 9000 minutes × 5
	net("45", "150 h at five instances")
	b.scale(1)
	b.ticks("160h", "172h")
	net("45.72", "then 12 h at one (0.72), past the cap of a month at one")
	if wm := b.bill.Items[0].TimeUnits.MinuteLastRateTime; wm == nil || !wm.Equal(b.at("172h")) {
		t.Fatalf("the watermark must keep up at the lower count: %v", wm)
	}
	b.scale(5)
	b.ticks("172h", "172h1m")
	net("45.725", "then one minute at five (0.005), not the 12 h again")

	// The same across a stop: the end of the interval at five, then an hour at one and a minute at three.
	b.stop("172h1m30s")
	b.ticks("172h1m", "180h")
	net("45.73", "the minute up to the end of the interval (172:02) at five, and nothing while stopped")
	b.start("180h0m20s")
	b.scale(1)
	b.ticks("180h", "181h")
	net("45.79", "an hour at one after the stop (0.06)")
	b.scale(3)
	b.ticks("181h", "181h1m")
	net("45.793", "then one minute at three (0.003)")
	if got := b.minutes(); got != 9000+720+1+1+60+1 {
		t.Fatalf("%d minutes on the item, want the minutes it ran", got)
	}
}

// The count is read at the pass. What that costs is pinned here, so that it does not grow: a change between two passes
// is billed for the whole minute of the pass that sees it, a change that comes and goes between two passes is not
// seen, and minutes whose passes were missed are billed at the count of the first pass after them.
func TestFunctionBillingInstancesBetweenTicks(t *testing.T) {
	b := newFnBilling(t, minuteRule("vcpus", "0.004")) // 0.25 vCPU: 0.001 per instance-minute
	net := func(want, why string) {
		t.Helper()
		if got := b.bill.Items[0].NetAmount; !got.Equal(decimal.RequireFromString(want)) {
			t.Fatalf("%s: net amount = %s, want %s", why, got, want)
		}
	}
	b.start("10h0m20s")
	b.scale(1)
	b.ticks("10h", "10h5m")
	net("0.005", "five minutes at one")
	b.scale(5) // at 10:05:58, two seconds before the pass
	b.ticks("10h5m", "10h6m")
	net("0.01", "up between two passes: the whole minute at five, at most a minute of the step too many")
	b.scale(1) // at 10:06:30
	b.ticks("10h6m", "10h7m")
	net("0.011", "down between two passes: the whole minute at one, at most a minute of the step too few")
	b.scale(5) // up and down again within one minute
	b.scale(1)
	b.ticks("10h7m", "10h8m")
	net("0.012", "a change that does not last to the pass is not billed")
	// No pass for half an hour (the charge job was down) while it runs one instance, and a scale up just before the
	// first pass after it.
	b.scale(5)
	b.ticks("10h37m", "10h38m")
	net("0.162", "30 minutes without a pass are billed at the count of the pass that ends them")
	if got := b.minutes(); got != 38 {
		t.Fatalf("%d minutes on the item, want 38", got)
	}
}

// An interval is charged through its end whether or not a pass saw the function stopped: one that no pass saw
// stopped, because the function started again before the next pass was worked (or the pass was lost), is returned
// ahead of the row's own interval and charged as the pass that would have seen it.
func TestFunctionBillingRestartBetweenTicks(t *testing.T) {
	for _, c := range []struct {
		name          string
		seen          bool // the 10:06 pass is worked before the restart and sees the function stopped
		restart, stop string
		want          int64
	}{
		{"a pass sees the stop", true, "10h6m40s", "10h8m50s", 6 + 3},
		{"no pass sees the stop: the 10:06 pass is worked after the restart", false, "10h6m40s", "10h8m50s", 6 + 3},
		{"30 s apart, a pass sees the stop", true, "10h6m10s", "10h8m20s", 6 + 3},
		{"30 s apart, it starts again before the next pass", false, "10h6m10s", "10h8m20s", 6 + 3},
	} {
		b := newFnBilling(t, minuteRule("vcpus", "0.004")) // created 10:00:20
		b.start("10h0m30s")
		b.ticks("10h", "10h5m")
		b.stop("10h5m40s") // 5m10s: 6 minutes, 10:00 to 10:06
		from := "10h5m"
		if c.seen {
			b.ticks(from, "10h6m")
			from = "10h6m"
		}
		b.start(c.restart)
		b.ticks(from, "10h8m")
		b.stop(c.stop) // 2m10s: 3 minutes, 10:06 to 10:09
		b.ticks("10h8m", "10h30m")
		if got := b.minutes(); got != c.want {
			t.Errorf("%s: %d minutes, want %d", c.name, got, c.want)
		}
		if want := decimal.New(c.want, -3).String(); b.net() != want { // 0.001 a minute
			t.Errorf("%s: net amount %s, want %s", c.name, b.net(), want)
		}
	}
}

// restartScript is a function that stops and starts again four times in twenty minutes, at several counts. tick works
// the passes in (from, to]; lost says whether they are among the ones the charge job misses in the test.
func restartScript(b *fnBilling, tick func(from, to string, lost bool)) {
	b.start("10h0m30s")
	b.scale(2)
	tick("10h", "10h5m", false)
	b.stop("10h5m40s") // 5m10s at two: 6 minutes, of which the passes have charged 5
	tick("10h5m", "10h7m", true)
	b.start("10h7m10s")
	tick("10h7m", "10h8m", true)
	b.stop("10h8m20s") // 1m10s at one: 2 minutes
	tick("10h8m", "10h10m", true)
	b.start("10h10m5s")
	b.scale(3)
	b.stop("10h10m35s") // 30 s at three: 1 minute
	tick("10h10m", "10h12m", true)
	b.start("10h12m10s")
	tick("10h12m", "10h14m", true)
	tick("10h14m", "10h20m", false)
	b.stop("10h20m15s") // 8m5s at one: 9 minutes
	tick("10h20m", "10h40m", false)
}

// Several stops and starts between two passes: the charge job is down from 10:05 to 10:14 and restarts with nothing
// but the stored bill. The function is charged what it is when every pass comes: each interval to its end, at the
// count it ran with.
func TestFunctionBillingRestartsWhileTheJobIsDown(t *testing.T) {
	rules := []pricing.PricePlanRule{minuteRule("vcpus", "0.004"), minuteRule("ram_gb", "0.002")} // 0.002 per instance-minute
	every := newFnBilling(t, rules...)
	restartScript(every, func(from, to string, _ bool) { every.ticks(from, to) })
	down := newFnBilling(t, rules...)
	restartScript(down, func(from, to string, lost bool) {
		if lost {
			down.restartJob()
			return
		}
		down.ticks(from, to)
	})
	// 6 × 2 + 2 × 1 + 1 × 3 + 9 × 1 = 26 instance-minutes in 18 minutes.
	for name, b := range map[string]*fnBilling{"every pass": every, "the job was down": down} {
		if b.minutes() != 18 || b.net() != "0.052" {
			t.Errorf("%s: %d minutes, net %s; want 18, 0.052", name, b.minutes(), b.net())
		}
	}
}

// A pass that comes twice, or after a later one, charges nothing: the item's watermark says what is charged, and it
// never moves back.
func TestFunctionBillingRepeatedAndOutOfOrderTicks(t *testing.T) {
	b := newFnBilling(t, minuteRule("vcpus", "0.004")) // 0.001 per instance-minute
	check := func(minutes int64, net, when string) {
		t.Helper()
		if b.minutes() != minutes || b.net() != net {
			t.Fatalf("%s: %d minutes, net %s; want %d, %s", when, b.minutes(), b.net(), minutes, net)
		}
	}
	b.start("10h0m30s")
	b.scale(2)
	b.ticks("10h", "10h5m")
	b.stop("10h5m40s") // 6 minutes at two; the passes have charged 5
	b.start("10h6m10s")
	b.tick(b.at("10h6m"))
	check(6, "0.012", "the pass after the restart charges the end of the interval before")
	for _, again := range []string{"10h6m", "10h6m", "10h3m", "9h", "10h5m"} {
		b.tick(b.at(again))
		check(6, "0.012", "the pass of "+again+" again")
	}
	b.ticks("10h6m", "10h8m")
	check(8, "0.014", "two minutes of the second interval, at one")
	b.tick(b.at("10h7m"))
	b.tick(b.at("10h1m"))
	check(8, "0.014", "older passes while it runs")
	b.stop("10h8m20s") // 2m10s from 10:06:10: billed to 10:09
	b.ticks("10h8m", "10h30m")
	check(9, "0.015", "the end of the second interval")
	for _, again := range []string{"10h9m", "10h2m", "10h30m", "10h6m"} {
		b.tick(b.at(again))
	}
	b.restartJob()
	b.ticks("10h8m", "10h40m")
	check(9, "0.015", "every pass again, after a restart of the job")
}

// An interval that ended is charged at the size it ran with, not at the one the row has when the pass comes: a deploy
// writes the new size to the row before it starts an instance. The same whether a pass sees the function stopped,
// with the row already at the new size, or only running again.
func TestFunctionBillingResizeBetweenIntervals(t *testing.T) {
	for _, seen := range []bool{false, true} {
		b := newFnBilling(t, minuteRule("vcpus", "0.004"))
		b.start("10h0m30s")
		b.ticks("10h", "10h1m")        // the passes from 10:02 on are lost
		b.stop("10h8m40s")             // 8m10s at 0.25 vCPU: 9 minutes
		b.row.Data["cpuMillis"] = 1000 // a redeploy
		if seen {
			b.ticks("10h8m", "10h9m")
		}
		b.start("10h10m10s")
		b.ticks("10h10m", "10h12m")
		b.stop("10h12m20s") // 2m10s at 1 vCPU: 3 minutes
		b.ticks("10h12m", "10h30m")
		// 9 × 0.001 + 3 × 0.004
		if b.minutes() != 12 || b.net() != "0.021" {
			t.Errorf("a pass sees the stop: %v: %d minutes, net %s; want 12, 0.021", seen, b.minutes(), b.net())
		}
	}
	// An interval without a size (none was kept for it) is charged at the row's.
	cr := &cloud.CloudResource{ID: "r1", Data: map[string]any{"cpuMillis": float64(500), "instances": float64(1), "runningSince": "2026-11-16T10:06:10Z",
		"readyAt":        "2026-11-16T10:06:12Z",
		"endedIntervals": []any{map[string]any{"from": "2026-11-16T10:00:30Z", "to": "2026-11-16T10:05:40Z", "instances": float64(2)}}}}
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr); len(out) != 2 || out[0].Values["vcpus"] != float64(1) {
		t.Errorf("an interval without a size: %+v", out)
	}
}

// What is left, pinned so that it does not grow: the minute an ended interval shares with the one that follows it (the
// function started again in the minute the first one ended in) is charged once, at the count and size of the first.
// When the function comes back larger, that minute is charged below what ran in it, by at most one minute of the
// difference per restart. Never above: no time is charged twice.
func TestFunctionBillingSharedMinute(t *testing.T) {
	for _, c := range []struct {
		name                               string
		stop1, tick1, start2, stop2, tick2 string
		minutes                            int64
		net                                string
	}{
		{"1 s at one, then 57 s at three", "10h0m31s", "10h0m", "10h0m32s", "10h1m29s", "10h1m", 1, "0.001"},
		{"5m10s at one, then 2m30s at three", "10h5m40s", "10h5m", "10h5m50s", "10h8m20s", "10h8m", 8, "0.012"},
	} {
		b := newFnBilling(t, minuteRule("vcpus", "0.004")) // 0.001 per instance-minute
		b.start("10h0m30s")
		b.ticks("10h", c.tick1)
		b.stop(c.stop1)
		b.start(c.start2) // before the next pass
		b.scale(3)
		b.ticks(c.tick1, c.tick2)
		b.stop(c.stop2)
		b.ticks(c.tick2, "10h30m")
		if b.minutes() != c.minutes || b.net() != c.net {
			t.Errorf("%s: %d minutes, net %s; want %d, %s", c.name, b.minutes(), b.net(), c.minutes, c.net)
		}
	}
}

// What is left, pinned so that it does not grow: the row keeps an ended interval for ten minutes, then until the next
// stop. While the charge job is down for longer and the function goes on stopping and starting, the intervals the row
// has let go are charged up to the last pass that saw them running.
func TestFunctionBillingEndedKeep(t *testing.T) {
	b := newFnBilling(t, minuteRule("vcpus", "0.004"))
	b.start("10h0m30s")
	b.ticks("10h", "10h5m")
	b.stop("10h5m40s") // 6 minutes, 5 charged: the job is down from here to 11:00
	b.start("10h7m10s")
	b.stop("10h8m20s") // 2 minutes
	b.start("10h30m0s")
	b.stop("10h31m10s") // 2 minutes; the row lets go of the two before, which ended over 20 minutes ago
	b.start("10h40m0s")
	b.ticks("11h", "11h1m") // 21 minutes
	if got := b.minutes(); got != 5+2+21 {
		t.Fatalf("%d minutes, want 5 + 2 + 21: 1 + 2 of the intervals the row let go are not charged", got)
	}
}

// The provider returns the intervals that ended ahead of the row's own, each to be charged to its end at its own count,
// and never the row's own twice.
func TestFunctionBillingEarlierIntervals(t *testing.T) {
	cr := &cloud.CloudResource{ID: "r1", ProjectID: "p1", ExternalID: "fn-1", Data: map[string]any{
		"name": "api", "cpuMillis": float64(250), "memoryMi": float64(512), "instances": float64(1), "billedInstances": float64(1),
		"status": "RUNNING", "runningSince": "2026-11-16T10:06:10Z", "readyAt": "2026-11-16T10:06:12Z",
		"endedIntervals": []any{
			map[string]any{"from": "2026-11-16T09:50:00Z", "to": "2026-11-16T09:50:20Z", "instances": float64(1)},
			map[string]any{"from": "2026-11-16T10:00:30Z", "to": "2026-11-16T10:05:40Z", "instances": float64(3)},
			map[string]any{"to": "2026-11-16T10:05:50Z"}, "garbage", // no start: not an interval
		},
	}}
	at := func(clock string) time.Time {
		ts, _ := time.Parse(time.RFC3339, "2026-11-16T"+clock+"Z")
		return ts
	}
	out, err := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if err != nil || len(out) != 3 {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	for i, want := range []struct {
		from, end string
		earlier   bool
		instances float64
	}{{"09:50:00", "09:51:00", true, 1}, {"10:00:30", "10:06:00", true, 3}, {"10:06:10", "", false, 1}} {
		r := out[i]
		if r.ResourceID != "r1" || r.ResourceType != "function" || !r.VariableRate || r.EarlierInterval != want.earlier ||
			r.ChargeFrom == nil || !r.ChargeFrom.Equal(at(want.from)) || r.Values["instances"] != want.instances || r.Values["vcpus"] != 0.25*want.instances {
			t.Errorf("resource %d: %+v", i, r)
		}
		if (want.end == "") != (r.DeletedAt == nil) || (r.DeletedAt != nil && !r.DeletedAt.Equal(at(want.end))) {
			t.Errorf("resource %d: end %v, want %q", i, r.DeletedAt, want.end)
		}
	}
	// One that began in the second the row's own did (it was stopped at once) is one more interval.
	sameSecond := &cloud.CloudResource{ID: "r1", Data: map[string]any{"instances": float64(1), "runningSince": "2026-11-16T10:06:10Z",
		"endedIntervals": []any{map[string]any{"from": "2026-11-16T10:06:10Z", "to": "2026-11-16T10:06:10Z", "instances": float64(1)}}}}
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, sameSecond); len(out) != 2 || !out[0].EarlierInterval {
		t.Errorf("an interval that ended in the second the next began: %+v", out)
	}
	// Stopped: the last interval that ended is the row's own, returned once.
	cr.Data["instances"], cr.Data["stoppedAt"] = float64(0), "2026-11-16T10:08:20Z"
	cr.Data["endedIntervals"] = append(cr.Data["endedIntervals"].([]any), map[string]any{"from": "2026-11-16T10:06:10Z", "to": "2026-11-16T10:08:20Z", "instances": float64(1)})
	out, _ = NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if len(out) != 3 || out[2].EarlierInterval || out[2].DeletedAt == nil || !out[2].DeletedAt.Equal(at("10:09:00")) {
		t.Errorf("stopped: %+v", out)
	}
	// A void start leaves no runningSince: only the intervals that ended are returned.
	delete(cr.Data, "runningSince")
	delete(cr.Data, "stoppedAt")
	cr.Data["endedIntervals"] = cr.Data["endedIntervals"].([]any)[:2]
	if out, _ := NewFunctionProvider().GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr); len(out) != 2 || !out[0].EarlierInterval || !out[1].EarlierInterval {
		t.Errorf("after a void start: %+v, want the two earlier intervals only", out)
	}
}
