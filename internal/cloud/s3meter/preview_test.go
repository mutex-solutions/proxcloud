package s3meter

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestS3PreviewComparison(t *testing.T) {
	p := Preview{Month: "2027-01", Provider: "test", LedgerAvailable: true, Observed: Counters{2, 1, math.MaxInt64}, Unattributed: Counters{0, 1, 17}}
	r, err := p.Compare(p.Observed)
	if err != nil || !r.CountersMatch || r.ObservedMinusExpected != (Counters{}) || r.Unattributed != p.Unattributed {
		t.Fatalf("exact match: %+v %v", r, err)
	}
	r, err = p.Compare(Counters{3, 0, 0})
	if err != nil || r.CountersMatch || r.ObservedMinusExpected != (Counters{-1, 1, math.MaxInt64}) {
		t.Fatalf("mismatch: %+v %v", r, err)
	}
	b, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(b), `"gatewayResponseBytes":"9223372036854775807"`) {
		t.Fatalf("precision: %s (%v)", b, err)
	}
	if _, err = p.Compare(Counters{RequestsB: -1}); err == nil {
		t.Fatal("negative counters accepted")
	}
	p.LedgerAvailable = false
	if _, err = p.Compare(Counters{}); err == nil {
		t.Fatal("absent ledger passed")
	}
}

func TestS3PreviewMonth(t *testing.T) {
	for _, s := range []string{"", "2026-2", "1969-12", "2026-13", "2027-01-15"} {
		if _, err := ParseMonth(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	if start, err := ParseMonth("2026-12"); err != nil || start.AddDate(0, 1, 0).Format("2006-01-02Z07:00") != "2027-01-01Z" {
		t.Fatal(start, err)
	}
}
