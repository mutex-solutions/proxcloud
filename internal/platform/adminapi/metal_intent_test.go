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
