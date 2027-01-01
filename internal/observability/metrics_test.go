package observability

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestOff(t *testing.T) {
	m := Current()
	if m != nil || m.Registry() != nil {
		t.Fatal("metrics enabled by default")
	}
	m.InFlight(1)
	m.ObserveHTTP("GET", "/", 200, "http", time.Second, false)
	ctx, finish := Upstream(t.Context(), "pve", http.MethodGet)
	finish(0, syscall.ECONNREFUSED)
	w := httptest.NewRecorder()
	m.Handler("").ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if ctx != t.Context() || w.Code != 404 {
		t.Fatal("disabled metrics changed the context or served a scrape")
	}
}

func TestMetricsHandler(t *testing.T) {
	token := strings.Repeat("t", 32)
	h := NewMetrics("first").Handler(token)
	NewMetrics("second") // a second registry must not collide with or leak into the first
	for _, start := range []func(http.Handler) *httptest.Server{httptest.NewServer, httptest.NewTLSServer} {
		s := start(h)
		defer s.Close()
		for _, tc := range []struct {
			method, path, auth string
			status             int
		}{
			{"GET", "/metrics", "Bearer " + token, 200},
			{"GET", "/metrics", "", 401},
			{"GET", "/metrics", "Bearer " + strings.Repeat("x", 32), 401},
			{"GET", "/metrics", token, 401},
			{"GET", "/metrics", "prefix Bearer " + token, 401},
			{"GET", "/metrics", "Bearer " + token + "suffix", 401},
			{"GET", "/", "Bearer " + token, 404},
			{"GET", "/metrics/", "Bearer " + token, 404},
			{"POST", "/metrics", "Bearer " + token, 404},
			{"HEAD", "/metrics", "Bearer " + token, 404},
		} {
			r, err := http.NewRequest(tc.method, s.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			res, err := s.Client().Do(r)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || res.StatusCode != tc.status || res.Header.Get("Cache-Control") != "no-store" || strings.Contains(string(body), token) {
				t.Fatalf("%s %s: got %d, want %d, read error %v", tc.method, tc.path, res.StatusCode, tc.status, err)
			}
			switch tc.status {
			case 401:
				if len(body) != 0 || res.Header.Get("WWW-Authenticate") != "Bearer" {
					t.Fatal("expected bare bearer challenge")
				}
			case 200:
				if !strings.HasPrefix(res.Header.Get("Content-Type"), "text/plain") || strings.Contains(string(body), `version="second"`) {
					t.Fatal("expected private text registry")
				}
				for _, sample := range []string{`proxcloud_build_info{goversion=`, `version="first"} 1`, "go_goroutines ", "process_cpu_seconds_total "} {
					if !strings.Contains(string(body), sample) {
						t.Errorf("missing %s", sample)
					}
				}
			}
		}
	}
}

func TestUpstreamOutcomes(t *testing.T) {
	m := NewMetrics("test")
	defer Use(Current())
	Use(m)
	ctx := t.Context()
	deadline, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer stop()
	cancelled, cancel := context.WithCancel(ctx)
	for _, tc := range []struct {
		ctx    context.Context
		status int
		err    error
	}{
		{ctx, 200, nil}, {ctx, 404, nil}, {ctx, 500, io.ErrUnexpectedEOF},
		{ctx, 0, syscall.ECONNREFUSED}, {deadline, 0, deadline.Err()},
	} {
		_, finish := Upstream(tc.ctx, "pve", http.MethodGet)
		finish(tc.status, tc.err)
	}
	_, finish := Upstream(cancelled, "pve", http.MethodGet)
	cancel()
	finish(0, cancelled.Err())
	token := strings.Repeat("a", 32)
	r := httptest.NewRequest("GET", "/metrics", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	m.Handler(token).ServeHTTP(w, r)
	for outcome, count := range map[string]string{"ok": "1", "4xx": "1", "5xx": "1", "network": "2", "cancelled": "1"} {
		if !strings.Contains(w.Body.String(), `proxcloud_upstream_request_duration_seconds_count{outcome="`+outcome+`",system="pve"} `+count+"\n") {
			t.Errorf("expected %s %s attempts", count, outcome)
		}
	}
}
