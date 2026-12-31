package billing

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// A server's instance + instance_traffic must merge into one top-resource row, and the list must be
// sorted by total cost (so cheap volumes don't crowd out the expensive VMs).
func TestBillCostBreakdown_TopMergedAndSorted(t *testing.T) {
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	bill := pricing.Bill{
		BillingCycle: &pricing.BillBillingCycle{StartDate: &start},
		Items: []pricing.BillItem{
			// Volume first — mirrors the real bill's storage order; it must NOT lead "top".
			{Name: "pvc-1", ResourceID: "v1", ResourceType: "volume", NetAmount: mustDec("0.02")},
			{Name: "big-vm", ResourceID: "s1", ResourceType: "instance", NetAmount: mustDec("100.00")},
			{Name: "big-vm", ResourceID: "instance_traffic-s1", ResourceType: "instance_traffic", NetAmount: mustDec("5.00")},
			{Name: "small-vm", ResourceID: "s2", ResourceType: "instance", NetAmount: mustDec("1.00")},
		},
	}
	_, _, _, _, top := BillCostBreakdown([]pricing.Bill{bill}, now, nil)

	// instance + instance_traffic collapse into one row → 3 entries, not 4.
	if len(top) != 3 {
		t.Fatalf("expected 3 merged entries, got %d: %#v", len(top), top)
	}

	first := top[0].(map[string]any)
	res := first["resource"].(map[string]any)
	if res["name"] != "big-vm" {
		t.Fatalf("top[0] should be big-vm (highest cost), got %v", res["name"])
	}
	if res["id"] != "s1" {
		t.Errorf("merged id should be the server id s1, got %v", res["id"])
	}
	if res["type"] != "SERVER" {
		t.Errorf("merged type should be SERVER, got %v", res["type"])
	}
	numEq(t, "big-vm merged cost (100 + 5 traffic)", first["currentCost"], "105.00")

	names := make([]string, len(top))
	for i, e := range top {
		names[i] = e.(map[string]any)["resource"].(map[string]any)["name"].(string)
	}
	if names[0] != "big-vm" || names[1] != "small-vm" || names[2] != "pvc-1" {
		t.Errorf("sort order should be by cost desc, got %v", names)
	}
}

// A month back from the 31st is no day of a shorter month: Go turns "31 November" into 1 December.
func TestLastMonthCostsOnTheLastDays(t *testing.T) {
	for _, day := range []string{"2026-12-31", "2026-05-31", "2026-03-29", "2026-03-31", "2027-01-31", "2026-06-15"} {
		now, _ := time.Parse(time.DateOnly, day)
		this := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		last := this.AddDate(0, -1, 0)
		bills := []pricing.Bill{
			{BillingCycle: &pricing.BillBillingCycle{StartDate: &this}, Items: []pricing.BillItem{{ResourceType: "instance", NetAmount: mustDec("3")}}},
			{BillingCycle: &pricing.BillBillingCycle{StartDate: &last}, Items: []pricing.BillItem{{ResourceType: "instance", NetAmount: mustDec("7")}}},
		}
		if cur, prev := MonthlyBillCosts(bills, now); !cur.Equal(mustDec("3")) || !prev.Equal(mustDec("7")) {
			t.Errorf("%s: MonthlyBillCosts = %s, %s; want 3, 7", day, cur, prev)
		}
		if cur, prev, _, _, _ := BillCostBreakdown(bills, now, nil); !cur.Equal(mustDec("3")) || !prev.Equal(mustDec("7")) {
			t.Errorf("%s: BillCostBreakdown = %s, %s; want 3, 7", day, cur, prev)
		}
	}
}
