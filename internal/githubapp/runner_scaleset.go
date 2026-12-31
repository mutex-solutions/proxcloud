package githubapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"
)

// RunnerScaleSetSDK constructs the pinned Actions SDK from the runners App
// only, scoped to the proved organization/installation. The private-group
// read also verifies the installation owner; only the caller's bound group
// may be used. App and installation secrets never leave this client boundary.
func (c *Client) RunnerScaleSetSDK(ctx context.Context, proof RunnerOrganization, name string, group int64) (*scaleset.Client, error) {
	if c == nil || c.app.Purpose != Runners || group < 1 {
		return nil, ErrConfig
	}
	actual, err := c.PrivateRunnerGroup(ctx, proof, name)
	if err != nil {
		return nil, err
	}
	if actual != group {
		return nil, ErrInstallation
	}
	return c.runnerScaleSetSDK(proof)
}

// RunnerRemovalSDK verifies the original installation and group by ID even
// when public repositories are now allowed. Callers only use it for drain.
func (c *Client) RunnerRemovalSDK(ctx context.Context, proof RunnerOrganization, group int64) (*scaleset.Client, error) {
	if _, err := c.runnerRemovalToken(ctx, proof, group); err != nil {
		return nil, err
	}
	return c.runnerScaleSetSDK(proof)
}

// RunnerSDKRetry repeats one request only: the exchange of a new registration token, which GitHub can refuse with 401 or
// 403 for a moment. The SDK adds these two codes to that request by itself, within Max. No other request is sent twice,
// also not after a lost answer or a rate limit.
func RunnerSDKRetry(cfg *scaleset.RetryConfig) {
	*cfg = scaleset.RetryConfig{
		Max:         3,
		MaxElapsed:  time.Minute,
		ShouldRetry: func(context.Context, *http.Response, error) (bool, error) { return false, nil },
		OnRateLimit: func(context.Context, *scaleset.RateLimitError) (time.Duration, bool) { return 0, false },
	}
}

func (c *Client) runnerScaleSetSDK(proof RunnerOrganization) (*scaleset.Client, error) {
	httpClient := *c.http
	httpClient.Timeout = 0 // caller and SDK bound the long poll
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	httpClient.Transport = runnerSDKTransport{
		next:      c.http.Transport,
		tokenPath: "/app/installations/" + strconv.FormatInt(proof.InstallationID, 10) + "/access_tokens",
		regPath:   "/orgs/" + proof.Organization + "/actions/runners/registration-token",
		now:       c.now,
	}
	var retry scaleset.RetryConfig
	RunnerSDKRetry(&retry)
	client, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
		GitHubConfigURL: "https://github.com/" + proof.Organization,
		InstallationID:  proof.InstallationID,
		SystemInfo:      scaleset.SystemInfo{System: "proxcloud", Subsystem: "runner-listener"},
	}, scaleset.JWTProviderFunc(func(ctx context.Context) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return c.jwt()
	}), scaleset.WithHTTPClient(&httpClient), scaleset.WithLogger(slog.New(slog.DiscardHandler)), scaleset.WithRetry(retry))
	if err != nil {
		return nil, ErrConfig
	}
	return client, nil
}

type runnerSDKTransport struct {
	next               http.RoundTripper
	tokenPath, regPath string
	now                func() time.Time
}

func (tr runnerSDKTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || u.Opaque != "" || u.Fragment != "" || req.Host != "" && req.Host != u.Host {
		return nil, ErrUnavailable
	}
	token := false
	switch host := u.Hostname(); {
	case host == "api.github.com":
		if req.Method != http.MethodPost || u.RawQuery != "" || u.RawPath != "" {
			return nil, ErrUnavailable
		}
		switch u.Path {
		case tr.tokenPath:
			token = true
			// SDK v0.5.0 otherwise asks for all installation permissions.
			body := []byte(`{"permissions":{"organization_self_hosted_runners":"write"}}`)
			req = req.Clone(req.Context())
			req.Body = io.NopCloser(bytes.NewReader(body))
			req.ContentLength = int64(len(body))
			req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		case tr.regPath, "/actions/runner-registration":
		default:
			return nil, ErrUnavailable
		}
	case strings.HasSuffix(host, ".actions.githubusercontent.com"):
		// Actions brokers and queue hosts are GitHub-controlled. Never follow
		// redirect or discovery to a caller-supplied/private service.
	default:
		return nil, ErrUnavailable
	}
	next := tr.next
	if next == nil {
		next = http.DefaultTransport
	}
	res, err := next.RoundTrip(req)
	if err != nil || res == nil || res.Body == nil {
		if res != nil && res.Body != nil {
			_ = res.Body.Close()
		}
		return nil, ErrUnavailable
	}
	if token || u.Hostname() == "api.github.com" && u.Path == tr.regPath {
		if res.StatusCode != http.StatusCreated {
			return res, nil // retain rate-limit/status information; no body reaches logs
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
		_ = res.Body.Close()
		var response struct {
			Token       string
			Expires     time.Time `json:"expires_at"`
			Permissions map[string]string
		}
		if err != nil || len(data) > maxResponse || json.Unmarshal(data, &response) != nil || response.Token == "" || !response.Expires.After(tr.now()) || token && checkPermissions(Runners, response.Permissions) != nil {
			return nil, ErrResponse
		}
		res.Body = io.NopCloser(bytes.NewReader(data))
	} else if res.StatusCode == http.StatusOK && req.Method == http.MethodGet &&
		(strings.HasSuffix(u.Path, "/_apis/runtime/runnerscalesets") && u.Query().Has("runnerGroupId") ||
			strings.HasSuffix(u.Path, "/_apis/distributedtask/pools/0/agents") && u.Query().Has("agentName")) {
		// The SDK can treat a missing or inconsistent list as empty. These
		// scoped reads must establish absence before releasing an intent.
		data, err := io.ReadAll(io.LimitReader(res.Body, 4*maxResponse+1))
		_ = res.Body.Close()
		var list struct {
			Count *int              `json:"count"`
			Value []json.RawMessage `json:"value"`
		}
		if err != nil || len(data) > 4*maxResponse || json.Unmarshal(data, &list) != nil || list.Count == nil || list.Value == nil || *list.Count != len(list.Value) {
			return nil, ErrResponse
		}
		res.Body = io.NopCloser(bytes.NewReader(data))
	} else {
		res.Body = &boundedRunnerResponse{ReadCloser: res.Body, reader: io.LimitReader(res.Body, 4*maxResponse)}
	}
	return res, nil
}

type boundedRunnerResponse struct {
	io.ReadCloser
	reader io.Reader
}

func (r *boundedRunnerResponse) Read(p []byte) (int, error) { return r.reader.Read(p) }

// RunnerSDKError normalizes SDK failures: SDK errors can include arbitrary
// provider bodies and URLs, so never expose or log them at caller boundaries.
func RunnerSDKError(err error) error {
	if err == nil {
		return nil
	}
	var limited *scaleset.RateLimitError
	if errors.As(err, &limited) {
		return &StatusError{Status: limited.StatusCode, RetryAfter: limited.RetryAfter}
	}
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, scaleset.ConflictError, scaleset.NotFoundError, scaleset.JobStillRunningError, scaleset.RunnerNotFoundError} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	return fmt.Errorf("runner scale set: %w", ErrUnavailable)
}
