package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The consoles run on another host than the API, and a browser hides every answer header outside the CORS safelist
// from them unless the API names it: the customer console reads Retry-After to tell a 409 for an Idempotency-Key
// that still runs from any other 409.
func TestCORSExposesTheIdempotencyAnswerHeaders(t *testing.T) {
	h := corsMiddleware([]string{"https://console.example.com"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(http.StatusConflict)
	}))
	req := httptest.NewRequest(http.MethodPost, "/api/v1/project/p1/cloud", nil)
	req.Header.Set("Origin", "https://console.example.com")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	exposed := rec.Header().Get("Access-Control-Expose-Headers")
	for _, name := range []string{"Retry-After", "Idempotency-Replayed"} {
		if !strings.Contains(exposed, name) {
			t.Errorf("Access-Control-Expose-Headers = %q, want it to name %s", exposed, name)
		}
	}

	// An origin that is not allowed gets no CORS header at all.
	req.Header.Set("Origin", "https://elsewhere.example.com")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Expose-Headers"); got != "" {
		t.Errorf("a foreign origin got Access-Control-Expose-Headers %q", got)
	}
}
