package project

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// There is deliberately no production implementation or configuration knob.
// Resolve must read protected, current installation and binding state under
// the lock, including independent recovery/custody, audit, backup and fence
// checks. Never infer readiness from a service document, even a managed one.
// Resolve is metadata only; it cannot log in or call OpenBao before the audit.
// The client must be pinned to that installation. Child is scoped to this
// operation on this generation; the provisioner only looks up the namespace.
type vaultProvider interface {
	resolve(context.Context, vaultTarget, string) (vaultSite, error)
}

type vaultTarget struct{ project, service, location, region, installation string }

var errVaultAttached = httpx.NewError(http.StatusConflict, http.StatusConflict, "Managed Vault must be removed before project deletion")

// Until recovery, journal and removal receipts are wired, refuse to lose the
// project that owns a Vault attachment, even if the provider is disabled.
func checkNoVaultAttachment(p *Project) error {
	for _, svc := range p.Services {
		if svcField(svc, "provider") == "vault" {
			return errVaultAttached
		}
	}
	return nil
}

type vaultSite struct {
	target                vaultTarget
	binding               vault.Binding
	client                *vault.Client
	provisioner, child    string
	growth                bool
	secretLimit, keyLimit int
}

func (vaultSite) String() string   { return "[redacted]" }
func (vaultSite) GoString() string { return "[redacted]" }
func (s vaultSite) matches(t vaultTarget) bool {
	return s.target == t && t.installation != "" && t.region != "" && s.binding.ProjectID == t.project && s.binding.ServiceID == t.service &&
		s.client != nil && s.provisioner != "" && s.child != "" && s.provisioner != s.child
}

// This does not activate any provider. A site with no strict guard fails closed.
func (h *Handler) SetVaultGuard(s *sso.Service, client string) {
	h.vaultGuard = func(ctx context.Context, rc *httpx.RequestContext) error {
		if s == nil || client == "" {
			return vault.ErrUnavailable
		}
		switch s.GuardVault(ctx, rc, client) {
		case "":
			return nil
		case sso.RefusedUnavailable:
			return vault.ErrUnavailable
		default:
			return vault.ErrDenied
		}
	}
}

func vaultRights(f rbac.Facts, action string) error {
	key := vaultPermission(action)
	d := rbac.Decide(f, key)
	if !d.Visible {
		return vault.ErrNotFound
	}
	if f.Token != nil || key == "" || !d.Allowed || (action == vaultRestore && !rbac.Decide(f, rbac.VaultRead).Allowed) {
		return vault.ErrDenied
	}
	return nil
}

func vaultAttachment(p *Project, providers []projectProvider, q vaultRequest) (vaultTarget, bool, error) {
	var service, location *externalservice.ExternalService
	for _, provider := range providers {
		switch provider.ID {
		case q.service:
			if service != nil || provider.location != q.location {
				return vaultTarget{}, false, vault.ErrNotFound
			}
			service = provider.ExternalService
		case q.location:
			if location != nil || provider.location != q.location {
				return vaultTarget{}, false, vault.ErrNotFound
			}
			location = provider.ExternalService
		}
	}
	region := p.ServiceRegion(q.service)
	if p.ID != q.project || p.ServiceProvider(q.service) != "vault" || p.ServiceProvider(q.location) != "proxmox" || region == "" || region != p.ServiceRegion(q.location) ||
		service == nil || service.Type != externalservice.TypeCloud || service.Provider() != "vault" || service.OwningInstallation() == "" || location == nil || location.Type != externalservice.TypeCloud || !location.IsProxmox() {
		return vaultTarget{}, false, vault.ErrNotFound
	}
	t := vaultTarget{p.ID, service.ID, location.ID, region, service.OwningInstallation()}
	// Do not use ServiceEnabledInRegion's legacy default-on fallback.
	services, _ := service.Config["services"].(map[string]any)
	regions, _ := services["vault"].(map[string]any)
	active := func(s *externalservice.ExternalService) bool {
		return s.Status == externalservice.StatusPublic || s.Status == externalservice.StatusPrivate
	}
	return t, active(service) && active(location) && len(regions) == 1 && regions[region] == true, nil
}

// A closed projection: no paths, namespace, provider configuration or values.
type vaultSummary struct {
	State       string `json:"state"`
	Service     string `json:"serviceId"`
	Location    string `json:"location"`
	SecretCount int    `json:"secretCount"`
	KeyCount    int    `json:"keyCount"`
	SecretLimit int    `json:"secretLimit"`
	KeyLimit    int    `json:"keyLimit"`
	Read        bool   `json:"canRead"`
	Write       bool   `json:"canWrite"`
	Admin       bool   `json:"canAdmin"`
}

type vaultAudit struct {
	event                  audit.AuditEvent
	attempt, service, item string
	version                uint64
	log                    func(context.Context, audit.AuditEvent) error
}

func (a *vaultAudit) record(ctx context.Context, outcome string) error {
	if a.log == nil {
		return vault.ErrUnavailable
	}
	ev := a.event
	ev.ResourceID, ev.Outcome = a.item, outcome
	ev.ResourceMetadata = map[string]any{"attemptId": a.attempt, "serviceId": a.service, "version": a.version}
	if a.log(ctx, ev) != nil {
		return vault.ErrUnavailable
	}
	return nil
}

func (a *vaultAudit) dispatch(ctx context.Context, run func() (vaultAnswer, error)) (vaultAnswer, error) {
	if err := a.record(ctx, "INTENT"); err != nil {
		return nil, err
	}
	return run()
}

