package sso

import (
	"regexp"
	"strings"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var (
	entraIssuer    = regexp.MustCompile(`^https://login\.microsoftonline\.com/([0-9A-Za-z.-]+)/v2\.0$`)
	entraIssuerDev = regexp.MustCompile(`^https?://[^/?#@\s]+/([0-9A-Za-z.-]+)/v2\.0$`)
)

// entraTenant finds the one Microsoft Entra tenant that an OIDC provider stands for: the GUID of its issuer. The
// discovery URL names the same GUID or a domain of the tenant; common, organizations and consumers stand for no single
// tenant. allowInternal (development) takes the same paths on another scheme and host.
func entraTenant(discoveryURL, issuer string, allowInternal bool) (tenant string, ok bool) {
	form := entraIssuer
	if allowInternal {
		form = entraIssuerDev
	}
	base, found := strings.CutSuffix(discoveryURL, "/.well-known/openid-configuration")
	from, by := form.FindStringSubmatch(base), form.FindStringSubmatch(issuer)
	if !found || from == nil || by == nil {
		return "", false
	}
	tenant = httpx.EntraGUID(by[1])
	if tenant == "" || tenant == httpx.EntraPersonalTenant {
		return "", false
	}
	if httpx.EntraGUID(from[1]) != tenant && !strings.Contains(from[1], ".") { // a GUID has no dot, a domain has one
		return "", false
	}
	return tenant, true
}

// guestTenant is the Entra tenant whose guests the provider can vouch for.
func (s *Service) guestTenant(p *Provider) (string, bool) {
	if p.Protocol != protoOIDC {
		return "", false
	}
	return entraTenant(p.DiscoveryURL, p.Issuer, s.opt.AllowInternal)
}
