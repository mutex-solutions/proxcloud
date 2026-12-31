package githubapp

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

type runnerTransportFunc func(*http.Request) (*http.Response, error)

func (f runnerTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func runnerResponse(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Status: http.StatusText(code), Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}
}

func TestRunnerSDKUsesScopedInstallationAndRealSessionFlow(t *testing.T) {
	// Fixed process-local transport, real SDK request construction and no
	// sockets. Only the existing generated test App key is used for signing.
	c, _, mux := fixture(t)
	c.app.Purpose = Runners
	proof := RunnerOrganization{Organization: "acme", OrganizationID: 55, InstallationID: 123, GitHubUserID: 7}
	const groups = "/orgs/acme/actions/runner-groups"
	mux.HandleFunc("GET /app/installations/123", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":123,"app_id":7,"account":{"login":"acme","id":55,"type":"Organization"}}`)
	})
	mux.HandleFunc("GET "+groups, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"total_count":1,"runner_groups":[{"id":2,"name":"Default"}]}`)
	})
	mux.HandleFunc("GET "+groups+"/2", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"id":2,"name":"Default","inherited":false,"allows_public_repositories":false}`)
	})
	mux.HandleFunc("POST /app/installations/123/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		permission := "read"
		if string(data) == `{"permissions":{"organization_self_hosted_runners":"write"}}` {
			permission = "write"
		} else if string(data) != `{"permissions":{"organization_self_hosted_runners":"read"}}` {
			t.Errorf("unscoped token request: %s", data)
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"token":%q,"expires_at":"2099-01-01T00:00:00Z","permissions":{"metadata":"read","organization_self_hosted_runners":%q}}`, permission+"-only", permission)
	})
	base := fakeGitHub{mux}
	actions := "https://broker.actions.githubusercontent.com"
	polls, acks, closes := 0, 0, 0
	bearer := "eyJhbGciOiJSUzI1NiJ9." + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, time.Now().Add(time.Hour).Unix())) + ".fixture"
	c.http.Transport = runnerTransportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.github.com" {
			if r.URL.Path == "/orgs/acme/actions/runners/registration-token" {
				if r.Header.Get("Authorization") != "Bearer write-only" {
					t.Fatalf("wrong installation credential for registration")
				}
				return runnerResponse(r, 201, `{"token":"registration-fixture","expires_at":"2099-01-01T00:00:00Z"}`), nil
			}
			if r.URL.Path == "/actions/runner-registration" {
				return runnerResponse(r, 200, fmt.Sprintf(`{"url":%q,"token":%q}`, actions, bearer)), nil
			}
			return base.RoundTrip(r)
		}
		if r.URL.Host != "broker.actions.githubusercontent.com" {
			t.Fatalf("unexpected host: %s", r.URL.Host)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/sessions") && r.Method == http.MethodPost:
			return runnerResponse(r, 200, fmt.Sprintf(`{"sessionId":"7b678fcf-1dea-43a2-a503-ee09baf323f8","runnerScaleSet":{"id":42},"messageQueueAccessToken":"queue-fixture","messageQueueUrl":%q}`, actions+"/message-queue")), nil
		case strings.HasSuffix(r.URL.Path, "/message-queue") && r.Method == http.MethodGet:
			polls++
			if r.URL.Query().Get("lastMessageId") != "100000006" || r.Header.Get("X-ScaleSetMaxCapacity") != "4" {
				t.Errorf("SDK did not send durable cursor/capacity: %s", r.URL)
			}
			return runnerResponse(r, 200, `{"messageType":"RunnerScaleSetJobMessages","messageId":100000007,"statistics":{"totalAssignedJobs":2,"totalRunningJobs":1},"body":"[]"}`), nil
		case strings.HasSuffix(r.URL.Path, "/message-queue/100000007") && r.Method == http.MethodDelete:
			acks++
			return runnerResponse(r, 204, ""), nil
		case strings.Contains(r.URL.Path, "/sessions/") && r.Method == http.MethodDelete:
			closes++
			return runnerResponse(r, 204, ""), nil
		}
		t.Fatalf("unexpected SDK request: %s %s", r.Method, r.URL)
		return nil, ErrUnavailable
	})
	sdk, err := c.RunnerScaleSetSDK(t.Context(), proof, "Default", 2)
	if err != nil {
		t.Fatal(err)
	}
	session, err := sdk.MessageSessionClient(t.Context(), 42, "pool")
	if err != nil {
		t.Fatal(RunnerSDKError(err))
	}
	m, err := session.GetMessage(t.Context(), 100000006, 4)
	if err != nil || m == nil || m.MessageID != 100000007 || m.Statistics.TotalAssignedJobs != 2 {
		t.Fatalf("SDK response %+v %v", m, RunnerSDKError(err))
	}
	if err := session.DeleteMessage(t.Context(), m.MessageID); err != nil {
		t.Fatal(RunnerSDKError(err))
	}
	if err := session.Close(t.Context()); err != nil || polls != 1 || acks != 1 || closes != 1 {
		t.Fatalf("session calls: poll=%d ack=%d close=%d %v", polls, acks, closes, RunnerSDKError(err))
	}
}

func TestRunnerSDKDeniesUntrustedBrokerAndRedactsErrors(t *testing.T) {
	tr := runnerSDKTransport{next: runnerTransportFunc(func(*http.Request) (*http.Response, error) { t.Fatal("network-bound request escaped"); return nil, nil })}
	for _, target := range []string{"https://localhost/", "http://broker.actions.githubusercontent.com/", "https://broker.actions.githubusercontent.com.evil.test/", "https://api.github.com/app/installations/9/access_tokens", "https://user@broker.actions.githubusercontent.com/", "https://broker.actions.githubusercontent.com:444/"} {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodPost, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.RoundTrip(r); err == nil {
			t.Fatalf("permitted %s", target)
		}
	}
	if got := RunnerSDKError(fmt.Errorf("sensitive body: %w", scaleset.JobStillRunningError)); got != scaleset.JobStillRunningError {
		t.Fatalf("wrapped provider content escaped: %v", got)
	}
}

func TestRunnerSDKAbsenceRequiresCompleteList(t *testing.T) {
	for _, route := range []string{
		"/_apis/distributedtask/pools/0/agents?agentName=pc-runner-slot",
		"/_apis/runtime/runnerscalesets?runnerGroupId=2",
	} {
		for _, body := range []string{`{"count":0,"value":[]}`, `{}`, `{"count":0,"value":[{}]}`, `{"count":1,"value":[]}`} {
			tr := runnerSDKTransport{next: runnerTransportFunc(func(r *http.Request) (*http.Response, error) {
				return runnerResponse(r, http.StatusOK, body), nil
			})}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://broker.actions.githubusercontent.com"+route, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := tr.RoundTrip(req)
			if res != nil {
				_ = res.Body.Close()
			}
			if (err == nil) != (body == `{"count":0,"value":[]}`) {
				t.Fatalf("unexpected lookup result for %s: %v", body, err)
			}
		}
	}
}
