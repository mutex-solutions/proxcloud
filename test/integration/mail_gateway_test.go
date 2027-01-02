//go:build integration && guest && mail

package integration

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/testcontainers/testcontainers-go"
)

const (
	gatewayTestDomain = "example.test"
	gatewayTestHost   = "mx." + gatewayTestDomain
	gatewaySender     = "sender@outside.test"
	gatewayRecipient  = "admin@" + gatewayTestDomain
	gatewayCustomSA   = "/etc/mail/spamassassin/custom.cf"
	gatewayTemplate   = "/etc/pmg/templates/main.cf.in"
)

// The runner need not own port 25. Only the gateway guest redirects its
// connections to the test process, never deliveries to a real mailbox peer.
func (g *mailGuest) gatewaySink(ctx context.Context, ip string) *smtpSink {
	s := newSMTPSink(g.t, net.JoinHostPort(ip, "0"))
	g.run(ctx, `nft -f - <<'EOF'
add table ip test_sinks
add chain ip test_sinks output { type nat hook output priority dstnat; }
add rule ip test_sinks output ip daddr `+ip+` tcp dport 25 dnat to `+s.Addr+`
EOF`)
	return s
}

func outsideDNS(outsideIP string) []string {
	reverse := strings.Split(outsideIP, ".")
	ptr := fmt.Sprintf("%s.%s.%s.%s.in-addr.arpa.", reverse[3], reverse[2], reverse[1], reverse[0])
	return []string{
		fmt.Sprintf(`local-zone: %q static`, ptr),
		ptr + " IN PTR sender.outside.test.",
		"outside.test. IN MX 10 sender.outside.test.",
		"sender.outside.test. IN A " + outsideIP,
		fmt.Sprintf(`outside.test. IN TXT "v=spf1 ip4:%s -all"`, outsideIP),
	}
}

func (g *mailGuest) scoreFixture(ctx context.Context) {
	// Assign a deterministic score without depending on changing upstream rules.
	g.run(ctx, "cp "+gatewayCustomSA+" /run/mail-test-original.cf && printf '%s\\n' 'header PC_TEST_SCORE X-Mail-Test-Score =~ /^yes$/' 'score PC_TEST_SCORE 5' >> "+gatewayCustomSA+" && systemctl restart pmg-smtp-filter")
}

func (g *mailGuest) expireRecipient(ctx context.Context) {
	// Let the entry pass the shortened expiry before the first query. Postfix
	// ignores a refused probe of an entry that is still valid, and does not
	// probe that address again for 1000 seconds.
	time.Sleep(10 * time.Second)
	// Shorten refresh to 3s and expiry to 8s instead of changing the guest clock.
	// Restart Postfix so verify(8) opens the same cache with the new settings.
	g.run(ctx, "set -e; cp /run/mail-test-template "+gatewayTemplate+"; sed -i 's/positive_refresh_time = 30m/positive_refresh_time = 3s/; s/positive_expire_time = 1h/positive_expire_time = 8s/' "+gatewayTemplate+"; pmgconfig sync --restart 1; systemctl restart postfix")
}

func (g *mailGuest) restoreRecipientTTL(ctx context.Context) {
	g.run(ctx, "set -e; cp /run/mail-test-template "+gatewayTemplate+"; pmgconfig sync --restart 1; systemctl restart postfix")
}

