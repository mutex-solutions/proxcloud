package s3meter

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const fakeCounter = `{"provider":"site","eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2026-12-31T23:59:59Z","bucket":"sample-bucket","scope":"object","method":"GET","status":206,"gatewayGETBytes":"519","payloadGETBytes":"410"}` + "\n"
const fakeOwner = `{"provider":"site","eventId":"01234567-1234-4000-8000-123456789012","startedAt":"2026-12-31T23:59:59Z","bucket":"sample-bucket","bucketResourceId":"gen-1","projectId":"project","billingProfileId":"payer"}` + "\n"

func draftMonth(t *testing.T, month string, now time.Time, counters, owners string) (MonthEvidence, error) {
	t.Helper()
	var out bytes.Buffer
	var e MonthEvidence
	report, err := DraftMonth(t.Context(), "site", month, now, strings.NewReader(counters), strings.NewReader(owners), t.TempDir(), &out)
	if err != nil {
		return e, err
	}
	if err := json.Unmarshal(out.Bytes(), &e); err != nil || report.Complete || report.Events != len(e.Events) {
		t.Fatalf("draft %s, report %+v: %v", out.String(), report, err)
	}
	return e, nil
}

// An archive with more rows than one run comes out joined and in order, and leaves no temporary file.
func TestS3DraftOfAnyLength(t *testing.T) {
	defer func(n int) { sortRun = n }(sortRun)
	sortRun = 7
	_, _, end := fixtureEvidence()
	const n = 100
	var counters, owners strings.Builder
	for i := range n {
		id := fmt.Sprintf("%012d", i*37%n) // every number below n once, in no order
		counters.WriteString(strings.Replace(fakeCounter, "123456789012", id, 1))
		owners.WriteString(strings.Replace(fakeOwner, "123456789012", fmt.Sprintf("%012d", i*61%n), 1))
	}
	dir := t.TempDir()
	var out bytes.Buffer
	report, err := DraftMonth(t.Context(), "site", "2026-12", end, strings.NewReader(counters.String()), strings.NewReader(owners.String()), dir, &out)
	var e MonthEvidence
	if err != nil || json.Unmarshal(out.Bytes(), &e) != nil || report.Events != n || len(e.Events) != n || strings.Count(out.String(), "\n") != n+1 {
		t.Fatalf("report %+v: %v", report, err)
	}
	for i, v := range e.Events {
		if want := fmt.Sprintf("01234567-1234-4000-8000-%012d", i); v.ID != want || v.Payer != "payer" {
			t.Fatalf("event %d: %+v", i, v)
		}
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("left behind: %v %v", left, err)
	}
	counters.WriteString(strings.Replace(fakeCounter, "123456789012", "000000000050", 1))
	owners.WriteString(strings.Replace(fakeOwner, "123456789012", "000000000050", 1))
	if _, err := draftMonth(t, "2026-12", end, counters.String(), owners.String()); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Fatalf("a duplicate in another run: %v", err)
	}
}

func TestS3DraftJoinsButNeverAttests(t *testing.T) {
	_, rows, end := fixtureEvidence()
	c, o := fakeCounter, fakeOwner
	d, err := draftMonth(t, "2026-12", end, c, o)
	if err != nil {
		t.Fatal(err)
	}
	if d.Complete || len(d.Events) != 1 || *d.Events[0].PayloadGETBytes != 410 || *d.Events[0].GatewayGETBytes != 519 || d.CounterArchive != fmt.Sprintf("%x", sha256.Sum256([]byte(c))) || d.OwnershipArchive != fmt.Sprintf("%x", sha256.Sum256([]byte(o))) {
		t.Fatalf("unexpected draft: %+v", d)
	}
	if _, err := verifyMonth("site", d, end, rows); err == nil {
		t.Fatal("unsigned incomplete input accepted as complete")
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readSigned(b, "", ""); err == nil {
		t.Fatal("draft accepted as signed envelope")
	}
	// Only a simulated subsequent independent completeness review, never the
	// publisher itself, permits the existing verifier to consume this projection.
	d.Complete = true
	if _, err := verifyMonth("site", d, end, rows); err != nil {
		t.Fatal("cannot feed existing period schema", err)
	}
	c2 := strings.NewReplacer("9012", "9013", `"object"`, `"bucket"`).Replace(c)
	o2 := strings.Replace(o, "9012", "9013", 1)
	d, err = draftMonth(t, "2026-12", end, c2+c, o+o2)
	if err != nil || len(d.Events) != 2 || d.Events[0].Class != "B" || d.Events[1].Class != "A" {
		t.Fatal("order or classes", d, err)
	}
}

func TestS3DraftRejectsIncompleteOrConflictingInputs(t *testing.T) {
	_, _, end := fixtureEvidence()
	for _, kind := range []string{"live", "boundary", "extra-counter", "duplicate-counter", "duplicate-owner", "duplicate-name", "unknown-field", "secret", "partial-row", "absent-bytes", "negative", "non-get", "oversize-row", "wrong-provider", "wrong-scope", "subsecond", "wrong-generation-owner", "half-owner", "empty", "non-2xx"} {
		t.Run(kind, func(t *testing.T) {
			c, o, now := fakeCounter, fakeOwner, end
			switch kind {
			case "live":
				now = end.Add(-time.Nanosecond)
			case "boundary":
				c = strings.Replace(c, "2026-12-31T23:59:59Z", "2027-01-01T00:00:00Z", 1)
			case "extra-counter":
				o = ""
			case "duplicate-counter":
				c += c
			case "duplicate-owner":
				o += o
			case "duplicate-name":
				c = strings.Replace(c, `"method":`, `"METHOD":"PUT","method":`, 1)
			case "unknown-field":
				c = strings.Replace(c, `"scope":`, `"extra":123,"scope":`, 1)
			case "secret":
				o = strings.Replace(o, `"bucketResourceId":`, `"SENSITIVE_TEST":"SENSITIVE_TEST","bucketResourceId":`, 1)
			case "partial-row":
				o = strings.TrimSuffix(o, "\n")
			case "absent-bytes":
				c = strings.Replace(c, `,"payloadGETBytes":"410"`, "", 1)
			case "negative":
				c = strings.Replace(c, "410", "-1", 1)
			case "non-get":
				c = strings.Replace(c, `"GET"`, `"HEAD"`, 1)
			case "oversize-row":
				o = strings.Repeat(" ", 4100) + o
			case "wrong-provider":
				o = strings.Replace(o, "site", "other", 1)
			case "wrong-scope":
				c = strings.Replace(c, "object", "root", 1)
			case "subsecond":
				c = strings.Replace(c, ":59Z", ":59.5Z", 1)
			case "wrong-generation-owner":
				c += strings.Replace(c, "9012", "9013", 1)
				o += strings.NewReplacer("9012", "9013", `"payer"`, `"other"`).Replace(o)
			case "half-owner":
				o = strings.Replace(o, `"project"`, `""`, 1)
			case "empty":
				o, c = "", ""
			case "non-2xx":
				c = strings.Replace(c, "206", "403", 1)
			}
			got, err := draftMonth(t, "2026-12", now, c, o)
			if err == nil || got.Events != nil || strings.Contains(err.Error(), "SENSITIVE_TEST") {
				t.Fatalf("unsafe draft or diagnostic: %v, %v", got, err)
			}
		})
	}
}
