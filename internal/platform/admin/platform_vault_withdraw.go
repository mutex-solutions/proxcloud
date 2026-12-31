package admin

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// platformVaultWithdraw takes a published Vault out of service for a Remove of its platform and takes the snapshot that
// the operator then exports. vault/publish undoes it.
func (h *Handler) platformVaultWithdraw(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultOperator(w, r)
	if rc == nil {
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
	if req.Rev < 1 || req.Confirm != "WITHDRAW VAULT "+id {
		httpx.Err(w, 400, 400, "rev and confirm are required: confirm is WITHDRAW VAULT and the installation ID")
		return
	}
	log := h.vaultAudit(rc.Sub, id, "VAULT_WITHDRAW")
	if err := h.vaultSpace.WithdrawVault(r.Context(), id, req.Rev, vaultPhases(log)); err != nil {
		vaultRefused(r.Context(), w, log, err, "The Vault was not taken out of service. Read the Vault status, then try again.")
		return
	}
	h.platformVaultSnapshot(w, r)
}

// PlatformVaultGone ends the provider of a Vault whose disks a Remove has deleted (platformlife.Runner.VaultGone).
func (h *Handler) PlatformVaultGone(ctx context.Context, installationID, serviceID, actor string, at time.Time) error {
	return h.repo.db.WithTx(ctx, func(ctx context.Context) error {
		var row pgdoc.M
		found, err := h.repo.c(externalServiceCollection).GetForUpdate(ctx, serviceID, &row)
		if err != nil {
			return err
		}
		cfg, _ := row["config"].(map[string]any)
		if !found || !platformlife.OwnsProvider(row, installationID) || cfg["provider"] != platformlife.FeatureVault || !platformlife.EndProvider(row, at) {
			return platformlife.ErrVaultPreserved
		}
		if err := h.repo.ReplaceDoc(ctx, externalServiceCollection, serviceID, row); err != nil {
			return err
		}
		return project.EndVaultService(ctx, h.repo.db, installationID, serviceID, actor)
	})
}
