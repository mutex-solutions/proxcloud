package server

// limits.go — what the public API takes from one caller: how large a request body may be, and how many mutating
// requests one principal may send. Both are per replica and in memory.

import (
	"bytes"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Limits configures AppRouter's request limits. The zero value limits nothing.
type Limits struct {
	// MaxBodyBytes caps a request body on every route bodyLimits does not name. 0 = no cap.
	MaxBodyBytes int64
	// WriteRatePerMinute and WriteBurst are one principal's token bucket for POST, PUT, PATCH and DELETE.
	// WriteRatePerMinute 0 = no limit.
	WriteRatePerMinute int
	WriteBurst         int
}

// operatorBodyBytes is the cap on the operator surfaces: an operator uploads documents a tenant never sends (a
// provider's kubeconfig and CA bundle, an invoice template with its images).
const operatorBodyBytes = 16 << 20

var mediaContentPath = regexp.MustCompile(`^/api/v1/project/[^/]+/media/[^/]+/content$`)
var mediaCompletePath = regexp.MustCompile(`^/api/v1/project/[^/]+/media/[^/]+/complete$`)

// projectActionPath matches the two cloud action routes whose action is in the JSON body.
var projectActionPath = regexp.MustCompile(`^/api/v1/project/[^/]+/cloud/(?:[^/]+/)?action$`)

// readOnlyAdminPosts are the admin POST connection checks and read-only probes that store nothing.
var readOnlyAdminPosts = []*regexp.Regexp{
	regexp.MustCompile(`^/api/v1/admin/service/object-store/test$`),
	regexp.MustCompile(`^/api/v1/admin/service/proxmox/auth$`),
	regexp.MustCompile(`^/api/v1/admin/service/[^/]+/metrics-test$`),
	regexp.MustCompile(`^/api/v1/admin/service/[^/]+/object-store/test$`),
	regexp.MustCompile(`^/api/v1/admin/service/[^/]+/sandbox/release-check$`),
}

// readOnlyPostPatterns are every POST-path pattern the write limiter leaves out, for the route test.
func readOnlyPostPatterns() []*regexp.Regexp {
	out := append([]*regexp.Regexp(nil), auth.ReadOnlyPostPatterns()...)
	return append(out, readOnlyAdminPosts...)
}

func mediaUploadPath(r *http.Request) bool {
	match := func(p string) bool {
		switch r.Method {
		case http.MethodPut, http.MethodHead:
			return mediaContentPath.MatchString(p)
		case http.MethodPost:
			return mediaCompletePath.MatchString(p)
		}
		return false
	}
	return match(r.URL.Path) || match(r.URL.RawPath)
}

// bodyLimits are the routes whose bodies are not held to Limits.MaxBodyBytes, first match wins. limit 0 leaves the
// body to the handler, which streams it or has its own, larger cap; a signed request is still capped (bodyLimit). Every route that reads more than the default has
// to be here: the cap is applied before the router knows the handler.
var bodyLimits = []struct {
	method string
	path   *regexp.Regexp
	limit  int64
}{
	{http.MethodPut, mediaContentPath, media.UploadChunkSize},
	// A bucket object is streamed to the object store with its Content-Length; the bucket's quota is its bound.
	{http.MethodPost, regexp.MustCompile(`^/api/v1/project/[^/]+/cloud/[^/]+/upload-bucket-file$`), 0},
	// The disk handler streams one declared file.
	{http.MethodPost, regexp.MustCompile(`^/api/v1/project/[^/]+/cloud/[^/]+/upload-server-disk/[0-9]+$`), 0},
	// A template build context: the handler's own cap (2 GiB) and the project's context budget.
	{http.MethodPut, regexp.MustCompile(`^/e2b/templates/[^/]+/files/[^/]+/upload$`), 0},
	// A bank transfer's proof file, base64 in JSON: the handler caps it at 3 MiB and answers 413 itself.
	{http.MethodPost, regexp.MustCompile(`^/api/v1/payment/[^/]+/bank-transfers/[^/]+/submit$`), 0},
	// The operator surfaces.
	{"", regexp.MustCompile(`^/(api/v1/admin|admin-api/v1)/`), operatorBodyBytes},
}

// bodyLimitFor is the cap for one request: -1 = none.
func bodyLimitFor(method, path string, def int64) int64 {
	// This cap is exact, even if the operator has disabled the default or set
	// it higher. Neither signature verification nor the handler may exceed it.
	if method == http.MethodPut && mediaContentPath.MatchString(path) {
		return media.UploadChunkSize
	}
	for _, l := range bodyLimits {
		if (l.method == "" || l.method == method) && l.path.MatchString(path) {
			if l.limit == 0 {
				return -1
			}
			if def <= 0 {
				return -1
			}
			return max(l.limit, def)
		}
	}
	if def <= 0 {
		return -1
	}
	return def
}

// bodyLimit refuses a body that announces more than its route's cap with 413, and cuts off one that sends more than
// it announced (or announced nothing): the handler's read then fails, as http.MaxBytesReader has it. It runs before
// authentication, which reads the whole body of a signed request.
// adminAPIPath is the public Admin API, whose errors use {"error":{code,message}} rather than the customer envelope.
func adminAPIPath(path string) bool {
	return path == "/admin-api/v1" || strings.HasPrefix(path, "/admin-api/v1/")
}

// writeLimitError writes a 413 or 429 in the envelope of the surface the request came in on.
func writeLimitError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	if adminAPIPath(r.URL.Path) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg}})
		return
	}
	httpx.Err(w, status, status, msg)
}

