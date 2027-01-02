package apps

import (
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/apps"
)

func TestRouter(t *testing.T) {
	m, err := parse([]byte(fixture(t, "vpn-router")))
	if err != nil {
		t.Fatal(err)
	}
	if m.CloudNameField() != "" || !slices.Equal(m.OnceKeys(""), []string{"joinKey"}) || !slices.Equal(m.OnceKeys("router"), m.OnceKeys("")) {
		t.Fatal("router needs a one-time key and no cloud name")
	}
	in := map[string]any{"network": "192.0.2.0/24"}
	values, secret, problems := m.CheckForm(in, Secrets{"joinKey": "marker"})
	if len(problems) != 0 || !maps.Equal(values, in) || secret["joinKey"] != "marker" {
		t.Fatalf("kept secret: %v", problems)
	}
	files, once := m.SecretFiles("router", secret, nil)
	if len(files) != 0 || once["joinKey"] != "marker" {
		t.Fatal("once secret not isolated")
	}
	if _, gone := m.SecretFiles("router", nil, nil); len(gone) != 0 {
		t.Fatal("absent secret materialized")
	}
	env, err := m.Env("router", Facts{Values: values})
	if err != nil || !strings.Contains(env, "FORM_NETWORK='192.0.2.0/24'") || !strings.Contains(env, "ROLE_ROUTER_PUBLIC_IP=''") || strings.Contains(env, "JOINKEY") {
		t.Fatal("router env")
	}
	if _, _, p := m.CheckForm(in, nil); len(p) != 1 || p[0].Field != "joinKey" {
		t.Error("missing join key")
	}
	if len(m.CheckChange(values, in)) != 0 {
		t.Error("no change")
	}
	in["network"] = "198.51.100.0/24"
	if p := m.CheckChange(values, in); len(p) != 1 || p[0].Field != "network" {
		t.Error("changed fixed network")
	}
	in["network"] = "not CIDR"
	in["joinKey"] = "PRIVATE_MARKER'"
	in["unknown"] = "PRIVATE_MARKER"
	if _, _, p := m.CheckForm(in, nil); len(p) != 3 || strings.Contains(fmt.Sprint(p), "PRIVATE_MARKER") {
		t.Error("expected three problems without their values")
	}
}

