package adminapi

import (
	"context"
	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetalWorkerCheckGate(t *testing.T) {
	for _, tc := range []struct {
		enabled, op bool
		body        string
		want        int
	}{{false, true, `{}`, 404}, {true, false, `{}`, 403}, {true, true, `{"join":true}`, 400}, {true, true, `{"cluster_row_id":"row"}`, 200}} {
		h := NewHandler(nil, nil, nil, nil, nil, "ops", "admin")
		h.SetMetal(metal.New(nil))
		if tc.enabled {
			h.SetMetalWorkerCheck(func(_ context.Context, id string, in metal.WorkerCheck) (metal.WorkerReport, error) {
				if id != "l" || in.ClusterRowID != "row" || tc.want != 200 {
					t.Fatal("unexpected check")
				}
				return metal.WorkerReport{}, nil
			})
		}
		router := chi.NewRouter()
		h.Routes(router)
		r := httptest.NewRequest("POST", "/metal/leases/l/worker-check", strings.NewReader(tc.body))
		rc := &httpx.RequestContext{Sub: "tenant", Issuer: "other", Azp: "web"}
		if tc.op {
			rc = &httpx.RequestContext{Sub: "operator", Issuer: "ops", Azp: "admin"}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), rc)))
		if w.Code != tc.want || w.Code == 200 && !strings.Contains(w.Body.String(), `"join_authorized":false`) {
			t.Fatal(tc, w.Code, w.Body.String())
		}
	}
}
