package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var claimSiteID = regexp.MustCompile(`^pi-[0-9a-f]{8}$`)

// vaultClaimCapacity is the read-only capacity gate of the raft claim's
// original placement. It reads the site's storage with the installation's own
// already loaded stored CAPI credential, the same read the platform capacity
// preflight makes, and changes nothing. It never re-reads the secrets, and it
// keeps provider errors out of its answers. Its result is candidate free
// space only: never the actual placement, a reservation against another
// writer, or ownership of any disk.
type vaultClaimCapacity struct{ h *Handler }

func (v vaultClaimCapacity) CheckVaultClaimCapacity(ctx context.Context, in *platformlife.Installation, capi *platformlife.TokenCredential) error {
	if v.h.esSvc == nil || in == nil || capi == nil {
		return errors.New("vault claim capacity: the provider, the installation or the stored CAPI credential is missing")
	}
	es, err := v.h.esSvc.Get(ctx, in.ServiceID)
	if err != nil || es == nil {
		return errors.New("vault claim capacity: the installation's provider could not be read")
	}
	client, err := platformlife.TokenClient(es, capi)
	if err != nil || client == nil {
		return errors.New("vault claim capacity: the stored CAPI credential could not be used")
	}
	return platformlife.VaultClaimSpaceProblem(ctx, in, client)
}

// The four case-sensitive fields identify a prior receipt, not desired disk
// settings. No duplicate keys, new resource IDs, alternate names or sources.
func decodeVaultClaim(src io.Reader, id string) (platformlife.VaultClaimSelection, bool) {
	var q platformlife.VaultClaimSelection
	var confirm string
	d := json.NewDecoder(src)
	open, e := d.Token()
	if e != nil || open != json.Delim('{') || !claimSiteID.MatchString(id) {
		return q, false
	}
	fields := map[string]any{"rev": &q.Revision, "operation": &q.Operation, "namespaceUid": &q.NamespaceUID, "confirm": &confirm}
	for d.More() {
		k, e := d.Token()
		key, ok := k.(string)
		dst := fields[key]
		if e != nil || !ok || dst == nil || d.Decode(dst) != nil {
			return q, false
		}
		delete(fields, key)
	}
	close, e := d.Token()
	if e != nil || close != json.Delim('}') || len(fields) != 0 {
		return q, false
	}
	_, e = d.Token()
	return q, e == io.EOF && q.Valid() && confirm == "PREPARE RAFT CLAIM "+id+" "+q.Operation
}

func (h *Handler) platformVaultPrepareClaim(w http.ResponseWriter, r *http.Request) {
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
	id := chi.URLParam(r, "id")
	q, ok := decodeVaultClaim(http.MaxBytesReader(w, r.Body, 2048), id)
	if !ok || r.URL.RawQuery != "" {
		httpx.Err(w, 400, 400, "Invalid Vault claim confirmation or namespace receipt")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	ev := audit.AdminEvent(rc.Sub, rc.Sub)
	ev.Action, ev.EventContext, ev.ResourceType, ev.ResourceID = "VAULT_PREPARE_RAFT_CLAIM", audit.ContextPlatform, "PLATFORM_VAULT", id
	ev.ResourceMetadata = map[string]any{"attemptId": pgdoc.NewID()}
	log := func(ctx context.Context, outcome string) error { ev.Outcome = outcome; return h.audit.Log(ctx, ev) }
	claimAttempt(w, ctx, log, func(commit func(context.Context) error) error {
		_, err := h.platform.PrepareVaultRaftClaim(ctx, id, q, h.vaultSpace, vaultClaimCapacity{h: h}, commit)
		return err
	})
}

func claimAttempt(w http.ResponseWriter, ctx context.Context, log func(context.Context, string) error, prepare func(func(context.Context) error) error) {
	if log(ctx, "INTENT") != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable")
		return
	}
	if err := prepare(func(tx context.Context) error { return log(tx, audit.OutcomeSuccess) }); err != nil {
		failure, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if log(failure, audit.OutcomeFailure) != nil {
			httpx.Err(w, 503, 503, "Vault claim outcome unavailable. Inspect the protected installation state.")
			return
		}
		httpx.Err(w, 409, 409, "Vault claim preparation was not confirmed. Inspect installation state before retrying.")
		return
	}
	// No disk allocation, credentials, Kubernetes object or readiness claim.
	w.WriteHeader(http.StatusNoContent)
}
