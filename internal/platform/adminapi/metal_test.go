package adminapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMetalAdminGateAndOff(t *testing.T) {
	do := func(enabled bool, rc *httpx.RequestContext, body string) *httptest.ResponseRecorder {
		h := NewHandler(nil, nil, nil, nil, nil, "operator-issuer", "operator-id")
		if enabled {
			h.SetMetal(metal.New(nil)) // Every request below must stop before DB access.
		}
		router := chi.NewRouter()
		h.Routes(router)
		r := httptest.NewRequest(http.MethodPost, "/metal/machines", strings.NewReader(body))
		if rc != nil {
			r = r.WithContext(httpx.WithRC(r.Context(), rc))
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	operator := &httpx.RequestContext{Sub: "operator", Issuer: "operator-issuer", Azp: "operator-id"}
	for _, tt := range []struct {
		on   bool
		rc   *httpx.RequestContext
		body string
		want int
	}{
		{false, operator, `{}`, 404},
		{true, nil, `{}`, 403},
		{true, &httpx.RequestContext{Sub: "customer", Issuer: "customer-issuer", Azp: "customer-id"}, `{}`, 403},
		{true, operator, `{"identity":{"unknown":true}}`, 400},
		{true, operator, `{} {}`, 400},
		{true, operator, `null`, 400},
	} {
		w := do(tt.on, tt.rc, tt.body)
		if w.Code != tt.want {
			t.Fatalf("enabled=%v, body=%s: got %d %s, want %d", tt.on, tt.body, w.Code, w.Body, tt.want)
		}
	}
}
