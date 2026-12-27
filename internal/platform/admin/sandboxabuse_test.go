package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestUnsupportedAutomaticActionsRejectedEvenWhileDisabled(t *testing.T) {
	for _, action := range []string{"pause", "kill"} {
		doc := pgdoc.M{"_id": "sbx", "status": "DISABLED", "config": map[string]any{"provider": "sandbox", "sandbox": map[string]any{"envd": true, "abuse": map[string]any{"action": action}}}}
		err := (&Handler{}).checkSandboxGoLive(context.Background(), doc)
		if err == nil || err.Status != http.StatusBadRequest {
			t.Fatalf("%s: %v", action, err)
		}
	}
}

func TestSandboxSafetyRoutesFailClosedWithoutAdmin(t *testing.T) {
	h := &Handler{adminIssuer: "operator-realm"}
	r := chi.NewRouter()
	h.routeSandboxProvider(r)
	for _, path := range []string{"/sandbox/templates", "/sandbox/abuse?projectId=other", "/service/other/sandbox/rotation-plan"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"}))
		r.ServeHTTP(w, req)
		if w.Code != 403 {
			t.Fatalf("%s = %d %s", path, w.Code, w.Body.String())
		}
	}
}

func TestSandboxReleaseTemplates(t *testing.T) {
	h := &Handler{adminIssuer: "operator-realm"}
	r := chi.NewRouter()
	h.routeSandboxProvider(r)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/sandbox/templates", nil)
	r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Issuer: "operator-realm"})))
	var got struct{ Data json.RawMessage }
	want, err := platformlife.SandboxTemplates()
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(want)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || string(got.Data) != string(wantJSON) {
		t.Fatalf("catalog: %d %s", w.Code, w.Body)
	}
}
