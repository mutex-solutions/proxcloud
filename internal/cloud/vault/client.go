// Package vault implements a fixed subset of OpenBao's v1 HTTP API. The
// installation owns the endpoint and trust material. No environment defaults,
// generic proxy, ambient token or automatic feature registration.
package vault

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// These are the only errors crossing the API boundary. In particular, do not
// wrap a url.Error: even the URL can contain sensitive customer path labels.
var (
	ErrInvalid     = errors.New("vault: invalid input")
	ErrIdentity    = errors.New("vault: namespace identity mismatch")
	ErrDenied      = errors.New("vault: access denied")
	ErrNotFound    = errors.New("vault: not found")
	ErrConflict    = errors.New("vault: version conflict")
	ErrRateLimited = errors.New("vault: rate limited")
	ErrUnavailable = errors.New("vault: backend unavailable")
	// ErrNoNewData: reads go on, but the site has no room or no fresh backup.
	ErrNoNewData = errors.New("vault: no new data at the moment")
)

const (
	privatePort = 9445
	maxResponse = 256 << 10
)

type Client struct {
	origin string
	http   *http.Client
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// New binds HTTPS to the recorded installation address, with Host and SNI
// set to its DNS name. Only the installation CA may authenticate the edge.
func New(host string, ip netip.Addr, ca, cert, key []byte) (*Client, error) {
	return newClient(host, netip.AddrPortFrom(ip, privatePort), ca, cert, key)
}

func newClient(host string, endpoint netip.AddrPort, ca, cert, key []byte) (*Client, error) {
	_, ipErr := netip.ParseAddr(host)
	if !endpoint.IsValid() || endpoint.Port() == 0 || endpoint.Addr().Zone() != "" ||
		endpoint.Addr().IsUnspecified() || endpoint.Addr().IsMulticast() ||
		len(host) > 253 || !strings.Contains(host, ".") || ipErr == nil {
		return nil, ErrInvalid
	}
	for label := range strings.SplitSeq(host, ".") {
		if !dnsLabel.MatchString(label) {
			return nil, ErrInvalid
		}
	}
	roots := x509.NewCertPool()
	identity, err := tls.X509KeyPair(cert, key)
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, ErrInvalid
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", endpoint.String())
		},
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12, ServerName: host,
			RootCAs: roots, Certificates: []tls.Certificate{identity},
		},
		TLSHandshakeTimeout: 5 * time.Second,
		IdleConnTimeout:     60 * time.Second,
		MaxConnsPerHost:     32,
		DisableCompression:  true,
	}
	return &Client{
		origin: "https://" + host + ":9445/v1/",
		http: &http.Client{
			Transport: transport, Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (c *Client) CloseIdleConnections() { c.http.CloseIdleConnections() }

func (c *Client) validToken(token string) bool {
	return c != nil && c.http != nil && len(token) > 0 && len(token) <= 8192 &&
		strings.IndexFunc(token, func(r rune) bool { return r < '!' || r > '~' }) == -1
}

func (c *Client) call(ctx context.Context, method, path, namespace, token string, in, out any) error {
	// The only token-free calls are an AppRole login and the two steps of a sign-in,
	// on pinned mTLS. A child namespace is always one that VerifyNamespace returned.
	login := token == "" && (method == http.MethodPost && (path == "auth/approle/login" || path == signInMount+"oidc/auth_url" && namespace != "") ||
		method == http.MethodGet && strings.HasPrefix(path, signInCallback) && namespace != "")
	if c == nil || c.http == nil || (!login && !c.validToken(token)) {
		return ErrInvalid
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return ErrInvalid
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if err != nil {
		return ErrInvalid
	}
	if !login {
		req.Header.Set("X-Vault-Token", token)
	}
	if namespace != "" {
		req.Header.Set("X-Vault-Namespace", namespace)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return ErrDenied
	case http.StatusNotFound:
		// An empty Bao LIST or absent item returns an explicit empty error
		// list. A proxy 404 or unknown endpoint is not proof of emptiness.
		if method == http.MethodGet && namespace != "" && (path == "secret/metadata?list=true" || path == "transit/keys?list=true" ||
			strings.HasPrefix(path, "secret/metadata/") || strings.HasPrefix(path, "transit/keys/")) {
			var empty struct{ Errors []string }
			body, err := io.ReadAll(io.LimitReader(res.Body, 4097))
			if err != nil || len(body) > 4096 || json.Unmarshal(body, &empty) != nil || empty.Errors == nil || len(empty.Errors) != 0 {
				return ErrUnavailable
			}
		}
		return ErrNotFound
	case http.StatusTooManyRequests:
		return ErrRateLimited
	case http.StatusConflict:
		return ErrConflict
	case http.StatusBadRequest:
		// OpenBao 2.7 also uses 400 for absent mounts and stale CAS.
		// Only match the exact operation and diagnostic; never expose it.
		var problem struct{ Errors []string }
		if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&problem) != nil || len(problem.Errors) != 1 {
			return ErrInvalid
		}
		if method == http.MethodGet && strings.HasPrefix(path, "sys/mounts/") &&
			problem.Errors[0] == "No secret engine mount at "+strings.TrimPrefix(path, "sys/mounts/")+"/" {
			return ErrNotFound
		}
		if strings.HasPrefix(path, "secret/data/") && method == http.MethodPost && problem.Errors[0] == "check-and-set parameter did not match the current version" {
			return ErrConflict
		}
		return ErrInvalid
	case http.StatusOK, http.StatusNoContent:
		if out == nil {
			return nil
		}
		b, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
		if err != nil || len(b) > maxResponse || json.Unmarshal(b, out) != nil {
			return ErrUnavailable
		}
		return nil
	default:
		return ErrUnavailable
	}
}
