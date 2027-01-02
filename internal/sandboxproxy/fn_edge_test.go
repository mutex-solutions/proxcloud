package sandboxproxy

// What function mode owes to being the edge, in one process with the sandbox path: the routing
// rule, the one list, the bounds on held requests, and what an instance is told of the client.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sandboxAndFunctions is the handler of a proxy in function mode, both under dom: a sandbox host
// reaches the port it names on this host, the function fnHostA reaches fnPort. It counts the
// function lookups.
func sandboxAndFunctions(t *testing.T, fnPort int, lookups *atomic.Int32) (both, sandboxOnly http.Handler) {
	t.Helper()
	sb := func(_ context.Context, id string) (Pod, error) {
		if id == "sbx-00000000" {
			return Pod{}, ErrNotFound
		}
		return Pod{IP: "127.0.0.1"}, nil
	}
	sandboxOnly = Handler(dom, sb, quiet)
	wk := NewWaker("http://127.0.0.1:1", "tok")
	wk.Wait = 200 * time.Millisecond // an instance that refuses is waited for that long, then 502
	fn := FunctionHandler(dom, fnLookup(fnPort, lookups), fnLocal, wk, NewActivity(), quiet)
	return WithFunctions(dom, fn, sandboxOnly), sandboxOnly
}

// A sandbox host and a function host through one listener that ends TLS. The function instance is
// told the peer's address and the scheme the listener served, whatever the client claimed.
func TestOneTLSListenerServesSandboxAndFunctionHosts(t *testing.T) {
	_, sbPort := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("sandbox")) }))
	var got http.Header
	_, fnPort := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header
		_, _ = w.Write([]byte("function"))
	}))
	var lookups atomic.Int32
	both, _ := sandboxAndFunctions(t, fnPort, &lookups)
	s := httptest.NewTLSServer(both)
	t.Cleanup(s.Close)
	call := func(host string, hdr map[string]string) (int, string) {
		req, _ := http.NewRequest("GET", s.URL, nil)
		req.Host = host
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := s.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	if code, body := call(fmt.Sprintf("%d-sbx-12345678.%s", sbPort, dom), nil); code != 200 || body != "sandbox" || lookups.Load() != 0 {
		t.Fatalf("sandbox host: %d %s, %d function lookups", code, body, lookups.Load())
	}
	host := fnHostA + "." + dom
	claimed := map[string]string{
		"X-Forwarded-For": "203.0.113.9", "X-Forwarded-Proto": "http", "X-Forwarded-Host": "evil.test",
		"Forwarded": "for=203.0.113.9;proto=http", "X-Forwarded-Port": "80", "X-Forwarded-Client-Cert": "x",
		"X-Real-Ip": "203.0.113.9", "True-Client-Ip": "203.0.113.9", "Cf-Connecting-Ip": "203.0.113.9",
		// The same names with an underscore: a CGI-style server hands both spellings to the code as one variable.
		"X_Forwarded_For": "203.0.113.9", "X_Real_Ip": "203.0.113.9", "True_Client_Ip": "203.0.113.9", "Cf_Connecting_Ip": "203.0.113.9",
		"X-Custom": "kept", "X_Custom": "kept",
	}
	if code, body := call(host, claimed); code != 200 || body != "function" {
		t.Fatalf("function host: %d %s", code, body)
	}
	for h, want := range map[string]string{
		"X-Forwarded-For": "127.0.0.1", "X-Forwarded-Proto": "https", "X-Forwarded-Host": host, "X-Custom": "kept",
		"Forwarded": "", "X-Forwarded-Port": "", "X-Forwarded-Client-Cert": "", "X-Real-Ip": "", "True-Client-Ip": "", "Cf-Connecting-Ip": "",
		"X_Forwarded_For": "", "X_Real_Ip": "", "True_Client_Ip": "", "Cf_Connecting_Ip": "", "X_Custom": "kept",
	} {
		if v := strings.Join(got.Values(h), ", "); v != want {
			t.Errorf("the instance got %s: %q, want %q", h, v, want)
		}
	}
}

