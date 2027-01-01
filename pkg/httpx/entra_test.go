package httpx

import (
	"strings"
	"testing"
)

func TestNewEntraClaims(t *testing.T) {
	const tenant, object, home = "aaaaaaaa-0000-4000-8000-00000000000a", "bbbbbbbb-0000-4000-8000-00000000000b", "cccccccc-0000-4000-8000-00000000000c"
	if c := NewEntraClaims("", "", "https://sts.windows.net/"+home+"/", "a@b.test", true); c != nil {
		t.Errorf("neither tenant nor object: %+v", c)
	}
	got := NewEntraClaims(strings.ToUpper(tenant), strings.ToUpper(object), "https://sts.windows.net/"+home+"/", "Kate@Partner.test", true)
	if want := (EntraClaims{Tenant: tenant, Object: object, Home: home, Email: "Kate@Partner.test", EmailOwner: true}); got == nil || *got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for _, id := range []string{"x", "x" + tenant, tenant + "\n", "{" + tenant + "}", "urn:uuid:" + tenant, strings.ReplaceAll(tenant, "-", "")} {
		if c := NewEntraClaims(id, object, "", "", nil); c == nil || c.Tenant != "" || c.Object != object {
			t.Errorf("tenant %q: %+v", id, c)
		}
		if c := NewEntraClaims(tenant, id, "", "", nil); c == nil || c.Object != "" || c.Tenant != tenant {
			t.Errorf("object %q: %+v", id, c)
		}
	}
	for idp, want := range map[string]string{
		"https://sts.windows.net/" + home + "/":                                home,
		"https://sts.windows.net/" + home:                                      home,
		"https://sts.windows.net/" + strings.ToUpper(home) + "/":               home,
		"https://login.microsoftonline.com/" + home + "/v2.0":                  home,
		"https://login.microsoftonline.com/" + home + "/v2.0/":                 home,
		"https://login.microsoftonline.com/" + strings.ToUpper(home) + "/v2.0": home,
		"":                          "",
		"live.com":                  "",
		"google.com":                "",
		"mail":                      "",
		home:                        "",
		"https://saml.partner.test": "",
		"https://sts.windows.net/" + EntraPersonalTenant + "/":               "",
		"https://login.microsoftonline.com/" + EntraPersonalTenant + "/v2.0": "",
		"https://login.microsoftonline.com/" + home:                          "",
		"https://login.microsoftonline.com/common/v2.0":                      "",
		"http://sts.windows.net/" + home + "/":                               "",
		"https://sts.windows.net/" + home + "/x":                             "",
		"https://sts.windows.net/" + home + "//":                             "",
		"https://sts.windows.net.evil.test/" + home + "/":                    "",
		"https://evil.test/https://sts.windows.net/" + home + "/":            "",
		"https://saml.partner.test/?from=https://sts.windows.net/" + home:    "",
		"https://sts.windows.net/" + home + "/\n":                            "",
	} {
		if c := NewEntraClaims(tenant, object, idp, "", nil); c.Home != want {
			t.Errorf("idp %q: home %q, want %q", idp, c.Home, want)
		}
	}
	for _, c := range []struct {
		edov any
		want bool
	}{{true, true}, {"true", true}, {"1", true}, {false, false}, {"false", false}, {"0", false}, {"", false}, {nil, false}, {[]any{true}, false}} {
		if got := NewEntraClaims(tenant, object, "", "", c.edov); got.EmailOwner != c.want {
			t.Errorf("edov %#v: %v", c.edov, got.EmailOwner)
		}
	}
}
