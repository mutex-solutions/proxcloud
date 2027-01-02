package sandboxproxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
)

const fnPub = "pub.test" // the public zone

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })

// fnPublicLookup is fnLookup with fnA (fnHostA) marked public, at rps a second and burst at once (0: none named), open
// to every caller.
func fnPublicLookup(port, rps, burst int, n *atomic.Int32) FnLookup {
	return func(ctx context.Context, host string) (Fn, error) {
		f, err := fnLookup(port, n)(ctx, host)
		if f.ID == fnA {
			f.Public, f.RPS, f.Burst, f.Auth = true, rps, burst, fnAuthNone
		}
		return f, err
	}
}

// withAuth is lookup with fnA's caller token hash set to auth.
func withAuth(lookup FnLookup, auth string) FnLookup {
	return func(ctx context.Context, host string) (Fn, error) {
		f, err := lookup(ctx, host)
		if f.ID == fnA {
			f.Auth = auth
		}
		return f, err
	}
}

func hashOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func fnPublicServer(t *testing.T, lookup FnLookup, pods FnPods, wk *Waker, pub *FnPublic) (*httptest.Server, *Activity) {
	t.Helper()
	act := NewActivity()
	s := httptest.NewServer(PublicFunctionHandler(fnPub, pub, lookup, pods, wk, act, quiet))
	t.Cleanup(s.Close)
	return s, act
}

