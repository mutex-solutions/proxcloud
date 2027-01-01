package sso

import (
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestEntraTenant(t *testing.T) {
	const tenant, other, ms, doc = "aaaaaaaa-0000-4000-8000-00000000000a", "bbbbbbbb-0000-4000-8000-00000000000b",
		"https://login.microsoftonline.com/", "/v2.0/.well-known/openid-configuration"
	const issuer = ms + tenant + "/v2.0"
	for _, c := range []struct {
		name, discovery, issuer string
		ok, dev                 bool // found without and with the development switch
	}{
		{"tenant id", ms + tenant + doc, issuer, true, true},
		{"tenant id in upper case", ms + strings.ToUpper(tenant) + doc, ms + strings.ToUpper(tenant) + "/v2.0", true, true},
		{"domain of the tenant", ms + "acme.onmicrosoft.com" + doc, issuer, true, true},
		{"common", ms + "common" + doc, ms + "{tenantid}/v2.0", false, false},
		{"organizations", ms + "organizations" + doc, ms + "{tenantid}/v2.0", false, false},
		{"common with the issuer of a tenant", ms + "common" + doc, issuer, false, false},
		{"consumers", ms + "consumers" + doc, ms + httpx.EntraPersonalTenant + "/v2.0", false, false},
		{"tenant of personal accounts", ms + httpx.EntraPersonalTenant + doc, ms + httpx.EntraPersonalTenant + "/v2.0", false, false},
		{"another tenant in the issuer", ms + other + doc, issuer, false, false},
		{"a domain in the issuer", ms + "acme.onmicrosoft.com" + doc, ms + "acme.onmicrosoft.com/v2.0", false, false},
		{"query", ms + tenant + doc + "?appid=1", issuer, false, false},
		{"query before the path", ms + "?" + tenant + doc, issuer, false, false},
		{"user", "https://user@login.microsoftonline.com/" + tenant + doc, issuer, false, false},
		{"version 1", ms + tenant + "/.well-known/openid-configuration", "https://sts.windows.net/" + tenant + "/", false, false},
		{"another document", ms + tenant + "/v2.0/", issuer, false, false},
		{"no issuer", ms + tenant + doc, "", false, false},
		{"http", "http://login.microsoftonline.com/" + tenant + doc, issuer, false, true},
		{"port", "https://login.microsoftonline.com:8443/" + tenant + doc, issuer, false, true},
		{"a host that only starts the same", "https://login.microsoftonline.com.evil.test/" + tenant + doc, issuer, false, true},
		{"another host in the issuer", ms + tenant + doc, "https://login.microsoftonline.com.evil.test/" + tenant + "/v2.0", false, true},
		{"a provider for development", "http://idp:8080/" + tenant + doc, "http://idp:8080/" + tenant + "/v2.0", false, true},
	} {
		for _, dev := range []bool{false, true} {
			want := c.ok
			if dev {
				want = c.dev
			}
			got, ok := entraTenant(c.discovery, c.issuer, dev)
			if ok != want || ok && got != tenant || !ok && got != "" {
				t.Errorf("%s, development %v: %q %v, want %v", c.name, dev, got, ok, want)
			}
		}
	}

	s := &Service{}
	p := Provider{Protocol: protoOIDC, DiscoveryURL: ms + tenant + doc, Issuer: issuer}
	if got, ok := s.guestTenant(&p); !ok || got != tenant {
		t.Errorf("OIDC provider: %q %v", got, ok)
	}
	p.Protocol = protoSAML
	if _, ok := s.guestTenant(&p); ok {
		t.Error("a SAML provider has guests")
	}
}
