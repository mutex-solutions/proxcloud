package s3meter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func compareDraft(t *testing.T, month string, e MonthEvidence, obs []observation) (DraftCheck, error) {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	start, err := ParseMonth(month)
	if err != nil {
		t.Fatal(err)
	}
	return checkDraft("site", start, bytes.NewReader(b), func() (observation, bool, error) {
		if len(obs) == 0 {
			return observation{}, false, nil
		}
		o := obs[0]
		obs = obs[1:]
		return o, true, nil
	})
}

func TestCheckDraftReplayMissingDuplicateAndMonthBoundary(t *testing.T) {
	_, _, end := fixtureEvidence()
	before := end.Add(-time.Second)
	first := line(1, before, "sample-bucket", "GET", "object", 206, 519)
	late := line(2, end, "sample-bucket", "GET", "object", 206, 519)
	observed := map[string]event{}
	result, err := replay(t.Context(), strings.NewReader(late+first+first), testHost, func(_ context.Context, e event) (outcome, error) {
		_, exists := observed[e.ID]
		observed[e.ID] = e
		return outcome{inserted: !exists, attributed: true}, nil
	})
	if err != nil || result.Inserted != 2 || result.Duplicates != 1 {
		t.Fatal(result, err)
	}
	for _, tc := range []struct {
		month string
		n     int
		ts    time.Time
	}{{"2026-12", 1, before}, {"2027-01", 2, end}} {
		t.Run(tc.month, func(t *testing.T) {
			start, _ := ParseMonth(tc.month)
			next := start.AddDate(0, 1, 0)
			var rows []observation
			for _, e := range observed {
				if !e.Started.Before(start) && e.Started.Before(next) {
					rows = append(rows, observation{e.ID, e.Bucket, "gen-1", "project", "B", e.Started, true, e.BytesSent})
				}
			}
			id := fmt.Sprintf("00000000-0000-4000-8000-%012d", tc.n)
			makeRow := strings.NewReplacer("01234567-1234-4000-8000-123456789012", id, "2026-12-31T23:59:59Z", tc.ts.Format(time.RFC3339))
			d, err := draftMonth(t, tc.month, next, makeRow.Replace(fakeCounter), makeRow.Replace(fakeOwner))
			if err != nil {
				t.Fatal(err)
			}
			r, err := compareDraft(t, tc.month, d, rows)
			if err != nil || !r.LedgerFieldsMatch || r.MatchedEvents != 1 || d.Complete {
				t.Fatal(r)
			}
			// A different ID carrying the same class and response bytes passes a sum check.
			d.Events[0].ID = "aaaaaaaa-0000-4000-8000-000000000000"
			r, err = compareDraft(t, tc.month, d, rows)
			if err != nil || r.LedgerFieldsMatch || r.LedgerOnly != 1 || r.DraftOnly != 1 || r.Conflicting != 0 || len(r.Samples) != 2 {
				t.Fatal(r)
			}
			d.Events = append(d.Events, d.Events[0])
			if _, err := compareDraft(t, tc.month, d, rows); err == nil {
				t.Fatal("duplicate draft event accepted")
			}
			d.Events = d.Events[:1]
			d.Events[0].Started = next
			if _, err := compareDraft(t, tc.month, d, rows); err == nil {
				t.Fatal("next month accepted")
			}
		})
	}
}

func TestCheckDraftOnlyComparesLedgerFields(t *testing.T) {
	for _, test := range []struct{ name, reason string }{{"unattributed", "ledger_unattributed"}, {"different generation", "bucket_or_project"}, {"different class", "time_or_class"}, {"GET response mismatch", "byte_counters"}, {"non-GET payload", "byte_counters"}, {"independent payload only", ""}, {"independent payer only", ""}, {"unattributed on both sides", ""}} {
		t.Run(test.name, func(t *testing.T) {
			e, obs, _ := fixtureEvidence()
			e.Complete = false
			switch test.name {
			case "unattributed":
				obs[0].project = ""
			case "unattributed on both sides":
				obs[0].project, obs[0].generation = "", ""
				e.Events[0].Project, e.Events[0].Generation, e.Events[0].Payer = "", "", ""
			case "different generation":
				obs[0].generation = "other"
			case "different class":
				obs[0].class = "A"
			case "GET response mismatch":
				obs[0].response++
			case "non-GET payload":
				obs[0].get = false
			case "independent payload only":
				*e.Events[0].PayloadGETBytes = 3
			case "independent payer only":
				e.Events[0].Payer = "other"
			}
			r, err := compareDraft(t, "2026-12", e, obs)
			if err != nil || (r.Unbilled == 1) != (test.name == "unattributed on both sides") {
				t.Fatal(r, err)
			}
			if test.reason == "" {
				if !r.LedgerFieldsMatch {
					t.Fatal(r)
				}
			} else if r.LedgerFieldsMatch || r.Conflicting != 1 || len(r.Samples) != 1 || r.Samples[0].Reason != test.reason {
				t.Fatal(r)
			}
		})
	}
	e, _, _ := fixtureEvidence()
	e.Complete = false
	var many []observation
	for i := 0; i < 17; i++ {
		many = append(many, observation{id: fmt.Sprintf("00000000-0000-4000-8000-%012d", i)})
	}
	r, err := compareDraft(t, "2026-12", e, many)
	if err != nil || len(r.Samples) != 10 || r.DraftOnly != 1 || r.LedgerOnly != 17 {
		t.Fatal(r)
	}
}