// do is get with the response headers.
func do(t *testing.T, s *httptest.Server, host string, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("GET", s.URL+"/", nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

// raw sends one request as written, on a connection of its own.
func raw(t *testing.T, s *httptest.Server, req string) (int, string) {
	t.Helper()
	c, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = io.WriteString(c, req)
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// The public proxy serves a function that carries the mark, at its label under the public zone, and nothing else: a
// private function there is a host nobody has (the same 404, no pod lookup, no wake, no activity), and so is every
// other name of the public function and every sandbox host. The private proxy serves every function on its own domain
// and never the public zone.
func TestFnPublicServesOnlyPublicFunctions(t *testing.T) {
	_, port := upstream(t, okHandler)
	api, wakes, _ := wakeAPI(t, 200, 0, nil)
	var lookups, lists atomic.Int32
	pods := func(_ context.Context, f Fn) ([]string, error) {
		lists.Add(1)
		if f.ID != fnA {
			t.Errorf("the pods of %s were listed by the public proxy", f.ID)
		}
		return nil, ErrNotFound // cold: served only through a wake
	}
	s, act := fnPublicServer(t, fnPublicLookup(port, 0, 0, &lookups), pods, NewWaker(api.URL, "tok"), NewFnPublic())

	_, unknown := get(t, s, "nope-0d0d0d."+fnPub, "/", nil)
	for _, host := range []string{
		fnHostB + "." + fnPub,      // a private function
		fnHostPaused + "." + fnPub, // a private function that is suspended: not even that is told
		"nope-0d0d0d." + fnPub,
		fnHostA + "." + fnDom, // the public function's private host
		fnHostA + "." + dom,
		fnPub, "a." + fnHostA + "." + fnPub, fnHostA + "." + fnPub + ".other.test",
		"8080-sbx-1a2b3c4d." + fnPub, "8080-sbx-1a2b3c4d." + dom, "sandbox." + fnPub, // sandbox hosts
	} {
		if code, body := get(t, s, host, "/", nil); code != 404 || body != unknown {
			t.Errorf("%s on the public proxy: %d %s, want the 404 of an unknown host (%s)", host, code, body, unknown)
		}
	}
	if wakes.Load() != 0 || lists.Load() != 0 || len(takeIDs(act)) != 0 {
		t.Fatalf("what the public proxy does not serve cost %d wakes, %d pod lists, activity %v", wakes.Load(), lists.Load(), takeIDs(act))
	}

	// The public function, cold: woken, once, like on the private proxy, and served when it is up, whatever the case of
	// its host, its port and a trailing dot.
	var up atomic.Bool
	waking, woken, _ := wakeAPI(t, 200, 0, func() { up.Store(true) })
	cold := func(_ context.Context, f Fn) ([]string, error) {
		if !up.Load() {
			return nil, ErrNotFound
		}
		return fnAddr(f), nil
	}
	s, act = fnPublicServer(t, fnPublicLookup(port, 0, 0, &lookups), cold, NewWaker(waking.URL, "tok"), NewFnPublic())
	if code, body := get(t, s, strings.ToUpper(fnHostA+"."+fnPub)+".:443", "/", nil); code != 200 || body != "ok" || woken.Load() != 1 {
		t.Fatalf("a cold public function on the public proxy: %d %s, %d wakes", code, body, woken.Load())
	}
	if ids := takeIDs(act); len(ids) != 1 || ids[0] != fnA {
		t.Fatalf("activity of the public proxy: %v", ids)
	}

	// The private proxy: both functions on its domain, the public one too; nothing under the public zone, which is not
	// even looked up.
	priv, _ := fnServer(t, fnPublicLookup(port, 0, 0, &lookups), fnLocal, NewWaker(api.URL, "tok"))
	for _, host := range []string{fnHostA + "." + fnDom, fnHostB + "." + fnDom} {
		if code, _ := get(t, priv, host, "/", nil); code != 200 {
			t.Errorf("%s on the private proxy: %d", host, code)
		}
	}
	n := lookups.Load()
	for _, host := range []string{fnHostA + "." + fnPub, fnHostB + "." + fnPub} {
		if code, body := get(t, priv, host, "/", nil); code != 404 || body != unknown {
			t.Errorf("%s on the private proxy: %d %s, want 404", host, code, body)
		}
	}
	if lookups.Load() != n {
		t.Fatalf("the private proxy looked a host under the public zone up")
	}
}

// The host is the request's Host alone. A private function's host in any spelling (upper case, with a port, with a
// trailing dot, in an absolute request line) and a host that names it only in X-Forwarded-Host get the answer of a
// host nobody has, byte for byte, as do a made-up host and a sandbox host; none of them wakes anything.
func TestFnPublicHostIsTheHostAlone(t *testing.T) {
	_, port := upstream(t, okHandler)
	api, wakes, _ := wakeAPI(t, 200, 0, nil)
	var lookups, lists atomic.Int32
	cold := func(context.Context, Fn) ([]string, error) { lists.Add(1); return nil, ErrNotFound }
	s, act := fnPublicServer(t, fnPublicLookup(port, 0, 0, &lookups), cold, NewWaker(api.URL, "tok"), NewFnPublic())
	private, public := fnHostB+"."+fnPub, fnHostA+"."+fnPub
	_, unknown := get(t, s, "nope-0d0d0d."+fnPub, "/", nil)
	for _, h := range [][2]string{ // Host, X-Forwarded-Host
		{strings.ToUpper(private), ""}, {private + ":443", ""}, {private + ".", ""}, {strings.ToUpper(private) + ".:8443", ""},
		{fnPub, private}, {"nope-0d0d0d." + fnPub, private}, {private, public}, {"8080-sbx-1a2b3c4d." + fnPub, ""},
	} {
		if code, body := get(t, s, h[0], "/", map[string]string{"X-Forwarded-Host": h[1]}); code != 404 || body != unknown {
			t.Errorf("Host %q, X-Forwarded-Host %q: %d %s, want the answer of a host nobody has: 404 %s", h[0], h[1], code, body, unknown)
		}
	}
	// The request line names the private function, the Host header the public one: the request line wins (RFC 9112
	// 3.2.2), and it is still a host nobody has here.
	if code, body := raw(t, s, "GET http://"+private+"/ HTTP/1.1\r\nHost: "+public+"\r\nConnection: close\r\n\r\n"); code != 404 || body != unknown {
		t.Errorf("an absolute request line: %d %s, want 404 %s", code, body, unknown)
	}
	if wakes.Load() != 0 || lists.Load() != 0 || len(takeIDs(act)) != 0 {
		t.Fatalf("cost %d wakes, %d pod lists, activity %v", wakes.Load(), lists.Load(), takeIDs(act))
	}

	// The control: the public function by the same means is served, and X-Forwarded-Host changes nothing of it.
	warm, _ := fnPublicServer(t, fnPublicLookup(port, 0, 0, &lookups), fnLocal, NewWaker(api.URL, "tok"), NewFnPublic())
	if code, body := get(t, warm, public, "/", map[string]string{"X-Forwarded-Host": private}); code != 200 || body != "ok" {
		t.Fatalf("the public function with X-Forwarded-Host naming a private one: %d %s", code, body)
	}
	if code, body := raw(t, warm, "GET http://"+strings.ToUpper(public)+":443/ HTTP/1.1\r\nHost: "+private+"\r\nConnection: close\r\n\r\n"); code != 200 || body != "ok" {
		t.Fatalf("the public function in an absolute request line: %d %s", code, body)
	}
}

// The token comes before the rate limit, and both before the wake: requests without the right token are answered 401,
// or 429 once their own bucket is empty, wake nothing, are no traffic to the portal and never take from the bucket of
// the function's callers, who are served at its full burst after them.
func TestFnPublicTokenBeforeTheLimit(t *testing.T) {
	const token = "the-callers-token"
	var reached atomic.Int32
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached.Add(1); _, _ = w.Write([]byte("ok")) }))
	var up atomic.Bool
	api, wakes, _ := wakeAPI(t, 200, 0, func() { up.Store(true) })
	cold := func(_ context.Context, f Fn) ([]string, error) {
		if !up.Load() {
			return nil, ErrNotFound
		}
		return fnAddr(f), nil
	}
	var lookups atomic.Int32
	s, act := fnPublicServer(t, withAuth(fnPublicLookup(port, 1, 3, &lookups), hashOf(token)), cold, NewWaker(api.URL, "tok"), NewFnPublic())
	codes, start := map[int]int{}, time.Now()
	for i := range 60 {
		var hdr map[string]string
		switch i % 3 {
		case 1:
			hdr = map[string]string{fnTokenHeader: "a guess"}
		case 2:
			hdr = map[string]string{fnTokenHeader: hashOf(token)} // the hash is not the token
		}
		code, body, h := do(t, s, fnHostA+"."+fnPub, hdr)
		codes[code]++
		if code == 429 && h.Get("Retry-After") != "1" {
			t.Fatalf("429 without Retry-After 1: %s", body)
		}
	}
	if n, most := codes[401], 3+int(time.Since(start).Seconds())+1; n < 3 || n > most || codes[401]+codes[429] != 60 {
		t.Fatalf("tokenless requests answered %v, want 401 for the burst of 3 (at most %d) and 429 after", codes, most)
	}
	if wakes.Load() != 0 || reached.Load() != 0 || len(takeIDs(act)) != 0 {
		t.Fatalf("tokenless requests cost %d wakes, reached the instance %d times, activity %v", wakes.Load(), reached.Load(), takeIDs(act))
	}
	if _, load := act.take(); len(load) != 0 {
		t.Fatalf("tokenless requests counted as load: %v", load)
	}
	for i := range 3 {
		if code, body, _ := do(t, s, fnHostA+"."+fnPub, map[string]string{fnTokenHeader: token}); code != 200 || body != "ok" {
			t.Fatalf("request %d with the token after 60 without: %d %s, want the burst of 3 served", i+1, code, body)
		}
	}
	if code, _, _ := do(t, s, fnHostA+"."+fnPub, map[string]string{fnTokenHeader: token}); code != 429 {
		t.Fatalf("a fourth request with the token at once: %d, want 429", code)
	}
	if wakes.Load() != 1 || reached.Load() != 3 {
		t.Fatalf("with the token: %d wakes, %d requests reached the instance, want 1 and 3", wakes.Load(), reached.Load())
	}
}

