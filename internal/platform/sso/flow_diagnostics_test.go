package sso

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

type flowListTransport func(*http.Request) (*http.Response, error)

func (f flowListTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFlowListDiagnostics(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		err    error
		reason string
		absent []string
	}{
		{name: "complete list", status: 200, body: `[{"alias":"proxcloud first login"},{"alias":"proxcloud post login"}]`},
		{name: "post-login definition absent", status: 200, body: `[{"alias":"proxcloud first login"}]`, absent: []string{flowPostLogin}},
		{name: "empty list", status: 200, body: `[]`, absent: []string{flowFirstLogin, flowPostLogin}},
		{name: "listing endpoint not found", status: 404, body: `{"error":"not found"}`, reason: "endpoint_not_found"},
		{name: "listing unavailable", status: 503, body: `{"error":"unavailable"}`, reason: "request_failed"},
		{name: "read timeout", err: context.DeadlineExceeded, reason: "timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kc := &KCAdmin{
				base: "https://identity.example.invalid", realm: "fixture", token: "fixture", exp: time.Now().Add(time.Hour),
				http: &http.Client{Transport: flowListTransport(func(r *http.Request) (*http.Response, error) {
					if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/authentication/flows") {
						t.Fatalf("unexpected request: %s %s", r.Method, r.URL.Path)
					}
					if tt.err != nil {
						return nil, tt.err
					}
					return &http.Response{StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(tt.body))}, nil
				})},
			}
			aliases, err := kc.FlowAliases(context.Background())
			if tt.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || flowListFailure(err) != tt.reason {
				t.Fatalf("listing error = %v; want reason %q", err, tt.reason)
			}
			if tt.status == http.StatusNotFound && !errors.Is(err, errFlowListNotFound) {
				t.Fatalf("listing 404 = %v; want errFlowListNotFound", err)
			}
			if got := missingPlatformFlows(aliases, err); !slices.Equal(got, tt.absent) {
				t.Fatalf("missing = %v; want %v", got, tt.absent)
			}
		})
	}
}
