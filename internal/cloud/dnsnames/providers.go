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
	"math/rand/v2"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Driver is one provider's API with one credential. Errors are a refusal,
// ErrUnavailable or errTooMany, never the provider's text or a request URL.
// Guarded sets can signal errSetChanged. Unguarded sets must provide a
// current, uncached hasTXT read and send nothing after ctx ends. Each write
// must land or be dropped within the late-write window (arrives) from send.
type Driver interface {
	// Zones reads the single named zone, or all pages for a listing provider.
	// A partial list is an error, not proof of which domains the key sees.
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

// Field is one input of a provider's form.
type Field struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Secret bool   `json:"secret"`
	Help   string `json:"help"`

	Optional bool     `json:"optional"`
	Kind     string   `json:"kind"`
	Choices  []string `json:"choices,omitempty"`
	Max      int      `json:"max,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
}

// Provider describes a DNS API. Its address is fixed by the driver, never
// taken from a field.
type Provider struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Fields []Field `json:"fields"`

	Levels []string      `json:"levels"`
	Zones  string        `json:"zones"`
	Writes string        `json:"writes"`
	Reach  string        `json:"reach"`
	Proof  string        `json:"proof"`
	Wait   time.Duration `json:"-"`
	Poll   time.Duration `json:"-"`
	TTL    int           `json:"ttl"` // zero if the driver reads it from the zone
	Guide  string        `json:"guide"`

	open   func(fields map[string]string, base string) (Driver, error)
	refuse func(fields map[string]string) string // public advice only; never include values
}

// MarshalJSON exposes the provider timings in seconds, not Go nanoseconds.
func (p Provider) MarshalJSON() ([]byte, error) {
	type row Provider
	return json.Marshal(struct {
		row
		Wait int `json:"wait"`
		Poll int `json:"poll"`
	}{row(p), int(p.Wait / time.Second), int(p.Poll / time.Second)})
}

// Providers are the providers a credential can name. Cloudflare and its token
// must stay first for older consoles.
var Providers = []Provider{{
	ID: "cloudflare", Name: "Cloudflare", Fields: []Field{{
		Name: "token", Label: "API token", Secret: true, Kind: "line", Max: 128, Pattern: cfToken.String(),
		Help: rightsMsg + ". Make it for one domain alone. The Global API Key is not taken: it opens the whole account",
	}},
	Levels: []string{"certificates", "records"}, Zones: "list", Writes: "values",
	Reach: "The token can change all DNS records in zones where it has DNS Edit permission.",
	Proof: "fake", Wait: 90 * time.Second, Poll: 5 * time.Second, TTL: cfProofTTL, Guide: "#cloudflare",
	open: func(fields map[string]string, base string) (Driver, error) {
		return cloudflare{endpoint: cmp.Or(base, cloudflareAPI), token: fields["token"]}, nil
	},
	refuse: refuseCloudflare,
}, {
	ID: "digitalocean", Name: "DigitalOcean", Fields: []Field{{
		Name: "token", Label: "Personal access token", Secret: true, Kind: "line", Max: 128, Pattern: `^dop_v1_[A-Za-z0-9_-]+$`,
		Help: "Choose the custom scopes domain:read and domain:update to list domains and add or remove DNS records. Do not edit _acme-challenge records by hand during a check, certificate order or renewal.",
	}},
	Levels: []string{"certificates"}, Zones: "list", Writes: "values",
	Reach: "The token can change all DNS records for every domain on your DigitalOcean team. Use the CNAME instead if offered.",
	Proof: "fake", Wait: time.Minute, Poll: 5 * time.Second, TTL: digitalOceanTTL, Guide: "#digitalocean",
	open: func(fields map[string]string, base string) (Driver, error) {
		return digitalOcean{endpoint: cmp.Or(base, digitalOceanAPI), token: fields["token"]}, nil
	},
}, {
	ID: "desec", Name: "deSEC", Fields: []Field{{
		Name: "token", Label: "API token", Secret: true, Kind: "line", Max: 128, Pattern: `^[!-~]+$`,
		Help: "Use a default deny policy and allow TXT writes at each exact challenge name",
	}},
	Levels: []string{"certificates"}, Zones: "list", Writes: "set",
	Reach: "Without write policies, the token can change DNS records across the account. Ordinary tokens can still read all domains in the account.",
	Proof: "fake", Wait: 120 * time.Second, Poll: 4 * time.Second, Guide: "#desec",
	open: func(fields map[string]string, base string) (Driver, error) {
		return desec{endpoint: cmp.Or(base, desecAPI), token: fields["token"]}, nil
	},
}}

func providerByID(id string) *Provider {
	for i := range Providers {
		if Providers[i].ID == id {
			return &Providers[i]
		}
	}
	return nil
}

func (p *Provider) records() bool {
	return p != nil && slices.Contains(p.Levels, "records")
}

// RecordProviders are the providers that can connect a zone, including the site's own.
func RecordProviders() []Provider {
	return slices.DeleteFunc(slices.Clone(Providers), func(p Provider) bool { return !p.records() })
}

var fieldName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{0,31}$`)

