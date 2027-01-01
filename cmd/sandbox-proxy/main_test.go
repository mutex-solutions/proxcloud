package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/sandboxproxy"
)

const (
	testDomain = "sbx.test"
	fnHost     = "app-0a0a0a." + testDomain
)

// fakeCluster has one sandbox pod and one function with one pod, both on this host.
type fakeCluster struct {
	fnPort          string
	deploymentLists atomic.Int32
}

func readyPod(annotations map[string]any) map[string]any {
	return map[string]any{"metadata": map[string]any{"annotations": annotations}, "status": map[string]any{
		"phase": "Running", "podIP": "127.0.0.1", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}}
}

func (c *fakeCluster) ListPodsAllNamespaces(context.Context, string) ([]map[string]any, error) {
	return []map[string]any{readyPod(nil)}, nil
}

func (c *fakeCluster) ListCRsAllNamespaces(context.Context, string, string, string, string) ([]map[string]any, error) {
	c.deploymentLists.Add(1)
	return []map[string]any{{"metadata": map[string]any{
		"name": "fn-00000000000000aa", "namespace": "fn-p1",
		"labels":      map[string]any{"proxcloud.io/function-host": "app-0a0a0a"},
		"annotations": map[string]any{"proxcloud.io/function-port": c.fnPort},
	}}}, nil
}

func (c *fakeCluster) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return []map[string]any{readyPod(map[string]any{})}, nil
}

func answer(h http.Handler, host string) string {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+"/", nil))
	return fmt.Sprint(w.Code, " ", strings.TrimSpace(w.Body.String()))
}

// Without FUNCTION_DOMAIN, or with it but without a wake URL and a token of its own, the proxy is
// the sandbox proxy it was: a function host is refused as any host that names no sandbox port,
// the function Deployments are never listed, and nothing is reported to the portal. The sandbox
// wake token is not a function wake token.
func TestFunctionModeOff(t *testing.T) {
	var portal atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { portal.Add(1) }))
	defer api.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("up")) }))
	defer up.Close()
	port := up.URL[strings.LastIndex(up.URL, ":")+1:]
	for name, env := range map[string]map[string]string{
		"no function domain":    {"PROXCLOUD_FUNCTION_WAKE_URL": api.URL, "PROXCLOUD_FUNCTION_WAKE_TOKEN": "fn-token"},
		"no wake url or token":  {"FUNCTION_DOMAIN": testDomain},
		"no token":              {"FUNCTION_DOMAIN": testDomain, "PROXCLOUD_FUNCTION_WAKE_URL": api.URL},
		"no url":                {"FUNCTION_DOMAIN": testDomain, "PROXCLOUD_FUNCTION_WAKE_TOKEN": "fn-token"},
		"only the sandbox wake": {"FUNCTION_DOMAIN": testDomain, "PROXCLOUD_WAKE_URL": api.URL, "PROXCLOUD_WAKE_TOKEN": "sandbox-token", "PROXCLOUD_FUNCTION_WAKE_URL": api.URL},
		// A list that does not parse would serve everyone if it were dropped.
		"a source list that does not parse": {"FUNCTION_DOMAIN": testDomain, "PROXCLOUD_FUNCTION_WAKE_URL": api.URL,
			"PROXCLOUD_FUNCTION_WAKE_TOKEN": "fn-token", "FUNCTION_INTERNAL_SOURCES": "10.0.0.0/8,10.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			env["SANDBOX_DOMAIN"] = testDomain
			var logged bytes.Buffer
			c := &fakeCluster{fnPort: port}
			h, drain, functions := handler(func(k string) string { return env[k] }, c, slog.New(slog.NewTextHandler(&logged, nil)))
			if functions {
				t.Fatal("function mode is on")
			}
			if got := answer(h, fnHost); got != `400 {"code":400,"message":"invalid sandbox port"}` {
				t.Errorf("a function host: %s", got)
			}
			if got := answer(h, port+"-sbx-12345678."+testDomain); got != "200 up" {
				t.Errorf("a sandbox host: %s", got)
			}
			drain()
			if c.deploymentLists.Load() != 0 || portal.Load() != 0 {
				t.Errorf("%d Deployment lists, %d calls to the portal", c.deploymentLists.Load(), portal.Load())
			}
			// A domain without the means to wake is a mistake the log must name.
			if said := strings.Contains(logged.String(), "functions are not served"); said != (env["FUNCTION_DOMAIN"] != "") {
				t.Errorf("log: %q", logged.String())
			}
		})
	}
}

