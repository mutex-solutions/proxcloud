//go:build integration && guest && mail

package integration

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/smtp"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
)

// Mailu's login page takes no address under .test.
const (
	mailDomain = "shop.example.com"
	mailAdmin  = "admin@" + mailDomain
	mailOther  = "someone@outside.test"
	mailWeb    = "mail." + mailDomain
)

// mailOldRedis is 8.0.6-bookworm. It plays the image of an earlier version, or one of the customer's own.
const mailOldRedis = "redis@sha256:ae471bdc20de180beed36e347d170ec0bdf8faa327959ea1f24692f22b05b955"

// mailbox is a mailbox server. The test process plays the gateway on the private network.
// It plays the users on the public one, and so has another address there.
type mailbox struct {
	*mailGuest
	t   *testing.T
	ctx context.Context
	// secrets has every secret that the server ever got, with its name. One that was replaced stays.
	secrets map[string]string
}

// bigMail is larger than the small quota of a test.
var bigMail = strings.Repeat("A line of a mail that fills the mailbox.\r\n", 100)

// prepare runs in the server, which has no apply behind it yet.
func startMailbox(t *testing.T, s mailSetup, dir fs.FS, prepare string, names ...string) *mailbox {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	t.Cleanup(cancel)
	s.Role = "mailbox"
	if s.Values == nil {
		s.Values = map[string]any{}
	}
	s.Values["domain"] = mailDomain
	m := &mailbox{mailGuest: startMailRole(t, s, dir), t: t, ctx: ctx, secrets: map[string]string{}}
	for i := range names {
		names[i] = strings.ReplaceAll(names[i], "GATEWAY", m.PrivateGateway)
	}
	m.Names(ctx, names...)
	m.run(ctx, prepare)
	return m
}

// script runs a script as the portal does, through /bin/sh.
func (m *mailbox) script(name string, limit time.Duration) (int, string) {
	return m.Exec(m.ctx, fmt.Sprintf("exec timeout %.0f /bin/sh /opt/proxcloud-app/current/mailbox/%s", limit.Seconds(), name))
}

// watched runs apply and says where a secret was seen: in a command line or in the output.
func (m *mailbox) watched(reason string) (code int, log string, leaks []string) {
	m.t.Helper()
	m.Reason = reason
	m.push(m.ctx)
	for key, secret := range m.Generated {
		for line := range strings.Lines(secret) {
			if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "-----") {
				m.secrets[line] = key
			}
		}
	}
	for key, secret := range m.Secrets {
		m.secrets[secret] = key
	}
	stop := m.Argv(m.ctx)
	code, log = m.script("apply", 12*time.Minute)
	seen := stop()
	for secret, key := range m.secrets {
		if seen(secret) {
			leaks = append(leaks, key+" in a command line")
		}
		if strings.Contains(log, secret) {
			leaks = append(leaks, key+" in the output")
		}
	}
	slices.Sort(leaks)
	return code, log, slices.Compact(leaks)
}

func (m *mailbox) apply(reason string) {
	m.t.Helper()
	code, log, leaks := m.watched(reason)
	if len(leaks) != 0 {
		m.t.Errorf("apply (%s): %v", reason, leaks)
	}
	if code != 0 {
		m.t.Fatalf("apply (%s): exit %d\n%s\n%s", reason, code, m.clean(log), m.state())
	}
}

// clean makes a text fit for the log of a test: its end, without the secrets.
func (m *mailbox) clean(text string) string {
	for secret := range m.secrets {
		text = strings.ReplaceAll(text, secret, "[secret]")
	}
	return text[max(0, len(text)-5000):]
}

func (m *mailbox) state() string {
	_, out := m.Exec(m.ctx, `cd /mailu && docker compose ps -a --format '{{.Service}} {{.Status}}'; docker compose logs --tail 6 2>&1`)
	return m.clean(out)
}