// With function mode on, every request that is not for a function host is answered exactly as
// the sandbox handler alone answers it, and nothing is looked up for it: sandbox.<domain> and
// localhost with the routing headers still reach a sandbox.
func TestNonFunctionHostsTakeTheSandboxPathUnchanged(t *testing.T) {
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("sandbox " + r.URL.Path)) }))
	var lookups atomic.Int32
	both, sandboxOnly := sandboxAndFunctions(t, 1, &lookups)
	routing := map[string]string{headerSandboxID: "sbx-12345678", headerSandboxPort: fmt.Sprint(port)}
	answer := func(h http.Handler, host string, hdr map[string]string) string {
		r := httptest.NewRequest("GET", "http://"+host+"/x", nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return fmt.Sprint(w.Code, " ", w.Body.String())
	}
	for _, tc := range []struct {
		host string
		hdr  map[string]string
		want string // "" = whatever the sandbox handler says
	}{
		{fmt.Sprintf("%d-sbx-12345678.%s", port, dom), nil, "200 sandbox /x"},
		{"sandbox." + dom, routing, "200 sandbox /x"},
		{"localhost", routing, "200 sandbox /x"},
		{"127.0.0.1", routing, "200 sandbox /x"},
		{"sandbox." + dom, nil, ""},
		{"localhost", nil, ""},
		{fmt.Sprintf("%d-sbx-00000000.%s", port, dom), nil, ""},
		{dom, nil, ""},
		{"app." + dom, nil, ""},                  // no suffix: not a function host
		{fnHostA + ".other.test", nil, ""},       // not this domain
		{fnHostA + "." + dom + ".", nil, ""},     // nor this
		{"a." + fnHostA + "." + dom, nil, ""},    // nor a name below a function host
		{"8080-" + fnHostA + "." + dom, nil, ""}, // a label that starts with a digit is a sandbox's
	} {
		got, was := answer(both, tc.host, tc.hdr), answer(sandboxOnly, tc.host, tc.hdr)
		if got != was || (tc.want != "" && got != tc.want) {
			t.Errorf("%s: %q with function mode, %q without, want %q", tc.host, got, was, tc.want)
		}
	}
	if lookups.Load() != 0 {
		t.Fatalf("%d function lookups for hosts that are not function hosts", lookups.Load())
	}
	// And the function host itself, which the sandbox handler alone refuses, as before the mode existed.
	if got := answer(sandboxOnly, fnHostA+"."+dom, nil); !strings.HasPrefix(got, "400 ") || !strings.Contains(got, "invalid sandbox port") {
		t.Fatalf("a function host with the mode off: %q", got)
	}
	if got := answer(both, strings.ToUpper(fnHostA)+"."+dom+":443", nil); !strings.HasPrefix(got, "502 ") || lookups.Load() == 0 {
		t.Fatalf("a function host with the mode on went to %q (%d lookups), want its instance (port 1: 502 after the wait)", got, lookups.Load())
	}
}

type fnCountingLister struct {
	deployments   []map[string]any
	lists, podsOf atomic.Int32
}

func (f *fnCountingLister) ListCRsAllNamespaces(context.Context, string, string, string, string) ([]map[string]any, error) {
	f.lists.Add(1)
	return f.deployments, nil
}

func (f *fnCountingLister) ListPods(context.Context, string, string) ([]map[string]any, error) {
	f.podsOf.Add(1)
	return nil, nil
}

// Anyone can ask the proxy for any number of names. Ten thousand that nobody has cost the cluster
// one list per fnCacheTTL, no wake, and leave nothing behind in the proxy.
func TestMadeUpHostsCostOneList(t *testing.T) {
	api, wakes, _ := wakeAPI(t, 200, 0, nil)
	c := &fnCountingLister{deployments: []map[string]any{fnDeployment("fn-p1", fnA, fnHostA, "3000")}}
	act, held, wk := NewActivity(), &fnHeld{}, NewWaker(api.URL, "tok")
	h := functionHandler(fnDom, K8sFnLookup(c), K8sFnPods(c), wk, act, held, quiet)
	start := time.Now()
	var wg sync.WaitGroup
	for g := range 10 {
		wg.Go(func() {
			for i := range 1000 {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("http://made-up-%d-%06x.%s/", g, i, fnDom), nil))
				if w.Code != 404 {
					t.Errorf("%d %s", w.Code, w.Body)
					return
				}
			}
		})
	}
	wg.Wait()
	if most := int32(1 + time.Since(start)/fnCacheTTL); c.lists.Load() < 1 || c.lists.Load() > most {
		t.Fatalf("%d lists for 10,000 made-up hosts in %s, want at most %d", c.lists.Load(), time.Since(start), most)
	}
	wk.mu.Lock()
	remembered := len(wk.notFound)
	wk.mu.Unlock()
	if c.podsOf.Load() != 0 || wakes.Load() != 0 || len(takeIDs(act)) != 0 || held.all != 0 || remembered != 0 {
		t.Fatalf("made-up hosts cost %d pod lists, %d wakes, and left %d wake answers behind", c.podsOf.Load(), wakes.Load(), remembered)
	}
}

