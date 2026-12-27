package project

import (
	"context"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_dns_credentials.go: who may see and use the DNS tokens of a project. The routes are dnsnames.Routes.

// SetDNSCredentials wires the DNS tokens. nil → their routes answer 503.
func (h *Handler) SetDNSCredentials(c *dnsnames.Credentials) { h.dnsCreds = c }

// dnsCredentialGate: reading needs read access. Everything that stores, uses or removes a token needs api_access, not
// manage: with a token the project acts with somebody's credential at another company. A suspended project, or one on
// its way out, takes, changes and checks none; it may delete one. Its token still goes to the provider for two things: to
// remove a test record an earlier check left, at that delete, in the maintenance job and when the project is deleted, and,
// while the project is suspended, to renew the certificates it has, which nobody gets before it is active again.
func (h *Handler) dnsCredentialGate(w http.ResponseWriter, r *http.Request, change bool) (*dnsnames.Access, bool) {
	perm := rbac.ProjectCloudResourceRead
	if change {
		perm = rbac.ProjectCloudResourceAPIAcc
	}
	u, ok := h.principal(w, r)
	if !ok {
		return nil, false
	}
	p, ok := h.project(w, r, u, perm)
	if !ok {
		return nil, false
	}
	if change && r.Method != http.MethodDelete && httpx.WriteError(w, refuseNewUsage(p)) {
		return nil, false
	}
	allowed := func(ctx context.Context) error {
		fresh, err := h.svc.getProject(ctx, u.Sub, p.ID, perm)
		if err != nil {
			return err
		}
		if err := h.policy.RequireProjectPermission(ctx, u.Sub, fresh, perm); err != nil {
			return err
		}
		return refuseNewUsage(fresh)
	}
	var authorities []dnsnames.Authority
	for _, a := range h.certAuthorities() {
		authorities = append(authorities, dnsnames.Authority{ID: a.ID, Name: a.Name, Public: a.Public})
	}
	needed := h.certTokenInUse(p.ID)
	access := &dnsnames.Access{Credentials: h.dnsCreds, Owner: p.ID, Sub: u.Sub, Allowed: allowed, Authorities: authorities,
		InUse: func(ctx context.Context, id string) error {
			if err := h.dnsTokenFree(ctx, p.ID, id); err != nil {
				return err
			}
			return needed(ctx, id)
		},
		Replaced: func(ctx context.Context, c *dnsnames.Credential) { h.tokenReplaced(ctx, p.ID, c) },
		Audit: func(action string, c *dnsnames.Credential, check *dnsnames.CheckResult) {
			ev := audit.ClientUserEvent(u.Sub, u.FullName())
			ev.EventContext, ev.Action, ev.ResourceType = audit.ContextProject, action, "DNS_CREDENTIAL"
			ev.OrganizationID, ev.ProjectID, ev.ResourceID, ev.ResourceDisplayName = p.OrganizationID, p.ID, c.ID, c.Name
			ev.ResourceMetadata = map[string]any{"name": c.Name, "provider": c.Provider, "zones": len(c.Zones)}
			ev.Outcome = audit.OutcomeSuccess
			if check != nil {
				ev.ResourceMetadata["zone"], ev.ResourceMetadata["record"] = check.Zone, check.Record
				if !check.OK {
					ev.Outcome = audit.OutcomeFailure
				}
			}
			h.audit.LogAsync(ev)
			if action != audit.ActionDelete {
				h.certHurry(r.Context(), p.ID)
			}
		}}
	if h.lbGW != nil && h.lbCerts != nil && h.lbCertKeys != nil {
		access.ClusterOptions = h.lbGW.CertificateOptions
	}
	return access, true
}