func (m *mailbox) healthy() {
	m.t.Helper()
	if code, out := m.script("health", 20*time.Second); code != 0 {
		m.t.Fatalf("health: exit %d %s\n%s", code, m.clean(out), m.state())
	}
}

func (m *mailbox) hasImage(image string) bool {
	code, _ := m.Exec(m.ctx, "docker image inspect "+image)
	return code == 0
}

// mailboxFiles are the files of the role with one text replaced in each of the named ones.
func mailboxFiles(t *testing.T, replace map[string][2]string) fstest.MapFS {
	t.Helper()
	dir := fstest.MapFS{}
	files, err := os.ReadDir(mailDir + "/mailbox")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(mailDir + "/mailbox/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		text := string(raw)
		if r, ok := replace[f.Name()]; ok {
			if text = strings.Replace(text, r[0], r[1], 1); text == string(raw) {
				t.Fatalf("nothing to replace in %s", f.Name())
			}
		}
		dir[f.Name()] = &fstest.MapFile{Data: []byte(text)}
	}
	return dir
}

// route sends what the guest's containers send to a port of the gateway to a sink, which
// so needs no port below 1024 of the machine that runs the test.
func (m *mailbox) route(port int, s *smtpSink) {
	m.t.Helper()
	rule := fmt.Sprintf("PREROUTING -t nat -d %s -p tcp --dport %d -j DNAT --to-destination", m.PrivateGateway, port)
	m.run(m.ctx, fmt.Sprintf("iptables -t nat -S PREROUTING | grep -- '--dport %d ' | grep DNAT | sed 's/^-A/-D/' | xargs -r -L1 iptables -t nat; iptables -I %s %s", port, rule, s.Addr))
}

func (m *mailbox) sink() *smtpSink {
	return newSMTPSink(m.t, net.JoinHostPort(m.PrivateGateway, "0"))
}

func (m *mailbox) tls() *tls.Config {
	roots := x509.NewCertPool()
	roots.AddCert(m.ca)
	return &tls.Config{RootCAs: roots, ServerName: mailWeb, MinVersion: tls.VersionTLS12}
}

func (m *mailbox) serial(port string) string {
	m.t.Helper()
	c, err := tls.Dial("tcp", net.JoinHostPort(m.PublicIP, port), m.tls())
	if err != nil {
		m.t.Fatal(err)
	}
	defer c.Close()
	return c.ConnectionState().PeerCertificates[0].SerialNumber.String()
}

// imap runs commands after a login and answers everything the server said.
func (m *mailbox) imap(user, password string, commands ...string) (string, error) {
	c, err := tls.Dial("tcp", net.JoinHostPort(m.PublicIP, "993"), m.tls())
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(time.Minute))
	r := bufio.NewReader(c)
	var all strings.Builder
	for i, command := range append([]string{fmt.Sprintf("LOGIN %q %q", user, password)}, commands...) {
		tag := fmt.Sprintf("t%d", i)
		command, literal, _ := strings.Cut(command, "\n")
		fmt.Fprintf(c, "%s %s\r\n", tag, command)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return all.String(), err
			}
			all.WriteString(line)
			if strings.HasPrefix(line, "+ ") && literal != "" {
				fmt.Fprintf(c, "%s\r\n", literal)
			}
			if rest, ok := strings.CutPrefix(line, tag+" "); ok {
				if !strings.HasPrefix(rest, "OK") {
					return all.String(), fmt.Errorf("IMAP: %s", strings.TrimSpace(rest))
				}
				break
			}
		}
	}
	return all.String(), nil
}

