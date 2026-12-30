package kamajik8s

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestListServicesCompleteInventory(t *testing.T) {
	const ns = "pc-db-p1"
	const cursor = "next+/="
	const broker = `{"metadata":{"name":"pc-d-00000001-pool-external-7","namespace":"pc-db-p1","labels":{"strimzi.io/cluster":"pc-d-00000001"}},"spec":{"type":"LoadBalancer"}}`
	page := func(meta, items string) string {
		return `{"kind":"ServiceList","apiVersion":"v1","metadata":{` + meta + `},"items":` + items + `}`
	}
	first := page(`"resourceVersion":"42","continue":`+strconv.Quote(cursor)+`,"remainingItemCount":1`, `[]`)
	last := page(`"resourceVersion":"42"`, `[`+broker+`]`)
	for _, tc := range []struct {
		name          string
		first, second string
		firstStatus   int
		secondStatus  int
		wantCursors   []string
		wantName      string
		wantError     bool
	}{
		{name: "complete", first: first, second: last, wantCursors: []string{"", cursor}, wantName: "pc-d-00000001-pool-external-7"},
		{name: "empty", first: page(`"resourceVersion":"42"`, `[]`), wantCursors: []string{""}},
		{name: "denied", firstStatus: http.StatusForbidden, wantCursors: []string{""}, wantError: true},
		{name: "expired after a valid page", first: first, secondStatus: http.StatusGone, wantCursors: []string{"", cursor}, wantError: true},
		{name: "malformed second page", first: first, second: `{"items":[]}`, wantCursors: []string{"", cursor}, wantError: true},
		{name: "inconsistent snapshot", first: first, second: strings.Replace(last, `"42"`, `"43"`, 1), wantCursors: []string{"", cursor}, wantError: true},
		{name: "second page missing item", first: first, second: page(`"resourceVersion":"42"`, `[]`), wantCursors: []string{"", cursor}, wantError: true},
		{name: "malformed continuation", first: page(`"resourceVersion":"42","continue":3`, `[]`), wantCursors: []string{""}, wantError: true},
		{name: "duplicate continuation", first: page(`"resourceVersion":"42","continue":"next","continue":""`, `[]`), wantCursors: []string{""}, wantError: true},
		{name: "repeated continuation", first: first, second: first, wantCursors: []string{"", cursor}, wantError: true},
		{name: "malformed item", first: page(`"resourceVersion":"42"`, `[null]`), wantCursors: []string{""}, wantError: true},
		{name: "wrong namespace", first: strings.Replace(last, ns, `pc-db-p2`, 1), wantCursors: []string{""}, wantError: true},
		{name: "malformed owner label", first: strings.Replace(last, `"strimzi.io/cluster":"pc-d-00000001"`, `"strimzi.io/cluster":{}`, 1), wantCursors: []string{""}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed := make(chan string, 8)
			c := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if want := fmt.Sprintf(pathServices, ns); r.Method != http.MethodGet || r.URL.Path != want || q.Get("limit") != strconv.Itoa(listPage) || q.Has("labelSelector") {
					t.Errorf("unexpected inventory request: %s %s %v", r.Method, r.URL.Path, q)
				}
				observed <- q.Get("continue")
				body, status := tc.first, tc.firstStatus
				if q.Get("continue") != "" {
					body, status = tc.second, tc.secondStatus
				}
				if status != 0 {
					w.WriteHeader(status)
				}
				_, _ = io.WriteString(w, body)
			})
			services, err := c.ListServices(t.Context(), ns)
			if tc.wantError {
				if err == nil || services != nil {
					t.Fatalf("partial inventory permitted: got %v, %v", services, err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else if tc.wantName == "" && len(services) != 0 || tc.wantName != "" && (len(services) != 1 || strValue(services[0]["metadata"].(map[string]any)["name"]) != tc.wantName) {
				t.Fatalf("unexpected inventory: %v", services)
			}
			var got []string
			for len(observed) > 0 {
				got = append(got, <-observed)
			}
			if !slices.Equal(got, tc.wantCursors) {
				t.Errorf("requested continuations %q, want %q", got, tc.wantCursors)
			}
		})
	}
}