func TestMail(t *testing.T) {
	grantMail(t)
	m, err := parse([]byte(fixture(t, "mail-server")))
	if err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"domain": "Example.ORG.", "relay": "bad", "auth": "ignored", "admins": "a@example.org, b@example.org", "home": "https://example.org/", "site-name": "Site ${form.owner}"}
	v, s, p := m.CheckForm(in, Secrets{"auth": "old"})
	if len(p) != 0 || len(s) != 0 || v["relay"] != nil || v["auth"] != nil || v["owner"] != "admin@example.org" {
		t.Fatalf("hidden fields or defaults: %v", p)
	}
	g, err := m.Generate(Secrets{"previous": "unchanged"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if k, err := base64.StdEncoding.DecodeString(g["peer"]); err != nil || len(k) != 32 || g["token"] == "" || g["login"] == "" {
		t.Fatal("generated keys")
	}
	next, err := m.Generate(g, []string{"login"})
	if err != nil || next["login"] == g["login"] || next["previous"] != "unchanged" || next["signing"] != g["signing"] || next["peer"] != g["peer"] || next["token"] != g["token"] {
		t.Fatal("only login should rotate")
	}
	if _, err := m.Generate(g, []string{"auth"}); err == nil {
		t.Error("regenerated a form secret")
	}
	f := Facts{ID: "app-test", Reason: "install", Values: v, Generated: g, Roles: map[string]RoleFacts{"smtp": {PrivateIP: "192.0.2.1", PrivateGateway: "192.0.2.254", PublicIP: "198.51.100.1"}, "inbox": {PublicIP: "198.51.100.2"}}}
	v["auth"], v["relay"] = "ignored", "ignored.example.org" // stale input cannot become visible
	env, err := m.Env("smtp", f)
	if err != nil || strings.Contains(env, "ignored") || strings.Contains(env, "FORM_NOTICE") || strings.Contains(env, g["login"]) {
		t.Fatal("env exposed hidden or secret fields")
	}
	for _, line := range []string{"APP_ID='app-test'", "APP_ROLE='smtp'", "APP_NAME='mail-server'", "APP_VERSION='1.2.3'", "APP_REASON='install'", "FORM_SITE_NAME='Site ${form.owner}'", "FORM_MODE='local'", "FORM_OWNER='admin@example.org'", "FORM_ADMINS='a@example.org,b@example.org'", "FORM_QUOTA='10'", "FORM_ARCHIVE='false'", "FORM_HOME='https://example.org/'", "FORM_DOMAIN='example.org'", "ROLE_SMTP_PRIVATE_IP='192.0.2.1'", "ROLE_SMTP_PRIVATE_GATEWAY='192.0.2.254'", "ROLE_INBOX_PUBLIC_IP='198.51.100.2'"} {
		if !strings.Contains(env, line+"\n") {
			t.Errorf("missing %s", line)
		}
	}
	if m.CloudNameField() != "" || !slices.Equal(m.CertificateNames("smtp", v), []string{"smtp.example.org"}) || !slices.Equal(m.CertificateNames("inbox", v), []string{"mail.example.org"}) {
		t.Fatal("role certificate names")
	}
	dns, err := m.DNS(f)
	if err != nil || len(dns) != 5 || dns[0].Values[0] != "198.51.100.1" || dns[3].Type != "MX" {
		t.Fatalf("mail DNS: %v", err)
	}
	der, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(dns[4].Values[0], "v=DKIM1; k=rsa; p="))
	if err != nil {
		t.Fatal("expected base64 public key")
	}
	key, err := x509.ParsePKIXPublicKey(der)
	if err != nil || key.(*rsa.PublicKey).N.BitLen() != 2048 {
		t.Fatal("expected RSA public key")
	}
	links, logins, notes := m.Finish(f)
	if !slices.Equal(links, []Link{{"Inbox", "https://mail.example.org/"}}) || !slices.Equal(logins, []Login{{"User", "admin@example.org", "login"}}) || !slices.Equal(notes, []string{"Mail for example.org on 192.0.2.1"}) {
		t.Error("finish should use the generated key name, not its value")
	}
	in["mode"], in["relay"] = "relay", "other.example.org"
	v, s, p = m.CheckForm(in, nil)
	if len(p) != 0 || v["relay"] != "other.example.org" || s["auth"] != "ignored" {
		t.Fatal("showIf did not restore visible fields")
	}
	smtp, _ := m.SecretFiles("smtp", s, g)
	inbox, _ := m.SecretFiles("inbox", s, g)
	if !maps.Equal(smtp, map[string]string{"auth": s["auth"], "peer": g["peer"], "signing": g["signing"]}) || !maps.Equal(inbox, map[string]string{"peer": g["peer"], "token": g["token"], "login": g["login"]}) {
		t.Error("secret delivered to wrong role")
	}
}