// The caller token: a function with the mark and no hash, or a hash that is no SHA-256, answers 401 to everyone; with
// a hash only the token whose hash it is gets through. The header never reaches the instance, nor the log, for a
// function open to every caller too.
func TestFnPublicToken(t *testing.T) {
	const token = "Q2FsbGVyIHRva2VuIG9mIGEgZnVuY3Rpb24gdGhhdCBu"
	var mu sync.Mutex
	var seen []string // the token header as each request reached the instance
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, strings.Join(r.Header.Values(fnTokenHeader), ","))
		mu.Unlock()
		if r.URL.Path == "/hang-up" {
			conn, _, _ := http.NewResponseController(w).Hijack()
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	api, wakes, _ := wakeAPI(t, 200, 0, nil)
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var auth atomic.Value
	var lookups atomic.Int32
	lookup := func(ctx context.Context, host string) (Fn, error) {
		return withAuth(fnPublicLookup(port, 1000, 1000, &lookups), auth.Load().(string))(ctx, host)
	}
	s := httptest.NewServer(PublicFunctionHandler(fnPub, NewFnPublic(), lookup, fnLocal, NewWaker(api.URL, "tok"), NewActivity(), log))
	t.Cleanup(s.Close)
	host := fnHostA + "." + fnPub
	call := func(path string, hdr map[string]string) int { code, _ := get(t, s, host, path, hdr); return code }
	with := map[string]string{fnTokenHeader: token}
	for _, a := range []string{"", "sha256:" + hashOf(token), strings.ToUpper(hashOf(token))[:63], token} {
		auth.Store(a)
		for _, hdr := range []map[string]string{nil, with, {fnTokenHeader: ""}} {
			if code := call("/", hdr); code != 401 {
				t.Errorf("hash %q, header %v: %d, want 401", a, hdr, code)
			}
		}
	}
	auth.Store(hashOf(token))
	for _, wrong := range []string{"", token + "x", token[:len(token)-1], strings.ToLower(token)} {
		if code := call("/", map[string]string{fnTokenHeader: wrong}); code != 401 {
			t.Errorf("a wrong token %q: %d, want 401", wrong, code)
		}
	}
	mu.Lock()
	if len(seen) != 0 || wakes.Load() != 0 {
		t.Fatalf("refused requests reached the instance %d times, %d wakes", len(seen), wakes.Load())
	}
	mu.Unlock()
	if code := call("/", with); code != 200 {
		t.Fatalf("the right token: %d", code)
	}
	if code := call("/hang-up", with); code != 502 { // an upstream error, which is logged
		t.Fatalf("an instance that hangs up: %d", code)
	}
	auth.Store(fnAuthNone)
	if code := call("/", with); code != 200 {
		t.Fatalf("a function open to every caller, with a token sent all the same: %d", code)
	}
	if code := call("/", nil); code != 200 {
		t.Fatalf("a function open to every caller: %d", code)
	}
	mu.Lock()
	defer mu.Unlock()
	// Four requests reached it (the one whose instance hung up may have been sent twice by the transport).
	if len(seen) < 4 || slices.ContainsFunc(seen, func(h string) bool { return h != "" }) {
		t.Fatalf("the token header as the instance got it: %q, want it gone each time", seen)
	}
	if !strings.Contains(logged.String(), "upstream error") || strings.Contains(logged.String(), token) {
		t.Fatalf("the log holds the token, or nothing was logged: %s", logged.String())
	}
}

// The rate limit is the one the Deployment names when it is lower than the provider's; none, a malformed one or a
// higher one is the provider's.
func TestFnPublicLimitIsTheProvidersAtMost(t *testing.T) {
	p := NewFnPublic()
	p.RateLimit = sandbox.RateLimit{RPS: 10, Burst: 20}
	for _, tc := range []struct{ rps, burst, wantRPS, wantBurst int }{
		{0, 0, 10, 20}, {5, 8, 5, 8}, {50, 80, 10, 20}, {5, 80, 5, 20}, {50, 8, 10, 8}, {0, 8, 10, 20}, {-1, -1, 10, 20},
	} {
		if rps, burst := p.limit(Fn{RPS: tc.rps, Burst: tc.burst}); rps != tc.wantRPS || burst != tc.wantBurst {
			t.Errorf("a function naming %d/%d: served at %d/%d, want %d/%d", tc.rps, tc.burst, rps, burst, tc.wantRPS, tc.wantBurst)
		}
	}
}

// The rate limit comes before the wake: requests over a function's limit are answered 429 with Retry-After and start
// nothing, however cold the function is, and are no traffic to the portal.
func TestFnPublicRateLimitBeforeWake(t *testing.T) {
	api, wakes, _ := wakeAPI(t, 500, 0, nil) // every wake that is asked for is counted, and fails fast
	var lookups atomic.Int32
	cold := func(context.Context, Fn) ([]string, error) { return nil, ErrNotFound }
	s, act := fnPublicServer(t, fnPublicLookup(80, 1, 3, &lookups), cold, NewWaker(api.URL, "tok"), NewFnPublic())
	limited, start := 0, time.Now()
	for range 20 {
		switch code, body, hdr := do(t, s, fnHostA+"."+fnPub, nil); code {
		case 429:
			if limited++; hdr.Get("Retry-After") != "1" || !strings.Contains(body, "Too many requests") {
				t.Fatalf("429: Retry-After %q, %s", hdr.Get("Retry-After"), body)
			}
		case 503: // let through, and its wake failed
		default:
			t.Fatalf("%d %s", code, body)
		}
	}
	// The burst of 3, and what 1 a second adds while the loop runs.
	if n, most := int(wakes.Load()), 3+int(time.Since(start).Seconds())+1; n < 3 || n > most || limited != 20-n || (most < 20 && limited == 0) {
		t.Fatalf("%d wakes and %d refusals for 20 requests at a burst of 3, want at most %d wakes", n, limited, most)
	}
	if _, load := act.take(); load[fnA].Requests != int(wakes.Load()) {
		t.Fatalf("load reported to the portal: %+v, want the %d requests that were let through", load[fnA], wakes.Load())
	}
	// The private proxy has no limit.
	priv, _ := fnServer(t, fnPublicLookup(80, 1, 3, &lookups), cold, NewWaker(api.URL, "tok"))
	before := wakes.Load()
	for range 10 {
		if code, _ := get(t, priv, fnHostA+"."+fnDom, "/", nil); code != 503 {
			t.Fatalf("private proxy: %d", code)
		}
	}
	if wakes.Load() != before+10 {
		t.Fatalf("the private proxy limited: %d wakes for 10 requests", wakes.Load()-before)
	}
}

// fnPublicLister is a cluster whose answer can be changed: it counts the LISTs of Deployments it is asked for.
type fnPublicLister struct {
	mu          sync.Mutex
	deployments []map[string]any
	err         error
	selector    string
	lists       atomic.Int32
}

func (c *fnPublicLister) set(deployments []map[string]any, err error) {
	c.mu.Lock()
	c.deployments, c.err = deployments, err
	c.mu.Unlock()
}

func (c *fnPublicLister) ListCRsAllNamespaces(_ context.Context, group, version, plural, sel string) ([]map[string]any, error) {
	c.lists.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.selector = group + "/" + version + "/" + plural + "?" + sel
	return c.deployments, c.err
}

func (c *fnPublicLister) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return nil, nil
}

func (c *fnPublicLister) asked() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.selector
}

