package adminapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestWorkerIntentDisabledWithoutWriter(t *testing.T) {
	for _, tc := range []struct {
		wired, operator      bool
		method, suffix, body string
		want                 int
	}{
		{false, true, "POST", "", `{}`, 404}, {false, true, "GET", "/i", "", 404}, {false, true, "POST", "/i/cancel", `{}`, 404}, {true, false, "POST", "", `{}`, 403}, {true, true, "POST", "", `{"join":true}`, 400}, {true, true, "POST", "", `{"request_id":"i"}`, 409}, {true, true, "POST", "/i/cancel", `{"request_id":"different"}`, 400},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		if tc.wired {
			h.SetMetalWorkerIntent(func(_ context.Context, id string, in metal.WorkerIntentRequest, actor string) (metal.WorkerIntent, bool, error) {
				if tc.want != 409 || id != "l" || actor != "op" || in.RequestID != "i" {
					t.Fatal("unexpected intent")
				}
				return metal.WorkerIntent{}, false, metal.ErrConflict
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest(tc.method, "/metal/leases/l/worker-intents"+tc.suffix, strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "other", Azp: "web"}
		if tc.operator {
			rc = &httpx.RequestContext{Sub: "op", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if w.Code != tc.want {
			t.Fatal(tc, w.Code, w.Body.String())
		}
	}
}

func TestWorkerBindRoute(t *testing.T) {
	for _, tc := range []struct {
		wired, operator bool
		err             error
		want            int
	}{{false, true, nil, 404}, {true, false, nil, 403}, {true, true, metal.ErrConflict, 409}, {true, true, nil, 200}} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		if tc.wired {
			h.SetMetalWorkerBind(func(_ context.Context, id, request, actor string) (metal.WorkerIntent, bool, error) {
				if !tc.operator || id != "l" || request != "r" || actor != "op" {
					t.Fatal("unexpected bind")
				}
				return metal.WorkerIntent{State: metal.WorkerJoining, NodeName: "metal-1", Endpoint: "192.0.2.5"}, true, tc.err
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest("POST", "/metal/leases/l/worker-intents/r/bind", nil)
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "other", Azp: "web"}
		if tc.operator {
			rc = &httpx.RequestContext{Sub: "op", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if body := w.Body.String(); w.Code != tc.want || w.Code == 200 && (!strings.Contains(body, `"state":"joining"`) || strings.Contains(body, "192.0.2.5")) {
			t.Fatal(tc, w.Code, body)
		}
	}
}

func TestWorkerDetachRoute(t *testing.T) {
	for _, tc := range []struct {
		wired, operator bool
		body            string
		err             error
		want            int
	}{
		{false, true, `{}`, nil, 404}, {true, false, `{}`, nil, 403}, {true, true, `{"forced":true}`, nil, 400},
		{true, true, `{"evidence_ref":"OPS-1","force":true}`, metal.ErrConflict, 409}, {true, true, `{"evidence_ref":"OPS-1","force":true}`, nil, 202},
	} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		if tc.wired {
			h.SetMetalWorkerDetach(func(_ context.Context, id, request string, in metal.DetachRequest, actor string) (metal.WorkerIntent, bool, error) {
				if !tc.operator || id != "l" || request != "r" || actor != "op" || in != (metal.DetachRequest{EvidenceRef: "OPS-1", Force: true}) {
					t.Fatal("unexpected detach")
				}
				return metal.WorkerIntent{State: metal.WorkerLeaving, NodeName: "metal-1", Endpoint: "192.0.2.5"}, true, tc.err
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest("POST", "/metal/leases/l/worker-intents/r/detach", strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "other", Azp: "web"}
		if tc.operator {
			rc = &httpx.RequestContext{Sub: "op", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		if body := w.Body.String(); w.Code != tc.want || w.Code == 202 && (!strings.Contains(body, `"state":"leaving"`) || !strings.Contains(body, `"node_name":"metal-1"`) || strings.Contains(body, "192.0.2.5")) {
			t.Fatal(tc, w.Code, body)
		}
	}
}

// The script is in the one answer and in nothing that is kept; the ledger's own facts about the token stay inside.
func TestWorkerJoinRoute(t *testing.T) {
	for _, tc := range []struct {
		wired, operator bool
		err             error
		want            int
	}{{false, true, nil, 404}, {true, false, nil, 403}, {true, true, metal.ErrConflict, 409}, {true, true, nil, 201}} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "control")
		h.SetMetal(metal.New(nil))
		if tc.wired {
			h.SetMetalWorkerJoin(func(_ context.Context, id, request, actor string) (metal.WorkerJoin, error) {
				if !tc.operator || id != "l" || request != "r" || actor != "op" {
					t.Fatal("unexpected join")
				}
				return metal.WorkerJoin{Intent: metal.WorkerIntent{State: metal.WorkerJoining, TokenID: "abc123", RequestUID: "csr-1"}, Script: "#!/usr/bin/env bash"}, tc.err
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		req := httptest.NewRequest("POST", "/metal/leases/l/worker-intents/r/join", nil)
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "other", Azp: "web"}
		if tc.operator {
			rc = &httpx.RequestContext{Sub: "op", Issuer: "ops", Azp: "control"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		body := w.Body.String()
		if w.Code != tc.want || strings.Contains(body, "#!/usr") != (tc.want == 201) || strings.Contains(body, "abc123") || strings.Contains(body, "csr-1") {
			t.Fatal(tc, w.Code, body)
		}
		if tc.want == 201 && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("the answer may be cached")
		}
	}
}
