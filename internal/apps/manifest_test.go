package apps

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

func fixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func grantMail(t *testing.T) {
	t.Helper()
	capabilities["mail-server"] = []string{"mail"}
	t.Cleanup(func() { delete(capabilities, "mail-server") })
}

func TestManifest(t *testing.T) {
	grantMail(t)
	mail := fixture(t, "mail-server")
	if _, err := parse([]byte(mail)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ old, next, want string }{
		{"schema: 1", "schema: 2", "schema: expected 1"},
		{"schema: 1", "schema: 1\nhook: run", "field hook not found"},
		{"schema: 1", "schema: 1\nschema: 1", "duplicate key"},
		{"Mail server", "${form.domain}", "title and summary"},
		{"name: mail-server", "name: A", "name: expected"},
		{"1.2.3", "1.2", "version: expected three numbers"},
		{"1.2.3", "1.2.3-beta", "version: expected three numbers"},
		{"preview", "testing", "stability: use preview or stable"},
		{"needs: [mail]", "licences: [{name: software}]", "licences[0]"},
		{"needs: [mail]", "downloads: [https://example.org]", "downloads[0]"},
		{"[mail]", "[other]", `capability "other" is not granted to mail-server`},
		{"key: owner", "key: ../owner", "unique identifier"},
		{"key: owner", "key: login", "unique identifier"},
		{"key: owner", "key: doMain", "unique identifier"},
		{"type: email,", "type: custom,", "unknown field type"},
		{"type: email,", "type: email, typo: true,", "field typo not found"},
		{"label: Owner", `label: "${form.mode}"`, "literal label"},
		{"label: Owner", `label: Owner, once: true`, "once requires a secret"},
		{"label: Relay password", "label: Relay password, default: PRIVATE_MARKER", "secret fields cannot have a default"},
		{"for: [smtp], showIf", "showIf", "auth.for: name the roles"},
		{"for: [smtp], showIf", "for: [smtp,inbox], once: true, showIf", "once requires a secret"},
		{"for: [smtp], showIf", "for: [missing], showIf", "auth.for: unknown role"},
		{"for: [inbox]", "for: []", "login.for: name the roles"},
		{"type: rsa2048", "type: rsa4096", "generated signing.type"},
		{"options: [local, relay]", "options: []", "choice takes options"},
		{"default: local", "default: nowhere", "default: Choose"},
		{"pattern: '^[A-Z].*$'", "pattern: '['", "pattern must be"},
		{"key: mode, equals: [relay]", "key: missing, equals: [relay]", "showIf needs"},
		{"equals: [relay]", "equals: {key: value}", "showIf.equals"},
		{"admin@${form.domain}", "${form.auth}", "default must be"},
		{"admin@${form.domain}", "${app.id}@example.org", "default must be"},
		{"label: Domain", "label: Domain, advanced: true", "required advanced field needs a default"},
		{"label: Domain", `label: Domain, advanced: true, default: ""`, "required advanced field needs a default"},
		{"https://mail.${form.domain}/", "https://mail.${form.domain}/${app.id}", "finish.links"},
		{"image: debian-13", "image: debian-${app.id}", "give an image name"},
		{"type: A,", "type: A, showIf: {key: mode, equals: relay},", "certificate cannot have showIf"},
		{"type: CNAME,", "type: CNAME, showIf: {key: auth, equals: relay},", "showIf needs"},
		{"type: CNAME,", "type: CNAME, showIf: {key: mode, equals: []},", "showIf needs"},
		{"type: CNAME,", `type: CNAME, showIf: {key: mode, equals: "${app.id}"},`, "showIf.equals"},
		{"type: CNAME,", "type: CNAME, showIf: {key: mode, equals: relay, typo: true},", "field typo not found"},
		{"type: CNAME,", "type: NS, showIf: {key: mode, equals: never},", "type: use A"},
		{"Mail for ${form.domain}", "Mail for ${form.missing}", "a note needs public text"},
		{"roles:", "roles:\n  - {}\n  - {}\n  - {}", "one to four roles"},
		{"name: inbox", "name: smtp", "unique app-style name"},
		{"name: inbox", "name: project", "unique app-style name"},
		{"image: debian-13", "image: ''", "give an image name"},
		{"vcpu: 1", "vcpu: 0", "must be positive"},
		{"memoryMiB: 1024", "memoryMiB: -1", "must be positive"},
		{"diskGiB: 10", "diskGiB: 0", "must be positive"},
		{"timeoutMinutes: 15", "timeoutMinutes: 0", "use 1 to 60"},
		{"timeoutMinutes: 15", "timeoutMinutes: 61", "use 1 to 60"},
		{"public: true", "public: false", "requires a public role"},
		{"${role.smtp.publicIp}", "${role.inbox.publicIp}", "an A record pointing at it"},
		{"from: inbox", "from: smtp", "another role"},
		{"from: inbox", "from: anywhere", "another role"},
		{"from: inbox", "from: project", "only for private roles"},
		{"protocol: tcp", "protocol: icmp", "use tcp or udp"},
		{"port: 587", "port: 65536", "use 1 to 65535"},
		{"smtp.${form.domain}", "*.${form.domain}", "fixed labels"},
		{"smtp.${form.domain}", "_ACME-Challenge.${form.domain}", "outside _acme-challenge"},
		{"smtp.${form.domain}", "${form.owner}", "domain or hostname field"},
		{"smtp.${form.domain}", "${form.domain}.example.org", "fixed labels"},
		{"smtp.${form.domain}", "${form.mode}.${form.domain}", "fixed labels"},
		{"type: CNAME", "type: NS", "type: use A"},
		{"type: CNAME", "type: CAA", "type: use A"},
		{"type: CNAME", "type: A", "must point at a public role's publicIp"},
		{"${generated.signing.public}", "${generated.login.public}", "unknown placeholder"},
		{"${generated.signing.public}", "${generated.signing}", "unknown placeholder"},
		{"${generated.signing.public}", "${form.auth}", "secret or unknown placeholder"},
		{"https://mail.${form.domain}/", "javascript:alert(1)", "web URL"},
		{"password: login", "password: missing", "generated password"},
		{"${role.smtp.privateIp}", "${role.unknown.privateIp}", "finish.notes"},
		{"${role.smtp.privateIp}", "${role.smtp.privateIp", "finish.notes"},
		{"${role.smtp.privateIp}", "${form.auth}", "finish.notes"},
	} {
		changed := strings.Replace(mail, tc.old, tc.next, 1)
		_, err := parse([]byte(changed))
		if changed == mail || err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "PRIVATE_MARKER") {
			t.Errorf("changing %q: want %q, got %v", tc.old, tc.want, err)
		}
	}
	if _, err := parse([]byte(mail + "---\nschema: 1\n")); err == nil {
		t.Error("accepted second document")
	}
	if !Newer("1.10.0", "1.9.9") || Newer("2.0.0", "2.0.0") || Newer("1.0.1", "2.0.0") {
		t.Error("version order")
	}
}

func TestMailRequiresGrantAndRequest(t *testing.T) {
	mail := fixture(t, "mail-server")
	if _, err := parse([]byte(mail)); err == nil || !strings.Contains(err.Error(), "not granted") {
		t.Fatalf("without grant: %v", err)
	}
	grantMail(t)
	noRequest := strings.Replace(mail, "needs: [mail]", "", 1)
	for _, record := range []string{"MX, value: '10 example.org'", "TXT, value: 'v=SpF1 -all'", "TXT, value: ' v=DMARC1'", `TXT, value: '"v=D" "KIM1"'`, "TXT, value: 'v=STSv1'", "TXT, value: 'v=TLSRPTv1'"} {
		start, _, _ := strings.Cut(noRequest, "dns:")
		input := start + fmt.Sprintf("dns:\n  - {name: '${form.domain}', type: %s}\n", record)
		input = strings.ReplaceAll(input, "certificate: true", "certificate: false")
		if _, err := parse([]byte(input)); err == nil || !strings.Contains(err.Error(), "mail capability") {
			t.Errorf("%s: %v", record, err)
		}
	}
}
