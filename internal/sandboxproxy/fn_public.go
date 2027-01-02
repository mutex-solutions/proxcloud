package sandboxproxy

// fn_public.go: public mode. The same binary, started with FUNCTION_PUBLIC_DOMAIN, is the second proxy of a sandbox
// cluster's functions, the one that faces the internet. It serves <name>-<6 hex>.<public zone> for the functions whose
// Deployment carries the public mark (label proxcloud.io/function-exposure=public), and nothing else: a function
// without the mark, a host nobody has, a sandbox host and every other name get the same 404, and nothing is woken or
// counted for them.
//
// Before the wake, the activity report and the load count, in this order (PublicFunctionHandler):
//   - the host: the request's Host alone (never X-Forwarded-Host), lower case, without its port and a trailing dot. With
//     custom domains (fn_domains.go) it must also be the name the TLS connection was opened for (421);
//   - the mark, from one list of the marked Deployments read at most every fnCacheTTL (K8sFnPublicLookup); a list
//     that could not be read again is not served from (502);
//   - the caller token: the SHA-256 of the Proxcloud-Function-Token header against the Deployment's
//     proxcloud.io/function-auth-sha256, in constant time. "none" takes every caller; a missing or malformed hash
//     takes none (401). The header never reaches the instance;
//   - the rate limit: a token bucket per function. A request that failed the token draws from a bucket of its own,
//     so that callers without the token cannot keep a function's callers at 429.
//
// Then a body cap (413), a bound on how long an instance may take to start its answer (504), and the end of a served
// request (a stream or a WebSocket too) within seconds of its function losing the mark. The
// checks of the host, the mark and the token are made again right before an instance gets the request, which may have
// waited for one. The listener's bounds (the header read, idle connections, connections per replica) are set in
// cmd/sandbox-proxy.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

// The public mark, as the function package writes it on a function's Deployment (fn_public_test.go checks the two
// against each other).
const (
	fnLabelExposure       = "proxcloud.io/function-exposure" // "public": served by the public proxy
	fnAnnotationRateLimit = "proxcloud.io/function-rate-limit"
	fnAnnotationAuth      = "proxcloud.io/function-auth-sha256"
	fnAuthNone            = "none"
	fnTokenHeader         = "Proxcloud-Function-Token"
	fnNeedsToken          = "The function needs a valid " + fnTokenHeader + " header" // the message of a 401
)

// fnMarkEvery is how often a served request looks whether its function still has the mark. With a list at most
// fnCacheTTL old, a request ends within fnCacheTTL+fnMarkEvery (and a list call) of the mark going.
const fnMarkEvery = time.Second

// fnStuckAfter is how long a request that was ended may still hang before its connection is closed (closeConn).
const fnStuckAfter = 3 * fnMarkEvery

// FnPublic makes the function handler the public proxy's (PublicFunctionHandler).
type FnPublic struct {
	// RateLimit is the provider's: what a function is served at when its Deployment names no usable limit, and the
	// most one may name (a function may lower it, never raise it).
	RateLimit sandbox.RateLimit
	// Replicas is how many replicas share the traffic: each allows a function its limit divided by it, so that
	// together they allow the limit (fnLimiter).
	Replicas int
	// MaxBodyBytes caps a request's body (413). ResponseHeaderTimeout bounds how long an instance may take to start its
	// answer once the request reached it (504). MaxConnections caps the connections one replica takes at once (the
	// listener's, set in cmd/sandbox-proxy).
	MaxBodyBytes          int64
	ResponseHeaderTimeout time.Duration
	MaxConnections        int
	// Domains are the custom domains (fn_domains.go); nil: none are served.
	Domains *FnDomains
}

// NewFnPublic returns the public mode with its defaults: the provider default limit, one replica, a 32 MiB body, 60 s
// to start an answer, 1000 connections.
func NewFnPublic() *FnPublic {
	return &FnPublic{RateLimit: sandbox.DefaultPublicRateLimit, Replicas: 1, MaxBodyBytes: 32 << 20,
		ResponseHeaderTimeout: 60 * time.Second, MaxConnections: 1000}
}

