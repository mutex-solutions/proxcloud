package admin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// platformVaultContinue goes on with an onboarding whose Raft claim is
// prepared. The operation ID names that onboarding; the call takes no setting,
// name or key, and the same call again resumes.
func (h *Handler) platformVaultContinue(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		httpx.Err(w, 403, 403, "An operator session is required")
		return
	}
	if !h.platformGate(w, r, externalServiceManagePerm) {
		return
	}
	if h.audit == nil || h.vaultSpace == nil || h.maintenanceOff {
		httpx.Err(w, 503, 503, "Vault preparation unavailable")
		return
	}
	var req struct {
		Operation string `json:"operation"`
	}
	if !decodeStrictLimited(w, r, &req, 2048) {
		return
	}
	if req.Operation == "" {
		httpx.Err(w, 400, 400, "operation is required: the ID that vault/prepare returned")
		return
	}
	id := chi.URLParam(r, "id")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	ev := audit.AdminEvent(rc.Sub, rc.Sub)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID = "VAULT_CONTINUE_INSTALL", audit.ContextPlatform, "PLATFORM_VAULT", id
	ev.ResourceMetadata = map[string]any{"attemptId": pgdoc.NewID()}
	continueVault(ctx, w, func(ctx context.Context, outcome, phase string) error {
		ev.Outcome = outcome
		if phase != "" {
			ev.ResourceMetadata["phase"] = phase
		}
		return h.audit.Log(ctx, ev)
	}, func() (platformlife.VaultInstallProgress, error) {
		return h.platform.ContinueVaultInstall(ctx, id, req.Operation, h.vaultSpace, h)
	})
}

func continueVault(ctx context.Context, w http.ResponseWriter, log func(ctx context.Context, outcome, phase string) error, run func() (platformlife.VaultInstallProgress, error)) {
	if log(ctx, "INTENT", "") != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable")
		return
	}
	progress, err := run()
	outcome := audit.OutcomeSuccess
	if err != nil {
		outcome = audit.OutcomeFailure
	}
	// The phases that were reached are committed, also when the time is up.
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if log(after, outcome, progress.Phase) != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable. Read the installation for the phase it reached.")
		return
	}
	if err != nil {
		httpx.Err(w, 409, 409, vaultReason(err, "Vault setup did not go on. Read the installation, then continue again."))
		return
	}
	httpx.OK(w, progress)
}

// vaultReason is the message of a refusal that is meant for the operator, else fallback.
func vaultReason(err error, fallback string) string {
	if errors.Is(err, platformlife.ErrVaultSpace) {
		return "The room for Vault or for its backups in the internal object store is too small or could not be read."
	}
	if errors.Is(err, platformlife.ErrVaultBusy) {
		return "Another Vault operation or a platform run holds the installation. Try again when it has ended."
	}
	if told := platformlife.VaultRefusal(err, nil); told != nil {
		return told.Error()
	}
	return fallback
}
