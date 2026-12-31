package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// platform_vault_operate.go — what an operator does with an enrolled Vault: read where it stands, take the recovery
// kit out and confirm it, take a snapshot now and export it. No route takes or returns a key or a login: the kit leaves
// only encrypted to the recipient. The writes and the export write their own synchronous audit events.

// vaultExportSum is the trailer of an export. The status has the same sum, for a client that cannot read trailers.
const vaultExportSum = "X-Checksum-Sha256"

// platformVaultStatus answers from the saved records, also while the voter or the store is down.
func (h *Handler) platformVaultStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.platformGate(w, r, serviceReadPerm) {
		return
	}
	if h.vaultSpace == nil {
		httpx.Err(w, 503, 503, "Vault status unavailable")
		return
	}
	s, err := h.vaultSpace.Status(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, platformlife.ErrNotFound) {
		platformStoreErr(w, err)
		return
	}
	if err != nil {
		httpx.Err(w, 503, 503, "Vault status unavailable")
		return
	}
	s.Metering = h.vaultMetering
	httpx.OK(w, s)
}

// platformVaultVoters asks the platform cluster and the active voter now, unlike the status.
func (h *Handler) platformVaultVoters(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.platformGate(w, r, serviceReadPerm) {
		return
	}
	if h.vaultSpace == nil {
		httpx.Err(w, 503, 503, "Vault status unavailable")
		return
	}
	voters, err := h.vaultSpace.Voters(r.Context(), chi.URLParam(r, "id"))
	if errors.Is(err, platformlife.ErrNotFound) {
		platformStoreErr(w, err)
		return
	}
	if err != nil {
		httpx.Err(w, 409, 409, vaultReason(err, "The voters could not be read. Read the Vault status."))
		return
	}
	httpx.OK(w, map[string]any{"voters": voters})
}

// platformVaultRestartVoters makes at most one change to the voters and says what it waits for.
func (h *Handler) platformVaultRestartVoters(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultOperator(w, r)
	if rc == nil {
		return
	}
	id := chi.URLParam(r, "id")
	log := h.vaultAudit(rc.Sub, id, "VAULT_RESTART_VOTERS")
	continueVault(r.Context(), w, func(ctx context.Context, outcome, _ string) error { return log(ctx, outcome) }, func() (platformlife.VaultInstallProgress, error) {
		p, err := h.vaultSpace.RestartVoters(r.Context(), id)
		if err != nil {
			err = platformlife.VaultRefusal(err, platformlife.VaultInstallStop("No voter was restarted by this request. Read the Vault status, then try again."))
		}
		return p, err
	})
}

// platformVaultRenewCertificates renews the private certificates as far as it can go now and says what it waits for.
func (h *Handler) platformVaultRenewCertificates(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultOperator(w, r)
	if rc == nil {
		return
	}
	id := chi.URLParam(r, "id")
	log := h.vaultAudit(rc.Sub, id, "VAULT_RENEW_CERTIFICATES")
	continueVault(r.Context(), w, func(ctx context.Context, outcome, _ string) error { return log(ctx, outcome) }, func() (platformlife.VaultInstallProgress, error) {
		p, err := h.vaultSpace.RenewCertificates(r.Context(), id)
		if err != nil {
			err = platformlife.VaultRefusal(err, platformlife.VaultInstallStop("The renewal did not go on. Read the Vault status, then try again."))
		}
		return p, err
	})
}

// SetVaultMetering records whether this API records Vault usage for billing: the console says so beside the rates.
func (h *Handler) SetVaultMetering(on bool) { h.vaultMetering = on }

// vaultOperator admits an interactive operator who may manage services; nil = the answer went out.
func (h *Handler) vaultOperator(w http.ResponseWriter, r *http.Request) *httpx.RequestContext {
	w.Header().Set("Cache-Control", "no-store")
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		httpx.Err(w, 403, 403, "An operator session is required")
		return nil
	}
	if !h.platformGate(w, r, externalServiceManagePerm) {
		return nil
	}
	if h.audit == nil || h.vaultSpace == nil || h.maintenanceOff {
		httpx.Err(w, 503, 503, "Vault operations need the audit log and the maintenance jobs")
		return nil
	}
	return rc
}