// ParseRateLimit reads "<rps>/<burst>", the form of the rate-limit annotation: false for anything else, a number below
// 1 or above sandbox.MaxPublicRate included.
func ParseRateLimit(s string) (sandbox.RateLimit, bool) {
	r, b, ok := strings.Cut(s, "/")
	rps, err1 := strconv.Atoi(r)
	burst, err2 := strconv.Atoi(b)
	l := sandbox.RateLimit{RPS: rps, Burst: burst}
	return l, ok && err1 == nil && err2 == nil && l.Check() == nil
}

// limit is the rate limit f is served at: the one its Deployment names, never above the provider's; none or a
// malformed one is the provider's.
func (p *FnPublic) limit(f Fn) (rps, burst int) {
	rps, burst = p.RateLimit.RPS, p.RateLimit.Burst
	if f.RPS > 0 && f.Burst > 0 {
		rps, burst = min(rps, f.RPS), min(burst, f.Burst)
	}
	return rps, burst
}

// authorized checks got, a request's caller token, against f's hash: "none" takes every caller; a hash that is missing
// (a token function whose token was not minted yet) or is no SHA-256 in hex matches no token.
func authorized(f Fn, got string) bool {
	if f.Auth == fnAuthNone {
		return true
	}
	if got == "" {
		return false
	}
	sum := sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(f.Auth)) == 1
}

// admit runs the public proxy's checks on a request for f, after its host: the mark, the token, the rate limit and the
// body cap, in this order. A refusal is the status, Retry-After and message to answer with; code 0 lets the request
// in, without its token header and with its body capped.
func (p *FnPublic) admit(w http.ResponseWriter, r *http.Request, f Fn, limits, refused *fnLimiter) (code int, retryAfter, msg string) {
	if !f.Public { // a function without the mark is, here, a host nobody has
		return http.StatusNotFound, "", "The function was not found"
	}
	ok := authorized(f, r.Header.Get(fnTokenHeader))
	r.Header.Del(fnTokenHeader)
	rps, burst := p.limit(f)
	switch now := time.Now(); {
	case !ok && !refused.allow(f.ID, rps, burst, now):
		return http.StatusTooManyRequests, "1", "Too many requests"
	case !ok:
		return http.StatusUnauthorized, "", fnNeedsToken
	case !limits.allow(f.ID, rps, burst, now):
		return http.StatusTooManyRequests, "1", "Too many requests"
	case r.ContentLength > p.MaxBodyBytes:
		return http.StatusRequestEntityTooLarge, "", "The request body is too large"
	}
	r.Body = http.MaxBytesReader(w, r.Body, p.MaxBodyBytes)
	return 0, "", ""
}

// fnLimiter is the rate limit of the public functions: a token bucket each, of burst tokens, refilled rps a second.
// Each of the replicas that share the traffic allows its share, the limit divided by their number (a burst of one at
// least), so that together they allow the limit and no more.
//
// ponytail: exact while the load balancer spreads a function's requests evenly over that number of replicas; one that
// restarts or takes over the address hands each function its share of the burst again, and so does dropping the buckets
// wholesale past 4096 functions. A shared counter when the limit must be exact.
type fnLimiter struct {
	replicas int
	mu       sync.Mutex
	m        map[string]*fnBucket
}

type fnBucket struct {
	tokens float64
	at     time.Time
}

