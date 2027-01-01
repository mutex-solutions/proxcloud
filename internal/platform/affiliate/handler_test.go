package affiliate

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The referral lookup answers whether an id exists, so one account gets a limited number of them.
func TestCheckIsLimitedPerAccount(t *testing.T) {
	r := chi.NewRouter()
	NewHandler(nil, nil, nil, nil, nil).Routes(r)
	check := func(sub string) int {
		req := httptest.NewRequest(http.MethodGet, "/affiliate/check", nil) // no cfy: 404 without a read
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: sub})))
		return w.Code
	}
	for i := range checksPerMinute {
		if code := check("ann"); code != http.StatusNotFound {
			t.Fatalf("lookup %d: %d, want 404", i+1, code)
		}
	}
	if code := check("ann"); code != http.StatusTooManyRequests {
		t.Fatalf("lookup past the limit: %d, want 429", code)
	}
	if code := check("bob"); code != http.StatusNotFound {
		t.Fatalf("another account: %d, want 404", code)
	}
}
