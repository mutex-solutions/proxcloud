package project

import (
	"maps"
	"slices"
	"strings"
	"testing"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
)

// The form's own rules and those between its fields together are what a check, a create and a change of settings ask.
func TestVPNSignInProblems(t *testing.T) {
	catalog, err := apps.Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	m := &catalog["vpn-headscale"].Manifest
	with := func(signIn string, more map[string]any) map[string]any {
		in := map[string]any{"hostname": "vpn.example.org", "networks": []any{"n"}, "adminEmail": "owner@example.org", "signIn": signIn,
			"clientId": "client", "clientSecret": "CANARY", "people": "a@example.org,B@example.org"}
		switch signIn {
		case "none":
			in = map[string]any{"hostname": "vpn.example.org", "networks": []any{"n"}, "adminEmail": "owner@example.org"}
		case "microsoft":
			in["tenant"] = "0f0e0d0c-0b0a-4908-8706-050403020100"
		case "oidc":
			in["issuer"] = "https://id.example.com/realms/main"
		}
		maps.Copy(in, more)
		return in
	}
	issuer := func(s string) map[string]any { return with("oidc", map[string]any{"issuer": s}) }
	domain := map[string]any{"who": "domain", "mailDomain": "example.org"}
	for name, tt := range map[string]struct {
		in   map[string]any
		want string // the field refused
	}{
		"none":                      {with("none", nil), ""},
		"google":                    {with("google", map[string]any{"hostedDomain": "example.org"}), ""},
		"google, a domain":          {with("google", domain), ""},
		"github":                    {with("github", map[string]any{"githubOrg": "an-org"}), ""},
		"microsoft":                 {with("microsoft", nil), ""},
		"oidc":                      {with("oidc", nil), ""},
		"oidc, port 443":            {issuer("https://id.example.com:443/"), ""},
		"an empty list":             {with("google", map[string]any{"people": ""}), "people"},
		"no address":                {with("google", map[string]any{"people": "a@example.org,,"}), "people"},
		"no domain":                 {with("google", map[string]any{"who": "domain"}), "mailDomain"},
		"everybody":                 {with("google", map[string]any{"who": "all"}), "who"},
		"too many people":           {with("google", map[string]any{"people": strings.TrimSuffix(strings.Repeat("a@example.org,", 201), ",")}), "people"},
		"no secret":                 {with("google", map[string]any{"clientSecret": ""}), "clientSecret"},
		"a client ID with a space":  {with("google", map[string]any{"clientId": "a b"}), "clientId"},
		"github, a path":            {with("github", map[string]any{"githubOrg": "a/b"}), "githubOrg"},
		"any tenant":                {with("microsoft", map[string]any{"tenant": "common"}), "tenant"},
		"a tenant by name":          {with("microsoft", map[string]any{"tenant": "example.org"}), "tenant"},
		"no tenant":                 {with("microsoft", map[string]any{"tenant": ""}), "tenant"},
		"microsoft, a domain":       {with("microsoft", domain), "who"},
		"microsoft, a guest":        {with("microsoft", map[string]any{"people": "x_example.com#EXT#@example.org"}), "people"},
		"HTTP":                      {issuer("http://id.example.com"), "issuer"},
		"a private address":         {issuer("https://10.1.0.5/"), "issuer"},
		"a public address":          {issuer("https://[2001:db8::1]/"), "issuer"},
		"a name without a suffix":   {issuer("https://keycloak/"), "issuer"},
		"another port":              {issuer("https://id.example.com:8443/"), "issuer"},
		"credentials":               {issuer("https://u:p@id.example.com/"), "issuer"},
		"a query":                   {issuer("https://id.example.com/?a=b"), "issuer"},
		"a fragment":                {issuer("https://id.example.com/#a"), "issuer"},
		"an empty query":            {issuer("https://id.example.com/?"), "issuer"},
		"itself":                    {issuer("https://vpn.example.org/dex"), "issuer"},
		"never asked again":         {with("none", map[string]any{"expiryDays": 366}), "expiryDays"},
		"asked again after no time": {with("none", map[string]any{"expiryDays": 0}), "expiryDays"},
	} {
		values, _, problems := m.CheckForm(tt.in, nil)
		problems = append(problems, vpnSignInProblems(values)...)
		if (tt.want == "") != (len(problems) == 0) || tt.want != "" && !slices.ContainsFunc(problems, func(p apps.Problem) bool { return p.Field == tt.want }) {
			t.Errorf("%s: %+v, want %q", name, problems, tt.want)
		}
		for _, p := range problems {
			if strings.Contains(p.Message, "CANARY") {
				t.Errorf("%s: a secret in the answer", name)
			}
		}
	}
}
