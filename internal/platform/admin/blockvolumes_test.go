package admin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/csigw"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestEnsureGatewayTokenPolicyPostgres(t *testing.T) {
	h := Handler{gatewayTokens: &csigw.Tokens{
		Reg: csigw.NewStore(templateUpdatesDB(t)),
		Provider: func(context.Context, string) (*externalservice.ExternalService, error) {
			return nil, fmt.Errorf("backend details: %w", pve.ErrTokenPolicy)
		},
	}}
	_, err := h.ensureGatewayToken(t.Context(), &externalservice.ExternalService{ID: "compute"}, true)
	w := httptest.NewRecorder()
	httpx.WriteError(w, err)
	if w.Code != http.StatusConflict || err == nil || err.Error() != pve.ErrTokenPolicy.Error() {
		t.Fatalf("expected a token-policy conflict without backend details, got %d: %s", w.Code, w.Body.String())
	}
}
