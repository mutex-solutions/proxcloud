package project

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

type reportRoundTrip func(*http.Request) (*http.Response, error)

func (f reportRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRegistryImageReportLookup(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	digest := "sha256:" + strings.Repeat("a", 64)
	fixture := func(repo, digest string, at time.Time) string {
		return fmt.Sprintf(`{"version":1,"repository":%q,"digest":%q,"reportedAt":%q,"counts":{"critical":0,"high":0,"medium":0,"low":0,"unknown":0},"logs":"do not return"}`,
			repo, digest, at.Format(time.RFC3339))
	}
	current := fixture("demo/apps/api", digest, now.Add(-24*time.Hour))
	for _, tc := range []struct {
		name, status, payload string
		code                  int
		unavailable           bool
	}{
		{"present with explicit zero counts", "CURRENT", current, 200, false},
		{"stale by provider timestamp", "STALE", fixture("demo/apps/api", digest, now.Add(-25*time.Hour)), 200, false},
		{"missing", "MISSING", "", 404, false},
		{"provider unavailable", "", "provider private error", 503, true},
		{"foreign repo with same digest", "", fixture("other/apps/api", digest, now), 200, true},
		{"different digest in own repository", "", fixture("demo/apps/api", "sha256:"+strings.Repeat("c", 64), now), 200, true},
		{"future report", "", fixture("demo/apps/api", digest, now.Add(6*time.Minute)), 200, true},
		{"missing count", "", strings.Replace(current, `,"unknown":0`, "", 1), 200, true},
		{"negative count", "", strings.Replace(current, `"high":0`, `"high":-1`, 1), 200, true},
		{"oversize export", "", current + strings.Repeat(" ", 16<<10), 200, true},
		{"trailing data", "", current + `{}`, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			o := &ociRegistry{base: "https://registry.invalid", pass: func() (string, error) { return "fixture", nil }, http: &http.Client{Transport: reportRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				q := r.URL.Query()
				if r.Method != http.MethodGet || r.URL.Host != "registry.invalid" || r.URL.Path != registry.ImageReportPath || r.Body != nil ||
					q.Get("repository") != "demo/apps/api" || q.Get("digest") != digest || r.Header.Get("Authorization") != "Bearer fixture" {
					t.Error("expected only an authenticated GET for the exact report key")
				}
				return &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(tc.payload))}, nil
			})}}
			got, err := o.readImageReport(context.Background(), "demo", "apps/api", digest, now)
			if calls != 1 || (err != nil) != tc.unavailable {
				t.Fatalf("calls=%d, err=%v", calls, err)
			}
			if tc.unavailable {
				return
			}
			if got.Status != tc.status || got.Digest != digest || got.Repository != "apps/api" {
				t.Fatalf("incorrect view: %+v", got)
			}
			if tc.status == "MISSING" {
				if got.Counts != nil || got.ReportedAt != nil {
					t.Fatal("missing report included counts or a report date")
				}
				return
			}
			b, err := json.Marshal(got)
			if err != nil || !strings.Contains(string(b), `"high":0`) || strings.Contains(string(b), "do not return") {
				t.Fatal("view did not preserve a real zero count without leaking provider detail")
			}
		})
	}
}