// The requests held for an instance are bounded per function and per replica. One over the bound
// is answered 503 with Retry-After at once, not parked; a request that needs no hold is served.
func TestHeldRequestsAreBounded(t *testing.T) {
	_, port := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hi")) }))
	// Every host label is a function of its own; only "warm-…" has an instance.
	lookup := func(_ context.Context, host string) (Fn, error) {
		var n int
		if _, err := fmt.Sscanf(host, "cold-%06x", &n); err != nil && !strings.HasPrefix(host, "warm-") {
			return Fn{}, ErrNotFound
		}
		return Fn{ID: fmt.Sprintf("fn-%016x", n), Namespace: "fn-p1", Port: port, Suspended: false}, nil
	}
	pods := func(_ context.Context, f Fn) ([]string, error) {
		if f.ID == fmt.Sprintf("fn-%016x", 0) {
			return fnAddr(f), nil
		}
		return nil, ErrNotReady // starting, and never ready
	}
	held, act := &fnHeld{}, NewActivity()
	wk := NewWaker("http://127.0.0.1:1", "tok")
	wk.Wait = 20 * time.Second
	h := functionHandler(fnDom, lookup, pods, wk, act, held, quiet)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	hold := func(fn, n int) {
		for range n {
			wg.Go(func() {
				defer func() { _ = recover() }() // http.ErrAbortHandler once the caller is gone, as the server does
				r := httptest.NewRequest("GET", fmt.Sprintf("http://cold-%06x.%s/", fn, fnDom), nil).WithContext(ctx)
				h.ServeHTTP(httptest.NewRecorder(), r)
			})
		}
	}
	count := func() (all, of1 int) {
		held.mu.Lock()
		defer held.mu.Unlock()
		return held.all, held.per[fmt.Sprintf("fn-%016x", 1)]
	}
	waitHeld := func(want int) {
		t.Helper()
		for i := 0; ; i++ {
			if all, _ := count(); all == want {
				return
			} else if i > 1000 {
				t.Fatalf("%d requests held, want %d", all, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	now := func(host string) (int, string, string, time.Duration) {
		start := time.Now()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+"."+fnDom+"/", nil))
		return w.Code, w.Header().Get("Retry-After"), w.Body.String(), time.Since(start)
	}

	// One function at its bound: the next request for it is refused at once, another function's is held.
	hold(1, heldPerFunction)
	waitHeld(heldPerFunction)
	if code, retry, body, took := now("cold-000001"); code != 503 || retry != "2" || !strings.Contains(body, "Too many requests are waiting") || took > 5*time.Second {
		t.Fatalf("over the bound of a function: %d retry=%q %s after %s", code, retry, body, took)
	}
	if all, of1 := count(); all != heldPerFunction || of1 != heldPerFunction {
		t.Fatalf("the refused request was counted: %d held, %d for the function", all, of1)
	}
	// The replica at its bound: a function nobody waits for is refused too.
	for fn := 2; fn <= heldPerReplica/heldPerFunction; fn++ {
		hold(fn, heldPerFunction)
	}
	waitHeld(heldPerReplica)
	if code, retry, body, took := now("cold-0000ff"); code != 503 || retry != "2" || !strings.Contains(body, "Too many requests are waiting") || took > 5*time.Second {
		t.Fatalf("over the bound of the replica: %d retry=%q %s after %s", code, retry, body, took)
	}
	// A function with a ready instance needs no place: it is served.
	if code, _, body, _ := now("warm-000000"); code != 200 || body != "hi" {
		t.Fatalf("a warm function while the replica holds its bound: %d %s", code, body)
	}
	// The callers go away: every place is given back.
	cancel()
	wg.Wait()
	held.mu.Lock()
	defer held.mu.Unlock()
	if held.all != 0 || len(held.per) != 0 {
		t.Fatalf("after the held requests ended: %d held, %d functions counted", held.all, len(held.per))
	}
}

// A request whose only instance refuses waits for it in a place like a request for a start: with the
// function or the replica at its bound it is answered 503 with Retry-After at once, not held for the
// Waker's Wait, and takes no place.
func TestRefusedInstanceWaitIsBounded(t *testing.T) {
	wk := NewWaker("http://127.0.0.1:1", "tok")
	wk.Wait = 5 * time.Second
	for _, full := range []struct {
		name     string
		per, all int // the places taken already, of fnA and in all
	}{{"function", heldPerFunction, heldPerFunction}, {"replica", 0, heldPerReplica}} {
		t.Run(full.name, func(t *testing.T) {
			held := &fnHeld{per: map[string]int{fnA: full.per}, all: full.all}
			var lookups atomic.Int32
			h := functionHandler(fnDom, fnLookup(closedPort, &lookups), fnLocal, wk, NewActivity(), held, quiet)
			start := time.Now()
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+fnHostA+"."+fnDom+"/", nil))
			if took := time.Since(start); w.Code != 503 || w.Header().Get("Retry-After") != "2" ||
				!strings.Contains(w.Body.String(), "Too many requests are waiting") || took > time.Second {
				t.Fatalf("%d retry=%q %s after %s", w.Code, w.Header().Get("Retry-After"), w.Body.String(), took)
			}
			if held.all != full.all || held.per[fnA] != full.per {
				t.Fatalf("the refused request was counted: %d held, %d for the function", held.all, held.per[fnA])
			}
		})
	}
}