// vaultAudit writes the rows of one attempt: INTENT, then the outcome.
func (h *Handler) vaultAudit(sub, id, action string) func(ctx context.Context, outcome string) error {
	ev := audit.AdminEvent(sub, sub)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID = action, audit.ContextPlatform, "PLATFORM_VAULT", id
	ev.ResourceMetadata = map[string]any{"attemptId": pgdoc.NewID()}
	return func(ctx context.Context, outcome string) error {
		ev.Outcome = outcome
		return h.audit.Log(ctx, ev)
	}
}

// vaultPhases is log as the lifecycle calls it, inside its lock and its commits.
func vaultPhases(log func(context.Context, string) error) platformlife.VaultAudit {
	return func(ctx context.Context, _, phase string) error {
		if strings.HasSuffix(phase, "_intent") {
			return log(ctx, "INTENT")
		}
		return log(ctx, audit.OutcomeSuccess)
	}
}

// vaultOutcome records how an attempt ended, also when the caller is gone.
func vaultOutcome(ctx context.Context, log func(context.Context, string) error, outcome string) error {
	after, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return log(after, outcome)
}

// vaultRefused records the failure and answers with the reason that is meant for the operator, else fallback.
func vaultRefused(ctx context.Context, w http.ResponseWriter, log func(context.Context, string) error, err error, fallback string) {
	if vaultOutcome(ctx, log, audit.OutcomeFailure) != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable. Read the Vault status.")
		return
	}
	httpx.Err(w, 409, 409, vaultReason(err, fallback))
}

func vaultAttachment(w http.ResponseWriter, kind, name string) {
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
}

func (h *Handler) platformVaultCustody(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultOperator(w, r)
	if rc == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req struct {
		Recipient   string `json:"recipient"`
		Fingerprint string `json:"fingerprint"`
		Confirm     string `json:"confirm"`
	}
	if !decodeStrictLimited(w, r, &req, 80<<10) {
		return
	}
	// gpg prints the fingerprint in groups.
	req.Fingerprint = strings.ReplaceAll(req.Fingerprint, " ", "")
	replace := "REPLACE RECOVERY KIT " + id
	if req.Recipient == "" || req.Fingerprint == "" || req.Confirm != "" && req.Confirm != replace {
		httpx.Err(w, 400, 400, "recipient (an armored OpenPGP public key) and its full fingerprint are required. confirm is only for the replacement of a kit: "+replace)
		return
	}
	log := h.vaultAudit(rc.Sub, id, "VAULT_ISSUE_RECOVERY_KIT")
	issueVaultKit(r.Context(), w, id, log, func(ctx context.Context) ([]byte, error) {
		return h.vaultSpace.IssueVaultCustody(ctx, id, []byte(req.Recipient), req.Fingerprint, req.Confirm == replace, vaultPhases(log))
	})
}

func issueVaultKit(ctx context.Context, w http.ResponseWriter, id string, log func(context.Context, string) error, issue func(context.Context) ([]byte, error)) {
	kit, err := issue(ctx)
	if err != nil {
		vaultRefused(ctx, w, log, err, "No recovery kit was made. Read the Vault status, then try again.")
		return
	}
	vaultAttachment(w, "application/octet-stream", "vault-recovery-kit-"+id+".pgp")
	_, _ = w.Write(kit)
}

func (h *Handler) platformVaultCustodyConfirm(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultOperator(w, r)
	if rc == nil {
		return
	}
	id := chi.URLParam(r, "id")
	var req struct {
		Answer string `json:"answer"`
	}
	if !decodeStrictLimited(w, r, &req, 1024) {
		return
	}
	log := h.vaultAudit(rc.Sub, id, "VAULT_CONFIRM_RECOVERY_KIT")
	receipt, err := h.vaultSpace.ConfirmVaultCustody(r.Context(), id, strings.TrimSpace(req.Answer), vaultPhases(log))
	if err != nil {
		vaultRefused(r.Context(), w, log, err, "The recovery kit was not confirmed. Read the Vault status, then try again.")
		return
	}
	httpx.OK(w, map[string]any{"recipient": receipt.Recipient, "kitSha256": receipt.KitSHA256, "confirmedAt": receipt.ConfirmedAt})
}

