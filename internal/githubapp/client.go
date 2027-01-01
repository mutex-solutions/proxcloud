// Package githubapp is the GitHub.com App client. It has no token cache or
// persistent state. In particular it never uses the template registry PAT.
package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

type Purpose string

const (
	Builds      Purpose = "builds"
	Agents      Purpose = "agents"
	Runners     Purpose = "runners"
	api                 = "https://api.github.com"
	maxResponse         = 4 << 20

	// secondaryLimitWait is the least that GitHub asks for after a secondary rate limit without a time of its own.
	secondaryLimitWait = time.Minute
)

var (
	ErrConfig       = errors.New("invalid GitHub App credentials or permissions")
	ErrResponse     = errors.New("invalid GitHub response")
	errOversized    = fmt.Errorf("%w: size limit exceeded", ErrResponse)
	ErrUnavailable  = errors.New("GitHub request failed")
	ErrExpired      = errors.New("GitHub token expired")
	ErrInstallation = errors.New("GitHub installation missing or suspended")
	ErrRepository   = errors.New("GitHub repository changed or unavailable")
	ErrIncomplete   = errors.New("incomplete GitHub list")
	identifier      = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}$`)
	clientID        = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,100}$`)
)

// StatusError deliberately excludes URLs, headers and response bodies: even
// the request path can carry a single-use manifest conversion code.
type StatusError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("GitHub HTTP %d", e.Status) }

type Config struct {
	Purpose      Purpose `json:"purpose"`
	AppID        int64   `json:"appId"`
	ClientID     string  `json:"clientId"`
	Slug         string  `json:"slug"`
	ClientSecret string  `json:"-"`
	PrivateKey   string  `json:"-"`
}

type Client struct {
	app  Config
	key  *rsa.PrivateKey
	http *http.Client
	now  func() time.Time
}

func (c Config) String() string  { return fmt.Sprintf("GitHub App %d (%s)", c.AppID, c.Purpose) }
func (c *Client) String() string { return c.app.String() }
func (a *Access) String() string { return "GitHub repository access" }

func transport() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func New(cfg Config) (*Client, error) {
	if (cfg.Purpose != Builds && cfg.Purpose != Agents && cfg.Purpose != Runners) || cfg.AppID <= 0 || !clientID.MatchString(cfg.ClientID) ||
		!identifier.MatchString(cfg.Slug) || cfg.ClientSecret == "" || len(cfg.ClientSecret) > 1024 || len(cfg.PrivateKey) > 16384 {
		return nil, ErrConfig
	}
	block, rest := pem.Decode([]byte(cfg.PrivateKey))
	if block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return nil, ErrConfig
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, _ = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		k, _ := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ = k.(*rsa.PrivateKey)
	}
	if key == nil || key.N.BitLen() < 2048 || key.Validate() != nil {
		return nil, ErrConfig
	}
	cfg.PrivateKey = ""
	return &Client{app: cfg, key: key, http: transport(), now: time.Now}, nil
}

func (c *Client) jwt() (string, error) {
	now := c.now()
	claims, _ := json.Marshal(map[string]any{"iss": c.app.ClientID, "iat": now.Add(-time.Minute).Unix(), "exp": now.Add(9 * time.Minute).Unix()})
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, c.key, crypto.SHA256, digest[:])
	if err != nil {
		return "", ErrConfig
	}
	return unsigned + "." + encode(sig), nil
}

type request struct {
	url, token, accept, etag string
	post                     any
	status                   int
}