func (f Field) valid(v string) bool {
	if strings.TrimSpace(v) == "" || f.Max > 0 && len(v) > f.Max {
		return false
	}
	if f.Kind == "line" && strings.ContainsAny(v, "\r\n") || f.Kind == "choice" && !slices.Contains(f.Choices, v) {
		return false
	}
	if f.Pattern != "" {
		matched, _ := regexp.MatchString(f.Pattern, v)
		return matched
	}
	return true
}

func (p *Provider) validate(fields map[string]string) error {
	for name := range fields {
		if slices.ContainsFunc(p.Fields, func(f Field) bool { return name == f.Name }) {
			continue
		}
		// Only echo a short identifier that is not itself a supplied value.
		for _, value := range fields {
			if !fieldName.MatchString(name) || name == value {
				return httpx.BadRequest("Unknown DNS credential field")
			}
		}
		return httpx.BadRequest("Unknown field: " + name)
	}
	for _, f := range p.Fields {
		v, ok := fields[f.Name]
		if !ok && f.Optional {
			continue
		}
		if !f.valid(v) {
			// Keep the existing advice for malformed tokens and global keys.
			if p.ID == "cloudflare" {
				return httpx.BadRequest("Invalid field token. " + refuseCloudflare(fields))
			}
			return httpx.BadRequest("Missing or invalid field: " + f.Name)
		}
	}
	if p.refuse != nil {
		if msg := p.refuse(fields); msg != "" {
			return httpx.BadRequest(msg)
		}
	}
	return nil
}

// ErrUnavailable means the request may or may not have taken effect, unless it is throttled.
var ErrUnavailable = errors.New("DNS provider is unavailable")

var errTooMany = errors.New("DNS provider lists more than the portal reads")

// throttled is the answer 429. The provider refuses such a request before it does anything, so it cannot take effect later,
// and it says nothing about the credential.
type throttled struct {
	after time.Duration // the wait the provider asks for, 0 when it names none
	wrote bool          // the change itself was answered as done, only the look at it afterwards was refused
}

func (e *throttled) Error() string { return ErrUnavailable.Error() + ": status 429" }
func (e *throttled) Unwrap() error { return ErrUnavailable }

// patiently repeats a proof's change while the provider's rate limit refuses it, if ctx leaves time for the wait it asks for.
func patiently(ctx context.Context, change func() error) error {
	for {
		err := change()
		var slow *throttled
		end, ok := ctx.Deadline()
		if !errors.As(err, &slow) || slow.after == 0 || !ok || time.Until(end) <= slow.after {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(slow.after):
		}
	}
}

// A refusal means nothing changed. Keep the status, code and local metadata, never the provider's text.
type refusal struct {
	status, code int
	provider     string
	recordDenied bool // a write policy can deny the record without refusing the token
}

func (e *refusal) Error() string {
	return fmt.Sprintf("%s refused the request: status %d, code %d", cmp.Or(e.provider, "cloudflare"), e.status, e.code)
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
	link       string
	retryAfter time.Duration
}

// Retry only reads. After a lost write the caller must look up the value first.
func providerRequest(ctx context.Context, method, target string, headers map[string]string, in any) (providerReply, error) {
	for tries := 1; ; tries++ {
		reply, err := sendProviderRequest(ctx, method, target, headers, in)
		if method != http.MethodGet || tries == 3 || !errors.Is(err, ErrUnavailable) || reply.status/100 == 3 || reply.retryAfter > 10*time.Second {
			return reply, err
		}
		pause := reply.retryAfter
		if pause == 0 {
			pause = 50*time.Millisecond + rand.N(100*time.Millisecond)
		}
		select {
		case <-ctx.Done():
			return reply, networkError(ctx.Err())
		case <-time.After(pause):
		}
	}
}

// A driver may read the numeric code from a refusal's body. Do not wrap
// transport errors: they contain the URL.
func sendProviderRequest(ctx context.Context, method, target string, headers map[string]string, in any) (providerReply, error) {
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
	reply.link = strings.Join(res.Header.Values("Link"), ",")
	reply.body, err = io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		reply.body = nil // an incomplete refusal has a status, not a trusted code
	}
	switch {
	case reply.status >= 500 || reply.status == http.StatusTooManyRequests || reply.status/100 == 3:
		after := res.Header.Get("Retry-After")
		if secs, e := strconv.ParseUint(after, 10, 32); e == nil || errors.Is(e, strconv.ErrRange) {
			reply.retryAfter = time.Duration(secs) * time.Second
		} else if at, e := http.ParseTime(after); e == nil {
			reply.retryAfter = max(time.Until(at), 0)
		}
		if reply.status == http.StatusTooManyRequests {
			return reply, &throttled{after: reply.retryAfter}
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
