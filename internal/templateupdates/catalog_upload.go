package templateupdates

// catalog_upload.go — the air-gapped upload of design 6.5 (v0.15.3): an admin
// posts the three catalog artifact files — catalog.json, the exact signed
// manifest.json bytes and the sigstore bundle.json bytes; they are verified
// OFFLINE with the embedded trusted root (no TUF refresh, no registry request
// at all) and accepted through the exact fetch path (store.upload), so
// approvals, withdrawals, the display audit and the refusal audit behave
// exactly as for a fetched catalog. The source is reported as "uploaded" on
// GET catalog.

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
)

// CatalogUploadRequest is the admin upload body: the catalog.json bytes, the
// exact manifest.json bytes (what `oras manifest fetch <repo>@<digest>` of
// the same digest prints) and the sigstore bundle.json bytes, each base64
// (standard alphabet, padding).
type CatalogUploadRequest struct {
	DocumentB64 string `json:"catalog"`
	ManifestB64 string `json:"manifest"`
	BundleB64   string `json:"bundle"`
}

// CatalogUploadResult reports what was accepted.
type CatalogUploadResult struct {
	Serial string `json:"serial"`
	Digest string `json:"digest"`
}

// UploadCatalog verifies and accepts an uploaded candidate (design 6.5). It
// never fetches: the offline half is the same verifyCandidate the fetch path
// runs, and the accept is one transaction under the catalog lock. The full
// policy applies, including the pin rule ("pinned" accepts only the
// configured pin; moving a pinned site is the serial reset's job); in "off"
// mode there is no reader and the endpoint is inert. The upload's proof
// lives in the stored state (lastUpload) and the audit event; GET catalog
// reports the source as "uploaded" while no accepted registry read has
// superseded it — the response does not read the status back, so the endpoint
// stays a pure write even on an air-gapped site whose registry is
// unreachable.
func (s *Service) UploadCatalog(ctx context.Context, actor string, req CatalogUploadRequest) (CatalogUploadResult, error) {
	var empty CatalogUploadResult
	r := s.Catalog
	if r == nil {
		return empty, catalogDisabledError()
	}
	if _, enabled := r.store.policy.reference(); !enabled {
		return empty, catalogDisabledError()
	}
	if strings.TrimSpace(actor) == "" {
		return empty, lcErr(http.StatusBadRequest, "catalog_invalid_choice", "Supply the catalog.json, manifest.json and bundle.json bytes to upload.")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	mark, _, err := r.store.upload(ctx, actor, catalogUploadRequest{DocumentB64: req.DocumentB64, ManifestB64: req.ManifestB64, BundleB64: req.BundleB64})
	if err != nil {
		return empty, catalogUploadError(err)
	}
	s.mu.Lock()
	s.cache = nil
	s.mu.Unlock()
	return CatalogUploadResult{Serial: mark.Serial, Digest: mark.Digest}, nil
}

// catalogUploadError keeps the refusal codes fixed: a malformed body/upload
// is 400 (the unbounded-fields refusal keeps its own catalog_invalid_upload;
// an invalid size or a manifest that is not the bounded shape keeps the
// shared check's code), a policy or verification refusal is 409 with its
// documented code, and only an unavailable site is 503 catalog_check_failed.
func catalogUploadError(err error) error {
	switch err.Error() {
	case "catalog_invalid_upload":
		return lcErr(http.StatusBadRequest, "catalog_invalid_upload", "The upload is not bounded catalog.json, manifest.json and bundle bytes.")
	case "catalog_invalid_size":
		return lcErr(http.StatusBadRequest, "catalog_invalid_upload", "The uploaded files exceed the catalog, manifest or bundle bounds.")
	case "catalog_invalid_manifest":
		return lcErr(http.StatusBadRequest, "catalog_invalid_manifest", "The uploaded manifest is not well-formed bounded catalog manifest bytes.")
	case "catalog_verifier_unavailable", "catalog_store_unavailable", "catalog_unavailable":
		return lcErr(http.StatusServiceUnavailable, "catalog_check_failed", "Could not verify the upload. Reload the catalog status before trying again.")
	case "catalog_revoked_locally", "catalog_below_floor", "catalog_serial_future", "catalog_serial_stale", "catalog_missing_signing_time",
		"catalog_invalid_signing_time", "catalog_pin_mismatch", "catalog_equivocation", "catalog_downgrade", "catalog_invalid_bundle",
		"catalog_signature_invalid", "catalog_wrong_identity", "catalog_document_mismatch",
		"catalog_invalid_statement", "catalog_subject_mismatch", "catalog_source_mismatch", "catalog_rerun", "catalog_wrong_workflow",
		"catalog_invalid_candidate":
		return lcErr(http.StatusConflict, err.Error(), "The uploaded catalog did not pass verification or the site's catalog policy.")
	}
	// Anything unexpected: the code stays fixed and no internal text reaches
	// the operator.
	return lcErr(http.StatusServiceUnavailable, "catalog_check_failed", "Could not verify the upload. Reload the catalog status before trying again.")
}

// auditUpload keeps the operator event in the same transaction as the
// acceptance (like the entry decisions and the serial reset): action
// template_catalog.uploaded, resource TEMPLATE_CATALOG, with the actor, the
// before/after marks and the manifest digest of the accepted bytes.
func (s catalogStore) auditUpload(ctx context.Context, actor string, before, after catalogMark) error {
	ev := audit.AdminEvent(actor, actor)
	ev.EventContext = audit.ContextPlatform
	ev.Action = "template_catalog.uploaded"
	ev.ResourceType = "TEMPLATE_CATALOG"
	ev.ResourceID = catalogRow
	ev.Outcome = audit.OutcomeSuccess
	ev.ResourceMetadata = map[string]any{"source": "uploaded"}
	ev.Changes = audit.DiffSnapshots(map[string]any{"serial": before.Serial, "digest": before.Digest},
		map[string]any{"serial": after.Serial, "digest": after.Digest})
	return audit.NewRepo(s.db).Insert(ctx, ev)
}
