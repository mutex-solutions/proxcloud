package billingjob

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

func TestAssignmentResolution(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	a, b := start.Add(time.Hour), start.Add(2*time.Hour)
	cfg := &billing.PricePlanConfiguration{AssignedSince: map[string]time.Time{"scoped": a, "old": start.Add(-time.Hour)}, PublicSince: &b}
	plans := []pricing.PricePlan{{ID: "scoped", AccessMode: pricing.AccessScoped}, {ID: "public", AccessMode: pricing.AccessPublic}, {ID: "old", AccessMode: pricing.AccessScoped}, {ID: "reactivated", AccessMode: pricing.AccessScoped, ActiveSince: b}}
	rules := make([]pricing.PricePlanRule, len(plans))
	for i, p := range plans {
		rules[i].PricePlanID = p.ID
	}
	setAssignmentStarts(cfg, plans, rules, start)
	for i, want := range []time.Time{a, b, {}, b} {
		if !rules[i].AssignedSince.Equal(want) {
			t.Fatalf("%s: %s, want %s", plans[i].ID, rules[i].AssignedSince, want)
		}
	}
	// A newly created public plan is not a forgotten rule in an already active public plan.
	plans[1].ActiveSince = b
	setAssignmentStarts(nil, plans, rules, start)
	if !rules[1].AssignedSince.Equal(b) {
		t.Fatal("public plan creation backdated")
	}
}