// fnPublicDeployment is a function's Deployment with the public mark, open to every caller, as the function package
// writes it.
func fnPublicDeployment(id, host string, port int) map[string]any {
	return function.BuildDeployment(sandbox.Config{}, "svc1", function.Function{ID: id, ProjectID: "p1", Host: host + "." + fnDom,
		Public: &function.Exposure{RateLimit: "1000/1000", AuthSHA256: function.AuthNone}},
		function.Snapshot{Image: "img", Port: port, CPUMillis: 250, MemoryMi: 256})
}

// Anyone can ask the public proxy for any number of names. It answers every one from a single list of the functions
// with the mark, read once per fnCacheTTL: made-up names cost the cluster nothing, are never answered "try again", and
// take nothing from a real function that is asked for among them.
func TestFnPublicLookupIsOneList(t *testing.T) {
	_, port := upstream(t, okHandler)
	api, wakes, _ := wakeAPI(t, 200, 0, nil)
	c := &fnPublicLister{deployments: []map[string]any{fnPublicDeployment(fnA, fnHostA, port)}}
	s, _ := fnPublicServer(t, K8sFnPublicLookup(c), fnLocal, NewWaker(api.URL, "tok"), NewFnPublic())
	start := time.Now()
	for i := range 1500 {
		host, want := fmt.Sprintf("nope-%d-%06x.%s", i, i, fnPub), 404
		if i%100 == 99 { // fewer than its rate limit allows
			host, want = fnHostA+"."+fnPub, 200
		}
		if code, body, _ := do(t, s, host, nil); code != want {
			t.Fatalf("%s among made-up names: %d %s, want %d", host, code, body, want)
		}
	}
	if n, most := int(c.lists.Load()), 2+int(time.Since(start)/fnCacheTTL); n < 1 || n > most || wakes.Load() != 0 {
		t.Fatalf("%d LISTs and %d wakes for 1500 hosts, want at most %d LISTs", n, wakes.Load(), most)
	}
	if want := "apps/v1/deployments?app.kubernetes.io/managed-by=proxcloud,proxcloud.io/function-exposure=public"; c.asked() != want {
		t.Fatalf("listed %q, want %q", c.asked(), want)
	}
}