// waitMail waits until a mail with this subject is in the folder and answers its text.
func (m *mailbox) waitMail(password, folder, subject string) string {
	m.t.Helper()
	var last string
	for end := time.Now().Add(45 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		out, err := m.imap(mailAdmin, password, "SELECT "+folder, "UID SEARCH SUBJECT "+subject)
		last = fmt.Sprint(out, err)
		if hit := regexp.MustCompile(`\* SEARCH (\d+)`).FindStringSubmatch(out); err == nil && hit != nil {
			out, err = m.imap(mailAdmin, password, "SELECT "+folder, "UID FETCH "+hit[1]+" BODY.PEEK[]")
			if err != nil {
				m.t.Fatal(err)
			}
			return out
		}
	}
	m.t.Fatalf("mail %s is not in %s: %s\n%s", subject, folder, last, m.state())
	return ""
}

// web logs in as a browser does and says whether Roundcube opened.
func (m *mailbox) web(password string) bool {
	m.t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: m.tls(),
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, net.JoinHostPort(m.PublicIP, "443"))
		}}}
	page := func(r *http.Response, err error) string {
		m.t.Helper()
		if err != nil {
			m.t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return string(b)
	}
	out := page(c.PostForm("https://"+mailWeb+"/sso/login?url=/webmail/", url.Values{"email": {mailAdmin}, "pw": {password}, "submitAdmin": {"Sign in"}}))
	return strings.Contains(out, "rcmail") && strings.Contains(out, "task-mail")
}

// send gives a mail to the gateway's side (password empty) or sends it as a user.
func (m *mailbox) send(password, from, to, message string) error {
	var c *smtp.Client
	var err error
	if password == "" {
		c, err = smtp.Dial(net.JoinHostPort(m.PrivateIP, "25"))
	} else {
		var conn net.Conn
		if conn, err = tls.Dial("tcp", net.JoinHostPort(m.PublicIP, "465"), m.tls()); err == nil {
			c, err = smtp.NewClient(conn, mailWeb)
		}
	}
	if err != nil {
		return err
	}
	defer c.Close()
	if password != "" {
		if err := c.Auth(smtp.PlainAuth("", mailAdmin, password, mailWeb)); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := io.WriteString(w, message); err != nil {
		return err
	}
	return w.Close()
}

func mailText(from, to, subject, header, body string) string {
	return fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@outside.test>\r\nMIME-Version: 1.0\r\n%s\r\n%s\r\n",
		from, to, subject, time.Now().Format(time.RFC1123Z), subject, header, body)
}

func mailFile(from, subject, name, content string) string {
	const edge = "edge-of-a-part"
	return mailText(from, mailAdmin, subject, "Content-Type: multipart/mixed; boundary="+edge+"\r\n",
		"--"+edge+"\r\nContent-Type: text/plain\r\n\r\nSee the file.\r\n--"+edge+
			"\r\nContent-Type: application/octet-stream; name="+name+"\r\nContent-Disposition: attachment; filename="+name+"\r\n\r\n"+content+"\r\n--"+edge+"--")
}

// This SYLK macro opens a file, not a program: it tests the mailbox macro filter,
// not the gateway's virus rule. The macro filter skips files below 500 bytes.
var mailMacro = "ID;P\r\nO;E\r\nNN;NAuto_open;ER101C1;KOut Flank;F\r\nC;X1;Y101;K0;EFOPEN(\"report.txt\",3)\r\nC;X1;Y102;K0;EHALT()\r\n" +
	strings.Repeat("C;X2;Y1;K1\r\n", 60) + "E"

func (m *mailbox) waitSink(s *smtpSink, subject string) string {
	m.t.Helper()
	for end := time.Now().Add(60 * time.Second); time.Now().Before(end); time.Sleep(time.Second) {
		for _, message := range s.Messages() {
			if strings.Contains(message, "Subject: "+subject+"\r\n") {
				return message
			}
		}
	}
	m.t.Fatalf("mail %s did not arrive\n%s\n%s", subject, m.run(m.ctx, "cd /mailu; docker compose exec -T smtp postqueue -p 2>/dev/null"), m.state())
	return ""
}

