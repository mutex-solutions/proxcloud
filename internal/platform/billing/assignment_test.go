package billing

import (
	"testing"
	"time"
)

func TestAssignmentStarts(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Hour)
	t3 := t2.Add(time.Hour)
	c := PricePlanConfiguration{PricePlanIDs: []string{"legacy"}}.AssignPlans([]string{"legacy", "A", "A"}, true, t1)
	if len(c.PricePlanIDs) != 2 || !c.AssignedSince["legacy"].IsZero() || !c.AssignedSince["A"].Equal(t1) || c.PublicSince == nil || !c.PublicSince.Equal(t1) {
		t.Fatal(c)
	}
	c = c.AssignPlans([]string{"B", "A"}, true, t2)
	if !c.AssignedSince["A"].Equal(t1) || !c.AssignedSince["B"].Equal(t2) || !c.PublicSince.Equal(t1) {
		t.Fatal(c)
	}
	c = c.AssignPlans(nil, false, t3)
	if len(c.AssignedSince) != 0 || !c.PublicSince.Equal(t1) {
		t.Fatal("removing all does not interrupt public selection", c)
	}
	c = c.AssignPlans([]string{"A"}, false, t3)
	if c.PublicSince != nil || !c.AssignedSince["A"].Equal(t3) {
		t.Fatal("reassigning starts a fresh interval", c)
	}
}