// With the three settings the same handler serves both, and the portal's function routes are
// called with the function token only.
func TestFunctionModeOn(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	api := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
	}))
	defer api.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("up")) }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	env := map[string]string{
		"SANDBOX_DOMAIN": testDomain, "FUNCTION_DOMAIN": "SBX.test", // a domain is not case sensitive
		"PROXCLOUD_WAKE_URL": api.URL + "/internal/sandboxes", "PROXCLOUD_WAKE_TOKEN": "sandbox-token",
		"PROXCLOUD_FUNCTION_WAKE_URL": api.URL + "/internal/functions", "PROXCLOUD_FUNCTION_WAKE_TOKEN": "fn-token",
	}
	c := &fakeCluster{fnPort: u.Port()}
	h, drain, functions := handler(func(k string) string { return env[k] }, c, slog.New(slog.DiscardHandler))
	if !functions {
		t.Fatal("function mode is off")
	}
	if got := answer(h, fnHost); got != "200 up" {
		t.Errorf("a function host: %s", got)
	}
	if got := answer(h, u.Port()+"-sbx-12345678."+testDomain); got != "200 up" {
		t.Errorf("a sandbox host: %s", got)
	}
	drain() // the last activity report
	mu.Lock()
	defer mu.Unlock()
	if len(calls) == 0 {
		t.Fatal("no activity report reached the portal")
	}
	for _, call := range calls {
		if call != "/internal/functions/activity Bearer fn-token" {
			t.Errorf("portal call %q, want the function routes with the function token", call)
		}
	}
}

// FUNCTION_INTERNAL_SOURCES, read at start: a function host is served to a caller from those ranges only, and a caller
// from outside is not even looked up; a sandbox host is served to everyone, as before.
func TestFunctionInternalSources(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer api.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("up")) }))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	env := map[string]string{
		"SANDBOX_DOMAIN": testDomain, "FUNCTION_DOMAIN": testDomain, "FUNCTION_INTERNAL_SOURCES": " 10.0.0.0/8 , fd00::/8,",
		"PROXCLOUD_FUNCTION_WAKE_URL": api.URL, "PROXCLOUD_FUNCTION_WAKE_TOKEN": "fn-token",
	}
	c := &fakeCluster{fnPort: u.Port()}
	h, drain, functions := handler(func(k string) string { return env[k] }, c, slog.New(slog.DiscardHandler))
	defer drain()
	if !functions {
		t.Fatal("function mode is off")
	}
	from := func(peer, host string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "http://"+host+"/", nil)
		r.RemoteAddr = peer
		r.Header.Set("X-Forwarded-For", "10.1.2.3")
		h.ServeHTTP(w, r)
		return fmt.Sprint(w.Code, " ", strings.TrimSpace(w.Body.String()))
	}
	if got := from("192.0.2.1:1234", fnHost); got != `404 {"code":404,"message":"The function was not found"}` {
		t.Errorf("a function host from outside: %s", got)
	}
	if got := from("192.0.2.1:1234", u.Port()+"-sbx-12345678."+testDomain); got != "200 up" {
		t.Errorf("a sandbox host from outside: %s", got)
	}
	if c.deploymentLists.Load() != 0 {
		t.Fatalf("%d Deployment lists for callers from outside", c.deploymentLists.Load())
	}
	if got := from("10.9.9.9:1234", fnHost); got != "200 up" {
		t.Errorf("a function host from inside: %s", got)
	}
}

func TestInternalSourcesParse(t *testing.T) {
	for in, want := range map[string]string{
		"": "[]", "10.0.0.0/8": "[10.0.0.0/8]", "10.1.2.3/8, 100.64.0.0/10": "[10.0.0.0/8 100.64.0.0/10]",
		"127.0.0.0/8,::1/128,fd00::/8": "[127.0.0.0/8 ::1/128 fd00::/8]",
	} {
		if got, err := internalSources(in); err != nil || fmt.Sprint(got) != want {
			t.Errorf("%q: %v %v, want %s", in, got, err, want)
		}
	}
	for _, in := range []string{"10.0.0.1", "10.0.0.0/33", "fe80::/10%eth0", "ten", "10.0.0.0/8;192.168.0.0/16", ",", "  ", " , "} {
		if got, err := internalSources(in); err == nil {
			t.Errorf("%q: %v, want an error", in, got)
		}
	}
}

// DRAIN_TIMEOUT sets how long a stopping proxy waits for its open requests; without it, or with a value that is not a
// positive duration, the wait is the 20 s it always was.
func TestDrainFor(t *testing.T) {
	for v, want := range map[string]time.Duration{"": 20 * time.Second, "120s": 120 * time.Second, "2m30s": 150 * time.Second,
		"120": 20 * time.Second, "0s": 20 * time.Second, "-5s": 20 * time.Second} {
		if got := drainFor(func(string) string { return v }); got != want {
			t.Errorf("DRAIN_TIMEOUT=%q: %v, want %v", v, got, want)
		}
	}
}

