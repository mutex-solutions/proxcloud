package admin

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// platformVaultAbandon takes back a Vault onboarding that was never published.
// It does not wait for the cluster: the same call again goes on.
func (h *Handler) platformVaultAbandon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		httpx.Err(w, 403, 403, "An operator session is required")
		return
	}
	if !h.platformGate(w, r, externalServiceManagePerm) {
		return
	}
	if h.audit == nil || h.maintenanceOff {
		httpx.Err(w, 503, 503, "Vault preparation unavailable")
		return
	}
	var req struct {
		Rev     int64  `json:"rev"`
		Confirm string `json:"confirm"`
	}
	if !decodeStrictLimited(w, r, &req, 2048) {
		return
	}
	id := chi.URLParam(r, "id")
	if req.Rev < 1 || req.Confirm != "ABANDON VAULT "+id {
		httpx.Err(w, 400, 400, "rev and confirm are required: confirm is ABANDON VAULT and the installation ID")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	ev := audit.AdminEvent(rc.Sub, rc.Sub)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID = "VAULT_ABANDON_INSTALL", audit.ContextPlatform, "PLATFORM_VAULT", id
	ev.ResourceMetadata = map[string]any{"attemptId": pgdoc.NewID()}
	continueVault(ctx, w, func(ctx context.Context, outcome, phase string) error {
		ev.Outcome = outcome
		if phase != "" {
			ev.ResourceMetadata["phase"] = phase
		}
		return h.audit.Log(ctx, ev)
	}, func() (platformlife.VaultInstallProgress, error) {
		p, err := h.platform.AbandonVaultOnboarding(ctx, id, req.Rev)
		if err != nil {
			err = platformlife.VaultRefusal(err, platformlife.VaultInstallStop("The Vault installation was not abandoned. Read the installation, then abandon again."))
		}
		return p, err
	})
}
