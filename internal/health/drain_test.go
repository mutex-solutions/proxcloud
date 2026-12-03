package health

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