func bodyLimit(def int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limit := bodyLimitFor(r.Method, r.URL.Path, def)
			upload := mediaUploadPath(r)
			if upload && r.Method == http.MethodPut {
				limit = media.UploadChunkSize // also match the escaped path chi may route on
			}
			if upload && strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
				if r.ProtoMajor == 1 {
					w.Header().Set("Connection", "close") // do not drain a rejected HTTP/1 body
				}
				writeLimitError(w, r, http.StatusForbidden, "FORBIDDEN", "Use a signed-in customer session for browser ISO uploads")
				return
			}
			// The signature check reads the whole body into memory before it knows the caller: never without a cap.
			if limit < 0 && strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256") {
				limit = def
				if limit <= 0 {
					limit = operatorBodyBytes
				}
			}
			if limit < 0 || r.Body == nil || r.Body == http.NoBody {
				next.ServeHTTP(w, r)
				return
			}
			if r.ContentLength > limit {
				if upload && r.ProtoMajor == 1 {
					w.Header().Set("Connection", "close")
				}
				writeLimitError(w, r, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE",
					"The request body is too large: at most "+strconv.FormatInt(limit, 10)+" bytes are accepted here")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			next.ServeHTTP(w, r)
		})
	}
}

// bucket is one principal's token bucket.
type bucket struct {
	tokens float64
	last   time.Time
}

// writeLimiter is a token bucket per principal for mutating requests. It is per replica: with N replicas a principal
// gets up to N times the rate, which is what "generous" already assumes. Its purpose is to stop one runaway script
// from taking the API and the Proxmox cluster behind it away from everyone else, not to meter anything.
type writeLimiter struct {
	mu      sync.Mutex
	rate    float64 // tokens a second
	burst   float64
	buckets map[string]*bucket
	now     func() time.Time
	swept   time.Time
}

func newWriteLimiter(perMinute, burst int) *writeLimiter {
	if burst <= 0 {
		burst = max(perMinute, 1)
	}
	return &writeLimiter{rate: float64(perMinute) / 60, burst: float64(burst), buckets: map[string]*bucket{}, now: time.Now}
}