// allow takes a token of the function's bucket: false when it has none. A limit below 1 is the provider default,
// never none.
func (l *fnLimiter) allow(id string, rps, burst int, now time.Time) bool {
	if rps <= 0 || burst <= 0 {
		rps, burst = sandbox.DefaultPublicRateLimit.RPS, sandbox.DefaultPublicRateLimit.Burst
	}
	n := float64(max(l.replicas, 1))
	rate, most := float64(rps)/n, max(float64(burst)/n, 1)
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.m[id]
	if b == nil {
		if l.m == nil || len(l.m) > 4096 {
			l.m = map[string]*fnBucket{}
		}
		b = &fnBucket{tokens: most, at: now}
		l.m[id] = b
	}
	b.tokens = min(most, b.tokens+now.Sub(b.at).Seconds()*rate)
	if b.at = now; b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// K8sFnPublicLookup is the public proxy's lookup: the functions that carry the mark, all of them in one LIST that is
// kept for fnCacheTTL and shared by the requests that find it old, and every host label answered from it. One nobody
// has, or a function's without the mark, is not in the list and costs the cluster nothing. A LIST that fails is kept
// for fnCacheTTL too: the cluster is read at most once a period, and nothing is served from an older list.
func K8sFnPublicLookup(c FnLister) FnLookup {
	return fnListLookup(c, fnLabelExposure+"=public", fnCacheTTL)
}

// K8sFnPublicPods is K8sFnPods for the public proxy: of a function's pods only the ones that carry the mark themselves.
// The Deployment gets it at once, its pods as they are replaced, and the network lets the proxy reach no other.
func K8sFnPublicPods(c FnLister) FnPods {
	return fnListPods(c, ","+fnLabelExposure+"=public")
}

// PublicFunctionHandler is the public proxy's handler: function hosts under domain (the public zone, lower case) of
// the functions lookup names with the mark, and the 404 of an unknown host for everything else. lookup is asked on
// every request and while one is served, so it must answer from memory (K8sFnPublicLookup); waker carries the public
// proxy's own bearer.
func PublicFunctionHandler(domain string, pub *FnPublic, lookup FnLookup, pods FnPods, waker *Waker, act *Activity, log *slog.Logger) http.Handler {
	return fnHandler(domain, lookup, pods, waker, act, &fnHeld{}, pub, log)
}

// watchMark returns a child of ctx that ends once host no longer names f with the mark. A list the cluster did not
// give is no "no": the request goes on.
func watchMark(ctx context.Context, lookup FnLookup, host string, f Fn) (context.Context, context.CancelFunc) {
	return watch(ctx, func(ctx context.Context) bool {
		g, err := lookup(ctx, host)
		return errors.Is(err, ErrNotFound) || (err == nil && (!g.Public || g.ID != f.ID))
	})
}

type fnConnKey struct{}

// ConnContext is the public listener's http.Server.ConnContext: it keeps the connection for closeConn.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if t, ok := c.(*tls.Conn); ok { // below TLS, whose Close may wait to send a last alert
		c = t.NetConn()
	}
	return context.WithValue(ctx, fnConnKey{}, c)
}

// closeConn closes the connection of the request with the context ctx, and so every request on it. It is for a request
// that was ended and still hangs: over HTTP/2 a client that reads nothing blocks the frame under way, and the reset of
// the stream waits behind it. http.HTTP2Config.WriteByteTimeout is no way out: it ends downloads that are only slow.
func closeConn(ctx context.Context) {
	if c, ok := ctx.Value(fnConnKey{}).(net.Conn); ok {
		_ = c.Close()
	}
}

// errFnGone is the cause of a context that watch ended.
var errFnGone = errors.New("the function is no longer served here")

// watch returns a child of ctx that ends, with the cause errFnGone, once gone, asked every fnMarkEvery, says so.
func watch(ctx context.Context, gone func(context.Context) bool) (context.Context, context.CancelFunc) {
	served, end := context.WithCancelCause(ctx)
	go func() {
		t := time.NewTicker(fnMarkEvery)
		defer t.Stop()
		for {
			select {
			case <-served.Done():
				return
			case <-t.C:
				if gone(served) {
					end(errFnGone)
					return
				}
			}
		}
	}()
	return served, func() { end(nil) }
}
