package project

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const vaultProjectWait = 5 * time.Second

type vaultTarget struct{ project, service, location, region, installation string }

var errVaultAttached = httpx.NewError(http.StatusConflict, http.StatusConflict, "Managed Vault must be removed before project deletion")

// Only an attached service can have a binding: detachVault refuses while there is one.
func vaultServices(p *Project) (ids []string) {
	for _, svc := range p.Services {
		if id := svcField(svc, "serviceId"); id != "" && svcField(svc, "provider") == "vault" {
			ids = append(ids, id)
		}
	}
	return ids
}

type vaultSite struct {
	binding               vault.Binding
	growth                bool
	secretLimit, keyLimit int
}

// This does not activate any provider. A site with no strict guard fails closed.
func (h *Handler) SetVaultGuard(s *sso.Service, client string) {
	h.vaultGuard = func(ctx context.Context, rc *httpx.RequestContext) error {
		if s == nil || client == "" {
			slog.Warn("vault: request refused", "gate", "organization_sign_in", "read", "the organization SSO guard is not set up")
			return vault.ErrUnavailable
		}
		expected := client
		if mcp.VaultMetadataCaller(ctx, rc) {
			expected = mcp.VaultMetadataClient
		}
		// Only the native edge has no portal request in its context. Its claims come
		// from a stored session or a sign-in there, never from a portal bearer.
		if httpx.RC(ctx) == nil && h.vaultSignIn != (vault.SignIn{}) && rc != nil && rc.Azp == vault.SignInClient {
			expected = vault.SignInClient
		}
		switch s.GuardVault(ctx, rc, expected) {
		case "":
			// A native sign-in or session has no portal request to check the account.
			u, err := h.users.Live(ctx, rc.Sub)
			if err != nil {
				return vault.ErrUnavailable
			}
			if u == nil {
				return vault.ErrDenied
			}
			return nil
		case sso.RefusedUnavailable:
			slog.Warn("vault: request refused", "gate", "organization_sign_in", "read", "the sign-in rules of the organizations could not be read, or the guard is not set up")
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
	if f.Token != nil || key == "" || !d.Allowed || (action == vaultRestore && !rbac.Decide(f, rbac.VaultRead).Allowed) ||
		(action == vaultMetadata && !rbac.Decide(f, rbac.ProjectCloudResourceRead).Allowed) ||
		(action == vaultToken && !rbac.Decide(f, rbac.ProjectCloudResourceAPIAcc).Allowed) ||
		((action == vaultAppCreate || action == vaultAppPreview || action == vaultAppReplace) && (!rbac.Decide(f, rbac.VaultRead).Allowed || !rbac.Decide(f, rbac.ProjectCloudResourceAPIAcc).Allowed)) ||
		((action == vaultEnable || action == vaultRemove) && !rbac.Decide(f, rbac.ProjectCloudResourceManage).Allowed) {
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
	declared, _ := service.Config["regions"].(map[string]any)
	return t, active(service) && active(location) && service.Secret == nil && !service.AttachToNewProjects() &&
		service.Config[externalservice.DataGoneKey] == nil && service.Config["region"] == region && len(declared) == 1 && declared[region] != nil &&
		len(services) == 1 && len(regions) == 1 && regions[region] == true, nil
}

// A closed projection: no paths, provider configuration or values. The address
// and the namespace are only for a caller who may use them (see current).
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
	CanEnable   bool   `json:"canEnable"`
	CanRemove   bool   `json:"canRemove"`
	CanReview   bool   `json:"canReview"`
	vaultDetails
}

// Recheck both permissions at the final membership read. The site decision
// can only be reduced here; no permission by itself enables an installation.
func (s vaultSummary) current(now rbac.Facts) vaultSummary {
	s.CanEnable = s.CanEnable && (s.State == "disabled" || s.State == vaultPending) && vaultRights(now, vaultEnable) == nil
	s.CanRemove = s.CanRemove && vaultRights(now, vaultRemove) == nil
	if vaultRights(now, vaultToken) != nil {
		s.Connection = nil
	}
	if vaultRights(now, vaultAppList) != nil {
		s.NextLoginExpiry = time.Time{}
	}
	s.CanReview = s.CanReview && vaultRights(now, vaultReviewEnd) == nil
	return s
}

type vaultAudit struct {
	event                  audit.AuditEvent
	attempt, service, item string
	version                uint64
	log                    func(context.Context, audit.AuditEvent) error
	staged                 *stagedVaultApp
	cli                    *stagedVaultCLI
	appSession             *vaultSessionRow
	committed              bool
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
	if !a.committed {
		if e := a.record(ctx, outcome); e != nil {
			err = e
		}
	}
	if err == nil && answer != nil {
		httpx.OK(w, answer())
		return
	}
	status, message := http.StatusServiceUnavailable, ""
	switch err {
	case vault.ErrDenied:
		status = 403
	case vault.ErrInvalid:
		status = 400
	case errVaultESOFields:
		status, message = 400, err.Error()
	case vault.ErrNoNewData:
		message = "This Vault takes no new data at the moment. What it holds can still be read. Try again later or ask your platform operator"
	case vault.ErrNotFound:
		status = 404
	case vault.ErrConflict:
		status = 409
	case errVaultRotatedLately:
		status, message = 409, err.Error()
	case vault.ErrRateLimited:
		status = 429
		w.Header().Set("Retry-After", "1")
	}
	httpx.Err(w, status, status, cmp.Or(message, http.StatusText(status)))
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
		case !vaultCallerAllowed(ctx, rc, action):
			err = vault.ErrDenied
		default:
			if err = q.parse(r); err != nil {
				// Who cannot see the project is told so, not what is wrong with the request.
				if _, _, e := h.vaultProject(ctx, rc, q, &a); e != nil {
					err = e
				}
				break
			}
			id := q.project + ":" + q.service
			called := false
			err = h.cloud.DB().WithAdvisoryLockWait(ctx, "vault:"+id, vaultReadOnly(action), vaultProjectWait, func(locked context.Context) error {
				called = true
				var e error
				answer, e = h.runVault(r.WithContext(locked), rc, q, id, &a)
				if a.staged != nil {
					if e == nil && answer != nil {
						e = a.staged.commit(locked, &a)
					}
					if !a.committed {
						a.staged.discard(locked)
						return vault.ErrUnavailable
					}
				}
				return e
			})
			if !called && errors.Is(err, context.DeadlineExceeded) {
				err = vault.ErrConflict
			}
		}
		a.finish(w, ctx, answer, err)
	}
}