// A place is for waiting, not for being served: a request that was held and then reached its
// instance gives the place back, however long the instance takes to answer (a stream, a WebSocket).
func TestServedRequestHoldsNoPlace(t *testing.T) {
	serving, finish := make(chan struct{}), make(chan struct{})
	_, port := upstream(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(serving)
		<-finish
	}))
	finished := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(finished) // before the instance's own cleanup, which waits for its request
	var ready atomic.Bool
	pods := func(_ context.Context, f Fn) ([]string, error) {
		if !ready.Load() {
			return nil, ErrNotReady
		}
		return fnAddr(f), nil
	}
	var lookups atomic.Int32
	held := &fnHeld{}
	h := functionHandler(fnDom, fnLookup(port, &lookups), pods, NewWaker("http://127.0.0.1:1", "tok"), NewActivity(), held, quiet)
	done := make(chan int)
	go func() {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+fnHostA+"."+fnDom+"/", nil))
		done <- w.Code
	}()
	places := func() int {
		held.mu.Lock()
		defer held.mu.Unlock()
		return held.all
	}
	for i := 0; places() != 1; i++ {
		if i > 1000 {
			t.Fatal("the request for a starting function was not held")
		}
		time.Sleep(5 * time.Millisecond)
	}
	ready.Store(true)
	<-serving
	if n := places(); n != 0 {
		t.Fatalf("%d places taken while the request is being served", n)
	}
	finished()
	if code := <-done; code != 200 {
		t.Fatalf("status %d", code)
	}
}

// A wake that fails before it is sent (a wake URL that is no URL) has no status of the portal's. The
// caller is told 503 and to retry: a handler that wrote nothing would answer an empty 200, which a
// caller takes for the function's own answer.
func TestWakeErrorWithoutStatusIs503(t *testing.T) {
	none := func(context.Context, Fn) ([]string, error) { return nil, ErrNotFound }
	var lookups atomic.Int32
	s, _ := fnServer(t, fnLookup(80, &lookups), none, NewWaker("http://127.0.0.1:1/\x7f", "tok"))
	req, _ := http.NewRequest("GET", s.URL, nil)
	req.Host = fnHostA + "." + fnDom
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 503 || res.Header.Get("Retry-After") != "2" || !strings.Contains(string(body), "could not be started") {
		t.Fatalf("got %d retry=%q %q", res.StatusCode, res.Header.Get("Retry-After"), body)
	}
}