// settled waits until Mailu's queue is empty. What would become a bounce has left by then.
func (m *mailbox) settled() {
	m.t.Helper()
	m.run(m.ctx, `cd /mailu && timeout 60 sh -c 'until docker compose exec -T smtp postqueue -p 2>/dev/null | grep -q "queue is empty"; do sleep 1; done' && sleep 2`)
}

func (m *mailbox) config(doc map[string]any) {
	m.t.Helper()
	raw, _ := json.Marshal(doc)
	m.put(m.ctx, "/root/config.json", raw, 0600)
	code, _ := m.Exec(m.ctx, `trap 'rm -f /root/config.json' EXIT; cd /mailu && docker compose exec -T admin flask mailu config-import --update --quiet < /root/config.json`)
	if code != 0 {
		m.t.Fatalf("mailbox fixture import: exit %d", code)
	}
}

func (m *mailbox) containers() map[string]string {
	m.t.Helper()
	ids := map[string]string{}
	out := m.run(m.ctx, `cd /mailu; docker inspect -f '{{index .Config.Labels "com.docker.compose.service"}} {{.Id}} {{.State.StartedAt}}' $(docker compose ps -aq)`)
	for line := range strings.Lines(out) {
		service, id, _ := strings.Cut(strings.TrimSpace(line), " ")
		ids[service] = id
	}
	return ids
}

func (m *mailbox) restarted(before map[string]string) (changed []string) {
	for service, id := range m.containers() {
		if before[service] != id {
			changed = append(changed, service)
		}
	}
	return changed
}

// noSecret looks for the secrets where others could read them. Each apply looks at its own
// command lines and output.
func (m *mailbox) noSecret() {
	m.t.Helper()
	patterns := strings.Join(slices.Collect(maps.Keys(m.secrets)), "\n") + "\n"
	m.put(m.ctx, "/root/patterns", []byte(patterns), 0600)
	m.put(m.ctx, "/var/tmp/control", []byte(m.Generated["adminPassword"]), 0644)
	// The last search runs as nobody: every file that somebody other than root can read, with one that must be found.
	out := m.run(m.ctx, `cd /mailu
journalctl --no-pager -o cat | grep -qFf /root/patterns && echo journal
docker inspect -f '{{.Name}} {{json .Config.Labels}} {{json .Config.Cmd}} {{json .Args}}' $(docker ps -aq) | grep -qFf /root/patterns && echo containers
grep -rlFf /root/patterns compose.yaml .env mailu.env unbound.conf overrides
setpriv --reuid=65534 --regid=65534 --clear-groups grep -rlFI -f - --exclude-dir=proc --exclude-dir=sys --exclude-dir=dev / < /root/patterns 2>/dev/null
rm /root/patterns /var/tmp/control`)
	if out != "/var/tmp/control" {
		m.t.Errorf("a secret is in, or the control was not found: %s", out)
	}
}