// vaultProject finds the caller and the project, if they see it without an access grant: none opens Vault.
func (h *Handler) vaultProject(ctx context.Context, rc *httpx.RequestContext, q vaultRequest, a *vaultAudit) (*user.User, *Project, error) {
	if err := h.vaultGuard(ctx, rc); err != nil {
		return nil, nil, err
	}
	findUser := h.users.Require
	if q.action == vaultMetadata {
		findUser = h.users.FindBySub // never initialize an account from a tool
	}
	u, err := findUser(ctx, rc.Sub)
	if err != nil || u == nil || u.Sub != rc.Sub {
		return nil, nil, vault.ErrUnavailable
	}
	a.event.Actor.DisplayName = u.FullName()
	p, err := h.svc.GetProject(ctx, u.Sub, q.project)
	if err != nil {
		var e *httpx.HTTPError
		if errors.As(err, &e) && e.Status == 404 {
			return nil, nil, vault.ErrNotFound
		}
		return nil, nil, vault.ErrUnavailable
	}
	return u, p, nil
}

func (h *Handler) runVault(r *http.Request, rc *httpx.RequestContext, q vaultRequest, id string, a *vaultAudit) (vaultAnswer, error) {
	ctx := r.Context()
	u, p, err := h.vaultProject(ctx, rc, q, a)
	if err != nil {
		return nil, err
	}
	f, err := h.policy.facts(ctx, u.Sub, p)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	if rbac.Decide(f, vaultPermission(q.action)).Visible {
		a.event.ProjectID, a.event.OrganizationID = p.ID, p.OrganizationID
	}
	if err := q.rights(f); err != nil {
		return nil, err
	}
	if !p.IsEnabled() || p.Deleting() || p.DisabledByOperator || p.OrganizationID == "" {
		return nil, vault.ErrConflict
	}
	q.appEpoch = appEpoch(p)
	q.readWorkload = func(ctx context.Context) (vaultWorkload, error) {
		return h.readVaultWorkload(ctx, p, q.location, q.workload.ClusterID, q.workload.Namespace, q.workload.ServiceAccount)
	}
	q.readMembers = func(ctx context.Context) ([]vaultReviewMember, error) { return h.vaultReviewMembers(ctx, p) }
	providersFor := h.projectProviders
	if q.action == vaultMetadata {
		providersFor = h.vaultMetadataProviders
	}
	providers, err := providersFor(r, p)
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
	if (q.action == vaultRemove || q.action == vaultReviewEnd) && q.confirm != p.Name {
		return nil, vault.ErrInvalid
	}
	if q.action == vaultRemove && q.removal == nil { // needs no live site
		return a.dispatch(ctx, func() (vaultAnswer, error) { return h.detachVault(ctx, q) })
	}
	summary := vaultSummary{State: "disabled", Service: q.service, Location: q.location, CanRemove: vaultRights(f, vaultRemove) == nil}
	if h.vaultProvider == nil || !enabled {
		if q.action == vaultOverview {
			return h.vaultOff(ctx, id, p.OrganizationID, summary)
		}
		if h.vaultProvider == nil || q.action != vaultRemove {
			return nil, vault.ErrUnavailable
		}
	}
	answer, err := h.vaultProvider.run(ctx, target, q, f, a)
	if a.cli != nil {
		defer func() {
			if !a.committed {
				a.cli.discard(ctx, h.vaultProvider)
			}
		}()
	}
	if err != nil {
		return nil, err
	}
	// A live site check can take several seconds. Re-read on the original
	// project lock session before releasing a result: a detached service,
	// suspended project, transfer, membership replacement, reduced scope or
	// dead lock connection must not release a value staged by the callback.
	if err := h.vaultGuard(ctx, rc); err != nil {
		return nil, err
	}
	current, err := h.svc.getProject(ctx, u.Sub, q.project, vaultPermission(q.action))
	if err != nil || current == nil || current.OrganizationID != p.OrganizationID || !current.IsEnabled() || current.DisabledByOperator {
		return nil, vault.ErrUnavailable
	}
	if (q.action == vaultToken || q.action == vaultAppCreate || q.action == vaultAppReplace || q.action == vaultAppPreview || q.action == vaultAppList || q.action == vaultSessionList || q.action == vaultSessionRevoke) && q.appEpoch != appEpoch(current) {
		return nil, vault.ErrUnavailable
	}
	now, err := h.policy.facts(ctx, u.Sub, current)
	if err != nil || now.MembershipID != f.MembershipID || q.rights(now) != nil ||
		a.staged != nil && !appGrantAllowed(now, a.staged.row.Grant) {
		return nil, vault.ErrUnavailable
	}
	providers, err = providersFor(r, current)
	if err != nil {
		return nil, vault.ErrUnavailable
	}
	matched, on, err := vaultAttachment(current, providers, q)
	if err != nil || !on && q.action != vaultRemove || matched != target {
		return nil, vault.ErrUnavailable
	}
	if q.action == vaultToken {
		if a.cli == nil || answer == nil || current.Deleting() {
			return nil, vault.ErrUnavailable
		}
		if err := h.commitCLI(ctx, rc, now, q.appEpoch, a); err != nil {
			return nil, err
		}
	}
	if q.action == vaultOverview || q.action == vaultEnable {
		price, err := vaultPrice(ctx, h.cloud.DB(), current, q.service)
		if err != nil {
			return nil, err
		}
		return func() any {
			s := answer().(vaultSummary).current(now)
			s.Price = price
			return s
		}, nil
	}
	if q.action == vaultAppList {
		return func() any { return answer().(vaultAppListView).current(now) }, nil
	}
	return answer, nil
}

func vaultCallerAllowed(ctx context.Context, rc *httpx.RequestContext, action string) bool {
	if rc == nil || rc.PAT || rc.ProjectToken != nil || rc.SigV4KeyID != "" {
		return false
	}
	if action == vaultToken && !rc.SignInExpiry.After(time.Now()) {
		return false
	}
	if auth.IsMCPDispatch(ctx) {
		return action == vaultMetadata && mcp.VaultMetadataCaller(ctx, rc)
	}
	return true
}