// drainServer serves h, counted as serve counts it, on a local port.
func drainServer(t *testing.T, h http.Handler) (*http.Server, *atomic.Int64, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int64
	s := &http.Server{Handler: counted(h, &n), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = s.Serve(ln) }()
	return s, &n, ln.Addr().String()
}

// upgrade opens a raw connection to path, as a WebSocket client does, and returns it once the first byte after the
// 101 arrived.
func upgrade(t *testing.T, addr, path string) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n", path)
	r := bufio.NewReader(c)
	if res, err := http.ReadResponse(r, nil); err != nil || res.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", res, err)
	}
	if b, err := r.ReadByte(); err != nil || b != 'a' {
		t.Fatalf("upgrade: first byte %q %v", b, err)
	}
	return c, r
}

// hijackThenWrite answers 101, writes "a", waits for release, writes "b" and closes: the shape of a WebSocket the
// reverse proxy copies (its handler runs until the connection ends).
func hijackThenWrite(release <-chan struct{}, done chan<- struct{}) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		defer close(done)
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\na")
		_ = rw.Flush()
		<-release
		_, _ = rw.WriteString("b")
		_ = rw.Flush()
	}
}

// A stopping proxy lets an open stream and an open WebSocket finish: it returns only once both handlers are done and
// both clients read their last byte. http.Server.Shutdown alone waits for the stream but not for the hijacked
// connection, and the process would then exit under the WebSocket.
func TestStopServingWaitsForStreamsAndWebSockets(t *testing.T) {
	endStream, endWS := make(chan struct{}), make(chan struct{})
	wsDone, streamDone := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.Handle("/ws", hijackThenWrite(endWS, wsDone))
	mux.HandleFunc("/stream", func(w http.ResponseWriter, _ *http.Request) {
		defer close(streamDone)
		_, _ = io.WriteString(w, "a")
		_ = http.NewResponseController(w).Flush()
		<-endStream
		_, _ = io.WriteString(w, "b")
	})
	s, n, addr := drainServer(t, mux)

	ws, wsr := upgrade(t, addr, "/ws")
	defer ws.Close()
	res, err := http.Get("http://" + addr + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	first := make([]byte, 1)
	if _, err := io.ReadFull(res.Body, first); err != nil || first[0] != 'a' {
		t.Fatalf("stream: first byte %q %v", first, err)
	}

	stopped := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		stopServing(ctx, s, n)
		close(stopped)
	}()
	stillOpen := func(what string) {
		t.Helper()
		time.Sleep(300 * time.Millisecond) // a few of Shutdown's and stopServing's polls
		select {
		case <-stopped:
			t.Fatalf("stopServing returned while %s open", what)
		default:
		}
	}
	stillOpen("a stream and a WebSocket were")
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Error("a stopping proxy still accepts new connections")
	}
	close(endStream)
	if rest, err := io.ReadAll(res.Body); err != nil || string(rest) != "b" {
		t.Errorf("stream: read %q after the drain (%v), want \"b\"", rest, err)
	}
	stillOpen("a WebSocket was")
	close(endWS)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stopServing did not return after both finished")
	}
	for name, done := range map[string]chan struct{}{"WebSocket": wsDone, "stream": streamDone} {
		select {
		case <-done:
		default:
			t.Errorf("stopServing returned before the %s's handler ended", name)
		}
	}
	if rest, err := io.ReadAll(wsr); err != nil || string(rest) != "b" {
		t.Errorf("WebSocket: read %q after the drain (%v), want \"b\" and the close", rest, err)
	}
}

// The drain is bounded: a connection still open when the wait ends does not hold the proxy past it.
func TestStopServingEndsAtTheDeadline(t *testing.T) {
	release, done := make(chan struct{}), make(chan struct{})
	defer close(release)
	s, n, addr := drainServer(t, hijackThenWrite(release, done))
	c, _ := upgrade(t, addr, "/")
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	stopServing(ctx, s, n)
	if d := time.Since(start); d < 250*time.Millisecond || d > 2*time.Second {
		t.Errorf("stopServing took %v with a 300ms deadline", d)
	}
	if n.Load() != 1 {
		t.Errorf("%d requests counted open, want the one left", n.Load())
	}
}

// Both modes close a connection that has no request open: the private proxy serves every sandbox.
func TestProxyServerEndsIdleConnections(t *testing.T) {
	if s := newProxyServer(nil); s.IdleTimeout <= 0 || s.ReadHeaderTimeout <= 0 || s.ReadTimeout != 0 || s.WriteTimeout != 0 {
		t.Errorf("idle %v, header %v, read %v, write %v", s.IdleTimeout, s.ReadHeaderTimeout, s.ReadTimeout, s.WriteTimeout)
	}
	if newProxyServer(nil).ConnContext != nil || newProxyServer(sandboxproxy.NewFnPublic()).ConnContext == nil {
		t.Error("the public proxy alone keeps the connection of a request, to close one that hangs")
	}
}