// allow takes one token of key's bucket. When there is none it answers how long until there is one.
func (l *writeLimiter) allow(key string) (ok bool, retryAfter time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// A bucket nobody used for as long as it takes to fill is a full one: forget it. Once a minute at most.
	if now.Sub(l.swept) > time.Minute {
		idle := time.Duration(l.burst/l.rate*float64(time.Second)) + time.Minute
		for k, b := range l.buckets {
			if now.Sub(b.last) > idle {
				delete(l.buckets, k)
			}
		}
		l.swept = now
	}
	b := l.buckets[key]
	if b == nil {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = math.Min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
}

// principalKey names who sends the request, "" when the gate identified nobody: the authenticated subject or admin
// key. A request without one is not limited here. Behind an ingress every anonymous caller has the same address,
// and one bucket for all of them would let one caller lock out the rest (payment callbacks and invite links among
// them). The sandbox API (/e2b, its own X-API-Key gate) is left out too: an SDK keeps hundreds of sandboxes alive
// with a write each every few seconds, and that surface has its own quotas and abuse pass.
func principalKey(r *http.Request) string {
	if rc := httpx.RC(r.Context()); rc != nil {
		if rc.SigV4KeyID != "" {
			return "k:" + rc.SigV4KeyID
		}
		if rc.Sub != "" {
			return "u:" + rc.Issuer + "|" + rc.Sub
		}
	}
	return ""
}

// countedWrite reports whether r takes a token of its principal's bucket.
// The MCP endpoint carries a tool call, which its handler sends through this router again
// as the REST request it is: that request is counted, so a tool that reads takes nothing and a tool that writes
// takes one token, not two. The resource list is a POST because its filters are a body. It changes nothing of the
// caller's, but it is not free: for the types KUBERNETES_CLUSTER, DATABASE_CLUSTER and SANDBOX every call reads the
// cluster and brings the project's cached rows up to date before it answers, and since the list left this limit
// nothing bounds that refresh. An explicitly listed read action takes nothing either,
// and neither does an operator's read-only connection test. Every other POST
// takes a token. The path is the one the router matches on, the escaped one when the URL has it, so no request is
// one route here and another one there.
func countedWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return false
	}
	path := r.URL.Path
	if r.URL.RawPath != "" {
		path = r.URL.RawPath
	}
	if path == "/mcp" || strings.HasPrefix(path, "/mcp/") {
		return false
	}
	if r.Method != http.MethodPost {
		return true
	}
	if auth.ReadOnlyPost(path) || readOnlyAdminPost(path) {
		return false
	}
	return !(projectActionPath.MatchString(path) && readOnlyAction(r))
}

func readOnlyAdminPost(path string) bool {
	for _, p := range readOnlyAdminPosts {
		if p.MatchString(path) {
			return true
		}
	}
	return false
}

// Only reviewed read actions are exempt. A new action does not acquire an
// exemption from its name; the MCP tool inventory test checks both directions.
func readOnlyCloudAction(action string) bool {
	switch action {
	case "GET_KUBECONFIG", "GET_CONNECTION_INFO", "GET_ACCESS", "GET_LOGS", "GET_PROTECTION",
		"LIST_BACKUPS", "LIST_SNAPSHOTS", "LIST_FLAVORS", "PUBLIC_IMAGES", "PUBLIC_IMAGES_AS_CLOUD_RESOURCE":
		return true
	}
	return false
}

// maxActionReadBytes bounds what the limiter buffers to read the action name of a cloud action request. A body with
// no declared length, or one larger than this, stays with the handler and is counted as a write.
const maxActionReadBytes = 1 << 20

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// readOnlyAction reads the action name of a cloud action POST and restores the request body for the handler. Any
// read or JSON error leaves the body as it was and classifies the request as a write.
func readOnlyAction(r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength < 0 || r.ContentLength > maxActionReadBytes {
		return false
	}
	original := r.Body
	data, err := io.ReadAll(io.LimitReader(original, maxActionReadBytes+1))
	if err != nil {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(data), errReader{err}), original}
		return false
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(data), original), original}
	if int64(len(data)) != r.ContentLength || len(data) > maxActionReadBytes {
		return false
	}
	// Reject duplicate keys and case aliases: the limiter must not classify
	// a different action than a handler using a case-insensitive decoder.
	var fields map[string]json.RawMessage
	if jsonv2.Unmarshal(data, &fields) != nil {
		return false
	}
	for name := range fields {
		if name != "action" && strings.EqualFold(name, "action") {
			return false
		}
	}
	var action string
	return json.Unmarshal(fields["action"], &action) == nil && readOnlyCloudAction(action)
}

// writeRateLimit answers 429 with Retry-After to a principal that sends mutating requests faster than its bucket
// refills. A GET is never limited; countedWrite says which other requests are not. It runs after authentication.
func writeRateLimit(l *writeLimiter) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if countedWrite(r) {
				if key := principalKey(r); key != "" {
					if ok, wait := l.allow(key); !ok {
						// Also in the message: an MCP tool call passes on the text of an answer, not its headers.
						secs := strconv.Itoa(int(math.Ceil(wait.Seconds())))
						w.Header().Set("Retry-After", secs)
						writeLimitError(w, r, http.StatusTooManyRequests, "TOO_MANY_REQUESTS",
							"Too many requests: slow down and try again in "+secs+" s")
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