// A list that could not be read again is not served from: once the list call fails, the answer is 502 within one
// period, and stays 502 while it fails; the cluster is asked at most once a period meanwhile.
func TestFnPublicStaleListIs502(t *testing.T) {
	_, port := upstream(t, okHandler)
	api, _, _ := wakeAPI(t, 200, 0, nil)
	c := &fnPublicLister{deployments: []map[string]any{fnPublicDeployment(fnA, fnHostA, port)}}
	pub := NewFnPublic()
	pub.RateLimit = sandbox.RateLimit{RPS: 1000, Burst: 1000}
	s, _ := fnPublicServer(t, K8sFnPublicLookup(c), fnLocal, NewWaker(api.URL, "tok"), pub)
	host := fnHostA + "." + fnPub
	if code, body, _ := do(t, s, host, nil); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	c.set(nil, errors.New("the API server is away"))
	failed := time.Now()
	for {
		code, body, _ := do(t, s, host, nil)
		if code == 502 {
			break
		}
		if code != 200 || time.Since(failed) > fnCacheTTL+200*time.Millisecond {
			t.Fatalf("%s after the list call began to fail: %d %s, want 502 within one period (%s)", time.Since(failed), code, body, fnCacheTTL)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("502 after %s", time.Since(failed))
	lists, start := c.lists.Load(), time.Now()
	for time.Since(start) < 2*fnCacheTTL+100*time.Millisecond {
		if code, body, _ := do(t, s, host, nil); code != 502 || !strings.Contains(body, "Function lookup failed") {
			t.Fatalf("while the list call fails: %d %s, want 502", code, body)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := c.lists.Load() - lists; n > 3 {
		t.Fatalf("%d LISTs in two periods of a cluster that is down", n)
	}
}

// The bucket itself: burst at once, then rps a second, per function; a function that names no usable limit gets the
// default, never none.
func TestFnLimiter(t *testing.T) {
	l, now := &fnLimiter{}, time.Now()
	take := func(id string, rps, burst int, at time.Time) (n int) {
		for l.allow(id, rps, burst, at) {
			n++
		}
		return n
	}
	if n := take("a", 2, 5, now); n != 5 {
		t.Fatalf("burst: %d, want 5", n)
	}
	if n := take("b", 2, 5, now); n != 5 {
		t.Fatalf("another function's bucket: %d, want 5", n)
	}
	if n := take("a", 2, 5, now.Add(time.Second)); n != 2 {
		t.Fatalf("after a second at 2 a second: %d", n)
	}
	if n := take("a", 2, 5, now.Add(time.Hour)); n != 5 {
		t.Fatalf("a long quiet spell fills the bucket and no more: %d", n)
	}
	if n := take("c", 0, 0, now); n != sandbox.DefaultPublicRateLimit.Burst {
		t.Fatalf("no limit named: %d, want the default burst %d", n, sandbox.DefaultPublicRateLimit.Burst)
	}

	// Several replicas: each allows its share, so that together they allow the limit, never the limit each. A limit of
	// one request is not divided into none.
	l = &fnLimiter{replicas: 2}
	if n := take("a", 4, 10, now); n != 5 {
		t.Fatalf("one of 2 replicas, burst 10: %d, want 5", n)
	}
	if n := take("a", 4, 10, now.Add(time.Second)); n != 2 {
		t.Fatalf("one of 2 replicas after a second at 4 a second: %d, want 2", n)
	}
	l = &fnLimiter{replicas: 4}
	if n := take("b", 1, 1, now); n != 1 {
		t.Fatalf("one of 4 replicas, burst 1: %d, want 1", n)
	}
	if n := take("b", 1, 1, now.Add(time.Second)); n != 0 {
		t.Fatalf("one of 4 replicas a second later at 1 a second: %d, want none yet", n)
	}
	if n := take("b", 1, 1, now.Add(4*time.Second)); n != 1 {
		t.Fatalf("one of 4 replicas after 4 seconds at 1 a second: %d, want 1", n)
	}
}

// What an instance is told of the client is the proxy's word: the proxy ends TLS itself and trusts nothing in front of
// it, so X-Forwarded-For is the peer's address and X-Forwarded-Proto the scheme it served. Whatever the client sent of
// that kind is gone, and so is the caller token.
func TestFnPublicForwardedHeaders(t *testing.T) {
	var got http.Header
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header
		_, _ = w.Write([]byte("ok"))
	}))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	var lookups atomic.Int32
	sent := map[string]string{
		"X-Forwarded-For": "6.6.6.6", "Forwarded": "for=6.6.6.6", "X-Forwarded-Proto": "http", "X-Forwarded-Host": "evil.test",
		"CF-Connecting-IP": "203.0.113.9", "CF-IPCountry": "XX", "True-Client-IP": "6.6.6.6", "X-Real-IP": "6.6.6.6",
		"X-Forwarded-Prefix": "/x", "X-Forwarded-Port": "1", "X-Forwarded-Scheme": "ftp", "X-Forwarded-Ssl": "off",
		"X-Forwarded-Server": "evil.test", "X_Forwarded_For": "6.6.6.6", fnTokenHeader: "a token", "X-Other": "kept",
	}
	s := httptest.NewTLSServer(PublicFunctionHandler(fnPub, NewFnPublic(), fnPublicLookup(port, 0, 0, &lookups), fnLocal,
		NewWaker(api.URL, "tok"), NewActivity(), quiet))
	t.Cleanup(s.Close)
	host := fnHostA + "." + fnPub
	req, _ := http.NewRequest("GET", s.URL+"/", nil)
	req.Host = host
	for k, v := range sent {
		req.Header.Set(k, v)
	}
	res, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	var clientsWord []string
	for h := range got {
		k := strings.ToLower(strings.ReplaceAll(h, "_", "-"))
		if (strings.HasPrefix(k, "x-forwarded-") && k != "x-forwarded-for" && k != "x-forwarded-host" && k != "x-forwarded-proto") ||
			k == "true-client-ip" || k == "x-real-ip" || k == "forwarded" || strings.HasPrefix(k, "cf-") || k == strings.ToLower(fnTokenHeader) {
			clientsWord = append(clientsWord, h)
		}
	}
	if xff := got.Values("X-Forwarded-For"); len(xff) != 1 || xff[0] != "127.0.0.1" || got.Get("X-Forwarded-Proto") != "https" ||
		got.Get("X-Forwarded-Host") != host || len(clientsWord) != 0 || got.Get("X-Other") != "kept" {
		t.Fatalf("the instance was told %v (the client's word that got through: %v)", got, clientsWord)
	}
}

// A function that loses the mark (made private, its project taken off the list) is no longer served to the requests
// let in while it had it: an open stream is ended within 5 s, the list's period included, and a request still held for
// an instance is answered the 404 of an unknown host and never reaches the instance.
func TestFnPublicEndsWhatIsOpenWhenTheMarkGoes(t *testing.T) {
	gone := make(chan struct{})
	var reached atomic.Int32
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stream" {
			reached.Add(1)
			return
		}
		_, _ = w.Write([]byte("first"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	}))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	marked := []map[string]any{fnPublicDeployment(fnA, fnHostA, port), fnPublicDeployment(fnB, fnHostB, port)}
	c := &fnPublicLister{deployments: marked}
	var up atomic.Bool
	waits := make(chan struct{})
	var once sync.Once
	pods := func(_ context.Context, f Fn) ([]string, error) { // fnB is starting until up
		if f.ID == fnB && !up.Load() {
			once.Do(func() { close(waits) })
			return nil, ErrNotReady
		}
		return fnAddr(f), nil
	}
	s, _ := fnPublicServer(t, K8sFnPublicLookup(c), pods, NewWaker(api.URL, "tok"), NewFnPublic())

	req, _ := http.NewRequest("GET", s.URL+"/stream", nil)
	req.Host = fnHostA + "." + fnPub
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if b := make([]byte, 5); res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	} else if _, err := io.ReadFull(res.Body, b); err != nil || string(b) != "first" {
		t.Fatalf("the stream: %q %v", b, err)
	}
	held := make(chan int, 1)
	go func() {
		code, _ := get(t, s, fnHostB+"."+fnPub, "/", nil)
		held <- code
	}()

	<-waits         // the held request is in
	c.set(nil, nil) // the selector matches nothing any more
	start := time.Now()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream of a function that lost the mark was still open after 5 s")
	}
	if _, err := io.ReadAll(res.Body); err == nil {
		t.Error("the stream ended as if the function had finished it")
	}
	t.Logf("ended after %s", time.Since(start))
	up.Store(true) // the instance the held request waited for is ready, too late
	if code := <-held; code != 404 || reached.Load() != 0 {
		t.Fatalf("a request held while the function lost the mark: %d, %d requests reached the instance; want 404 and none", code, reached.Load())
	}
}

