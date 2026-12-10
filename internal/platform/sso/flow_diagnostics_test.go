package sso

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

type flowListTransport func(*http.Request) (*http.Response, error)

func (f flowListTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// transportTimeout is shaped like the transport's TLS handshake timeout: a net.Error that times out
// without wrapping context.DeadlineExceeded.
type transportTimeout struct{}

func (transportTimeout) Error() string   { return "net/http: TLS handshake timeout" }
func (transportTimeout) Timeout() bool   { return true }
func (transportTimeout) Temporary() bool { return true }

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
		{name: "transport timeout", err: transportTimeout{}, reason: "timeout"},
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

// The logs pinPlatform writes: a failed read gives only the fixed reason (no upstream body, no
// missing-flows warning); a successful incomplete read names only the expected aliases it lacks.
func TestPinPlatformFlowLogs(t *testing.T) {
	const upstream = "upstream-body-must-not-be-logged"
	tests := []struct {
		name        string
		flowStatus  int
		flowBody    string
		want        []string
		mustNotHave []string
	}{
		{name: "failed read", flowStatus: 503, flowBody: upstream,
			want:        []string{"could not read the realm's flow list", "reason=request_failed"},
			mustNotHave: []string{upstream, "expected flows are missing", flowFirstLogin, flowPostLogin}},
		{name: "incomplete read", flowStatus: 200, flowBody: `[{"alias":"proxcloud first login"},{"alias":"other flow"}]`,
			want:        []string{"expected flows are missing", flowPostLogin},
			mustNotHave: []string{"could not read", flowFirstLogin, "other flow"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kc := &KCAdmin{
				base: "https://identity.example.invalid", realm: "fixture", token: "fixture", exp: time.Now().Add(time.Hour),
				http: &http.Client{Transport: flowListTransport(func(r *http.Request) (*http.Response, error) {
					status, body := 200, "{}"
					switch {
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/authentication/flows"):
						status, body = tt.flowStatus, tt.flowBody
					case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/identity-provider/instances"):
						body = `[{"alias":"google","providerId":"google"}]`
					case r.Method == http.MethodPut: // the pin write fails, so no audit is needed here
						status = 500
					}
					return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
				})},
			}
			var logs bytes.Buffer
			s := &Service{kc: kc, log: slog.New(slog.NewTextHandler(&logs, nil))}
			if _, err := s.pinPlatform(context.Background()); err == nil {
				t.Fatal("the failed pin write was not reported")
			}
			// Only the flow lines: the failed pin write logs the request path on its own line.
			var flowLines []string
			for _, l := range strings.Split(logs.String(), "\n") {
				if strings.Contains(l, "flow") {
					flowLines = append(flowLines, l)
				}
			}
			got := strings.Join(flowLines, "\n")
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("flow logs lack %q:\n%s", w, got)
				}
			}
			for _, w := range tt.mustNotHave {
				if strings.Contains(got, w) {
					t.Errorf("flow logs contain %q:\n%s", w, got)
				}
			}
		})
	}
}
