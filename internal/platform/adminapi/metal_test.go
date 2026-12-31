package adminapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/config"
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

func TestMetalBindRequiresOperator(t *testing.T) {
	for _, tt := range []struct {
		enabled, operator bool
		want              int
	}{
		{false, true, 404}, {true, false, 403}, {true, true, 409},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		called := false
		if tt.enabled {
			h.SetMetal(metal.New(nil))
		}
		h.SetMetalBind(func(_ context.Context, id string, in metal.NetworkRequest, actor string) (metal.NetworkBinding, bool, error) {
			called = true
			if id != "l1" || in.IP != "10.4.1.9" || actor == "" {
				t.Fatalf("binding identity: %q %+v actor=%q", id, in, actor)
			}
			return metal.NetworkBinding{}, false, metal.ErrConflict
		})
		router := chi.NewRouter()
		h.Routes(router)
		r := httptest.NewRequest("POST", "/metal/leases/l1/network", strings.NewReader(`{"ip":"10.4.1.9"}`))
		rc := &httpx.RequestContext{Sub: "customer", Issuer: "tenant", Azp: "web"}
		if tt.operator {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), rc)))
		if w.Code != tt.want || called != (tt.enabled && tt.operator) {
			t.Errorf("enabled=%v operator=%v: status=%d called=%v", tt.enabled, tt.operator, w.Code, called)
		}
	}
}

