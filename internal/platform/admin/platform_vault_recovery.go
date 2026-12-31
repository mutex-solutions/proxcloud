package admin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type vaultRecovery interface {
	VaultRecovery(context.Context, string) (platformlife.VaultRecoveryView, error)
	BeginVaultRecovery(context.Context, string, platformlife.VaultRecoveryRequest, platformlife.VaultClaimCapacity) (platformlife.VaultInstallProgress, error)
	ContinueVaultRecovery(ctx context.Context, id, caseID string) (platformlife.VaultInstallProgress, error)
	AbandonVaultRecovery(ctx context.Context, id, caseID string) (platformlife.VaultInstallProgress, error)
	RestoreVault(ctx context.Context, id, caseID string, begin func() error) (platformlife.VaultRecoveryAction, error)
}

const vaultRecoveryClosed = platformlife.VaultInstallStop("The recovery did not go on. Read it, then continue again.")

// vaultRecoveryGate answers the request itself when it returns nil.
func (h *Handler) vaultRecoveryGate(w http.ResponseWriter, r *http.Request) *httpx.RequestContext {
	w.Header().Set("Cache-Control", "no-store")
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		httpx.Err(w, 403, 403, "An operator session is required")
		return nil
	}
	if !h.platformGate(w, r, externalServiceManagePerm) {
		return nil
	}
	if h.audit == nil || h.vaultRecovery == nil || h.maintenanceOff {
		httpx.Err(w, 503, 503, "Vault recovery unavailable")
		return nil
	}
	return rc
}

func (h *Handler) vaultRecoveryAudit(rc *httpx.RequestContext, action, id string, meta map[string]any) func(ctx context.Context, outcome, phase string) error {
	ev := audit.AdminEvent(rc.Sub, rc.Sub)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID = action, audit.ContextPlatform, "PLATFORM_VAULT", id
	meta["attemptId"] = pgdoc.NewID()
	return func(ctx context.Context, outcome, phase string) error {
		row := ev
		row.Outcome, row.ResourceMetadata = outcome, map[string]any{}
		for k, v := range meta {
			row.ResourceMetadata[k] = v
		}
		if phase != "" {
			row.ResourceMetadata["phase"] = phase
		}
		return h.audit.Log(ctx, row)
	}
}

// platformVaultRecovery shows what a recovery would restore and whom it affects,
// or where the open case stands.
func (h *Handler) platformVaultRecovery(w http.ResponseWriter, r *http.Request) {
	if h.vaultRecoveryGate(w, r) == nil {
		return
	}
	view, err := h.vaultRecovery.VaultRecovery(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		httpx.Err(w, 409, 409, vaultReason(err, "The recovery could not be read."))
		return
	}
	httpx.OK(w, view)
}

