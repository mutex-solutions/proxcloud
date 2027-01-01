package sse

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// What the membership check of openStream answers.
const (
	yes = iota
	no
	unread
)

// serve runs the handler behind the middleware that wraps the writer in the API, for the person of rc.
func serve(h *Handler, rc httpx.RequestContext) *httptest.Server {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(middleware.NewWrapResponseWriter(w, req.ProtoMajor), req.WithContext(httpx.WithRC(req.Context(), &rc)))
		})
	})
	h.Routes(r)
	return httptest.NewUnstartedServer(r)
}

// openStream opens a stream of proj1 and returns its event names; the channel closes when the server ends the stream.
func openStream(t *testing.T, h *Handler, rc httpx.RequestContext) <-chan string {
	t.Helper()
	srv := serve(h, rc)
	srv.Start()
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // before srv.Close, which waits for the stream
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/events/proj1", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	if res.StatusCode != http.StatusOK {
		t.Fatalf("open: %d", res.StatusCode)
	}
	events := make(chan string, 64)
	go func() {
		defer close(events)
		s := bufio.NewScanner(res.Body)
		for s.Scan() {
			if name, ok := strings.CutPrefix(s.Text(), "event: "); ok {
				events <- name
			}
		}
		if err := s.Err(); err != nil { // an answer that was cut off, not ended
			events <- "broken: " + err.Error()
		}
	}()
	return events
}

// next is the next event, or "end" when the stream ended, or "nothing" when neither came in the time.
func next(events <-chan string, wait time.Duration) string {
	select {
	case name, open := <-events:
		if !open {
			return "end"
		}
		return name
	case <-time.After(wait):
		return "nothing"
	}
}

func checked(h *Handler) *atomic.Int32 {
	var answer atomic.Int32
	h.SetMembership(func(context.Context, string, string) (bool, error) {
		switch answer.Load() {
		case no:
			return false, nil
		case unread:
			return true, errors.New("the store did not answer") // the error counts, not the value beside it
		}
		return true, nil
	})
	return &answer
}

