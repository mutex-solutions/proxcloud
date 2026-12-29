package project

import "testing"

func TestMeasuredTemplateBytes(t *testing.T) {
	const retired, shared, unknown = "00000000000000000001", "00000000000000000002", "00000000000000000003"
	shares := map[string]int64{retired: 20, shared: 15, unknown: 10}
	template, kept, err := measuredTemplateBytes("project1", 50, shares, map[string]bool{retired: true, shared: true}, map[string]bool{shared: true})
	if err != nil || template != 45 || kept != 20 {
		t.Fatalf("template=%d retained=%d err=%v", template, kept, err)
	}
	if _, _, err := measuredTemplateBytes("project1", 44, shares, nil, nil); err == nil {
		t.Fatal("accepted an impossible physical share")
	}
}
