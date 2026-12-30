package admin

import (
	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestS3PreviewOperatorReadOnly(t *testing.T) {
	r := chi.NewRouter()
	(&Handler{adminIssuer: "operator-realm"}).Routes(r)
	const path = "/admin/service/site-a/s3-usage-preview"
	if !r.Match(chi.NewRouteContext(), http.MethodGet, path) || r.Match(chi.NewRouteContext(), http.MethodPost, path) {
		t.Fatal("preview route must be GET only")
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path+"?month=bad", nil)
	r.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "tenant", Issuer: "tenant-realm"})))
	if w.Code != 403 || !strings.Contains(w.Body.String(), "admin:service:read") {
		t.Fatalf("expected permission check before input/DB: %d %s", w.Code, w.Body.String())
	}
}
