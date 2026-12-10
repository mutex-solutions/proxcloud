package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A pod that is stopping answers not ready while its dependencies are fine, and stays live.
func TestDrain(t *testing.T) {
	h := New(Checker{Name: "postgres", Check: func(context.Context) error { return nil }})
	get := func(fn http.HandlerFunc) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		fn(w, httptest.NewRequest("GET", "/", nil))
		return w
	}
	if w := get(h.Readiness); w.Code != http.StatusOK {
		t.Fatalf("ready before the drain: %d", w.Code)
	}
	h.Drain()
	w := get(h.Readiness)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"shutdown":{"status":"DOWN"}`) || !strings.Contains(w.Body.String(), `"postgres":{"status":"UP"}`) {
		t.Fatalf("readiness while draining: %d %s", w.Code, w.Body.String())
	}
	if w := get(h.Liveness); w.Code != http.StatusOK {
		t.Fatalf("liveness while draining: %d", w.Code)
	}
}

// Liveness asks the API port: UP while it answers, DOWN when it takes connections but never answers or is gone, and UP
// whatever it says while the pod drains (the API listener closes first).
func TestLivenessAsksTheAPI(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer ok.Close()
	stuck := make(chan struct{})
	wedged := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stuck }))
	defer wedged.Close()
	defer close(stuck)
	gone := "http://127.0.0.1:1" // nothing listens on port 1, and no test server can take it

	probe := func(h *Handler) *httptest.ResponseRecorder {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		w := httptest.NewRecorder()
		h.Liveness(w, httptest.NewRequest("GET", "/", nil).WithContext(ctx))
		return w
	}
	for _, c := range []struct {
		url  string
		code int
	}{{ok.URL, http.StatusOK}, {wedged.URL, http.StatusServiceUnavailable}, {gone, http.StatusServiceUnavailable}} {
		h := New()
		h.Live(Checker{Name: "api", Check: Answers(c.url)})
		if w := probe(h); w.Code != c.code || !strings.Contains(w.Body.String(), `"api"`) {
			t.Fatalf("%s: %d %s, want %d", c.url, w.Code, w.Body.String(), c.code)
		}
		h.Drain()
		if w := probe(h); w.Code != http.StatusOK {
			t.Fatalf("%s while draining: %d", c.url, w.Code)
		}
	}
}
