package admin

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"golang.org/x/net/idna"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/sso"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// dnscredentials.go: the DNS tokens of the site itself, rows with the owner dnsnames.Site beside those of the projects.

// SetDNSCredentials wires the DNS tokens. nil → their routes answer 503.
func (h *Handler) SetDNSCredentials(c *dnsnames.Credentials) { h.dnsCreds = c }

// dnsCredentialGate: the site's tokens are for those who manage providers. The audit middleware records each change; a check is
// none and gets an event of its own, with its outcome.
func (h *Handler) dnsCredentialGate(w http.ResponseWriter, r *http.Request, _ bool) (*dnsnames.Access, bool) {
	if !h.require(w, r, externalServiceManagePerm) {
		return nil, false
	}
	return &dnsnames.Access{Credentials: h.dnsCreds, Owner: dnsnames.Site, Sub: adminActor(r),
		Allowed: func(context.Context) error { return nil }, InUse: h.dnsTokenFree,
		Audit: func(_ string, c *dnsnames.Credential, check *dnsnames.CheckResult) {
			if check != nil && h.audit != nil {
				h.audit.LogEvent(dnsCheckEvent(r, c, check))
			}
		}}, true
}

func dnsCheckEvent(r *http.Request, c *dnsnames.Credential, check *dnsnames.CheckResult) audit.AuditEvent {
	ev := operatorEvent(httpx.RC(r.Context()))
	ev.EventContext, ev.Action = audit.ContextPlatform, "CHECK"
	ev.ResourceType, ev.ResourceID, ev.ResourceDisplayName = "DNS_CREDENTIAL", c.ID, c.Name
	ev.ResourceMetadata = map[string]any{"zone": check.Zone, "record": check.Record}
	ev.Outcome = audit.OutcomeSuccess
	if !check.OK {
		ev.Outcome = audit.OutcomeFailure
	}
	if ev.Actor != nil {
		ev.Actor.IPAddress, ev.Actor.UserAgent = sso.ClientIP(r), r.UserAgent()
	}
	return ev
}

// dnsTokenFree refuses to delete the token that a provider opens the site's own zone with.
func (h *Handler) dnsTokenFree(ctx context.Context, credentialID string) error {
	providers := h.repo.c(externalServiceCollection)
	if err := providers.Ensure(ctx); err != nil { // in a transaction a missing table is an error, not an empty one
		return err
	}
	var es externalservice.ExternalService
	found, err := providers.FindOne(ctx, pgdoc.M{"config.credentialId": credentialID}, &es)
	if err == nil && found {
		err = httpx.NewError(http.StatusConflict, http.StatusConflict, "The provider "+es.Name+" opens the site zone with this token. Name another one there first, or enter a new token here")
	}
	return err
}

// siteZoneErr checks config.siteZone of a dns-hosted provider when a save sets or changes it, with a test record at the name, and
// stores which domain holds it. stored is the config before the save, nil on a create.
func (h *Handler) siteZoneErr(ctx context.Context, cfg, stored map[string]any) *httpx.HTTPError {
	if cfg["provider"] != externalservice.ProviderHostedDNS {
		return nil
	}
	delete(cfg, externalservice.SiteDomainKey) // found here, never sent
	if v := stored[externalservice.SiteDomainKey]; v != nil {
		cfg[externalservice.SiteDomainKey] = v
	}
	name, credentialID := strings.TrimSuffix(strings.TrimSpace(str(cfg["siteZone"])), "."), str(cfg["credentialId"])
	if name == str(stored["siteZone"]) && credentialID == str(stored["credentialId"]) {
		cfg["siteZone"] = name
		return nil
	}
	delete(cfg, externalservice.SiteDomainKey)
	if name == "" && credentialID == "" {
		return nil
	}
	name, err := idna.Lookup.ToASCII(name)
	name = strings.ToLower(name)
	if err != nil || name == "" || credentialID == "" {
		return httpx.BadRequest("config.siteZone is a domain name, such as apps.example.net, and needs config.credentialId, a DNS token of the site. Send both, or both empty")
	}
	if h.dnsCreds == nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "DNS tokens are not available on this portal")
	}
	c, check, err := h.dnsCreds.CheckZone(ctx, dnsnames.Site, credentialID, name, "")
	if he := (*httpx.HTTPError)(nil); errors.As(err, &he) {
		return he
	} else if err != nil {
		return httpx.NewError(http.StatusInternalServerError, http.StatusInternalServerError, "The DNS token could not be checked").WithCause(err)
	}
	if !check.OK {
		return httpx.BadRequest("config.siteZone: " + check.Message)
	}
	z := c.Holding(name)
	cfg["siteZone"], cfg[externalservice.SiteDomainKey] = name, map[string]any{"zoneId": z.ZoneID, "name": z.Name}
	return nil
}

// holdSiteZone runs in the transaction that stores a dns-hosted provider, over a row that has the config stored (nil: a new one). For
// another site zone than that, or none, it waits for the work in all zones, which goes by the old one (dnsnames.SiteNames). It refuses to
// give up a zone while proofs of certificates stand there, since nobody could take them out any more, and keeps the token in place that
// siteZoneErr checked: a delete of it waits, and then finds the provider.
func (h *Handler) holdSiteZone(ctx context.Context, cfg, stored map[string]any) error {
	es, was := &externalservice.ExternalService{Config: cfg}, &externalservice.ExternalService{Config: stored}
	name, credentialID, zoneID, domain := es.SiteZone()
	wasName, wasCredentialID, wasZoneID, wasDomain := was.SiteZone()
	if !es.IsHostedDNS() || name == wasName && credentialID == wasCredentialID && zoneID == wasZoneID && domain == wasDomain {
		return nil
	}
	if err := h.repo.db.LockXact(ctx, dnsnames.SiteNames); err != nil {
		return err
	}
	if wasZoneID != "" && wasZoneID != zoneID {
		if proving, err := dnsnames.Proving(ctx, h.repo.c("dns_name"), dnsnames.HostedKey(wasZoneID)); err != nil {
			return err
		} else if proving {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "Certificates are being proved in the zone "+wasDomain+" at this moment, and their records there have to go first. Nothing was changed. Try again in a few minutes")
		}
	}
	if name == "" {
		return nil
	}
	if h.dnsCreds == nil {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "DNS tokens are not available on this portal")
	}
	return h.dnsCreds.Hold(ctx, dnsnames.Site, credentialID, zoneID)
}