func TestMailMailbox(t *testing.T) {
	t.Parallel()
	current := mailboxFiles(t, nil)["compose.yaml"].Data
	redis := regexp.MustCompile(`redis@sha256:[0-9a-f]{64}`).FindString(string(current))
	m := startMailbox(t, mailSetup{}, mailboxFiles(t, map[string][2]string{"compose.yaml": {redis, mailOldRedis}}), "true")
	m.apply("install")
	password := m.Generated["adminPassword"]
	m.healthy()
	gateway := m.sink()
	m.route(26, gateway)

	before := m.containers()
	if len(before) != 9 {
		t.Fatal(before)
	}
	// An update takes the image of the earlier version away.
	if !m.hasImage(mailOldRedis) {
		t.Fatal("the earlier version is not installed")
	}
	m.put(m.ctx, "/opt/proxcloud-app/current/mailbox/compose.yaml", current, 0600)
	m.apply("update")
	// Compose also restarts the two that depend on it.
	if changed := m.restarted(before); !slices.Contains(changed, "redis") || len(changed) > 3 {
		t.Errorf("an update of redis restarted %v", changed)
	}
	if m.hasImage(mailOldRedis) {
		t.Error("the image of the earlier version is still there")
	}
	before = m.containers()
	m.apply("repair")
	if changed := m.restarted(before); len(changed) != 0 {
		t.Errorf("a second apply restarted %v", changed)
	}
	m.healthy()

	if _, err := m.imap(mailAdmin, password); err != nil {
		t.Fatal(err)
	}
	if _, err := m.imap(mailAdmin, "wrong-"+password); err == nil {
		t.Fatal("IMAP took a wrong password")
	}
	if !m.web(password) || m.web("wrong-"+password) {
		t.Fatal("webmail login")
	}

	// Out: through the gateway, signed with the key whose public half the portal puts into DNS.
	if err := m.send(password, mailAdmin, mailOther, mailText(mailAdmin, mailOther, "going-out", "", "Hello.")); err != nil {
		t.Fatal(err)
	}
	m.verifyDKIM(m.waitSink(gateway, "going-out"))

	// In.
	if err := m.send("", mailOther, mailAdmin, mailText(mailOther, mailAdmin, "clean", "", "Hello.")); err != nil {
		t.Fatal("a clean mail was put off or refused: ", err)
	}
	if clean := m.waitMail(password, "INBOX", "clean"); strings.Contains(clean, "s=pxc"+mailAppID) {
		t.Error("mail of a stranger was signed as ours")
	}
	for subject, mark := range map[string]string{"marked-number": "Spam detection results:  3\r\n\tBAYES_50 0.8 Bayes", "marked-stars": "***"} {
		if err := m.send("", mailOther, mailAdmin, mailText(mailOther, mailAdmin, subject, "X-SPAM-LEVEL: "+mark+"\r\n", "Hello.")); err != nil {
			t.Fatal(err)
		}
		m.waitMail(password, "Junk", subject)
	}
	if err := m.send("", mailOther, mailAdmin, mailText(mailOther, mailAdmin, "low-mark", "X-SPAM-LEVEL: Spam detection results:  2\r\n", "Hello.")); err != nil {
		t.Fatal(err)
	}
	m.waitMail(password, "INBOX", "low-mark")
	if m.send("", mailOther, "nobody@"+mailDomain, "") == nil || m.send("", mailOther, mailOther, "") == nil {
		t.Error("an unknown name or a foreign domain was accepted")
	}

	// What Mailu would refuse. A refusal, now or later, becomes a mail to a stranger.
	sent := len(gateway.Messages())
	for subject, text := range map[string]string{
		"macro":  mailFile(mailOther, "macro", "table.slk", mailMacro),
		"script": mailFile(mailOther, "script", "run.js", "alert(1)"),
		"forged": mailText(mailAdmin, mailAdmin, "forged", "", "Hello."),
	} {
		if err := m.send("", "stranger@no-such-domain.test", mailAdmin, text); err != nil {
			t.Errorf("%s was refused: %v", subject, err)
			continue
		}
		folder := "Junk"
		if subject == "forged" { // the gateway has judged that
			folder = "INBOX"
		}
		m.waitMail(password, folder, subject)
	}
	m.config(map[string]any{"user": []any{map[string]any{"email": mailAdmin, "quota_bytes": 1000}}})
	if err := m.send("", "stranger@outside.test", mailAdmin, mailText(mailOther, mailAdmin, "full", "", bigMail)); err != nil {
		t.Errorf("a full mailbox refuses: %v", err)
	}
	m.waitMail(password, "INBOX", "full")
	own := mailText(mailAdmin, mailAdmin, "own-copy", "", bigMail)
	if _, err := m.imap(mailAdmin, password, fmt.Sprintf("APPEND INBOX {%d}\n%s", len(own), own)); err == nil || !strings.Contains(err.Error(), "OVERQUOTA") {
		t.Errorf("a user's own copy into a full mailbox: %v", err)
	}
	m.settled()
	if n := len(gateway.Messages()); n != sent {
		t.Errorf("%d mails left to strangers:\n%s", n-sent, strings.Join(gateway.Messages()[sent:], "\n---\n"))
	}

	// A new certificate restarts nothing.
	before = m.containers()
	leaf := m.NewCertificate(m.ctx)
	m.apply("certificate")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(time.Second) {
		if m.serial("443") == leaf.SerialNumber.String() && m.serial("465") == leaf.SerialNumber.String() && m.serial("993") == leaf.SerialNumber.String() {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the old certificate is still shown")
		}
	}
	if changed := m.restarted(before); len(changed) != 0 {
		t.Errorf("a certificate restarted %v", changed)
	}
	m.healthy()

	// What the customer changed in Mailu stays.
	m.config(map[string]any{
		"user": []any{map[string]any{"email": mailAdmin, "password": "chosen-by-the-user", "hash_password": true},
			map[string]any{"email": "second@" + mailDomain, "password": "chosen-by-the-user", "hash_password": true, "global_admin": true}},
	})
	m.apply("repair")
	if _, err := m.imap(mailAdmin, "chosen-by-the-user"); err != nil {
		t.Error("the changed password is gone: ", err)
	}
	m.run(m.ctx, "cd /mailu; docker compose exec -T admin flask mailu user-delete -r "+mailAdmin)
	m.run(m.ctx, "cd /mailu; docker compose exec -T admin flask mailu alias-delete postmaster@"+mailDomain)
	m.apply("repair")
	m.healthy()
	if _, err := m.imap(mailAdmin, password); err == nil {
		t.Error("the deleted account is back")
	}
	if _, err := m.imap("second@"+mailDomain, "chosen-by-the-user"); err != nil {
		t.Error(err)
	}

	// Also without any administrator, and then without any account.
	accounts := func() string {
		t.Helper()
		return m.run(m.ctx, "cd /mailu; docker compose exec -T admin flask mailu config-export --json domain user alias | jq -cS '[.domain[].name, (.user[] | [.email, .global_admin]), (.alias[] | [.email, .destination])]'")
	}
	m.config(map[string]any{
		"user":  []any{map[string]any{"email": "second@" + mailDomain, "global_admin": false}},
		"alias": []any{map[string]any{"email": "abuse@" + mailDomain, "destination": []any{"second@" + mailDomain}}},
	})
	for _, change := range []string{"true", "cd /mailu; docker compose exec -T admin flask mailu user-delete -r second@" + mailDomain} {
		m.run(m.ctx, change)
		was := accounts()
		if strings.Contains(was, "true") || !strings.Contains(was, "abuse@") {
			t.Fatal(was)
		}
		m.apply("repair")
		if now := accounts(); now != was {
			t.Errorf("a repair without an administrator made %s of %s", now, was)
		}
	}

	// Also when the customer deleted the last domain: nothing but an installation fills an empty Mailu.
	m.run(m.ctx, `cd /mailu; echo '{"domain": []}' | docker compose exec -T admin flask mailu config-import --quiet`)
	if was := accounts(); was != "[]" {
		t.Fatal("the domain is still there: ", was)
	}
	for _, reason := range []string{"repair", "settings", "update"} {
		code, log, leaks := m.watched(reason)
		if code == 0 || !strings.Contains(log, "Mailu has no domain and no account.") || len(leaks) != 0 {
			t.Errorf("%s of an empty Mailu: exit %d, leaks %v\n%s", reason, code, leaks, m.clean(log))
		}
		if now := accounts(); now != "[]" {
			t.Errorf("%s of an empty Mailu made %s", reason, now)
		}
	}
	// An installation that stopped before the first mailbox looks the same and can be tried again.
	m.apply("install")
	m.healthy()
	if _, err := m.imap(mailAdmin, password); err != nil {
		t.Error("the repeated installation made no first mailbox: ", err)
	}
	m.noSecret()
}