// A request that waited is checked again before an instance gets it. What the cluster says of the function changes here
// right before the list names an instance, so the request would reach it if only the periodic look (watchMark) ended it.
func TestFnWaitingRequestIsCheckedAgain(t *testing.T) {
	const token = "t1"
	for name, tc := range map[string]struct {
		private bool
		change  func(*Fn) error // what the lookup answers from then on
		want    int
	}{
		"nothing changed":                {false, func(*Fn) error { return nil }, 200},
		"the mark is gone":               {false, func(f *Fn) error { f.Public = false; return nil }, 404},
		"the host is another function's": {false, func(f *Fn) error { f.ID = fnB; return nil }, 404},
		"the token was replaced":         {false, func(f *Fn) error { f.Auth = hashOf("t2"); return nil }, 401},
		"suspended":                      {false, func(f *Fn) error { f.Suspended = true; return nil }, 503},
		"the list cannot be read":        {false, func(*Fn) error { return errors.New("no answer") }, 502},
		"private, nothing changed":       {true, func(*Fn) error { return nil }, 200},
		"private, deleted":               {true, func(*Fn) error { return ErrNotFound }, 404},
		"private, another function's":    {true, func(f *Fn) error { f.ID = fnB; return nil }, 404},
		"private, suspended":             {true, func(f *Fn) error { f.Suspended = true; return nil }, 503},
	} {
		for wait, first := range map[string]FnPods{
			"a cold start": func(context.Context, Fn) ([]string, error) { return nil, ErrNotReady },
			"a refused dial": func(context.Context, Fn) ([]string, error) {
				return []string{fmt.Sprintf("127.0.0.1:%d", closedPort)}, nil
			},
		} {
			for kind, rest := range map[string]string{
				"no body":        "\r\n",
				"half an upload": "Content-Length: 8\r\n\r\nhalf", // the client never sends the other half
			} {
				if kind == "half an upload" && tc.want == 200 {
					continue // the instance has it, and waits for the other half
				}
				t.Run(name+" during "+wait+", "+kind, func(t *testing.T) {
					t.Parallel()
					var reached, lists atomic.Int32
					_, port := upstream(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
					var changed atomic.Bool
					lookup := func(context.Context, string) (Fn, error) {
						f := Fn{ID: fnA, Namespace: "fn-p1", Port: port, Public: !tc.private, Auth: hashOf(token)}
						if changed.Load() {
							err := tc.change(&f)
							return f, err
						}
						return f, nil
					}
					pods := func(ctx context.Context, f Fn) ([]string, error) {
						if lists.Add(1) == 1 {
							return first(ctx, f)
						}
						changed.Store(true)
						return fnAddr(f), nil
					}
					api, _, _ := wakeAPI(t, 200, 0, nil)
					wk, zone := NewWaker(api.URL, "tok"), fnPub
					var s *httptest.Server
					var act *Activity
					if tc.private {
						zone = fnDom
						s, act = fnServer(t, lookup, pods, wk)
					} else {
						s, act = fnPublicServer(t, lookup, pods, wk, NewFnPublic())
					}
					code, body := raw(t, s, fmt.Sprintf("POST / HTTP/1.1\r\nHost: %s.%s\r\n%s: %s\r\n%s", fnHostA, zone, fnTokenHeader, token, rest))
					if code != tc.want || (reached.Load() != 0) != (tc.want == 200) {
						t.Fatalf("%d %s, %d requests reached the instance; want %d", code, body, reached.Load(), tc.want)
					}
					waitIdle(t, act) // a report of the replica no longer names it
				})
			}
		}
	}
}

// A request held for an instance that never becomes ready is answered 404 within 5 s of its function losing the mark,
// not at the end of the 50 s hold, and nothing of it stays in flight: a report of the replica no longer names it.
func TestFnPublicHeldRequestEndsWhenTheMarkGoes(t *testing.T) {
	api, _, _ := wakeAPI(t, 200, 0, nil)
	c := &fnPublicLister{deployments: []map[string]any{fnPublicDeployment(fnB, fnHostB, 1)}}
	starting := func(context.Context, Fn) ([]string, error) { return nil, ErrNotReady } // never ready
	s, act := fnPublicServer(t, K8sFnPublicLookup(c), starting, NewWaker(api.URL, "tok"), NewFnPublic())

	held := make(chan int, 1)
	go func() {
		code, _ := get(t, s, fnHostB+"."+fnPub, "/", nil)
		held <- code
	}()
	time.Sleep(300 * time.Millisecond) // the request is held
	c.set(nil, nil)
	start := time.Now()
	select {
	case code := <-held:
		if code != 404 {
			t.Fatalf("a held request whose function lost the mark: %d, want 404", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a held request whose function lost the mark was still held after 5 s")
	}
	t.Logf("answered after %s", time.Since(start))
	act.mu.Lock()
	defer act.mu.Unlock()
	if n := act.inflight[fnB]; n != 0 {
		t.Fatalf("%d requests of a function that lost the mark are still in flight", n)
	}
}

// Wherever a request let in is when its function loses the mark, it is answered 404 within 5 s and nothing of it stays
// in flight: while the portal is asked for an instance, on its way to an instance that has not started its answer,
// and while it waits for an instance that refuses the dial.
func TestFnPublicWaitingRequestEndsWhenTheMarkGoes(t *testing.T) {
	dead := fmt.Sprintf("127.0.0.1:%d", closedPort) // nothing listens there, and no test server can take it
	for name, tc := range map[string]struct {
		portalWaits, instanceWaits bool
		pods                       FnPods
	}{
		"the wake is asked for":         {portalWaits: true, pods: func(context.Context, Fn) ([]string, error) { return nil, ErrNotFound }},
		"on its way to an instance":     {instanceWaits: true, pods: fnLocal},
		"the instance refuses the dial": {pods: func(context.Context, Fn) ([]string, error) { return []string{dead}, nil }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			over := make(chan struct{}) // a wake is not its request's: it goes on until the test lets it go
			server := func(waits bool) *httptest.Server {
				return httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					if waits {
						select {
						case <-r.Context().Done():
						case <-over:
						}
					}
				}))
			}
			portal, instance := server(tc.portalWaits), server(tc.instanceWaits)
			t.Cleanup(func() { close(over); portal.Close(); instance.Close() })
			port := 1
			if tc.instanceWaits {
				port = instance.Listener.Addr().(*net.TCPAddr).Port
			}
			c := &fnPublicLister{deployments: []map[string]any{fnPublicDeployment(fnA, fnHostA, port)}}
			s, act := fnPublicServer(t, K8sFnPublicLookup(c), tc.pods, NewWaker(portal.URL, "tok"), NewFnPublic())
			done := make(chan int, 1)
			go func() {
				code, _ := get(t, s, fnHostA+"."+fnPub, "/", nil)
				done <- code
			}()
			time.Sleep(300 * time.Millisecond) // the request is where the case puts it
			act.mu.Lock()
			in := act.inflight[fnA]
			act.mu.Unlock()
			if in != 1 {
				t.Fatalf("%d requests in flight before the mark goes, want the one", in)
			}
			c.set(nil, nil)
			select {
			case code := <-done:
				if code != 404 {
					t.Fatalf("answered %d, want 404", code)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("still open 5 s after its function lost the mark")
			}
			act.mu.Lock()
			defer act.mu.Unlock()
			if n := act.inflight[fnA]; n != 0 {
				t.Fatalf("%d requests of a function that lost the mark are still in flight", n)
			}
		})
	}
}

// A served request also ends when its host now names another function. A list the cluster did not give ends nothing.
func TestWatchMark(t *testing.T) {
	var answer atomic.Value // what the list says of the host
	answer.Store(func() (Fn, error) { return Fn{}, errors.New("the cluster did not answer") })
	lookup := func(context.Context, string) (Fn, error) { return answer.Load().(func() (Fn, error))() }
	served, stop := watchMark(context.Background(), lookup, fnHostA, Fn{ID: fnA, Public: true})
	defer stop()
	ended := func(within time.Duration) bool {
		select {
		case <-served.Done():
			return true
		case <-time.After(within):
			return false
		}
	}
	if ended(fnMarkEvery + fnMarkEvery/2) {
		t.Fatal("a list that could not be read ended the request")
	}
	answer.Store(func() (Fn, error) { return Fn{ID: fnA, Public: true}, nil })
	if ended(fnMarkEvery + fnMarkEvery/2) {
		t.Fatal("the request ended while its function had the mark")
	}
	answer.Store(func() (Fn, error) { return Fn{ID: fnB, Public: true}, nil })
	if !ended(3 * fnMarkEvery) {
		t.Fatal("the request went on after its host named another function")
	}
}