// vaultSnapshotAnswer is how long the request waits for a refusal or a quick end before it leaves the snapshot running.
const vaultSnapshotAnswer = 5 * time.Second

// platformVaultSnapshot takes a snapshot now. It goes on without the request; the status shows how it ends.
func (h *Handler) platformVaultSnapshot(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultOperator(w, r)
	if rc == nil {
		return
	}
	id := chi.URLParam(r, "id")
	snapshotVault(r.Context(), w, vaultSnapshotAnswer, h.vaultAudit(rc.Sub, id, "VAULT_SNAPSHOT"), func(ctx context.Context) error {
		return h.vaultSpace.RunSnapshot(ctx, id, true)
	})
}

func snapshotVault(ctx context.Context, w http.ResponseWriter, wait time.Duration, log func(context.Context, string) error, run func(context.Context) error) {
	if log(ctx, "INTENT") != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable")
		return
	}
	ctx = context.WithoutCancel(ctx)
	done := make(chan error, 1)
	go func() {
		err := run(ctx)
		outcome := audit.OutcomeSuccess
		if err != nil {
			outcome = audit.OutcomeFailure
		}
		_ = vaultOutcome(ctx, log, outcome)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			httpx.Err(w, 409, 409, vaultReason(err, "No snapshot was taken. Read the Vault status for the reason."))
			return
		}
		httpx.OK(w, map[string]bool{"running": false})
	case <-time.After(wait):
		running := map[string]bool{"running": true}
		httpx.Raw(w, http.StatusAccepted, httpx.Response[map[string]bool]{Data: &running})
	}
}

// platformVaultExport streams the last verified snapshot, still sealed, with the journal. A stream that stops early is
// cut off, so that no client takes it for whole, and leaves no receipt.
func (h *Handler) platformVaultExport(w http.ResponseWriter, r *http.Request) {
	rc := h.vaultOperator(w, r)
	if rc == nil {
		return
	}
	id := chi.URLParam(r, "id")
	log := h.vaultAudit(rc.Sub, id, "VAULT_EXPORT")
	exportVault(r.Context(), w, id, vaultExportStall, log, func(dst *vaultExportBody) (platformlife.VaultExportReceipt, error) {
		return h.vaultSpace.Export(r.Context(), id, dst, vaultPhases(log))
	})
}

// vaultExportStall ends an export whose client takes nothing for this long: the stream holds the installation's lock.
const vaultExportStall = time.Minute

// vaultExportBody sends the headers with the first byte, so that a refusal before it is an ordinary answer.
type vaultExportBody struct {
	http.ResponseWriter
	id      string
	stall   time.Duration
	started bool
}

func (b *vaultExportBody) Write(p []byte) (int, error) {
	if !b.started {
		b.started = true
		vaultAttachment(b.ResponseWriter, "application/x-tar", "vault-export-"+b.id+"-"+time.Now().UTC().Format("20060102T150405Z")+".tar")
		b.Header().Set("Trailer", vaultExportSum)
	}
	_ = http.NewResponseController(b.ResponseWriter).SetWriteDeadline(time.Now().Add(b.stall))
	return b.ResponseWriter.Write(p)
}

func exportVault(ctx context.Context, w http.ResponseWriter, id string, stall time.Duration, log func(context.Context, string) error, run func(*vaultExportBody) (platformlife.VaultExportReceipt, error)) {
	body := &vaultExportBody{ResponseWriter: w, id: id, stall: stall}
	receipt, err := run(body)
	if err != nil {
		if body.started {
			_ = vaultOutcome(ctx, log, audit.OutcomeFailure)
			panic(http.ErrAbortHandler)
		}
		vaultRefused(ctx, w, log, err, "Nothing was exported. Read the Vault status, then try again.")
		return
	}
	w.Header().Set(vaultExportSum, receipt.SHA256)
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{}) // the connection goes on
}