func TestMailApp(t *testing.T) {
	manifest, err := appfiles.FS.ReadFile("mail/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parse([]byte(strings.Replace(string(manifest), "name: mail\n", "name: other\n", 1))); err == nil || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("mail under another name: %v", err)
	}
	m, err := parse(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if m.Stability != "preview" || len(m.Roles) != 2 || m.Roles[0].Name != "mailbox" || m.Roles[1].Name != "gateway" {
		t.Fatal("expected the preview mail app with the mailbox installed before the gateway")
	}
	for _, field := range m.Form {
		advanced := slices.Contains([]string{"mxHost", "webHost", "dmarc", "accept", "subscriptionKey"}, field.Key)
		if field.Advanced != advanced {
			t.Errorf("wrong advanced setting on %s", field.Key)
		}
	}
	if _, _, p := m.CheckForm(map[string]any{"domain": "example.org", "mailbox": "a'b"}, nil); len(p) != 1 || p[0].Field != "mailbox" {
		t.Error("mailbox with quote accepted")
	}
	in := map[string]any{"domain": "example.org", "mailbox": "admin"}
	values, _, p := m.CheckForm(in, nil)
	if len(p) != 0 || values["mxHost"] != "mx.example.org" || values["webHost"] != "mail.example.org" || m.CloudNameField() != "" {
		t.Fatalf("mail defaults: %v", p)
	}
	if !slices.Equal(m.CertificateNames("gateway", values), []string{"mx.example.org"}) || !slices.Equal(m.CertificateNames("mailbox", values), []string{"mail.example.org"}) {
		t.Fatal("wrong certificate names")
	}
	generated, err := m.Generate(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := Facts{Values: values, Generated: generated, Roles: map[string]RoleFacts{"gateway": {PublicIP: "192.0.2.1"}, "mailbox": {PublicIP: "192.0.2.2"}}}
	if _, err := m.DNS(f); err == nil {
		t.Fatal("rendered a DKIM selector without an app id")
	}
	public := publicKey(generated["dkim"])
	if public == "" {
		t.Fatal("missing public key")
	}
	check := func(id, sender string) {
		t.Helper()
		f.ID = id
		records, err := m.DNS(f)
		if err != nil || len(records) != 6 {
			t.Fatalf("expected six records: %v", err)
		}
		if records[2].FQDN != "example.org" || !slices.Equal(records[2].Values, []string{"v=spf1 " + sender + " ~all"}) {
			t.Error("wrong SPF line")
		}
		if records[3].FQDN != "pxc"+id+"._domainkey.example.org" || !slices.Equal(records[3].Values, []string{"v=DKIM1; k=rsa; p=" + public}) {
			t.Error("wrong DKIM selector or key")
		}
	}
	check("123456abcdef", "ip4:192.0.2.1")
	in["outgoing"], in["relayHost"], in["relayUser"], in["relaySpf"] = "relay", "relay.example.org", "user", "include:relay.example.org"
	if _, _, p := m.CheckForm(in, nil); len(p) != 1 || p[0].Field != "relayPassword" {
		t.Error("expected relay password requirement")
	}
	in["relayPassword"], in["subscriptionKey"] = "relay-secret", "subscription"
	values, secrets, p := m.CheckForm(in, nil)
	if len(p) != 0 || values["relayPort"] != "587" {
		t.Fatalf("relay: %v", p)
	}
	f.Values = values
	check("123456abcdee", "include:relay.example.org")
	gateway, _ := m.SecretFiles("gateway", secrets, generated)
	mailbox, _ := m.SecretFiles("mailbox", secrets, generated)
	if !maps.Equal(gateway, Secrets{"subscriptionKey": "subscription"}) || mailbox["subscriptionKey"] != "" || mailbox["relayPassword"] != "relay-secret" || len(mailbox) != 4 {
		t.Error("secrets sent to wrong role")
	}
	in["relayPort"] = "465"
	if _, _, p := m.CheckForm(in, nil); len(p) != 1 || p[0].Field != "relayPort" {
		t.Error("accepted a relay without STARTTLS")
	}
}

func TestConditionalRecords(t *testing.T) {
	catalog, err := Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	m := catalog["mail"].Manifest
	m.Records = []Record{
		{Name: "${form.domain}", Type: "TXT", Value: "v=spf1 -all"},
		{Name: "${form.domain}", Type: "TXT", Value: `"v=Sp" "F1 mx -all"`, ShowIf: &ShowIf{Key: "outgoing", Equals: []any{"relay"}}},
		{Name: "other.${form.domain}", Type: "TXT", Value: "v=spf1 mx -all"},
		{Name: "${form.domain}", Type: "TXT", Value: "id=${app.id}"},
	}
	f := Facts{ID: "abcdef012345", Values: map[string]any{"domain": "example.org", "outgoing": "direct"}}
	if records, err := m.DNS(f); err != nil || len(records) != 3 || records[2].Values[0] != "id="+f.ID {
		t.Fatalf("conditional records: %v", err)
	}
	f.Values["outgoing"] = "relay"
	if _, err := m.DNS(f); err == nil || !strings.Contains(err.Error(), "dns[1]") || !strings.Contains(err.Error(), "example.org") {
		t.Fatalf("expected duplicate SPF error naming the record: %v", err)
	}
	m.Records = []Record{{Name: "${form.domain}", Type: "A", Value: "${role.gateway.publicIp}", ShowIf: &ShowIf{Key: "outgoing", Equals: "direct"}}}
	if len(m.CertificateNames("gateway", f.Values)) != 0 {
		t.Error("hidden A record used for certificate")
	}
}

func TestNumberFieldsStayDecimal(t *testing.T) {
	m, err := parse([]byte(`schema: 1
name: sizes
version: 1.0.0
title: Sizes
summary: Show the chosen size.
stability: preview
form:
  - {key: size, type: number, label: Size, default: 1000000, pattern: '^[0-9]+$'}
  - {key: host, type: hostname, label: Host, default: 'n${form.size}.example.org', showIf: {key: size, equals: 1000000.0}}
roles:
  - {name: server, image: debian-13, size: {vcpu: 1, memoryMiB: 1024, diskGiB: 10}, timeoutMinutes: 15}
dns: [{name: '${form.host}', type: TXT, value: '${form.size}'}]
finish: {links: [{label: Size, url: 'https://${form.host}/${form.size}'}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{`{"size":1000000}`, `{"size":"1000000"}`, `{}`} {
		var in map[string]any
		if err := json.Unmarshal([]byte(input), &in); err != nil {
			t.Fatal(err)
		}
		values, _, problems := m.CheckForm(in, nil)
		if len(problems) != 0 || values["host"] != "n1000000.example.org" {
			t.Errorf("%s: got %v, problems %v", input, values, problems)
			continue
		}
		f := Facts{Values: values}
		env, err := m.Env("server", f)
		if err != nil || !strings.Contains(env, "FORM_SIZE='1000000'\n") {
			t.Errorf("%s: env %q, %v", input, env, err)
		}
		dns, err := m.DNS(f)
		if err != nil || len(dns) != 1 || !slices.Equal(dns[0].Values, []string{"1000000"}) {
			t.Errorf("%s: DNS %v, %v", input, dns, err)
		}
		if links, _, _ := m.Finish(f); len(links) != 1 || links[0].URL != "https://n1000000.example.org/1000000" {
			t.Errorf("%s: links %v", input, links)
		}
	}
}

func TestDefaultsUseRunFactsOnlyWhenOmitted(t *testing.T) {
	m := Manifest{Roles: []Role{{Name: "server"}}, Form: []Field{{Key: "target", Type: "text", Required: true, Default: "${role.server.privateIp}:443"}}}
	for _, tc := range []struct {
		in   map[string]any
		want string
	}{
		{nil, "192.0.2.1:443"},
		{map[string]any{"target": "${role.server.privateIp}"}, "${role.server.privateIp}"},
	} {
		v, _, p := m.CheckForm(tc.in, nil)
		env, err := m.Env("server", Facts{Values: v, Roles: map[string]RoleFacts{"server": {PrivateIP: "192.0.2.1"}}})
		if len(p) != 0 || err != nil || !strings.Contains(env, "FORM_TARGET='"+tc.want+"'") {
			t.Errorf("unexpected default: %v, %v", p, err)
		}
	}
}

func TestInputBoundaries(t *testing.T) {
	m := Manifest{Roles: []Role{{Name: "server"}}}
	for kind, bad := range map[string]string{"text": "pattern", "secret": "pattern", "number": "NaN", "boolean": "1", "choice": "other", "email": "bad", "emails": "a@example.org,bad", "domain": "co.uk", "hostname": "*.example.org", "url": "javascript:alert(1)", "cidr": "192.0.2.0/33"} {
		field := Field{Key: "input", Type: kind, Options: []string{"yes"}}
		if kind == "text" || kind == "secret" {
			field.Pattern = "^ok"
		}
		m.Form = []Field{field}
		for _, s := range []string{bad, "ok'", "ok\\", "ok\n", "ok\u0085"} {
			in := map[string]any{"input": s}
			if _, _, p := m.CheckForm(in, nil); len(p) != 1 || p[0].Field != "input" {
				t.Errorf("%s: invalid value accepted", kind)
			}
			if kind != "secret" && s != bad {
				if env, err := m.Env("server", Facts{Values: in}); err == nil || env != "" {
					t.Errorf("%s: unsafe env", kind)
				}
			}
		}
	}
}

func TestDNSAfterReplacement(t *testing.T) {
	catalog, err := Load(appfiles.FS)
	if err != nil {
		t.Fatal(err)
	}
	m := catalog["web-server"].Manifest
	f := Facts{Values: map[string]any{"hostname": "www.lab.test"}, Roles: map[string]RoleFacts{"server": {PublicIP: "192.0.2.1"}}}
	if _, _, p := m.CheckForm(f.Values, nil); len(p) > 0 {
		t.Fatal(p)
	}
	if wants, err := m.DNS(f); err != nil || len(wants) != 1 || wants[0].FQDN != "www.lab.test" {
		t.Fatalf("site: %v", err)
	}
	for _, name := range []string{"*.example.org", "_acme-challenge.example.org", "example.org. other.org", "example.org\nother.org", "example.org/other.org", "com"} {
		f.Values["hostname"] = name
		if _, err := m.DNS(f); err == nil {
			t.Errorf("accepted name %q", name)
		}
	}
	f.Values["hostname"] = "example.org"
	m.Form = append(m.Form, Field{Key: "value", Type: "text", Label: "Record"})
	m.Records = append(m.Records, Record{Name: "${form.hostname}", Type: "TXT", Value: "${form.value}"})
	if err := m.validate(); err != nil {
		t.Fatal(err)
	}
	f.Values["value"] = " v=SPF1 -all"
	if _, err := m.DNS(f); err == nil {
		t.Error("rendered policy without grant")
	}
}
