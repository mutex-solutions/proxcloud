package admin

import (
	"context"
	"net/http"
	"reflect"
	"regexp"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The callback MUST execute on the live evidence verifier's platform-run lock
// session. It is never installed from an API request or a readiness flag.
type vaultRegistrationEvidence interface {
	WithVaultRegistrationEvidence(context.Context, string, string, string, func(context.Context, *platformlife.Installation) error) error
}

// Registration and capacity checks must use this handler's own platform store.
func (h *Handler) SetVaultRegistration(j *platformlife.VaultJobs) {
	h.vaultRegistration = nil
	h.vaultSpace = nil
	h.vaultRecovery = nil
	if j != nil && h.platform != nil && j.Store == h.platform {
		h.vaultSpace = j
		h.vaultRecovery = j
		h.vaultRegistration = j
	}
}

type vaultPublishRequest struct {
	Rev            int64  `json:"rev"`
	Confirm        string `json:"confirm"`
	ProjectID      string `json:"projectId,omitempty"`
	OrganizationID string `json:"organizationId,omitempty"`
}

var vaultDocID = regexp.MustCompile(`^[0-9a-f]{24}$`)

func (q vaultPublishRequest) valid(id string, attach bool) bool {
	if q.Rev <= 0 {
		return false
	}
	if !attach {
		return q.ProjectID == "" && q.OrganizationID == "" && q.Confirm == "PUBLISH "+id
	}
	return vaultDocID.MatchString(q.ProjectID) && vaultDocID.MatchString(q.OrganizationID) && q.Confirm == "ATTACH "+id+" TO "+q.ProjectID
}

func (h *Handler) platformVaultPublish(w http.ResponseWriter, r *http.Request) {
	h.changeVaultProvider(w, r, false)
}
func (h *Handler) platformVaultAttach(w http.ResponseWriter, r *http.Request) {
	h.changeVaultProvider(w, r, true)
}
func (h *Handler) changeVaultProvider(w http.ResponseWriter, r *http.Request, attach bool) {
	w.Header().Set("Cache-Control", "no-store")
	if !h.platformGate(w, r, externalServiceManagePerm) || attach && !h.require(w, r, projectUpdatePerm) {
		return
	}
	rc := httpx.RC(r.Context())
	if rc == nil || rc.Sub == "" || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		httpx.Err(w, 403, 403, "An operator session is required")
		return
	}
	if h.audit == nil || h.vaultRegistration == nil || h.maintenanceOff {
		httpx.Err(w, 503, 503, "Vault registration evidence is unavailable")
		return
	}
	id := chi.URLParam(r, "id")
	var q vaultPublishRequest
	if !decodeStrictLimited(w, r, &q, 2048) {
		return
	}
	if !q.valid(id, attach) {
		httpx.Err(w, 400, 400, "Invalid Vault confirmation or revision")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	in, err := h.platform.Get(ctx, id)
	if err != nil || in == nil || in.ID != id || in.Rev != q.Rev || in.ServiceID == "" {
		httpx.Err(w, 409, 409, "Installation changed or unavailable")
		return
	}
	var loc externalservice.ExternalService
	found, err := h.repo.c(externalServiceCollection).Get(ctx, in.ServiceID, &loc)
	if err != nil || !found || !vaultLocation(&loc, in.ServiceID) {
		httpx.Err(w, 409, 409, "Vault location unavailable")
		return
	}
	region := loc.PVERegion()
	ev := audit.AdminEvent(rc.Sub, rc.Sub)
	ev.EventContext = audit.ContextPlatform
	ev.ResourceType = "PLATFORM_VAULT"
	ev.ResourceID = id
	ev.Action = "VAULT_PUBLISH_PROVIDER"
	if attach {
		ev.Action = "VAULT_ATTACH_PROVIDER"
		ev.ProjectID = q.ProjectID
		ev.OrganizationID = q.OrganizationID
	}
	ev.ResourceMetadata = map[string]any{"attemptId": pgdoc.NewID()}
	ev.Outcome = "INTENT"
	if h.audit.Log(ctx, ev) != nil {
		httpx.Err(w, 503, 503, "Vault audit unavailable")
		return
	}
	var service string
	err = h.vaultRegistration.WithVaultRegistrationEvidence(ctx, id, in.ServiceID, region, func(locked context.Context, witness *platformlife.Installation) error {
		if witness == nil || witness.ID != id || witness.ServiceID != in.ServiceID || witness.Rev != q.Rev {
			return platformlife.ErrVaultPreserved
		}
		return h.repo.db.WithTx(locked, func(tc context.Context) error {
			var current platformlife.Installation
			found, err := h.repo.c(platformlife.InstallationCollection).GetForUpdate(tc, id, &current)
			if err != nil || !found || !reflect.DeepEqual(current.Status.Vault, witness.Status.Vault) || current.ServiceID != witness.ServiceID || current.Rev != q.Rev {
				return platformlife.ErrVaultPreserved
			}
			found, err = h.repo.c(externalServiceCollection).GetForUpdate(tc, current.ServiceID, &loc)
			if err != nil || !found || !vaultLocation(&loc, current.ServiceID) || loc.PVERegion() != region {
				return platformlife.ErrVaultPreserved
			}
			service, err = h.commitVaultProvider(tc, &current, region, attach)
			if err != nil {
				return err
			}
			if attach {
				if err := h.attachVaultReference(tc, q, service, current.ServiceID, region); err != nil {
					return err
				}
			}
			ev.Outcome = audit.OutcomeSuccess
			return h.audit.Log(tc, ev)
		})
	})
	if err != nil || service == "" {
		ev.Outcome = audit.OutcomeFailure
		_ = h.audit.Log(ctx, ev)
		httpx.Err(w, 409, 409, "Vault registration or attachment was not confirmed; refresh before retrying")
		return
	}
	httpx.OK(w, map[string]string{"serviceId": service})
}

func vaultLocation(es *externalservice.ExternalService, id string) bool {
	return es != nil && es.ID == id && es.Type == externalservice.TypeCloud && es.IsProxmox() && (es.Status == externalservice.StatusPrivate || es.Status == externalservice.StatusPublic) && es.PVERegion() != ""
}

// Never adopt a row by name or marker. The generated ID and recording of
// status.providers.vault are in this same transaction. No upstream or secret
// is taken from an external service, not even for the idempotent case.
func (h *Handler) commitVaultProvider(ctx context.Context, in *platformlife.Installation, region string, attach bool) (string, error) {
	preview, err := in.StagedVaultProvider(region)
	if err != nil || in.Status.Providers == nil || !in.VaultReleaseMatches() {
		return "", platformlife.ErrVaultPreserved
	}
	preview.Status = externalservice.StatusPrivate
	preview.Config["services"] = map[string]any{"vault": map[string]any{region: true}}
	rows := h.repo.c(externalServiceCollection)
	var matches []externalservice.ExternalService
	live := pgdoc.M{"$exists": false} // a row whose data is gone is of an earlier platform
	if err := rows.Find(ctx, pgdoc.M{"config.provider": "vault", "config." + platformlife.ProviderMarker: in.ID, "config." + externalservice.DataGoneKey: live}, &matches); err != nil {
		return "", err
	}
	pid := in.Status.Providers.Vault
	if pid != "" {
		if len(matches) != 1 || matches[0].ID != pid {
			return "", platformlife.ErrVaultPreserved
		}
		var saved externalservice.ExternalService
		found, err := rows.GetForUpdate(ctx, pid, &saved)
		preview.ID = pid
		returned := !attach && platformlife.ReturnVaultProvider(&saved)
		if err != nil || !found || !reflect.DeepEqual(saved, *preview) {
			return "", platformlife.ErrVaultPreserved
		}
		if returned {
			if ok, err := rows.Replace(ctx, pid, saved); err != nil || !ok {
				return "", platformlife.ErrVaultPreserved
			}
		}
		return pid, nil
	}
	if attach || len(matches) != 0 {
		return "", platformlife.ErrVaultPreserved
	}
	if err := h.repo.db.LockXact(ctx, "vault-host:"+in.Spec.Vault.Host); err != nil {
		return "", err
	}
	occupied, err := rows.Count(ctx, pgdoc.M{"config.provider": "vault", "config.vault.host": in.Spec.Vault.Host, "config." + externalservice.DataGoneKey: live})
	if err != nil || occupied != 0 {
		return "", platformlife.ErrVaultPreserved
	}
	pid, err = rows.InsertOne(ctx, preview)
	if err != nil {
		return "", err
	}
	ok, err := h.repo.c(platformlife.InstallationCollection).SetByID(ctx, in.ID, pgdoc.M{"status.providers.vault": pid, "rev": in.Rev + 1, "updatedAt": time.Now().UTC()}, nil)
	if err != nil || !ok {
		return "", platformlife.ErrVaultPreserved
	}
	return pid, nil
}

func vaultAttachmentChange(p *project.Project, q vaultPublishRequest, service, location, region string) (bool, error) {
	if p == nil || p.ID != q.ProjectID || p.OrganizationID != q.OrganizationID || !vaultDocID.MatchString(p.OrganizationID) || !p.IsEnabled() || p.Deleting() || p.DisabledByOperator || service == location {
		return false, platformlife.ErrVaultPreserved
	}
	var locations, attached int
	for _, raw := range p.Services {
		m, ok := raw.(map[string]any)
		if !ok {
			return false, platformlife.ErrVaultPreserved
		}
		switch m["serviceId"] {
		case service:
			if m["provider"] != "vault" || m["region"] != region {
				return false, platformlife.ErrVaultPreserved
			}
			attached++
		case location:
			if m["provider"] != "proxmox" || m["region"] != region {
				return false, platformlife.ErrVaultPreserved
			}
			locations++
		}
	}
	if locations != 1 || attached > 1 {
		return false, platformlife.ErrVaultPreserved
	}
	return attached == 0, nil
}
func (h *Handler) attachVaultReference(ctx context.Context, q vaultPublishRequest, service, location, region string) error {
	var p project.Project
	found, err := h.repo.c("project").GetForUpdate(ctx, q.ProjectID, &p)
	if err != nil || !found {
		return platformlife.ErrVaultPreserved
	}
	add, err := vaultAttachmentChange(&p, q, service, location, region)
	if err != nil {
		return err
	}
	var org pgdoc.M
	found, err = h.repo.c("organization").GetForUpdate(ctx, q.OrganizationID, &org)
	if err != nil || !found || org["id"] != p.OrganizationID || org["status"] != nil && org["status"] != "ENABLED" {
		return platformlife.ErrVaultPreserved
	}
	if !add {
		return nil
	}
	p.Services = append(p.Services, map[string]any{"serviceId": service, "provider": "vault", "region": region, "attachedBy": "operator"})
	ok, err := h.repo.c("project").SetByID(ctx, p.ID, pgdoc.M{"services": p.Services, "updatedAt": time.Now().UTC()}, nil)
	if err != nil || !ok {
		return platformlife.ErrVaultPreserved
	}
	return nil
}
