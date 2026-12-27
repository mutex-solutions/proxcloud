package dnsnames

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"syscall"
	"time"
)

// Driver is one provider's API with one credential. Errors are a refusal,
// ErrUnavailable or errTooMany, never the provider's text or a request URL.
type Driver interface {
	// Zones returns all the domains the credential opens, or an error.
	Zones(ctx context.Context) ([]Zone, error)
	// AddTXT adds one value beside the others, unless it already stands there.
	AddTXT(ctx context.Context, zoneID, fqdn, value string) (id string, err error)
	// RemoveTXT removes just that value. Only an immediate undo has the id
	// from AddTXT; after a lost answer or a restart, look up the exact value.
	RemoveTXT(ctx context.Context, zoneID, fqdn, value, id string) (found bool, err error)
}

// Zoner is a driver that also opens a whole zone for editing.
type Zoner interface {
	Zone(zoneID, name string, refused func(context.Context)) Editor
}

// Field is one input of a provider's form. The extra rules are not on the wire.
type Field struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Secret bool   `json:"secret"`
	Help   string `json:"help"`

	Optional bool     `json:"-"`
	Kind     string   `json:"-"`
	Choices  []string `json:"-"`
	Max      int      `json:"-"`
	Pattern  string   `json:"-"`
}

// Provider describes a DNS API. Its address is fixed by the driver, never
// taken from a field. Only the existing form is sent in certificate-options.
type Provider struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Fields []Field `json:"fields"`

	Levels []string      `json:"-"`
	Zones  string        `json:"-"`
	Writes string        `json:"-"`
	Reach  string        `json:"-"`
	Proof  string        `json:"-"`
	Wait   time.Duration `json:"-"`
	Poll   time.Duration `json:"-"`
	TTL    int           `json:"-"`
	Guide  string        `json:"-"`

	open   func(fields map[string]string, base string) (Driver, error)
	refuse func(fields map[string]string) string
}

// Providers are the providers a credential can name.
var Providers = []Provider{{
	ID: "cloudflare", Name: "Cloudflare", Fields: []Field{{
		Name: "token", Label: "API token", Secret: true, Kind: "line", Max: 128, Pattern: cfToken.String(),
		Help: rightsMsg + ". Make it for one domain alone. The Global API Key is not taken: it opens the whole account",
	}},
	Levels: []string{"certificates", "records"}, Zones: "list", Writes: "values",
	Reach: "The token can change all DNS records of the domains it opens.",
	Proof: "fake", Wait: 90 * time.Second, Poll: 5 * time.Second, TTL: cfProofTTL, Guide: "#cloudflare",
	open: func(fields map[string]string, base string) (Driver, error) {
		return cloudflare{endpoint: cmp.Or(base, cloudflareAPI), token: fields["token"]}, nil
	},
	refuse: refuseCloudflare,
}}

func providerByID(id string) *Provider {
	for i := range Providers {
		if Providers[i].ID == id {
			return &Providers[i]
		}
	}
	return nil
}

// ErrUnavailable means the request may or may not have taken effect.
var ErrUnavailable = errors.New("cloudflare is unavailable")

var errTooMany = errors.New("cloudflare lists more than the portal reads")

// A refusal means nothing changed. Keep only the numbers.
type refusal struct{ status, code int }

func (e *refusal) Error() string {
	return fmt.Sprintf("cloudflare refused the request: status %d, code %d", e.status, e.code)
}

func (e *refusal) token() bool {
	return e.status == http.StatusUnauthorized || e.status == http.StatusForbidden || slices.Contains([]int{6003, 6111, 9109, 10000}, e.code)
}

// Never follow a redirect with a credential.
var providerClient = &http.Client{Timeout: 10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

type providerReply struct {
	status     int
	body       []byte
	retryAfter time.Duration
}

// providerRequest sends a single request. A driver may read the numeric code
// from a refusal's body. Do not wrap transport errors: they contain the URL.
func providerRequest(ctx context.Context, method, target string, headers map[string]string, in any) (providerReply, error) {
	var reply providerReply
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return reply, ErrUnavailable
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return reply, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := providerClient.Do(req)
	if err != nil {
		return reply, networkError(err)
	}
	defer res.Body.Close()
	reply.status = res.StatusCode
	reply.body, err = io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		reply.body = nil // an incomplete refusal has a status, not a trusted code
	}
	switch {
	case reply.status >= 500 || reply.status == http.StatusTooManyRequests || reply.status/100 == 3:
		after := res.Header.Get("Retry-After")
		if secs, e := strconv.ParseUint(after, 10, 32); e == nil {
			reply.retryAfter = time.Duration(secs) * time.Second
		} else if at, e := http.ParseTime(after); e == nil {
			reply.retryAfter = max(time.Until(at), 0)
		}
		return reply, fmt.Errorf("%w: status %d", ErrUnavailable, reply.status)
	case reply.status/100 == 4:
		return reply, &refusal{status: reply.status}
	case err != nil:
		return reply, fmt.Errorf("%w: an answer that is not its API's", ErrUnavailable)
	}
	return reply, nil
}

func networkError(err error) error {
	var ne net.Error
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("%w: %w", ErrUnavailable, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return fmt.Errorf("%w: %w", ErrUnavailable, context.DeadlineExceeded)
	case errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("%w: %w", ErrUnavailable, syscall.ECONNREFUSED)
	case errors.As(err, &cert), errors.As(err, &record):
		return fmt.Errorf("%w: TLS", ErrUnavailable)
	}
	return ErrUnavailable
}