func (c *Client) do(ctx context.Context, q request, out any) (http.Header, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	method := http.MethodGet
	var body io.Reader
	if q.post != nil {
		data, err := json.Marshal(q.post)
		if err != nil {
			return nil, ErrConfig
		}
		method, body = http.MethodPost, bytes.NewReader(data)
	}
	r, err := http.NewRequestWithContext(ctx, method, q.url, body)
	if err != nil {
		return nil, ErrConfig
	}
	if q.accept == "" {
		q.accept = "application/vnd.github+json"
	}
	r.Header.Set("Accept", q.accept)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if r.URL.Host == "api.github.com" {
		r.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	if q.token != "" {
		r.Header.Set("Authorization", "Bearer "+q.token)
	}
	if q.etag != "" {
		r.Header.Set("If-None-Match", q.etag)
	}
	resp, err := c.http.Do(r)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	if q.status == 0 {
		q.status = http.StatusOK
	}
	if resp.StatusCode != q.status {
		e := &StatusError{Status: resp.StatusCode}
		_, draft := q.post.(draftPull)
		if seconds, err := strconv.ParseUint(resp.Header.Get("Retry-After"), 10, 32); err == nil {
			e.RetryAfter = time.Duration(seconds) * time.Second
		} else if deadline, err := http.ParseTime(resp.Header.Get("Retry-After")); err == nil {
			e.RetryAfter = max(0, deadline.Sub(c.now()))
		} else if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
				e.RetryAfter = max(0, time.Unix(reset, 0).Sub(c.now()))
			}
		} else if resp.StatusCode == http.StatusForbidden || draft && resp.StatusCode == http.StatusUnprocessableEntity {
			// Only the text distinguishes these refusals. Never pass it to the caller.
			text, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			text = bytes.ToLower(text)
			if resp.StatusCode == http.StatusForbidden && bytes.Contains(text, []byte("secondary rate")) {
				e.RetryAfter = secondaryLimitWait
			} else if draft && (bytes.Contains(text, []byte("draft pull requests are not supported")) || bytes.Contains(text, []byte("draft pull requests are not available"))) {
				return resp.Header, errNoDrafts
			}
		}
		return resp.Header, e
	}
	if out != nil {
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
		if err != nil {
			return nil, ErrResponse
		}
		if len(data) > maxResponse {
			return nil, errOversized
		}
		if raw, ok := out.(*string); ok {
			*raw = string(data)
		} else if json.Unmarshal(data, out) != nil {
			return nil, ErrResponse
		}
	}
	return resp.Header, nil
}

// Check proves possession of the key against the client ID and compares the
// App's identity and entire permission set, not just its contents grant.
func (c *Client) Check(ctx context.Context) error {
	jwt, err := c.jwt()
	if err != nil {
		return err
	}
	var app struct {
		ID          int64
		Slug        string
		ClientID    string `json:"client_id"`
		Permissions map[string]string
	}
	if _, err := c.do(ctx, request{url: api + "/app", token: jwt}, &app); err != nil {
		return err
	}
	if app.ID != c.app.AppID || app.Slug != c.app.Slug || (app.ClientID != "" && app.ClientID != c.app.ClientID) {
		return ErrConfig
	}
	return checkPermissions(c.app.Purpose, app.Permissions)
}

func checkPermissions(purpose Purpose, got map[string]string) error {
	if got["metadata"] == "read" {
		delete(got, "metadata")
	}
	if purpose == Builds && len(got) == 1 && got["contents"] == "read" {
		return nil
	}
	if purpose == Runners && len(got) == 1 && got[runnerPermission] == "write" {
		return nil
	}
	if purpose == Agents && len(got) == 2 && got["contents"] == "write" && got["pull_requests"] == "write" {
		return nil
	}
	return ErrConfig
}

// ConvertManifest is called only after consuming the operator's one-use state.
func ConvertManifest(ctx context.Context, purpose Purpose, code string) (Config, error) {
	return (&Client{http: transport(), now: time.Now}).convert(ctx, purpose, code)
}

func (c *Client) convert(ctx context.Context, purpose Purpose, code string) (Config, error) {
	if !identifier.MatchString(code) || (purpose != Builds && purpose != Agents && purpose != Runners) {
		return Config{}, ErrConfig
	}
	var app struct {
		ID           int64
		Slug, PEM    string
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Permissions  map[string]string
	}
	if _, err := c.do(ctx, request{url: api + "/app-manifests/" + code + "/conversions", post: struct{}{}, status: 201}, &app); err != nil {
		return Config{}, err
	}
	if err := checkPermissions(purpose, app.Permissions); err != nil {
		return Config{}, err
	}
	cfg := Config{purpose, app.ID, app.ClientID, app.Slug, app.ClientSecret, app.PEM}
	if _, err := New(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
