package adminapi

import (
	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetalProfilesOperatorGate(t *testing.T) {
	for _, tc := range []struct {
		enabled, op bool
		path, body  string
		want        int
	}{{false, true, "/metal/gpu-profiles", "{}", 404}, {true, false, "/metal/gpu-profiles", "{}", 403}, {true, true, "/metal/gpu-profiles", `{"command":"unsupported"}`, 400}, {true, true, "/metal/machines/m/gpu-inventory", `{}`, 400}, {true, true, "/metal/machines/m/gpu-comparisons", `{}`, 400}} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "admin")
		store := metal.New(nil)
		h.SetMetal(store)
		if tc.enabled {
			h.SetMetalProfiles(store)
		}
		r := chi.NewRouter()
		h.Routes(r)
		req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "admin"}
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != tc.want {
			t.Fatal(tc, w.Code)
		}
	}
}