func TestOpenStreamAsksAgain(t *testing.T) {
	const long = 5 * time.Second
	member := httpx.RequestContext{Sub: "u1"}
	setup := func(t *testing.T) (*Handler, *atomic.Int32, func()) {
		h := NewHandler(NewPool())
		h.heartbeat, h.fresh = time.Hour, time.Millisecond
		return h, checked(h), func() {
			time.Sleep(5 * time.Millisecond) // the last answer is older than fresh
			h.pool.Notify(SseData{Type: "cloud_resource", ProjectID: "proj1"})
		}
	}

	t.Run("a removed person gets no event", func(t *testing.T) {
		h, answer, notify := setup(t)
		events := openStream(t, h, member)
		notify()
		if got := next(events, long); got != "cloud_resource" {
			t.Fatalf("a member got %q", got)
		}
		answer.Store(no)
		notify()
		if got := next(events, long); got != "end" {
			t.Fatalf("after the removal: %q", got)
		}
	})
	t.Run("a heartbeat ends the stream of a removed person", func(t *testing.T) {
		h, answer, _ := setup(t)
		h.heartbeat, h.fresh = 20*time.Millisecond, time.Hour
		events := openStream(t, h, member)
		if got := next(events, long); got != "heartbeat" {
			t.Fatalf("a member got %q", got)
		}
		answer.Store(no)
		got := next(events, long)
		for i := 0; i < 20 && got == "heartbeat"; i++ { // sent before the answer changed
			got = next(events, long)
		}
		if got != "end" {
			t.Fatalf("after the removal: %q", got)
		}
	})
	t.Run("a check that fails holds the event back", func(t *testing.T) {
		h, answer, notify := setup(t)
		events := openStream(t, h, member)
		answer.Store(unread)
		notify()
		if got := next(events, 100*time.Millisecond); got != "nothing" {
			t.Fatalf("without an answer: %q", got)
		}
		answer.Store(yes)
		if got := next(events, long); got != "cloud_resource" {
			t.Fatalf("after the answer came back: %q", got)
		}
		answer.Store(unread)
		notify()
		if got := next(events, 50*time.Millisecond); got != "nothing" {
			t.Fatalf("without an answer: %q", got)
		}
		answer.Store(no)
		if got := next(events, long); got != "end" {
			t.Fatalf("an error and then a no: %q", got)
		}
	})
	t.Run("a fresh answer is not asked for again", func(t *testing.T) {
		h, answer, notify := setup(t)
		h.fresh = time.Hour
		events := openStream(t, h, member)
		answer.Store(unread)
		notify()
		if got := next(events, long); got != "cloud_resource" {
			t.Fatalf("got %q", got)
		}
	})
	t.Run("a deleted key ends the stream", func(t *testing.T) {
		h, _, notify := setup(t)
		var deleted atomic.Bool
		h.SetAccepted(func(*http.Request) bool { return !deleted.Load() })
		events := openStream(t, h, httpx.RequestContext{Sub: "u1", PAT: true})
		notify()
		if got := next(events, long); got != "cloud_resource" {
			t.Fatalf("with the key: %q", got)
		}
		deleted.Store(true)
		notify()
		if got := next(events, long); got != "end" {
			t.Fatalf("after the key is deleted: %q", got)
		}
	})
	// The last answer is still fresh and no heartbeat comes: only the expiry ends these.
	for name, until := range map[string]func(*httpx.RequestContext, time.Time){
		"the stream ends with its sign-in": func(rc *httpx.RequestContext, end time.Time) { rc.SignInExpiry = end },
		"the stream ends with its key":     func(rc *httpx.RequestContext, end time.Time) { rc.PAT, rc.KeyExpiry = true, end },
	} {
		t.Run(name, func(t *testing.T) {
			h, _, notify := setup(t)
			h.fresh = time.Hour
			rc := httpx.RequestContext{Sub: "u1"}
			end := time.Now().Add(time.Second)
			until(&rc, end)
			events := openStream(t, h, rc)
			notify()
			if got := next(events, long); got != "cloud_resource" {
				t.Fatalf("before the expiry: %q", got)
			}
			time.Sleep(time.Until(end))
			notify()
			if got := next(events, long); got != "end" {
				t.Fatalf("after the expiry: %q", got)
			}
			for i := 0; i < 500 && h.pool.Count() != 0; i++ {
				time.Sleep(10 * time.Millisecond)
			}
			if n := h.pool.Count(); n != 0 {
				t.Fatalf("%d subscribers left", n)
			}
		})
	}
	// A check that gets no answer does not keep the stream open after the expiry.
	for _, stalled := range []string{"membership", "credential"} {
		t.Run("the expiry ends a waiting check of the "+stalled, func(t *testing.T) {
			h, _, notify := setup(t)
			var opened atomic.Bool
			waiting := make(chan struct{}, 1)
			wait := func(ctx context.Context) {
				waiting <- struct{}{}
				<-ctx.Done()
			}
			h.SetMembership(func(ctx context.Context, _, _ string) (bool, error) {
				if stalled == "membership" && opened.Load() {
					wait(ctx)
					return false, ctx.Err()
				}
				return true, nil
			})
			h.SetAccepted(func(r *http.Request) bool {
				if stalled == "credential" {
					wait(r.Context())
					return false
				}
				return true
			})
			end := time.Now().Add(time.Second)
			events := openStream(t, h, httpx.RequestContext{Sub: "u1", SignInExpiry: end})
			opened.Store(true)
			notify()
			select {
			case <-waiting:
			case <-time.After(long):
				t.Fatal("not asked again")
			}
			if got := next(events, time.Until(end)+checkTimeout/2); got != "end" { // sooner than the check's own limit
				t.Fatalf("after the expiry: %q", got)
			}
		})
	}
}

// A client that stops reading blocks the write of an event. The expiry ends that write too: the subscriber is gone and the
// connection is closed.
func TestExpiryEndsAStalledWrite(t *testing.T) {
	h := NewHandler(NewPool())
	h.heartbeat = time.Hour
	end := time.Now().Add(2 * time.Second)
	srv := serve(h, httpx.RequestContext{Sub: "u1", SignInExpiry: end})
	srv.Config.ConnContext = func(ctx context.Context, c net.Conn) context.Context {
		_ = c.(*net.TCPConn).SetWriteBuffer(4096)
		return ctx
	}
	srv.Start()
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() // before srv.Close, which waits for the stream
	_ = conn.(*net.TCPConn).SetReadBuffer(4096)
	if _, err := io.WriteString(conn, "GET /events/proj1 HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	subscribers := func(want int, until time.Time) bool {
		for h.pool.Count() != want {
			if time.Now().After(until) {
				return false
			}
			time.Sleep(5 * time.Millisecond)
		}
		return true
	}
	if !subscribers(1, end) {
		t.Fatal("no stream")
	}
	const size = 32 << 20 // more than the socket buffers hold
	h.pool.Notify(SseData{Type: "cloud_resource", ProjectID: "proj1", Data: strings.Repeat("x", size)})
	if subscribers(0, end.Add(-200*time.Millisecond)) {
		t.Fatal("the stream ended before the expiry")
	}
	if !subscribers(0, end.Add(checkTimeout/2)) {
		t.Fatal("the write goes on after the expiry")
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, err := io.Copy(io.Discard, conn)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("the connection is still open")
	}
	if n >= size {
		t.Fatalf("the write did not stall: %d bytes", n)
	}
}
