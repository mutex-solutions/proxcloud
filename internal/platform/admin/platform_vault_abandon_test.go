package admin

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultAbandonRouteFences(t *testing.T) {
	const operator, good = "operator", `{"rev":3,"confirm":"ABANDON VAULT pi-0123abcd"}`
	signed := &httpx.RequestContext{Sub: "user", Issuer: operator, Azp: "console"}
	for _, tc := range []struct {
		name     string
		identity *httpx.RequestContext
		body     string
		audit    bool
		want     int
	}{
		{"anonymous", nil, good, true, 403}, {"sigv4", &httpx.RequestContext{Sub: "admin", SigV4KeyID: "a"}, good, true, 403},
		{"project", &httpx.RequestContext{Sub: "admin", ProjectToken: &httpx.ProjectToken{}}, good, true, 403},
		{"pat", &httpx.RequestContext{Sub: "admin", PAT: true}, good, true, 403}, {"customer realm", &httpx.RequestContext{Sub: "user", Issuer: "customer"}, good, true, 403},
		{"no audit", signed, good, false, 503},
		{"no confirmation", signed, `{"rev":3}`, true, 400}, {"another installation", signed, `{"rev":3,"confirm":"ABANDON VAULT pi-ffffffff"}`, true, 400},
		{"no revision", signed, `{"confirm":"ABANDON VAULT pi-0123abcd"}`, true, 400}, {"unknown field", signed, `{"rev":3,"confirm":"ABANDON VAULT pi-0123abcd","force":true}`, true, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{adminIssuer: operator, adminClientID: "console", platform: &platformlife.Store{}}
			if tc.audit {
				h.audit = &audit.Service{}
			}
			req := httptest.NewRequest("POST", "/platform/installations/pi-0123abcd/vault/abandon", strings.NewReader(tc.body))
			if tc.identity != nil {
				req = req.WithContext(httpx.WithRC(req.Context(), tc.identity))
			}
			w, r := httptest.NewRecorder(), chi.NewRouter()
			r.Post("/platform/installations/{id}/vault/abandon", h.platformVaultAbandon)
			r.ServeHTTP(w, req)
			if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal(w.Code, w.Body)
			}
		})
	}
	if !auditSkip("/api/v1/admin/platform/installations/pi-0123abcd/vault/abandon") {
		t.Fatal("generic audit would add a second row")
	}
}