func TestMailGateway(t *testing.T) {
	ctx := t.Context()
	g := startMailGuest(t, mailSetup{Role: "gateway", Values: map[string]any{
		"domain": gatewayTestDomain, "accept": "trusted@outside.test admin@example.test partner",
	}})
	bridges := mailBridges(t, ctx)
	outsideIP := g.outsideIP
	g.closedDNS(ctx)
	// The start of the guest has pushed the files of an installation. Cut it among the packages of the gateway itself.
	appGuestCut(ctx, g.guestAgent, "/opt/proxcloud-app/current/gateway/apply", 100)
	if code, log := g.Apply(ctx, "install"); code != 0 {
		t.Fatalf("gateway install exited %d:\n%s", code, log)
	} else if !strings.Contains(log, "Ignored a welcome entry in the mail domain") {
		t.Fatal("own-domain welcome entry was not reported")
	}
	mailbox := g.gatewaySink(ctx, g.PrivateGateway)
	outside := g.gatewaySink(ctx, outsideIP)
	mailbox.Refuse("unknown@" + gatewayTestDomain)
	// The domain still has no public records. Health must not probe it on port 25.
	if !g.Health(ctx) {
		code, log := g.Exec(ctx, "exec /bin/sh /opt/proxcloud-app/current/gateway/health")
		t.Fatalf("gateway health before DNS publication: %d: %s", code, log)
	}
	t.Log("gateway health passed before DNS publication")

	state := func() string {
		return g.run(ctx, `set -e; sha256sum /etc/pmg/pmg.conf /etc/pmg/domains /etc/pmg/mynetworks /etc/pmg/pmg-tls.pem /etc/pmg/templates/main.cf.in /etc/mail/spamassassin/custom.cf; pmgsh get /config/ruledb/digest; pmgsh get /config/ruledb/rules`)
	}
	before := state()
	const localProfile = "/etc/apparmor.d/local/usr.sbin.clamd"
	g.run(ctx, `set -e
grep -Fxq '/var/spool/pmg/active/* r,' `+localProfile+`
grep -Fq '<local/usr.sbin.clamd>' /etc/apparmor.d/usr.sbin.clamd
systemctl stop clamav-daemon.socket clamav-daemon.service`)
	if code, log := g.Exec(ctx, "exec /bin/sh /opt/proxcloud-app/current/gateway/health"); code != 1 || strings.TrimSpace(log) != "A service of the mail gateway does not run: clamav-daemon.service is inactive." {
		t.Fatalf("gateway health without the virus scanner: %d: %s", code, log)
	}
	// The operator's link stays, and so does the file behind it.
	g.run(ctx, `set -e
printf '/srv/other/ r,\n# no newline' > /root/clamd-rules
chown root:adm /root/clamd-rules
chmod 640 /root/clamd-rules
ln -sf /root/clamd-rules `+localProfile)
	if code, log := g.Apply(ctx, "repair"); code == 0 || !strings.Contains(log, "changes only a regular, readable file: "+localProfile) {
		t.Fatalf("repair with a linked profile exited %d:\n%s", code, log)
	}
	g.run(ctx, `set -e
test "$(readlink `+localProfile+`)" = /root/clamd-rules
test "$(cat /root/clamd-rules)" = "$(printf '/srv/other/ r,\n# no newline')"
mv -T /root/clamd-rules `+localProfile)
	// Repair unchanged settings with Postfix stopped and only the daily ClamAV
	// database available. Restore main when apply first waits for signatures.
	// The guest has no AppArmor: stand-ins show that apply adds the missing rule of
	// an older install on a line of its own, keeps the rest and then loads the profile.
	g.run(ctx, `set -e
test ! -e /usr/sbin/apparmor_parser
rm /usr/local/bin/pmg-custom-check
printf '#!/bin/sh\n' > /usr/local/sbin/aa-enabled
printf '#!/bin/sh\necho "$@" > /run/mail-test-profile; cat /etc/apparmor.d/local/usr.sbin.clamd >> /run/mail-test-profile\n' > /usr/local/sbin/apparmor_parser
chmod 755 /usr/local/sbin/aa-enabled /usr/local/sbin/apparmor_parser
systemctl stop postfix.service
mkdir /var/lib/clamav/mail-test
mv /var/lib/clamav/main.c[lv]d /var/lib/clamav/mail-test/
cat > /run/mail-test-signatures <<'EOF'
unset BASH_ENV
sleep() {
    mv /var/lib/clamav/mail-test/main.c[lv]d /var/lib/clamav/
    rmdir /var/lib/clamav/mail-test
}
EOF`)
	g.Reason = "repair"
	g.push(ctx)
	if code, log := g.Exec(ctx, "BASH_ENV=/run/mail-test-signatures /bin/sh /opt/proxcloud-app/current/gateway/apply"); code != 0 || state() != before {
		t.Fatalf("repair changed gateway settings or failed (%d):\n%s", code, log)
	}
	// The customer may have removed the postmaster address in Mailu.
	mailbox.Refuse("postmaster@" + gatewayTestDomain)
	if code, log := g.Exec(ctx, "exec timeout 20 /bin/sh /opt/proxcloud-app/current/gateway/health"); code != 0 {
		t.Fatalf("gateway health after repair: %d: %s", code, log)
	}
	if got := g.run(ctx, "rm /usr/local/sbin/aa-enabled /usr/local/sbin/apparmor_parser; cat /run/mail-test-profile; stat -c '%a %U %G' "+localProfile); got != "-r -T -W /etc/apparmor.d/usr.sbin.clamd\n/srv/other/ r,\n# no newline\n/var/spool/pmg/active/* r,\n640 root adm" {
		t.Fatalf("repair did not load the profile of the virus scanner with its rule: %q", got)
	}
	g.run(ctx, `test ! -d /var/lib/clamav/mail-test; test -s /etc/unbound/unbound.conf.d/90-test.conf; test "$(postconf -h delay_warning_time)" = 4h; test "$(postconf -h maximal_queue_lifetime)" = 5d; test "$(stat -c %a /etc/pmg/pmg-tls.pem)" = 600`)

	ours := gatewayDKIMKey(t, gatewayTestDomain)
	theirs := gatewayDKIMKey(t, "outside.test")
	dnsRecords := append(outsideDNS(outsideIP),
		gatewayTestDomain+". IN A "+g.PublicIP,
		gatewayTestHost+". IN A "+g.PublicIP,
		fmt.Sprintf(`authorized.%s. IN TXT "v=spf1 ip4:%s -all"`, gatewayTestDomain, outsideIP),
		fmt.Sprintf(`%s. IN TXT "v=spf1 -all"`, gatewayTestDomain),
		fmt.Sprintf(`local-zone: "temporary.%s." always_refuse`, gatewayTestDomain),
		ours.record(), theirs.record(),
	)
	g.Names(ctx, dnsRecords...)
	g.scoreFixture(ctx)

	in := gatewaySMTP{t, g.PublicIP, outsideIP, 25}
	out := gatewaySMTP{t, g.PrivateIP, g.PrivateGateway, 26}
	in.greeting(gatewayTestHost)
	in.expect(gatewaySender, "unknown@"+gatewayTestDomain, "", 550)
	in.expect(gatewaySender, "receiver@outside.test", "", 454, 554)

	const gtube = "XJS*C4JDBQADN1.NSBN3*2IDNEN*GTUBE-STANDARD-ANTI-UBE-TEST-EMAIL*C.34X"
	const eicar = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STANDARD-ANTIVIRUS-TEST-FILE!$H+H*`
	virusHeaders := "MIME-Version: 1.0\r\nContent-Type: application/octet-stream; name=fixture.txt\r\n" +
		"Content-Disposition: attachment; filename=fixture.txt\r\nContent-Transfer-Encoding: base64\r\n"
	in.expect(gatewaySender, gatewayRecipient, gatewayMessage("gtube", gatewaySender, "", gtube), 554)
	virus := func(subject string) string {
		return gatewayMessage(subject, gatewaySender, virusHeaders, base64.StdEncoding.EncodeToString([]byte(eicar)))
	}
	in.expect(gatewaySender, gatewayRecipient, virus("virus"), 554)

	// Only a machine with AppArmor shows its refusal. A spool closed to the scanner's user gives
	// the scanner the same error: it answers a ping but cannot read the mail.
	g.run(ctx, "chmod 770 /var/spool/pmg/active && clamdscan --ping 1")
	if g.Health(ctx) {
		t.Fatal("gateway health passed with a spool that the virus scanner cannot read")
	}
	in.expect(gatewaySender, gatewayRecipient, virus("unscanned"), 451)
	// The notice of a timeout in Postfix would carry the session to an address outside.
	g.run(ctx, "chmod 775 /var/spool/pmg/active; ! postqueue -p | grep double-bounce")
	if !g.Health(ctx) {
		t.Fatal("gateway health failed after the virus scanner could read the spool again")
	}

	mark := "owner@" + gatewayTestDomain
	big := strings.Repeat(strings.Repeat("sample text ", 64)+"\r\n", 1200)
	for _, tc := range []struct {
		name, visible, envelope, extra, body string
		sign                                 *gatewayDKIM
		want                                 int
		junk                                 bool
	}{
		{name: "score-five", visible: gatewaySender, extra: "X-Mail-Test-Score: yes\r\n", want: 250, junk: true},
		{name: "no-proof", visible: mark, envelope: "admin@" + gatewayTestDomain, want: 554},
		{name: "foreign-spf", visible: mark, want: 554},
		{name: "claimed-spf", visible: mark, envelope: "admin@" + gatewayTestDomain, extra: "Received-SPF: pass\r\n", want: 554},
		{name: "aligned-spf", visible: mark, envelope: "sender@authorized." + gatewayTestDomain, want: 250},
		{name: "aligned-dkim", visible: mark, sign: ours, want: 250},
		{name: "foreign-dkim", visible: mark, sign: theirs, want: 554},
		{name: "list", visible: mark, extra: "List-Id: Fixture <list.outside.test>\r\n", want: 250, junk: true},
		{name: "two-headers", visible: mark, extra: "From: other@outside.test\r\n", envelope: "sender@authorized." + gatewayTestDomain, want: 554},
		{name: "two-authors-ours-last", visible: "other@outside.test, " + mark, envelope: "sender@authorized." + gatewayTestDomain, want: 554},
		{name: "two-authors-ours-first", visible: mark + ", other@outside.test", envelope: "sender@authorized." + gatewayTestDomain, want: 554},
		{name: "temporary-spf", visible: mark, envelope: "sender@temporary." + gatewayTestDomain, want: 250, junk: true},
		{name: "large-dkim", visible: mark, body: big, sign: ours, want: 250},
		{name: "welcomed", visible: mark, envelope: "trusted@outside.test", want: 250},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender := tc.envelope
			if sender == "" {
				sender = gatewaySender
			}
			message := gatewayMessage(tc.name, tc.visible, tc.extra, tc.body)
			if tc.sign != nil {
				message = tc.sign.sign(t, message)
			}
			gatewaySMTP{t, in.host, in.source, in.port}.expect(sender, gatewayRecipient, message, tc.want)
			if tc.want == 250 {
				gatewayDelivered(t, mailbox, tc.name, tc.junk)
			}
		})
	}

	out.expect("admin@"+gatewayTestDomain, "receiver@outside.test", gatewayMessage("outbound", mark, "", ""), 250)
	gatewayDelivered(t, outside, "outbound", false)
	out.expect("admin@"+gatewayTestDomain, "receiver@outside.test", gatewayMessage("outbound-spam", mark, "X-Mail-Test-Score: yes\r\n", ""), 554)

	for _, raw := range mailbox.Messages() {
		if strings.Contains(raw, "Subject: unscanned") {
			t.Fatal("the gateway delivered a mail that the virus scanner could not read")
		}
	}

	// Live control: without the custom rules, this spoof reaches the mailbox.
	g.run(ctx, "cp "+gatewayCustomSA+" /run/mail-test-rules.cf; : > "+gatewayCustomSA+"; systemctl restart pmg-smtp-filter")
	in.expect(gatewaySender, gatewayRecipient, gatewayMessage("spoof-control", mark, "", ""), 250)
	gatewayDelivered(t, mailbox, "spoof-control", false)
	g.run(ctx, "cp /run/mail-test-rules.cf "+gatewayCustomSA+"; systemctl restart pmg-smtp-filter")

	// With the deployed four cache settings removed, default positive caching
	// still accepts a removed mailbox. Use a sink-side toggle for this control.
	g.run(ctx, "cp "+gatewayTemplate+" /run/mail-test-template; sed -i '/^address_verify_.*_time =/d' "+gatewayTemplate+"; pmgconfig sync --restart 1")
	deleted := "removed@" + gatewayTestDomain
	in.expect(gatewaySender, deleted, "", 250)
	mailbox.Refuse(deleted)
	in.expect(gatewaySender, deleted, "", 250)
	g.expireRecipient(ctx)
	gatewayEventually(t, 20*time.Second, "removed mailbox still accepted after its cache TTL", func() bool {
		return in.send(gatewaySender, deleted, "") == 550
	})
	g.restoreRecipientTTL(ctx)

	warm := "warm@" + gatewayTestDomain
	cold := "cold@" + gatewayTestDomain
	in.expect(gatewaySender, warm, "", 250)
	mailbox.Stop()
	retry := gatewayMessage("retry", gatewaySender, "", "")
	in.expect(gatewaySender, warm, gatewayMessage("queued", gatewaySender, "", ""), 250)
	in.expect(gatewaySender, cold, retry, 450)
	mailbox.Start()
	g.run(ctx, "postqueue -f")
	gatewayDelivered(t, mailbox, "queued", false)
	gatewayEventually(t, 90*time.Second, "uncached recipient stayed deferred after mailbox restart", func() bool {
		return in.send(gatewaySender, cold, retry) == 250
	})
	gatewayDelivered(t, mailbox, "retry", false)

	packages := g.run(ctx, `dpkg-query -W -f='${Package} ${Version}\n' | sort`)
	oldSerial := in.serial(g.CA, gatewayTestHost)
	leaf := g.NewCertificate(ctx)
	if code, log := g.Apply(ctx, "certificate"); code != 0 {
		t.Fatalf("certificate apply exited %d: %s", code, log)
	}
	gatewayEventually(t, 10*time.Second, "gateway did not reload its certificate", func() bool {
		return in.serial(g.CA, gatewayTestHost) == leaf.SerialNumber.String()
	})
	if oldSerial == leaf.SerialNumber.String() || packages != g.run(ctx, `dpkg-query -W -f='${Package} ${Version}\n' | sort`) {
		t.Fatal("certificate apply did not renew TLS without package changes")
	}

	// Use an invalid-format fixture, not a real key or an activation request.
	// pmgsubscription's own CLI can put it in argv; the apply path must not.
	const invalid = "invalid-subscription-fixture"
	g.Secrets = apps.Secrets{"subscriptionKey": invalid}
	stop := g.Argv(ctx)
	code, log := g.Apply(ctx, "settings")
	seen := stop()
	if code == 0 || !strings.Contains(log, "did not accept the subscription key") || strings.Contains(log, invalid) || seen(invalid) {
		t.Fatal("invalid subscription was not refused safely")
	}
	g.run(ctx, "apt-get -o APT::Update::Error-Mode=any update -qq")
	stop = g.Argv(ctx)
	// Keep the control's CLI arguments observable even if validation is fast.
	g.run(ctx, `sh -c 'sleep 0.2; exec pmgsubscription set "$1"' control `+invalid+` || :`)
	if !stop()(invalid) {
		t.Fatal("argv watcher missed the intentionally exposed test value")
	}

	gatewayNeighbour(t, ctx, g.PrivateIP, bridges[0])
	g.run(ctx, "pmgsh set /config/mail --dwarning 5")
	if err := g.c.Stop(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := g.c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	g.booted(ctx)
	g.run(ctx, "nft list table inet proxcloud_mail_gateway")
	// Docker rewrites the search line on boot. Repair the name and exercise
	// the settings path that reloads a previously stopped Postfix.
	g.run(ctx, "systemctl stop postfix.service")
	g.Secrets = nil
	if code, log := g.Apply(ctx, "repair"); code != 0 {
		t.Fatalf("repair after reboot exited %d: %s", code, log)
	}
	g.run(ctx, `test "$(postconf -h delay_warning_time)" = 4h`)
	in.greeting(gatewayTestHost)
	gatewayNeighbour(t, ctx, g.PrivateIP, bridges[0])
}

type gatewaySMTP struct {
	t            *testing.T
	host, source string
	port         int
}

func (s gatewaySMTP) conn() net.Conn {
	s.t.Helper()
	dial := net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(s.source)}}
	c, err := dial.Dial("tcp", net.JoinHostPort(s.host, fmt.Sprint(s.port)))
	if err != nil {
		s.t.Fatal(err)
	}
	// The gateway holds a mail that it cannot scan for two minutes before it defers it.
	_ = c.SetDeadline(time.Now().Add(150 * time.Second))
	return c
}

func (s gatewaySMTP) greeting(host string) {
	s.t.Helper()
	c := s.conn()
	defer c.Close()
	// postscreen sends clients it does not know yet a "220-" teaser line first.
	_, greeting, err := textproto.NewConn(c).ReadResponse(220)
	if err != nil {
		s.t.Fatalf("unexpected gateway greeting %q: %v", greeting, err)
	}
	for line := range strings.SplitSeq(greeting, "\n") {
		if !strings.HasPrefix(line, host+" ") {
			s.t.Fatalf("unexpected gateway greeting %q", greeting)
		}
	}
}

func (s gatewaySMTP) client() *smtp.Client {
	s.t.Helper()
	conn := s.conn()
	c, err := smtp.NewClient(conn, gatewayTestHost)
	if err != nil {
		conn.Close()
		s.t.Fatal(err)
	}
	if err := c.Hello("sender.outside.test"); err != nil {
		c.Close()
		s.t.Fatal(err)
	}
	return c
}

func (s gatewaySMTP) serial(ca, host string) string {
	s.t.Helper()
	c := s.client()
	defer c.Close()
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM([]byte(ca))
	if err := c.StartTLS(&tls.Config{RootCAs: pool, ServerName: host}); err != nil {
		s.t.Fatal(err)
	}
	state, ok := c.TLSConnectionState()
	if !ok || len(state.PeerCertificates) == 0 {
		s.t.Fatal("gateway did not serve a certificate")
	}
	return state.PeerCertificates[0].SerialNumber.String()
}

func (s gatewaySMTP) send(sender, recipient, message string) int {
	s.t.Helper()
	c := s.client()
	defer c.Close()
	err := c.Mail(sender)
	if err == nil {
		err = c.Rcpt(recipient)
	}
	if err == nil && message != "" {
		var w io.WriteCloser
		if w, err = c.Data(); err == nil {
			if _, err = io.WriteString(w, message); err == nil {
				err = w.Close()
			}
		}
	}
	if err == nil {
		_ = c.Quit()
		return 250
	}
	var smtpErr *textproto.Error
	if errors.As(err, &smtpErr) {
		return smtpErr.Code
	}
	s.t.Fatal(err)
	return 0
}

func (s gatewaySMTP) expect(sender, recipient, message string, want ...int) {
	s.t.Helper()
	got := s.send(sender, recipient, message)
	for _, code := range want {
		if code == got {
			return
		}
	}
	s.t.Fatalf("SMTP response for %s to %s = %d; want %v", sender, recipient, got, want)
}

func gatewayMessage(subject, from, extra, body string) string {
	if body == "" {
		body = "Hello. This is a mail delivery check."
	}
	return fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@outside.test>\r\n%s\r\n%s\r\n",
		from, gatewayRecipient, subject, time.Now().UTC().Format(time.RFC1123Z), subject, extra, strings.TrimRight(body, "\r\n"))
}

func gatewayEventually(t *testing.T, max time.Duration, problem string, check func() bool) {
	t.Helper()
	for until := time.Now().Add(max); ; time.Sleep(time.Second) {
		if check() {
			return
		}
		if time.Now().After(until) {
			t.Fatal(problem)
		}
	}
}

func gatewayDelivered(t *testing.T, sink *smtpSink, subject string, junk bool) {
	t.Helper()
	gatewayEventually(t, 30*time.Second, "mail not delivered: "+subject, func() bool {
		for _, raw := range sink.Messages() {
			message, err := mail.ReadMessage(strings.NewReader(raw))
			if err != nil || message.Header.Get("Message-Id") != "<"+subject+"@outside.test>" {
				continue
			}
			if message.Header.Get("Subject") != subject || (message.Header.Get("X-SPAM-LEVEL") != "") != junk {
				t.Fatalf("subject or Junk mark changed unexpectedly for %s", subject)
			}
			return true
		}
		return false
	})
}

func gatewayNeighbour(t *testing.T, ctx context.Context, ip, network string) {
	t.Helper()
	pullImage(t, "debian:trixie")
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Name:     fmt.Sprintf("pc-mail-gateway-neighbour-%d", time.Now().UnixNano()),
			Image:    "debian:trixie",
			Cmd:      []string{"sleep", "60"},
			Networks: []string{network},
		},
		Started: true,
	})
	if c != nil {
		defer c.Terminate(context.Background())
	}
	if err != nil {
		t.Fatal(err)
	}
	neighbour := &guestAgent{t: t, c: c}
	neighbour.run(ctx, fmt.Sprintf(`timeout 15 bash -c 'exec 3<>/dev/tcp/%s/25; read -r -N 3 code <&3; test "$code" = 220'`, ip))
	for _, port := range []int{26, 8006} {
		if code, _, errOut := neighbour.sh(ctx, "closed port", "timeout", "2", "bash", "-c", fmt.Sprintf("exec 3<>/dev/tcp/%s/%d", ip, port)); code == 0 || code < 0 {
			t.Fatalf("port %d not closed: %d (%s)", port, code, errOut)
		}
	}
}

type gatewayDKIM struct {
	domain string
	key    *rsa.PrivateKey
	pub    string
}

func gatewayDKIMKey(t *testing.T, domain string) *gatewayDKIM {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return &gatewayDKIM{domain, key, base64.StdEncoding.EncodeToString(der)}
}

func (d *gatewayDKIM) record() string {
	return fmt.Sprintf(`fixture._domainkey.%s. IN TXT "v=DKIM1; k=rsa; p=%s" "%s"`, d.domain, d.pub[:180], d.pub[180:])
}

// Fixtures have one From header and no folding. Use DKIM simple/simple for
// these messages only; key material stays in the test process.
func (d *gatewayDKIM) sign(t *testing.T, message string) string {
	t.Helper()
	headers, body, _ := strings.Cut(message, "\r\n\r\n")
	bodyHash := sha256.Sum256([]byte(strings.TrimRight(body, "\r\n") + "\r\n"))
	const signed = "from:to:subject:date:message-id"
	sig := fmt.Sprintf("DKIM-Signature: v=1; a=rsa-sha256; c=simple/simple; d=%s; s=fixture; h=%s; bh=%s; b=", d.domain, signed, base64.StdEncoding.EncodeToString(bodyHash[:]))
	lines := strings.Split(headers, "\r\n")
	digest := sha256.Sum256([]byte(strings.Join(lines[:5], "\r\n") + "\r\n" + sig))
	buf, err := rsa.SignPKCS1v15(rand.Reader, d.key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return sig + base64.StdEncoding.EncodeToString(buf) + "\r\n" + message
}
