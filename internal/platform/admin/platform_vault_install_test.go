package admin

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultContinueRouteFences(t *testing.T) {
	const operator = "operator"
	for _, tc := range []struct {
		name     string
		identity *httpx.RequestContext
		want     int
		store    bool
	}{
		{"anonymous", nil, 403, true}, {"sigv4", &httpx.RequestContext{Sub: "admin", SigV4KeyID: "a"}, 403, true}, {"project", &httpx.RequestContext{Sub: "admin", ProjectToken: &httpx.ProjectToken{}}, 403, true},
		{"pat", &httpx.RequestContext{Sub: "admin", PAT: true}, 403, true}, {"customer realm", &httpx.RequestContext{Sub: "user", Issuer: "customer"}, 403, true},
		{"platform off", &httpx.RequestContext{Sub: "user", Issuer: operator, Azp: "console"}, 404, false}, {"no capacity reader", &httpx.RequestContext{Sub: "user", Issuer: operator, Azp: "console"}, 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Handler{adminIssuer: operator, adminClientID: "console"}
			if tc.store {
				h.platform = &platformlife.Store{}
			}
			req := httptest.NewRequest("POST", "/", strings.NewReader(`{"operation":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}`))
			if tc.identity != nil {
				req = req.WithContext(httpx.WithRC(req.Context(), tc.identity))
			}
			w := httptest.NewRecorder()
			h.platformVaultContinue(w, req)
			if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal(w.Code, w.Header())
			}
		})
	}
	if !auditSkip("/api/v1/admin/platform/installations/pi-0123abcd/vault/continue") {
		t.Fatal("generic audit would add a second row")
	}
}

func TestVaultContinueAuditAndAnswer(t *testing.T) {
	waiting := platformlife.VaultInstallProgress{Phase: "verifying_voter", Waiting: "Waiting for the voter's disk."}
	for _, tc := range []struct {
		name  string
		err   error
		lose  string
		want  int
		order []string
		body  string
	}{
		{"waiting", nil, "", 200, []string{"INTENT:", "run", audit.OutcomeSuccess + ":verifying_voter"}, waiting.Waiting},
		{"stop", platformlife.VaultInstallStop("The disk is another one."), "", 409, []string{"INTENT:", "run", audit.OutcomeFailure + ":verifying_voter"}, "The disk is another one."},
		{"unknown failure", errors.New("upstream-private"), "", 409, []string{"INTENT:", "run", audit.OutcomeFailure + ":verifying_voter"}, "continue again"},
		{"no room", platformlife.ErrVaultSpace, "", 409, []string{"INTENT:", "run", audit.OutcomeFailure + ":verifying_voter"}, "room for Vault"},
		{"no intent", nil, "INTENT", 503, []string{"INTENT:"}, "audit"},
		{"lost outcome", nil, audit.OutcomeSuccess, 503, []string{"INTENT:", "run", audit.OutcomeSuccess + ":verifying_voter"}, "audit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			var order []string
			continueVault(t.Context(), w, func(_ context.Context, outcome, phase string) error {
				if order = append(order, outcome+":"+phase); outcome == tc.lose {
					return errors.New("audit store")
				}
				return nil
			}, func() (platformlife.VaultInstallProgress, error) {
				order = append(order, "run")
				return waiting, tc.err
			})
			if w.Code != tc.want || !slices.Equal(order, tc.order) || !strings.Contains(w.Body.String(), tc.body) || strings.Contains(w.Body.String(), "upstream-private") {
				t.Fatal(w.Code, order, w.Body)
			}
		})
	}
}