func TestMetalIronicOperatorBoundary(t *testing.T) {
	for _, tc := range []struct {
		ledger, controller, operator bool
		body                         string
		want                         int
	}{
		{false, true, true, `{}`, 404}, {true, false, true, `{}`, 404}, {true, true, false, `{}`, 403},
		{true, true, true, `{"endpoint":"forbidden"}`, 400}, {true, true, true, `{"outcome":"engine_record_only"}`, 400}, {true, true, true, `{"evidence_ref":"ref"}`, 409},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		if tc.ledger {
			h.SetMetal(metal.New(nil))
		}
		called := false
		if tc.controller {
			h.SetMetalIronic(func(_ context.Context, id string, in metal.IronicRequest, actor string) (metal.Receipt, bool, error) {
				called = true
				if actor == "" || id != "l1" || in.EvidenceRef != "ref" {
					t.Fatal("missing command identity")
				}
				return metal.Receipt{}, false, metal.ErrConflict
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		r := httptest.NewRequest("POST", "/metal/leases/l1/ironic/reconcile", strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.operator {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), rc)))
		if w.Code != tc.want || called != (tc.want == 409) {
			t.Errorf("%+v: %d called=%v", tc, w.Code, called)
		}
	}
}

func TestMetalDeliveryOperatorGate(t *testing.T) {
	for _, tc := range []struct {
		on, op bool
		body   string
		want   int
	}{{false, true, `{}`, 404}, {true, false, `{}`, 403}, {true, true, `{"command":"unsupported"}`, 400}, {true, true, `{"step":"request_return"}`, 409}} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		if tc.on {
			h.SetMetalDelivery(func(_ context.Context, id string, r metal.DeliveryRequest, actor string) (metal.Receipt, bool, error) {
				if id != "l1" || r.Step != metal.RequestReturn || actor == "" {
					t.Fatal("command")
				}
				return metal.Receipt{}, false, metal.ErrConflict
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest("POST", "/metal/leases/l1/delivery", strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != tc.want {
			t.Fatal(tc, w.Code)
		}
	}
}

func TestMetalQualifyOperatorGate(t *testing.T) {
	for _, tc := range []struct {
		on, op bool
		body   string
		want   int
	}{{false, true, `{}`, 404}, {true, false, `{}`, 403}, {true, true, `{"node":"n1","setup":{}}`, 400}, {true, true, `{"node":"n1","evidence_ref":"OPS-1"}`, 201}} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		called := false
		if tc.on {
			h.SetMetalQualify(func(_ context.Context, in metal.QualificationRequest, actor string) (metal.Qualification, error) {
				called = in.Node == "n1" && in.EvidenceRef == "OPS-1" && actor != ""
				return metal.Qualification{QualificationRequest: in}, nil
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest("POST", "/metal/qualifications", strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != tc.want || called != (tc.want == 201) {
			t.Errorf("%+v: %d %s called=%v", tc, w.Code, w.Body, called)
		}
	}
}

func TestMetalStockOperatorRoutes(t *testing.T) {
	for _, tt := range []struct {
		method, path, body string
	}{
		{"PUT", "/metal/machines/m/engine", `{"class":"not-offered","bmc_password":"write-only"}`},
		{"PUT", "/metal/projects/p/limit", `{}`},
		{"GET", "/metal/stock?limit=invalid", ""},
	} {
		for _, state := range []struct {
			rental, operator bool
			want             int
		}{{false, true, 404}, {true, false, 403}, {true, true, 400}} {
			h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
			h.SetMetal(metal.New(nil))
			site := &config.MetalSite{Site: "site"}
			if state.rental {
				site.Rental = &config.MetalRental{Classes: []config.MetalClass{{Slug: "standard"}}}
			}
			h.SetMetalStock(site)
			router := chi.NewRouter()
			h.Routes(router)
			r := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
			if state.operator {
				rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), rc)))
			if w.Code != state.want || strings.Contains(w.Body.String(), "write-only") {
				t.Errorf("%s %s (rental=%t operator=%t): status %d, want %d; password echoed: %t", tt.method, tt.path, state.rental, state.operator, w.Code, state.want, strings.Contains(w.Body.String(), "write-only"))
			}
		}
	}
}

func TestMetalWireScriptOperatorGate(t *testing.T) {
	for _, tc := range []struct {
		on, op bool
		query  string
		want   int
	}{{false, true, "?node=n1&port=eno2", 404}, {true, false, "?node=n1&port=eno2", 403}, {true, true, "?node=n1&port=eno2%27%3Bid", 400}, {true, true, "", 400}, {true, true, "?node=n1&port=eno2", 200}} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		if tc.on {
			h.SetMetalWireScript(func(node, port string) (string, error) { return pve.WireScript(node, "vmbr9", port, 1450) })
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest("GET", "/metal/wire-script"+tc.query, nil)
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		script := strings.Contains(w.Body.String(), "NODE_WIRE")
		if w.Code != tc.want || script != (tc.want == 200) || script && !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
			t.Errorf("%+v: %d %s", tc, w.Code, w.Body)
		}
	}
}

// metalMaintainer answers every call like begin, which sees the evidence.
type metalMaintainer struct {
	begin func(id, evidence, actor string)
	wrong []string
}

func (m metalMaintainer) Begin(_ context.Context, id, evidence, actor string) (metal.Maintenance, bool, error) {
	m.begin(id, evidence, actor)
	return metal.Maintenance{MachineID: id}, false, nil
}

func (m metalMaintainer) Adopt(ctx context.Context, id, evidence, actor string) (metal.Maintenance, bool, error) {
	return m.Begin(ctx, id, "adopt "+evidence, actor)
}

func (m metalMaintainer) Return(_ context.Context, id, project, evidence, actor string) (metal.Receipt, bool, error) {
	m.begin(id, project+" "+evidence, actor)
	return metal.Receipt{}, false, nil
}

func (m metalMaintainer) Restore(ctx context.Context, id, project, evidence, actor string) (metal.Receipt, bool, error) {
	return m.Return(ctx, id, project, "restore "+evidence, actor)
}

func (m metalMaintainer) Disagreements() []string { return m.wrong }

func (metalMaintainer) SendLogin(context.Context, string) error { return nil }

func TestMetalMaintenanceRoutes(t *testing.T) {
	for _, tc := range []struct {
		on, op           bool
		path, body, want string
		status           int
	}{
		{false, true, "prepare", "", "", 404}, {true, false, "prepare", "", "", 403}, {true, true, "prepare", "", "", 202},
		{false, true, "release-quarantine", `{"evidence_ref":"OPS-1"}`, "", 404}, {true, false, "release-quarantine", `{"evidence_ref":"OPS-1"}`, "", 403},
		{false, true, "adopt", `{"evidence_ref":"OPS-1"}`, "", 404}, {true, false, "adopt", `{"evidence_ref":"OPS-1"}`, "", 403}, {true, true, "adopt", `{}`, "", 400}, {true, true, "adopt", `{"evidence_ref":"OPS-1"}`, "adopt OPS-1", 202},
		{false, true, "return", `{"project_id":"p","evidence_ref":"OPS-1"}`, "", 404}, {true, false, "return", `{"project_id":"p","evidence_ref":"OPS-1"}`, "", 403}, {true, true, "return", `{"project_id":"p"}`, "", 400},
		{true, true, "return", `{"project_id":"p","evidence_ref":"OPS-1"}`, "p OPS-1", 202},
		{false, true, "restore", `{"project_id":"p","evidence_ref":"OPS-1"}`, "", 404}, {true, false, "restore", `{"project_id":"p","evidence_ref":"OPS-1"}`, "", 403}, {true, true, "restore", `{"project_id":"p"}`, "", 400},
		{true, true, "restore", `{"project_id":"p","evidence_ref":"OPS-1"}`, "p restore OPS-1", 202},
		{true, true, "release-quarantine", `{}`, "", 400}, {true, true, "release-quarantine", `{"force":true}`, "", 400}, {true, true, "release-quarantine", `{"evidence_ref":"OPS-1"}`, "OPS-1", 202},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		h.SetMetalStock(&config.MetalSite{Site: "site", Rental: &config.MetalRental{}})
		called := false
		if tc.on {
			h.SetMetalMaintenance(metalMaintainer{begin: func(id, evidence, actor string) {
				called = id == "m1" && evidence == tc.want && actor != ""
			}})
		}
		router := chi.NewRouter()
		h.Routes(router)
		of := "machines"
		if tc.path == "return" || tc.path == "restore" {
			of = "leases"
		}
		req := httptest.NewRequest("POST", "/metal/"+of+"/m1/"+tc.path, strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != tc.status || called != (tc.status == 202) {
			t.Errorf("%+v: %d %s called=%v", tc, w.Code, w.Body, called)
		}
	}
}

// A tenant reaches neither route, and every change of a lease goes through the step that also handles its port.
func TestMetalPortOperatorGate(t *testing.T) {
	for _, tc := range []struct {
		on, op     bool
		path, body string
		want       int
	}{
		{false, true, "port", `{}`, 404}, {true, false, "port", `{}`, 403},
		{true, true, "port", `{"action":"attach","stage":"customer"}`, 400},
		{true, true, "port", `{"action":"attach","evidence_ref":"OPS-1"}`, 201},
		{true, true, "transitions", `{"action":"retire"}`, 409},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		called := false
		if tc.on {
			h.SetMetalPort(func(_ context.Context, id string, in metal.PortRequest, actor string) (metal.Port, bool, error) {
				called = id == "l1" && in.Action == "attach" && in.EvidenceRef == "OPS-1" && actor != ""
				return metal.Port{LeaseID: id, Wanted: metal.PortCustomer, Seen: metal.PortClosed}, true, nil
			}, func(_ context.Context, id string, _ func() (metal.Receipt, bool, error)) (metal.Receipt, bool, error) {
				called = id == "l1"
				return metal.Receipt{}, false, metal.ErrPortRemains
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest("POST", "/metal/leases/l1/"+tc.path, strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != tc.want || called != (tc.want == 201 || tc.want == 409) || tc.want == 201 && !strings.Contains(w.Body.String(), `"stage_seen":"closed","verified":false`) {
			t.Errorf("%+v: %d %s called=%v", tc, w.Code, w.Body, called)
		}
	}
}

// Only an operator compares after a restore, and only with a reference the fence opens.
func TestMetalFenceRoutes(t *testing.T) {
	for _, tc := range []struct {
		on, op       bool
		method, body string
		err          error
		want         int
	}{
		{false, true, "GET", "", nil, 404}, {true, false, "GET", "", nil, 403}, {true, true, "GET", "", nil, 200},
		{false, true, "POST", `{"evidence_ref":"OPS-1"}`, nil, 404}, {true, false, "POST", `{"evidence_ref":"OPS-1"}`, nil, 403},
		{true, true, "POST", `{}`, nil, 400}, {true, true, "POST", `{"evidence_ref":"OPS-1","force":true}`, nil, 400},
		{true, true, "POST", `{"evidence_ref":"OPS-1"}`, nil, 200}, {true, true, "POST", `{"evidence_ref":"OPS-1"}`, metal.ErrConflict, 409},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		called := false
		if tc.on {
			h.SetMetalFence(func(context.Context) (metal.FenceReport, error) {
				called = true
				return metal.FenceReport{Closed: true, Engine: []string{}}, nil
			}, func(_ context.Context, evidence, actor string) (metal.FenceReport, bool, error) {
				called = evidence == "OPS-1" && actor != ""
				return metal.FenceReport{Engine: []string{}}, false, tc.err
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest(tc.method, "/metal/fence", strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "tenant", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != tc.want || called != (tc.want == 200 || tc.want == 409) || tc.want == 200 && !strings.Contains(w.Body.String(), `"engine_disagreements":[]`) {
			t.Errorf("%+v: %d %s called=%v", tc, w.Code, w.Body, called)
		}
	}
}
