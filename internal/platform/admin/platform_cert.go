package admin

// platform_cert.go — the operator's own certificates of an installation (internal/platformlife/certificate.go):
//
//	PUT /admin/platform/installations/{id}/certificates/{use}  {certificate, privateKey}: PEM chain and PEM key,
//	                                                           checked and stored sealed in place of the one stored
//	                                                           for use (service:manage)
//
// use is "sandbox": sandbox-proxy's wildcard for *.<spec.sandbox.domain>, served once spec.sandbox.tls.mode is secret
// and a run wrote it. A refused upload is a 400 invalid_certificate and changes nothing. The answer is the
// installation, whose certificates list what each stored certificate says; no answer, log line or audit entry holds
// the key (the audit entry holds the fingerprints).

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) platformCertificate(w http.ResponseWriter, r *http.Request) {
	if !h.platformGate(w, r, externalServiceManagePerm) {
		return
	}
	var req struct {
		Certificate string `json:"certificate"`
		PrivateKey  string `json:"privateKey"`
	}
	// A body that is not JSON may hold a key: its decode error is not passed on.
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*pve.LBMaxCertBundle)).Decode(&req); err != nil {
		platformErr(w, http.StatusBadRequest, "invalid_certificate", "Send the certificate chain and the private key as JSON text fields certificate and privateKey", nil)
		return
	}
	in, err := h.platform.Get(r.Context(), chi.URLParam(r, "id"))
	if platformStoreErr(w, err) {
		return
	}
	use := chi.URLParam(r, "use")
	if use != platformlife.CertSandbox {
		platformErr(w, http.StatusNotFound, "not_found", "An installation stores a certificate for use "+platformlife.CertSandbox+" only", nil)
		return
	}
	domain, ok := in.CertificateDomain(use)
	if !ok {
		platformErr(w, http.StatusConflict, "no_sandbox_domain", "Save the sandbox settings with a placement and a domain first: the certificate is checked against *.<domain>", nil)
		return
	}
	before := map[string]any{}
	if sec, err := h.platform.Secrets(r.Context(), in.ID); httpx.WriteError(w, err) {
		return
	} else if old := sec.CertificateOf(use); old != nil {
		before["fingerprint"] = old.Fingerprint
	}
	c, err := h.platform.SaveCertificate(r.Context(), in.ID, use, domain, req.Certificate, req.PrivateKey, adminActor(r))
	var refused *platformlife.CertificateRefused
	switch {
	case errors.As(err, &refused):
		platformErr(w, http.StatusBadRequest, "invalid_certificate", refused.Reason, nil)
		return
	case errors.Is(err, platformlife.ErrNoCertificateKey):
		platformErr(w, http.StatusConflict, "no_encryption_key", err.Error(), nil)
		return
	case httpx.WriteError(w, err):
		return
	}
	audit.RecordSnapshots(r.Context(), map[string]any{"certificates": map[string]any{use: before}},
		map[string]any{"certificates": map[string]any{use: map[string]any{"fingerprint": c.Fingerprint}}})
	v, err := h.platformView(r, in)
	if httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, v)
}