// platformVaultRecover opens a case, which closes Vault for every project.
func (h *Handler) platformVaultRecover(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultRecoveryGate(w, r)
	if rc == nil {
		return
	}
	var req struct {
		Rev              int64  `json:"rev"`
		Confirm          string `json:"confirm"`
		Snapshot         string `json:"snapshot"`
		KitChallenge     string `json:"kitChallenge"`
		PortalUntouched  bool   `json:"portalUntouched"`
		JournalUntouched bool   `json:"journalUntouched"`
	}
	if !decodeStrictLimited(w, r, &req, 2048) {
		return
	}
	id := chi.URLParam(r, "id")
	taken, err := time.Parse(time.RFC3339Nano, req.Snapshot)
	if err != nil || req.Rev < 1 || req.KitChallenge == "" || req.Confirm != "RESTORE VAULT "+id+" FROM "+req.Snapshot {
		httpx.Err(w, 400, 400, "rev, snapshot, kitChallenge and confirm are required: snapshot is a takenAt of this recovery, and confirm is RESTORE VAULT, the installation ID, FROM and the snapshot")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	log := h.vaultRecoveryAudit(rc, "VAULT_OPEN_RECOVERY", id, map[string]any{"snapshot": req.Snapshot, "portalUntouched": req.PortalUntouched, "journalUntouched": req.JournalUntouched})
	continueVault(ctx, w, log, func() (platformlife.VaultInstallProgress, error) {
		p, err := h.vaultRecovery.BeginVaultRecovery(ctx, id, platformlife.VaultRecoveryRequest{Revision: req.Rev, Snapshot: taken, KitAnswer: req.KitChallenge,
			PortalUntouched: req.PortalUntouched, JournalUntouched: req.JournalUntouched}, h)
		return p, vaultRecoveryRefusal(err)
	})
}

// vaultRecoveryLong are the two parts of a case that go on after the answer.
var vaultRecoveryLong = map[string]struct{ audit, waiting string }{
	platformlife.VaultRecoveryReady:  {"VAULT_RESTORE", "The empty voter on the new disk passed its checks. The restore starts now and goes on in the background: continue again to see how it ended. If the phase stays target_ready, the portal's log says why."},
	platformlife.VaultRecoveryBackup: {"VAULT_CUTOVER", "Every project is settled. A snapshot of the restored Vault starts now and goes on in the background; Vault opens when it is verified. Continue again to see how it ended. If the phase stays taking_backup, read the recovery for the reason."},
}

// platformVaultRecoverContinue takes the open case further. It starts the restore
// once the target is ready, and the last snapshot once the projects are settled.
func (h *Handler) platformVaultRecoverContinue(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultRecoveryGate(w, r)
	if rc == nil {
		return
	}
	var req struct {
		CaseID string `json:"caseId"`
	}
	if !decodeStrictLimited(w, r, &req, 2048) {
		return
	}
	if req.CaseID == "" {
		httpx.Err(w, 400, 400, "caseId is required: the ID that the recovery shows")
		return
	}
	id := chi.URLParam(r, "id")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	meta := func() map[string]any { return map[string]any{"caseId": req.CaseID} }
	continueVault(ctx, w, h.vaultRecoveryAudit(rc, "VAULT_CONTINUE_RECOVERY", id, meta()), func() (platformlife.VaultInstallProgress, error) {
		p, err := h.vaultRecovery.ContinueVaultRecovery(ctx, id, req.CaseID)
		if long, ok := vaultRecoveryLong[p.Phase]; ok && err == nil && p.Waiting == "" {
			p.Waiting = long.waiting
			go restoreVault(context.WithoutCancel(r.Context()), h.vaultRecovery, h.vaultRecoveryAudit(rc, long.audit, id, meta()), id, req.CaseID)
		}
		return p, vaultRecoveryRefusal(err)
	})
}

// platformVaultRecoverAbandon ends a case whose old voter was not stopped yet.
func (h *Handler) platformVaultRecoverAbandon(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultRecoveryGate(w, r)
	if rc == nil {
		return
	}
	var req struct {
		CaseID           string `json:"caseId"`
		Confirm          string `json:"confirm"`
		PortalUntouched  bool   `json:"portalUntouched"`
		JournalUntouched bool   `json:"journalUntouched"`
	}
	if !decodeStrictLimited(w, r, &req, 2048) {
		return
	}
	id := chi.URLParam(r, "id")
	if req.CaseID == "" || req.Confirm != "ABANDON RECOVERY OF VAULT "+id || !req.PortalUntouched || !req.JournalUntouched {
		httpx.Err(w, 400, 400, "caseId, confirm, portalUntouched and journalUntouched are required: confirm is ABANDON RECOVERY OF VAULT and the installation ID, and both flags must be true. If the portal database or the backup bucket was put back from a copy, continue the recovery instead")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	continueVault(ctx, w, h.vaultRecoveryAudit(rc, "VAULT_ABANDON_RECOVERY", id, map[string]any{"caseId": req.CaseID}), func() (platformlife.VaultInstallProgress, error) {
		p, err := h.vaultRecovery.AbandonVaultRecovery(ctx, id, req.CaseID)
		return p, vaultRecoveryRefusal(err)
	})
}

// restoreVault has no caller to answer: the case and the audit log keep the
// outcome. If the portal ends first, the next continue finds out.
func restoreVault(ctx context.Context, v vaultRecovery, log func(ctx context.Context, outcome, phase string) error, id, caseID string) {
	ctx, cancel := context.WithTimeout(ctx, 80*time.Minute)
	defer cancel()
	begun := false
	action, err := v.RestoreVault(ctx, id, caseID, func() error {
		begun = true
		return log(ctx, "INTENT", "")
	})
	if err == nil {
		err = log(ctx, audit.OutcomeSuccess, string(action))
	} else if begun {
		after, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		err = errors.Join(err, log(after, audit.OutcomeFailure, ""))
	}
	if err != nil && !errors.Is(err, platformlife.ErrVaultBusy) {
		slog.Warn("vault restore did not complete", "installation", id, "case", caseID, "reason", err.Error())
	}
}

func vaultRecoveryRefusal(err error) error {
	if err == nil {
		return nil
	}
	return platformlife.VaultRefusal(err, vaultRecoveryClosed)
}