// An instance that does not start its answer within the public proxy's bound is given up on.
func TestFnPublicResponseHeaderTimeout(t *testing.T) {
	release := make(chan struct{})
	_, port := upstream(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release) })
	api, _, _ := wakeAPI(t, 200, 0, nil)
	var lookups atomic.Int32
	pub := NewFnPublic()
	pub.ResponseHeaderTimeout = 100 * time.Millisecond
	s, _ := fnPublicServer(t, fnPublicLookup(port, 0, 0, &lookups), fnLocal, NewWaker(api.URL, "tok"), pub)
	if code, body := get(t, s, fnHostA+"."+fnPub, "/", nil); code != 504 {
		t.Fatalf("%d %s, want 504", code, body)
	}
	if NewFnPublic().ResponseHeaderTimeout != 60*time.Second || NewWaker("u", "t").Wait != 50*time.Second {
		t.Fatal("the bounds: 60 s to start an answer once the instance is ready, 50 s of hold for a cold start")
	}
}

// The body cap: one byte over it is answered 413 before the instance sees the request, when the body says its length;
// a body without a length is cut at the cap, 413 too.
func TestFnPublicBodyCap(t *testing.T) {
	var reached atomic.Int32
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		n, _ := io.Copy(io.Discard, r.Body)
		_, _ = fmt.Fprint(w, n)
	}))
	api, _, _ := wakeAPI(t, 200, 0, nil)
	var lookups atomic.Int32
	pub := NewFnPublic()
	pub.MaxBodyBytes = 1024
	s, _ := fnPublicServer(t, fnPublicLookup(port, 1000, 1000, &lookups), fnLocal, NewWaker(api.URL, "tok"), pub)
	post := func(body io.Reader) (int, string) {
		req, _ := http.NewRequest("POST", s.URL+"/", body)
		req.Host = fnHostA + "." + fnPub
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}
	if code, body := post(bytes.NewReader(make([]byte, 1024))); code != 200 || body != "1024" {
		t.Fatalf("a body at the cap: %d %s", code, body)
	}
	if code, body := post(bytes.NewReader(make([]byte, 1025))); code != 413 || !strings.Contains(body, "too large") || reached.Load() != 1 {
		t.Fatalf("one byte over the cap: %d %s, the instance reached %d times; want 413 before it", code, body, reached.Load())
	}
	if code, body := post(io.MultiReader(bytes.NewReader(make([]byte, 1025)))); code != 413 {
		t.Fatalf("one byte over the cap without a length: %d %s, want 413", code, body)
	}
	if NewFnPublic().MaxBodyBytes != 32<<20 {
		t.Fatal("the default cap is 32 MiB")
	}
}

// The proxy reads the public mark the function package writes: the label, the limit (a malformed one is none) and the
// hash of the caller token.
func TestK8sFnLookupPublic(t *testing.T) {
	if fnLabelExposure != function.LabelExposure || fnAnnotationRateLimit != function.AnnotationRateLimit ||
		fnAnnotationAuth != function.AnnotationAuth || fnAuthNone != function.AuthNone || fnTokenHeader != function.TokenHeader {
		t.Fatal("the proxy and the function package disagree on the public mark")
	}
	if d := (sandbox.FunctionsPublic{}).WithDefaults().RateLimit; d != NewFnPublic().RateLimit {
		t.Fatalf("the proxy's default rate limit %+v is not the portal's %+v", NewFnPublic().RateLimit, d)
	}
	hash := hashOf("token")
	f := function.Function{ID: fnA, ProjectID: "p1", Host: fnHostA + "." + fnDom}
	dep := func(e *function.Exposure, label, rate any) map[string]any {
		f.Public = e
		d := function.BuildDeployment(sandbox.Config{}, "svc1", f, function.Snapshot{Image: "img", Port: 3000, CPUMillis: 250, MemoryMi: 256})
		md := d["metadata"].(map[string]any)
		if label != nil {
			md["labels"].(map[string]any)[function.LabelExposure] = label
		}
		switch rate {
		case nil:
		case "":
			delete(md["annotations"].(map[string]any), function.AnnotationRateLimit)
		default:
			md["annotations"].(map[string]any)[function.AnnotationRateLimit] = rate
		}
		return d
	}
	open := &function.Exposure{RateLimit: "5/10", AuthSHA256: function.AuthNone}
	cases := map[string]struct {
		dep  map[string]any
		want Fn
	}{
		"no mark":                     {dep(nil, nil, nil), Fn{}},
		"a rate limit without a mark": {dep(nil, nil, "5/10"), Fn{}},
		"another value":               {dep(nil, "true", "5/10"), Fn{}},
		"public":                      {dep(&function.Exposure{RateLimit: "5/10", AuthSHA256: hash}, nil, nil), Fn{Public: true, RPS: 5, Burst: 10, Auth: hash}},
		"public, open":                {dep(open, nil, nil), Fn{Public: true, RPS: 5, Burst: 10, Auth: fnAuthNone}},
		"public, no token yet":        {dep(&function.Exposure{RateLimit: "5/10"}, nil, nil), Fn{Public: true, RPS: 5, Burst: 10}},
		"public, no rate limit":       {dep(open, nil, ""), Fn{Public: true, Auth: fnAuthNone}},
	}
	for _, bad := range []string{"fast", "0/10", "5/0", "-1/5", "5/10/2", "5/10x", " 5/10", "100001/5", "5", "/"} {
		cases["public, the rate limit "+bad] = struct {
			dep  map[string]any
			want Fn
		}{dep(open, nil, bad), Fn{Public: true, Auth: fnAuthNone}}
	}
	var asked []string
	for name, tc := range cases {
		got, err := K8sFnLookup(fnFakeLister{deployments: []map[string]any{tc.dep}, asked: &asked})(context.Background(), function.HostLabel(f.Host))
		tc.want.ID, tc.want.Namespace, tc.want.Port = fnA, "fn-p1", 3000
		if err != nil || got != tc.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, tc.want)
		}
	}
}