// verifyDKIM checks the signature with the record that the manifest gives to DNS.
func (m *mailbox) verifyDKIM(message string) {
	m.t.Helper()
	wants, err := m.Manifest.DNS(apps.Facts{ID: mailAppID, Roles: map[string]apps.RoleFacts{"mailbox": m.RoleFacts, "gateway": {PrivateIP: m.PrivateGateway, PublicIP: "192.0.2.1"}}, Values: m.Values, Generated: m.Generated})
	if err != nil {
		m.t.Fatal(err)
	}
	record := ""
	name := "pxc" + mailAppID + "._domainkey." + mailDomain
	for _, want := range wants {
		if want.FQDN == name {
			record = want.Values[0]
		}
	}
	if record == "" || !strings.Contains(message, "s=pxc"+mailAppID+";") {
		m.t.Fatalf("no signature with the selector %s:\n%s", name, message)
	}
	m.put(m.ctx, "/root/signed.eml", []byte(message), 0600)
	m.put(m.ctx, "/root/verify.py", []byte(`import dkim, sys
def record(name, timeout=5):
    return sys.argv[2].encode() if name.decode().rstrip(".") == sys.argv[1] else None
sys.exit(not dkim.verify(open("/root/signed.eml", "rb").read(), dnsfunc=record))
`), 0600)
	m.run(m.ctx, lbInstall("python3-dkim"))
	m.run(m.ctx, fmt.Sprintf("python3 /root/verify.py '%s' '%s'", name, record))
}