// No response is written, and no reveal closure is invoked, until the outcome
// is durable. Don't pass even a wrapped provider error to httpx.WriteError.
type vaultAnswer func() any

func (a *vaultAudit) finish(w http.ResponseWriter, ctx context.Context, answer vaultAnswer, err error) {
	outcome := audit.OutcomeSuccess
	if err != nil || answer == nil {
		outcome = audit.OutcomeFailure
	}
	if e := a.record(ctx, outcome); e != nil {
		err = e
	}
	if err == nil && answer != nil {
		httpx.OK(w, answer())
		return
	}
	status := http.StatusServiceUnavailable
	switch err {
	case vault.ErrDenied:
		status = 403
	case vault.ErrInvalid:
		status = 400
	case vault.ErrNotFound:
		status = 404
	case vault.ErrConflict:
		status = 409
	case vault.ErrRateLimited:
		status = 429
		w.Header().Set("Retry-After", "1")
	}
	httpx.Err(w, status, status, http.StatusText(status))
}

func (h *Handler) vaultRoute(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		rc := httpx.FromRequest(r)
		if rc == nil || rc.Sub == "" {
			httpx.Err(w, 401, 401, "Unauthorized")
			return
		}
		a := vaultAudit{event: audit.ClientUserEvent(rc.Sub, ""), attempt: pgdoc.NewID()}
		a.event.Action, a.event.ResourceType, a.event.EventContext = action, "VAULT", audit.ContextProject
		if h.audit != nil {
			a.log = h.audit.Log
		}
		q := vaultRequest{action: action, project: chi.URLParam(r, "id")}
		ctx := r.Context()
		var answer vaultAnswer
		var err error
		switch {
		case h.vaultGuard == nil || a.log == nil || h.cloud == nil:
			err = vault.ErrUnavailable
		case rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "":
			err = vault.ErrDenied
		default:
			if err = q.parse(r); err != nil {
				break
			}
			id := q.project + ":" + q.service
			called := false
			err = h.cloud.DB().WithTryAdvisoryLock(ctx, "vault:"+id, func(locked context.Context) error {
				called = true
				var e error
				answer, e = h.runVault(r.WithContext(locked), rc, q, id, &a)
				return e
			})
			if err == nil && !called {
				err = vault.ErrConflict
			}
		}
		a.finish(w, ctx, answer, err)
	}
}

func (h *Handler) runVault(r *http.Request, rc *httpx.RequestContext, q vaultRequest, id string, a *vaultAudit) (vaultAnswer, error) {
	ctx := r.Context()
	if err := h.vaultGuard(ctx, rc); err != nil {
		return nil, err
	}
	u, err := h.users.Require(ctx, rc.Sub)
	if err != nil || u == nil || u.Sub != rc.Sub {
		return nil, vault.ErrUnavailable
	}
	p, err := h.svc.getProject(ctx, u.Sub, q.project, vaultPermission(q.action))
	if err != nil {
		var e *httpx.HTTPError
		if errors.As(err, &e) && e.Status == 404 {
			return nil, vault.ErrNotFound
		}
		return nil, vault.ErrUnavailable
	}
	f, err := h.policy.facts(ctx, u.Sub, p)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	if rbac.Decide(f, vaultPermission(q.action)).Visible {
		a.event.ProjectID, a.event.OrganizationID = p.ID, p.OrganizationID
	}
	if err := vaultRights(f, q.action); err != nil {
		return nil, err
	}
	if !p.IsEnabled() || p.Deleting() || p.DisabledByOperator {
		return nil, vault.ErrConflict
	}
	providers, err := h.projectProviders(r, p)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	target, enabled, err := vaultAttachment(p, providers, q)
	if err != nil {
		return nil, err
	}
	a.service, a.version = target.service, q.version
	if !h.vaultRates.allow(id, time.Now()) {
		return nil, vault.ErrRateLimited
	}
	summary := vaultSummary{State: "disabled", Service: q.service, Location: q.location}
	if h.vaultProvider == nil || !enabled {
		if q.action == vaultOverview {
			return func() any { return summary }, nil
		}
		return nil, vault.ErrUnavailable
	}
	site, err := h.vaultProvider.resolve(ctx, target, q.action)
	if err != nil || !site.matches(target) {
		return nil, vault.ErrUnavailable
	}
	quota, err := loadVaultQuota(ctx, h.cloud.DB(), id, site)
	if err != nil {
		return nil, err
	}
	if q.path != "" {
		a.item = quota.Secrets[q.path].ID
	} else if q.key != "" {
		a.item = quota.Keys[q.key].ID
	}
	return a.dispatch(ctx, func() (vaultAnswer, error) {
		ns, err := site.client.VerifyNamespace(ctx, site.provisioner, site.binding)
		if err != nil {
			return nil, vault.ErrUnavailable
		}
		if q.action == vaultOverview {
			summary.State = "ready"
			summary.SecretCount, summary.KeyCount = len(quota.Secrets), len(quota.Keys)
			summary.SecretLimit, summary.KeyLimit = quota.secretLimit, quota.keyLimit
			summary.Read, summary.Write, summary.Admin = rbac.Decide(f, rbac.VaultRead).Allowed, rbac.Decide(f, rbac.VaultWrite).Allowed, rbac.Decide(f, rbac.VaultAdmin).Allowed
			return func() any { return summary }, nil
		}
		return quota.execute(ctx, ns, site.child, q, a)
	})
}
