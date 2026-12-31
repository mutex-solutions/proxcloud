package admin

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMetalProviderHold(t *testing.T) {
	lookupErr := errors.New("ledger unavailable")
	h := &Handler{}
	for _, tt := range []struct {
		lease string
		err   error
	}{{"", nil}, {"lease1", nil}, {"", lookupErr}} {
		h.SetMetalProviderHold(func(_ context.Context, id string) (string, error) {
			if id != "svc" {
				t.Fatalf("queried %q", id)
			}
			return tt.lease, tt.err
		})
		err := h.checkMetalProvider(t.Context(), "svc")
		var he *httpx.HTTPError
		if tt.lease != "" {
			if !errors.As(err, &he) || he.Status != 409 {
				t.Fatalf("held: %v", err)
			}
		} else if err != tt.err {
			t.Fatalf("lookup: %v", err)
		}
	}
}

func TestMetalRoutesGate(t *testing.T) {
	operator := &httpx.RequestContext{Issuer: "operator-realm"}
	for _, tc := range []struct {
		on   bool
		rc   *httpx.RequestContext
		want int
	}{{false, operator, 404}, {true, &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}, 403}, {true, operator, 204}} {
		h, r, reached := &Handler{adminIssuer: "operator-realm"}, chi.NewRouter(), false
		if tc.on {
			h.SetMetalRoutes(func(r chi.Router) {
				r.Get("/metal/machines", func(w http.ResponseWriter, _ *http.Request) { reached = true; w.WriteHeader(204) })
			})
		}
		h.Routes(r)
		if w := tuDo(r, "GET", "/admin/metal/machines", "", tc.rc); w.Code != tc.want || reached != (tc.want == 204) {
			t.Errorf("on=%t: %d reached=%t, want %d", tc.on, w.Code, reached, tc.want)
		}
	}
	if !auditSkip("/api/v1/admin/metal/machines") {
		t.Error("a Metal change would be recorded twice")
	}
}
