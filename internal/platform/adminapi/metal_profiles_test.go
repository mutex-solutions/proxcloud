package adminapi

import (
	"context"
	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"net/http"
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

type fakeMetalBIOS struct{ calls []string }

func (f *fakeMetalBIOS) ChangeBIOS(_ context.Context, id string, in metal.BIOSRequest, actor string) (metal.BIOSPlan, bool, error) {
	f.calls = append(f.calls, "change "+id+" "+in.Profile+" "+in.EvidenceRef+" "+actor)
	if in.Profile == "other" {
		return metal.BIOSPlan{}, false, metal.ErrConflict
	}
	return metal.BIOSPlan{Action: "apply"}, false, nil
}

func (f *fakeMetalBIOS) RevertBIOS(_ context.Context, id string, _ metal.BIOSRequest, actor string) (metal.BIOSPlan, bool, error) {
	f.calls = append(f.calls, "revert "+id+" "+actor)
	return metal.BIOSPlan{Action: "revert"}, false, nil
}

func TestMetalBIOSOperatorGate(t *testing.T) {
	for _, tc := range []struct {
		engine, op         bool
		method, path, body string
		want               int
		call               string
	}{
		{false, true, "POST", "/metal/machines/m/bios", `{}`, 404, ""},
		{false, true, "GET", "/metal/machines/m/bios", ``, 404, ""},
		{true, false, "GET", "/metal/machines/m/bios", ``, 403, ""},
		{true, false, "POST", "/metal/machines/m/bios", `{}`, 403, ""},
		{true, false, "POST", "/metal/machines/m/bios/revert", `{}`, 403, ""},
		{true, true, "POST", "/metal/machines/m/bios", `{"settings":{"Turbo":"On"}}`, 400, ""},
		{true, true, "POST", "/metal/machines/m/bios", `{"profile":"other","version":1}`, 409, "change m other  operator"},
		{true, true, "POST", "/metal/machines/m/bios", `{"profile":"p","version":1}`, 200, "change m p  operator"},
		{true, true, "POST", "/metal/machines/m/bios", `{"profile":"p","version":1,"evidence_ref":"OPS-1","confirm":true}`, 202, "change m p OPS-1 operator"},
		{true, true, "POST", "/metal/machines/m/bios/revert", `{"confirm":true}`, 202, "revert m operator"},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "admin")
		store, bios := metal.New(nil), &fakeMetalBIOS{}
		h.SetMetal(store)
		h.SetMetalProfiles(store)
		if tc.engine {
			h.SetMetalBIOS(bios)
		}
		r := chi.NewRouter()
		h.Routes(r)
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "admin"}
		}
		w := httptest.NewRecorder()
		req, _ := http.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if got := strings.Join(bios.calls, ","); w.Code != tc.want || got != tc.call {
			t.Errorf("%+v: %d %s, calls %q", tc, w.Code, w.Body, got)
		}
	}
}
