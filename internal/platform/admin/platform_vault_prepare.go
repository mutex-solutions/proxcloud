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

// logVaultFailure writes ev as a FAILURE, also when the caller is gone or the time of ctx is over: the generic audit
// skips the Vault routes, so without this row only the intent would stay.
func (h *Handler) logVaultFailure(ctx context.Context, ev audit.AuditEvent) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	ev.Outcome = audit.OutcomeFailure
	return h.audit.Log(ctx, ev)
}

// Prepare is not an installation PUT or an Apply switch. This bounded first
// operation commits intent before requesting a new, empty private namespace.
func (h *Handler) platformVaultPrepare(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.platformGate(w, r, externalServiceManagePerm) {
		return
	}
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		httpx.Err(w, 403, 403, "An operator session is required")
		return
	}
	if h.audit == nil || h.vaultSpace == nil || h.maintenanceOff {
		httpx.Err(w, 503, 503, "Vault preparation unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	var req struct {
		Rev     int64                  `json:"rev"`
		Confirm string                 `json:"confirm"`
		Vault   platformlife.VaultSpec `json:"vault"`
	}
	if !decodeStrictLimited(w, r, &req, 4096) {
		return
	}
	if req.Rev < 1 || req.Confirm != "PREPARE FRESH VAULT "+id || !req.Vault.Enabled {
		httpx.Err(w, 400, 400, "Invalid fresh Vault confirmation or settings")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	ev := operatorEvent(rc)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID, ev.Outcome = "VAULT_PREPARE_NAMESPACE", audit.ContextPlatform, "PLATFORM_VAULT", id, "INTENT"
	ev.ResourceMetadata = map[string]any{"attemptId": pgdoc.NewID()}
	if h.audit.Log(ctx, ev) != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable")
		return
	}
	result, err := h.platform.BeginVaultOnboarding(ctx, id, req.Rev, req.Vault, h.vaultSpace, h, func(tc context.Context) error { ev.Outcome = audit.OutcomeSuccess; return h.audit.Log(tc, ev) })
	if err != nil {
		_ = h.logVaultFailure(ctx, ev)
		httpx.Err(w, 409, 409, vaultReason(err, "Vault preparation was not confirmed. Inspect installation state before retrying."))
		return
	}
	httpx.OK(w, result)
}

// Enroll or renew only the native edge selected during Vault preparation.
func (h *Handler) platformVaultEnrollNative(w http.ResponseWriter, r *http.Request) {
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
		httpx.Err(w, 503, 503, "Vault enrollment unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	var q struct {
		Rev       int64  `json:"rev"`
		TLSSecret string `json:"tlsSecret"`
		Confirm   string `json:"confirm"`
		UI        *bool  `json:"ui"` // absent: the browser console stays as it is
	}
	if !decodeStrictLimited(w, r, &q, 2048) {
		return
	}
	if r.URL.RawQuery != "" || q.Rev < 1 || q.TLSSecret == "" || q.Confirm != "ENROLL VAULT EDGE "+id+" "+q.TLSSecret {
		httpx.Err(w, 400, 400, "Invalid Vault edge confirmation or revision")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	ev := operatorEvent(rc)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID = "VAULT_ENROLL_NATIVE", audit.ContextPlatform, "PLATFORM_VAULT", id
	ev.ResourceMetadata = map[string]any{"attemptId": pgdoc.NewID()}
	if q.UI != nil {
		ev.ResourceMetadata["browserConsole"] = *q.UI
	}
	ev.Outcome = "INTENT"
	if h.audit.Log(ctx, ev) != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable")
		return
	}
	ready, err := h.platform.EnrollVaultNative(ctx, id, q.Rev, q.TLSSecret, q.UI, func(tc context.Context, enrolled bool) error {
		ev.Outcome = audit.OutcomeSuccess
		ev.ResourceMetadata["enrolled"] = enrolled
		return h.audit.Log(tc, ev)
	})
	if err != nil {
		if h.logVaultFailure(ctx, ev) != nil {
			httpx.Err(w, 503, 503, "Vault audit unavailable; inspect installation state")
			return
		}
		httpx.Err(w, 409, 409, "Vault edge not confirmed. Inspect the installation, TLS sources and Argo CD sync before retrying.")
		return
	}
	if !ready {
		httpx.Accepted(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