// A function the portal refuses in every report (403 for the whole request, as the portal answers the public proxy's
// report of a function that lost its mark) costs no other function its stamp or its load: fnA, with traffic in every
// period, is stamped every period, the request that says "this is all" lands with fnA's load, and fnB's load never
// does. The first report of a quiet spell (partial) keeps fnA's stamp too. Any other failure is still sent again
// (TestFnActivityReport).
func TestFnActivityRefusedFunctionCostsNoOtherItsStamp(t *testing.T) {
	var mu sync.Mutex
	var stamped, refused []string
	var loads []map[string]fnLoad
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			IDs     []string          `json:"ids"`
			Partial bool              `json:"partial"`
			Load    map[string]fnLoad `json:"load"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		defer mu.Unlock()
		if _, ok := b.Load[fnB]; ok || slices.Contains(b.IDs, fnB) { // the portal's rule: refused whole
			refused = append(refused, fnB)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		stamped = append(stamped, b.IDs...)
		if !b.Partial {
			loads = append(loads, b.Load)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(api.Close)
	wk, act, ctx := NewWaker(api.URL, "tok"), NewActivity(), context.Background()
	take := func() (s []string, l []map[string]fnLoad, refusals int) {
		mu.Lock()
		defer mu.Unlock()
		s, l, refusals = stamped, loads, len(refused)
		stamped, loads, refused = nil, nil, nil
		return s, l, refusals
	}
	for period := range 4 {
		for _, id := range []string{fnA, fnB, fnA} {
			act.begin(id)
			act.end(id)
		}
		act.Report(ctx, wk, quiet)
		s, l, refusals := take()
		if !slices.Contains(s, fnA) || refusals == 0 {
			t.Fatalf("period %d: stamped %v after %d refusals, want fnA stamped despite fnB refused", period, s, refusals)
		}
		if len(l) != 1 || l[0][fnA] != (fnLoad{Peak: 1, Requests: 2}) || len(l[0]) != 1 {
			t.Fatalf("period %d: loads %v, want one report that is all, with fnA's load alone", period, l)
		}
	}
	if err := wk.reportActivity(ctx, "r", []string{fnB, fnA}, true, nil); err != nil {
		t.Fatal(err)
	}
	if s, l, _ := take(); !slices.Equal(s, []string{fnA}) || len(l) != 0 {
		t.Fatalf("a partial report stamped %v and recorded %v, want fnA stamped and nothing recorded", s, l)
	}
}

// The split of a refused report, on a portal that answers by rule: it finds every refused function among several, one
// that is named only by the load too; an error in a half is the report's error; and a function the portal refuses
// is not kept for the next report, also when the last request is refused.
func TestFnActivityRefusedReportSplit(t *testing.T) {
	type request struct {
		IDs     []string          `json:"ids"`
		Partial bool              `json:"partial"`
		Load    map[string]fnLoad `json:"load"`
	}
	var mu sync.Mutex
	var taken []request
	var rule func(request) int // the portal's answer; 0: taken
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b request
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		defer mu.Unlock()
		if code := rule(b); code != 0 {
			w.WriteHeader(code)
			return
		}
		taken = append(taken, b)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(api.Close)
	wk, ctx := NewWaker(api.URL, "tok"), context.Background()
	names := func(b request) []string { return append(slices.Clone(b.IDs), slices.Collect(maps.Keys(b.Load))...) }
	refuses := func(private ...string) func(request) int {
		return func(b request) int {
			if slices.ContainsFunc(names(b), func(id string) bool { return slices.Contains(private, id) }) {
				return http.StatusForbidden
			}
			return 0
		}
	}
	fn := func(i int) string { return fmt.Sprintf("fn-%016x", i) }

	// Seven functions with traffic, two of them refused, and an eighth, refused, that only the load names.
	var ids []string
	load := map[string]fnLoad{}
	for i := 1; i <= 7; i++ {
		ids = append(ids, fn(i))
		load[fn(i)] = fnLoad{Peak: i, Requests: i}
	}
	load[fn(8)] = fnLoad{Peak: 8, Requests: 8}
	rule = refuses(fn(2), fn(5), fn(8))
	if err := wk.reportActivity(ctx, "r", ids, false, load); err != nil {
		t.Fatal(err)
	}
	others := []string{fn(1), fn(3), fn(4), fn(6), fn(7)}
	last := taken[len(taken)-1]
	if last.Partial || !slices.Equal(last.IDs, others) || !slices.Equal(slices.Sorted(maps.Keys(last.Load)), others) {
		t.Fatalf("the request that ends the report: %+v, want the five others and their load, not partial", last)
	}
	for _, b := range taken[:len(taken)-1] {
		if !b.Partial || len(b.Load) != 0 {
			t.Fatalf("a half was sent as %+v, want partial and without load", b)
		}
	}

	// A half the portal cannot take (503) is the report's error, as for any request that failed (TestFnActivityReport).
	taken, rule = nil, func(b request) int {
		if slices.Equal(b.IDs, []string{fn(1)}) { // its half
			return http.StatusServiceUnavailable
		}
		return refuses(fn(2))(b)
	}
	if err := wk.reportActivity(ctx, "r", []string{fn(1), fn(2)}, true, nil); err == nil || errors.Is(err, errReportRefused) {
		t.Fatalf("a half answered 503: err %v, want that error", err)
	}

	// The last request refused as well (a function turned private after its half was taken): nothing is kept for
	// the next report, which would be refused for it again; the stamps of the halves stand.
	taken, rule = nil, func(b request) int {
		if !b.Partial {
			return http.StatusForbidden
		}
		return refuses(fn(2))(b)
	}
	act := NewActivity()
	for _, id := range []string{fn(1), fn(2), fn(3)} {
		act.begin(id)
		act.end(id)
	}
	act.Report(ctx, wk, quiet)
	var stamped []string
	for _, b := range taken {
		stamped = append(stamped, b.IDs...)
	}
	if slices.Sort(stamped); !slices.Equal(slices.Compact(stamped), []string{fn(1), fn(3)}) {
		t.Fatalf("stamped %v, want the two functions the portal takes", stamped)
	}
	act.mu.Lock()
	defer act.mu.Unlock()
	if len(act.seen) != 0 {
		t.Fatalf("kept for the next report: %v, want none", act.seen)
	}
}