func TestMailMailboxRelay(t *testing.T) {
	t.Parallel()
	const user = "sender+1%x=y@relay.test"
	const password = "p:a s$s#{{ 7*7 }}%;&|<>`~!" // a quote or a backslash cannot occur
	relay := func(host string) map[string]any {
		return map[string]any{"domain": mailDomain, "outgoing": "relay", "relayHost": host, "relayPort": "587", "relayUser": user, "relaySpf": "include:spf.relay.test"}
	}
	m := startMailbox(t, mailSetup{Values: relay("relay.test"), Secrets: apps.Secrets{"relayPassword": password}}, os.DirFS(mailDir+"/mailbox"), "true",
		"relay.test. IN A GATEWAY", "other.test. IN A GATEWAY")
	m.closedDNS(m.ctx)
	m.apply("install")
	m.healthy()
	gateway, sink := m.sink(), m.sink()
	authority := sink.StartTLS("relay.test", user, password)
	m.route(26, gateway)
	m.route(587, sink)
	login := m.Generated["adminPassword"]
	send := func(subject string) {
		t.Helper()
		if err := m.send(login, mailAdmin, mailOther, mailText(mailAdmin, mailOther, subject, "", "Hello.")); err != nil {
			t.Fatal(err)
		}
	}
	// waits proves that the mail was tried, is still there, and that nothing was given away.
	waits := func(subject, why string, s *smtpSink) {
		t.Helper()
		send(subject)
		m.run(m.ctx, `cd /mailu; timeout 60 sh -c 'until docker compose exec -T smtp postqueue -p 2>/dev/null | grep -q "`+why+`"; do sleep 1; done'`)
		if s.AuthAttempts() != 0 || len(s.Messages()) != 0 {
			t.Fatalf("%s: the login or the mail left", subject)
		}
	}
	waits("unknown-authority", "certificate not verified", sink)
	m.Trust(m.ctx, authority)
	// A process of Postfix reads the authorities once and lives a minute or two longer.
	m.run(m.ctx, "cd /mailu; docker compose exec -T smtp postfix reload; docker compose exec -T smtp postqueue -f")
	m.verifyDKIM(m.waitSink(sink, "unknown-authority"))
	if sink.AuthAttempts() == 0 {
		t.Fatal("no login at the relay")
	}

	plain := m.sink()
	m.route(587, plain)
	waits("no-starttls", "TLS is required", plain)

	// Another name for the same relay: its certificate does not say so.
	strict := m.sink()
	m.Trust(m.ctx, strict.StartTLS("relay.test", user, password))
	m.route(587, strict)
	m.Values = relay("other.test")
	before := m.containers()
	// The customer's own image: no container of the app ever used it.
	m.run(m.ctx, "docker pull -q "+mailOldRedis)
	m.apply("settings")
	if !m.hasImage(mailOldRedis) {
		t.Error("an image that the app never used is gone")
	}
	if changed := m.restarted(before); len(changed) != 1 || changed[0] != "smtp" {
		t.Errorf("new settings of the relay restarted %v", changed)
	}
	waits("other-name", "certificate not verified", strict)
	if n := len(gateway.Messages()); n != 0 {
		t.Errorf("%d mails went to the gateway", n)
	}
	m.noSecret()

	// Back to the gateway: no login, and the relay's password is gone.
	m.Values, m.Secrets = map[string]any{"domain": mailDomain}, nil
	m.apply("settings")
	m.healthy()
	m.run(m.ctx, `cd /mailu; ! docker compose exec -T smtp env | grep -E '^RELAY(USER|PASSWORD)='`)
	send("direct")
	m.waitSink(gateway, "direct")
	m.noSecret()
}

