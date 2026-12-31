package s3meter

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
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

// verifyMonth is Seal without the envelope and the database.
func verifyMonth(provider string, e MonthEvidence, now time.Time, rows []observation) (Period, error) {
	m, err := newMonthVerifier(provider, e, now)
	if err != nil {
		return Period{}, err
	}
	if len(rows) != len(e.Events) {
		return Period{}, errEventsDiffer
	}
	for i, v := range e.Events {
		if err := m.add(v, rows[i]); err != nil {
			return Period{}, err
		}
	}
	return m.period()
}

// A request whose owner the ownership authority cannot prove is signed without one. It is counted and never billed, and the
// rest of the month is. The digest is the one of the whole evidence as one JSON document, as in earlier versions.
func TestS3PeriodWithoutOwner(t *testing.T) {
	e, rows, end := fixtureEvidence()
	v, r := e.Events[0], rows[0]
	v.ID, v.Generation, v.Project, v.Payer = strings.Replace(v.ID, "9012", "9013", 1), "", "", ""
	r.id, r.generation, r.project = v.ID, "", ""
	e.Events, rows = append(e.Events, v), append(rows, r)
	for _, ledgerOwner := range []string{"", "gen-1"} {
		rows[1].generation, rows[1].project = ledgerOwner, ledgerOwner
		p, err := verifyMonth("site", e, end, rows)
		if err != nil || len(p.Lines) != 1 || p.Lines[0].RequestsB != 1 || p.Lines[0].PayloadGETBytes != 410 || p.Unbilled != (UnbilledUsage{RequestsB: 1, PayloadGETBytes: 410}) {
			t.Fatalf("projection %+v: %v", p, err)
		}
		if b, err := json.Marshal(e); err != nil || p.EvidenceSHA256 != fmt.Sprintf("%x", sha256.Sum256(b)) {
			t.Fatalf("digest %s of %s: %v", p.EvidenceSHA256, b, err)
		}
	}
	e.Events[1].Payer = "payer"
	if _, err := verifyMonth("site", e, end, rows); err == nil {
		t.Fatal("half an owner accepted")
	}
}

func TestS3VerifiedPeriod(t *testing.T) {
	e, rows, end := fixtureEvidence()
	p, err := verifyMonth("site", e, end, rows)
	if err != nil || len(p.Lines) != 1 || p.Lines[0].PayloadGETBytes != 410 || p.Lines[0].RequestsB != 1 || !validDigest(p.EvidenceSHA256) {
		t.Fatalf("projection %+v: %v", p, err)
	}
	for _, kind := range []string{"month-open", "missing", "extra", "same-count-wrong-id", "owner", "generation", "unmatched", "missing-payer", "wrong-byte", "payload-missing", "over-response", "wrong-provider", "no-archive", "month-boundary", "incomplete", "non-get-bytes"} {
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