// With a source list (FUNCTION_INTERNAL_SOURCES, rules B8 and B9), a function host answers a caller from outside it as
// a host nobody has, with nothing looked up, woken or counted, whatever the request says of its source; a caller
// inside is served, a cold function woken for it; a sandbox host is answered as before. The list is read from the
// peer's address alone.
func TestInternalSources(t *testing.T) {
	_, sbPort := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("sandbox")) }))
	_, fnPort := upstream(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("function")) }))
	var warm atomic.Bool // cold until woken: a request that reaches the function wakes it
	api, wakes, _ := wakeAPI(t, 200, 0, func() { warm.Store(true) })
	pods := func(_ context.Context, f Fn) ([]string, error) {
		if !warm.Load() {
			return nil, ErrNotFound
		}
		return fnAddr(f), nil
	}
	var lookups atomic.Int32
	act := NewActivity()
	fn := FunctionHandler(dom, fnLookup(fnPort, &lookups), pods, NewWaker(api.URL, "tok"), act, quiet)
	sb := Handler(dom, func(context.Context, string) (Pod, error) { return Pod{IP: "127.0.0.1"}, nil }, quiet)
	sources := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00::/8")}
	h := WithFunctions(dom, InternalSources(sources, fn), sb)
	open := WithFunctions(dom, InternalSources(nil, fn), sb)
	answer := func(h http.Handler, peer, host string, hdr map[string]string) string {
		r := httptest.NewRequest("GET", "http://"+host+"/", nil)
		r.RemoteAddr = peer
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return fmt.Sprint(w.Code, " ", strings.TrimSpace(w.Body.String()))
	}
	fnHost, sbHost := fnHostA+"."+dom, fmt.Sprintf("%d-sbx-12345678.%s", sbPort, dom)
	claims := map[string]string{ // an inside address, as a client may claim it
		"X-Forwarded-For": "10.1.2.3", "X-Real-IP": "10.1.2.3", "Forwarded": "for=10.1.2.3", "True-Client-IP": "10.1.2.3",
		"X-Forwarded-Host": fnHost, "X_Forwarded_For": "10.1.2.3",
	}
	outside := map[string]bool{}
	for _, peer := range []string{"192.0.2.1:1234", "[2001:db8::1]:1234", "[::ffff:192.0.2.1]:1234", "11.0.0.1:1234", ""} {
		for _, hdr := range []map[string]string{nil, claims} {
			got := answer(h, peer, fnHost, hdr)
			outside[got] = true
			if !strings.HasPrefix(got, "404 ") {
				t.Errorf("a function host from %q (claims %v): %s", peer, hdr != nil, got)
			}
			if got := answer(h, peer, sbHost, hdr); got != "200 sandbox" {
				t.Errorf("a sandbox host from %q: %s", peer, got)
			}
		}
	}
	if lookups.Load() != 0 || wakes.Load() != 0 || len(takeIDs(act)) != 0 {
		t.Fatalf("callers from outside: %d lookups, %d wakes, activity reported", lookups.Load(), wakes.Load())
	}
	for _, peer := range []string{"10.1.2.3:1234", "[::ffff:10.1.2.3]:1234", "[fd00::5]:1234"} {
		if got := answer(h, peer, fnHost, nil); got != "200 function" {
			t.Errorf("a function host from %q: %s", peer, got)
		}
	}
	if wakes.Load() != 1 {
		t.Fatalf("%d wakes, want the one of the first caller inside", wakes.Load())
	}
	// The answer outside is the one of a host nobody has: it does not tell that the function exists.
	if unknown := answer(h, "10.1.2.3:1234", "nope-0d0d0d."+dom, nil); len(outside) != 1 || !outside[unknown] {
		t.Fatalf("outside %v, a host nobody has %q", outside, unknown)
	}
	// No list: every caller, as before the list existed.
	if got := answer(open, "192.0.2.1:1234", fnHost, nil); got != "200 function" {
		t.Fatalf("no list, a caller from outside: %s", got)
	}
}
