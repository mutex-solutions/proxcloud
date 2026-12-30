package s3meter

import (
	"strings"
	"testing"
	"time"
)

func fixtureEvidence() (MonthEvidence, []observation, time.Time) {
	end := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	at := end.Add(-time.Second)
	var response, payload int64 = 519, 410
	e := IndependentEvent{ID: "01234567-1234-4000-8000-123456789012", Started: at, Bucket: "sample-bucket", Generation: "gen-1", Project: "project", Payer: "payer", Class: "B", GatewayGETBytes: &response, PayloadGETBytes: &payload}
	return MonthEvidence{Version: 1, Provider: "site", Month: "2026-12", Complete: true, CounterArchive: strings.Repeat("a", 64), OwnershipArchive: strings.Repeat("b", 64), Events: []IndependentEvent{e}}, []observation{{e.ID, e.Bucket, e.Generation, e.Project, e.Class, at, true, response}}, end
}

func TestS3VerifiedPeriod(t *testing.T) {
	e, rows, end := fixtureEvidence()
	p, err := verifyMonth("site", e, end, rows)
	if err != nil || len(p.Lines) != 1 || p.Lines[0].PayloadGETBytes != 410 || p.Lines[0].RequestsB != 1 || !validDigest(p.EvidenceSHA256) {
		t.Fatalf("projection %+v: %v", p, err)
	}
	for _, kind := range []string{"month-open", "missing", "extra", "same-count-wrong-id", "owner", "generation", "unmatched", "missing-payer", "wrong-byte", "payload-missing", "over-response", "wrong-provider", "no-archive", "duplicate", "month-boundary", "incomplete", "non-get-bytes"} {
		t.Run(kind, func(t *testing.T) {
			e, rows, end := fixtureEvidence()
			v := &e.Events[0]
			switch kind {
			case "month-open":
				end = end.Add(-time.Nanosecond)
			case "missing":
				e.Events = nil
			case "extra":
				rows = nil
			case "same-count-wrong-id":
				v.ID = "01234567-1234-4000-8000-123456789013"
			case "owner":
				v.Project = "other"
			case "generation":
				v.Generation = "other"
			case "unmatched":
				rows[0].project = ""
			case "missing-payer":
				v.Payer = ""
			case "wrong-byte":
				*v.GatewayGETBytes++
			case "payload-missing":
				v.PayloadGETBytes = nil
			case "over-response":
				*v.PayloadGETBytes = 900
			case "wrong-provider":
				e.Provider = "other"
			case "no-archive":
				e.CounterArchive = e.OwnershipArchive
			case "duplicate":
				e.Events = append(e.Events, *v)
				rows = append(rows, rows[0])
			case "month-boundary":
				rows[0].started = end
				v.Started = end
			case "incomplete":
				e.Complete = false
			case "non-get-bytes":
				rows[0].get = false
			}
			if _, err := verifyMonth("site", e, end, rows); err == nil {
				t.Fatal("unsafe period accepted")
			}
		})
	}
}
