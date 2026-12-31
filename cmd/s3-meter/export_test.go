package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
)

func TestIndependentExportsToDraft(t *testing.T) {
	t.Setenv("S3_METER_POSTGRES_DSN", "")
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := func(name string) string { return filepath.Join(dir, name) }
	put := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(file(name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const first, last = "2020-01-01T00:00:00Z", "2020-01-31T23:59:59Z"
	const header = `{"provider":"site","source":"edge","seq":%d,`
	const watermark = header + `"watermark":{"from":"2020-01-01T00:00:00Z","until":"2020-02-01T00:00:00Z"}}` + "\n"
	id := func(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }
	request := func(n int, ts, method, scope string, status, response int) string {
		return fmt.Sprintf(header+`"entry":{"eventId":%q,"startedAt":%q,"bucket":"sample","method":%q,"scope":%q,"status":%d,"responseBytes":%d}}`+"\n", n, id(n), ts, method, scope, status, response)
	}
	delivery := func(seq, n int, ts, outcome string, body int) string {
		return fmt.Sprintf(header+`"entry":{"eventId":%q,"startedAt":%q,"outcome":%q,"bodyBytes":%d}}`+"\n", seq, id(n), ts, outcome, body)
	}
	// A client retry gets its own ID. Deliveries can finish in another order
	// and in February: the request start determines both joins and the month.
	requests := request(1, first, "GET", "object", 200, 101) +
		request(2, last, "GET", "object", 206, 222) +
		request(3, last, "GET", "object", 206, 333) +
		request(4, last, "POST", "object", 200, 77) +
		request(5, last, "GET", "bucket", 200, 444) +
		fmt.Sprintf(watermark, 6)
	deliveries := delivery(1, 1, first, "finished", 0) +
		delivery(2, 3, last, "finished", 210) +
		delivery(3, 2, last, "interrupted", 17) +
		delivery(4, 5, last, "finished", 240) +
		fmt.Sprintf(watermark, 5)
	const funding = `"funding":[{"projectId":"p1","billingProfileId":"direct","projectRevision":"initial","fundingOrganizationId":"-","organizationRevision":"-"},{"projectId":"p2","billingProfileId":"inherited","projectRevision":"rev1","fundingOrganizationId":"org","organizationRevision":"rev2"}]`
	const before = `{"provider":"site","month":"2020-01","observedAt":"2019-12-31T23:59:59Z",` + funding + `,"buckets":[]}`
	const after = `{"provider":"site","month":"2020-01","observedAt":"2020-02-01T01:00:00Z",` + funding + `,"buckets":[
		{"bucket":"sample","bucketResourceId":"new","projectId":"p2","from":"2020-01-03T00:00:00Z","until":"2020-02-01T00:00:00Z"},
		{"bucket":"sample","bucketResourceId":"old","projectId":"p1","from":"2020-01-01T00:00:00Z","until":"2020-01-02T00:00:00Z"}]}`
	put("requests", requests)
	put("deliveries", deliveries)
	put("before", before)
	put("after", after)
	var out bytes.Buffer
	invoke := func(dest string, args ...string) error {
		out.Reset()
		args = append(args, "-month", "2020-01", "-provider", "site", "-out", file(dest))
		return run(t.Context(), args, nil, &out)
	}
	counters := []string{"export-counters", "-source", "edge", "-requests", file("requests"), "-deliveries", file("deliveries")}
	owners := []string{"export-owners", "-counters", file("counters"), "-before", file("before"), "-after", file("after")}
	if err := invoke("counters", counters...); err != nil {
		t.Fatal(err)
	}
	var report s3meter.CounterExport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Complete || report.Source != "edge" || report.Month != "2020-01" || report.MeasuredGETs != 4 || report.InterruptedGETs != 1 ||
		report.RequestsA != 2 || report.RequestsB != 3 || report.PayloadGETBytes != 467 || report.GatewayResponseBytes != 1100 {
		t.Fatalf("counter report %s: %v", out.String(), err)
	}
	if err := invoke("owners", owners...); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `{"matchedEvents":5,"unbilledWithoutBucket":0,"unbilledWithoutFunding":0,"complete":false}`) {
		t.Fatalf("owner report %s", out.String())
	}
	if err := invoke("draft", "draft", "-counters", file("counters"), "-owners", file("owners")); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(file("draft"))
	var d s3meter.MonthEvidence
	if err != nil || json.Unmarshal(b, &d) != nil || d.Complete || len(d.Events) != 5 {
		t.Fatalf("draft: %s, %v", b, err)
	}
	for i, v := range d.Events {
		gen, project, payer, ts := "new", "p2", "inherited", last
		if i == 0 {
			gen, project, payer, ts = "old", "p1", "direct", first
		}
		if v.ID != id(i+1) || v.Started.Format(time.RFC3339) != ts || v.Generation != gen || v.Project != project ||
			v.Payer != payer || v.Class != string("BBBAA"[i]) ||
			*v.GatewayGETBytes != []int64{101, 222, 333, 0, 444}[i] || *v.PayloadGETBytes != []int64{0, 17, 210, 0, 240}[i] {
			t.Fatalf("event %d: %s", i, b)
		}
	}
	for _, tc := range []struct{ name, input, old, new string }{
		{"request gap", "requests", `"seq":2`, `"seq":3`},
		{"wrong source", "deliveries", `"edge"`, `"other"`},
		{"no request watermark", "requests", fmt.Sprintf(watermark, 6), ""},
		{"short delivery watermark", "deliveries", "2020-02-01", "2020-01-31"},
		{"missing response", "requests", `,"responseBytes":101`, ""},
		{"missing measured zero", "deliveries", `,"bodyBytes":0`, ""},
		{"impossible body", "deliveries", `"bodyBytes":17`, `"bodyBytes":223`},
		{"missing delivery", "deliveries", id(2), id(8)},
		{"duplicate retry", "requests", id(3), id(2)},
		{"wrong start", "deliveries", last, first},
		{"next month", "requests", request(4, last, "POST", "object", 200, 77), request(4, "2020-02-01T00:00:00Z", "POST", "object", 200, 77)},
		{"ambiguous field", "requests", `"method":"POST"`, `"method":"POST","status":200`},
		{"sensitive field", "requests", `"bucket":`, `"url":"SENSITIVE_TEST","bucket":`},
		{"late opening", "before", "2019-12-31", "2020-01-01"},
		{"incomplete funding", "after", `"rev1"`, `""`},
		{"overlap", "after", "2020-01-03", "2020-01-01"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := map[string]string{"before": before, "after": after, "requests": requests, "deliveries": deliveries}[tc.input]
			put(tc.input, strings.Replace(src, tc.old, tc.new, 1))
			defer put(tc.input, src)
			args := counters
			if tc.input == "before" || tc.input == "after" {
				args = owners
			}
			err := invoke("invalid", args...)
			if err == nil || strings.Contains(err.Error(), "SENSITIVE_TEST") || out.Len() != 0 {
				t.Fatalf("accepted or leaked invalid data: %v %s", err, out.String())
			}
			if _, err := os.Stat(file("invalid")); !os.IsNotExist(err) {
				t.Fatal("published a partial archive")
			}
		})
	}

	// A request whose owner or payer is not proven stays in the month without one, and does not stop the export.
	for _, tc := range []struct{ name, input, old, new, report string }{
		{"no initial funding", "before", `"p2"`, `"missing"`, `"unbilledWithoutBucket":0,"unbilledWithoutFunding":4`},
		{"changed payer", "after", `"inherited"`, `"different"`, `"unbilledWithoutBucket":0,"unbilledWithoutFunding":4`},
		{"project A-B-A", "after", `"rev1"`, `"rev3"`, `"unbilledWithoutBucket":0,"unbilledWithoutFunding":4`},
		{"org A-B-A", "after", `"rev2"`, `"rev3"`, `"unbilledWithoutBucket":0,"unbilledWithoutFunding":4`},
		{"generation gap", "after", first, "2020-01-01T00:00:01Z", `"unbilledWithoutBucket":1,"unbilledWithoutFunding":0`},
		{"subsecond ambiguity", "after", first, "2020-01-01T00:00:00.1Z", `"unbilledWithoutBucket":1,"unbilledWithoutFunding":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := map[string]string{"before": before, "after": after}[tc.input]
			put(tc.input, strings.Replace(src, tc.old, tc.new, 1))
			defer put(tc.input, src)
			for _, name := range []string{"partial-owners", "partial-draft"} {
				if err := os.Remove(file(name)); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			if err := invoke("partial-owners", owners...); err != nil || !strings.Contains(out.String(), tc.report) {
				t.Fatalf("report %s: %v", out.String(), err)
			}
			if err := invoke("partial-draft", "draft", "-counters", file("counters"), "-owners", file("partial-owners")); err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(file("partial-draft"))
			var d s3meter.MonthEvidence
			if err != nil || json.Unmarshal(b, &d) != nil || len(d.Events) != 5 {
				t.Fatalf("draft: %s, %v", b, err)
			}
			for i, v := range d.Events {
				unbilled := (i == 0) == strings.Contains(tc.report, `Bucket":1`)
				if (v.Payer == "") != unbilled || (v.Generation == "") != unbilled || (v.Project == "") != unbilled {
					t.Fatalf("event %d: %+v", i, v)
				}
			}
		})
	}
}