// Without the exceptions, and with the command that Mailu documents, the tests above must fail.
func TestMailMailboxControls(t *testing.T) {
	t.Parallel()
	dir := mailboxFiles(t, map[string][2]string{
		"rspamd-settings.conf": {"reject = null;", ""},
		"dovecot.conf":         {"mail_plugins = fts", "mail_plugins = quota fts"},
		"apply":                {"flask mailu config-import --update --quiet", `flask mailu admin admin shop.example.com "$(cat $in/secrets/adminPassword)"`},
	})
	m := startMailbox(t, mailSetup{}, dir, `set -e
ip route add 192.168.203.128/25 via $(ip route | awk '/^default/ { print $3 }')
ip link set eth0 mtu 1450`)
	if code, log, leaks := m.watched("install"); code != 0 {
		t.Fatalf("apply: exit %d\n%s\n%s", code, m.clean(log), m.state())
	} else if !slices.Equal(leaks, []string{"adminPassword in a command line"}) {
		t.Errorf("the watcher saw %v, not the password in an argument", leaks)
	}
	gateway := m.sink()
	m.route(26, gateway)
	if err := m.send("", mailOther, mailAdmin, mailFile(mailOther, "macro", "table.slk", mailMacro)); err == nil {
		t.Error("without reject = null the macro was not refused")
	}
	m.config(map[string]any{"user": []any{map[string]any{"email": mailAdmin, "quota_bytes": 1000}}})
	if err := m.send("", mailOther, mailAdmin, mailText(mailOther, mailAdmin, "full", "", bigMail)); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(time.Minute); len(gateway.Messages()) == 0; time.Sleep(time.Second) {
		if time.Now().After(end) {
			t.Fatal("without the exception for the quota no bounce left")
		}
	}
	// A network that the server needs is not taken, and a small MTU is kept.
	if net := m.run(m.ctx, `docker network inspect -f '{{(index .IPAM.Config 0).Subnet}} {{index .Options "com.docker.network.driver.mtu"}}' mailu_default`); net != "172.31.203.0/24 1450" {
		t.Error(net)
	}
	// An alias for every name is the customer's right. The health check counts the macro scanner.
	m.config(map[string]any{"alias": []any{map[string]any{"email": "%@" + mailDomain, "wildcard": true, "destination": []any{mailAdmin}}}})
	m.healthy()
	m.run(m.ctx, "cd /mailu; docker compose stop oletools")
	if code, _ := m.script("health", 20*time.Second); code == 0 {
		t.Error("healthy without the macro scanner")
	}
}
