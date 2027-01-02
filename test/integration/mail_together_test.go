//go:build integration && guest && mail

package integration

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
)

// Both guests share the private and public bridges, the order and the generated
// secrets. Only the manifest decides which files reach each guest.
func TestMailTogether(t *testing.T) {
	ctx := t.Context()
	box := startMailGuest(t, mailSetup{Role: "mailbox", Values: map[string]any{"domain": mailDomain}})
	m := &mailbox{mailGuest: box, t: t, ctx: ctx, secrets: map[string]string{}}
	g := startMailGuest(t, mailSetup{Role: "gateway", Values: m.Values, Generated: m.Generated, Facts: m.Facts})
	const mx = "mx." + mailDomain
	records := append(outsideDNS(g.outsideIP),
		`local-zone: "`+mailDomain+`." static`,
		mailDomain+". IN MX 10 "+mx+".", mx+". IN A "+g.PublicIP, mailWeb+". IN A "+m.PublicIP,
		fmt.Sprintf(`%s. IN TXT "v=spf1 ip4:%s ~all"`, mailDomain, g.PublicIP))
	m.Names(ctx, append(records, "relay.test. IN A "+m.PrivateGateway)...)
	apply := func(reason string) {
		t.Helper()
		for _, role := range m.Manifest.Roles {
			start := time.Now()
			if role.Name == "mailbox" {
				m.apply(reason)
			} else {
				g.Values, g.Secrets = m.Values, m.Secrets
				stop := g.Argv(ctx)
				code, log := g.Apply(ctx, reason)
				seen := stop()
				// Without a subscription the gateway needs no secret files.
				status, env := g.Exec(ctx, `cd /etc/proxcloud-app && test -z "$(ls -A secrets)" && cat env`)
				if status != 0 {
					t.Fatal("unexpected secret files on the gateway")
				}
				for secret, key := range m.secrets {
					if seen(secret) || strings.Contains(log, secret) || strings.Contains(env, secret) {
						t.Fatalf("gateway %s exposed %s", reason, key)
					}
				}
				if code != 0 {
					t.Fatalf("gateway %s: exit %d\n%s", reason, code, m.clean(log))
				}
			}
			t.Logf("%s %s: %s (budget %dm)", role.Name, reason, time.Since(start), role.TimeoutMinutes)
		}
		m.healthy()
		if !g.Health(ctx) {
			t.Fatal("gateway health failed after " + reason)
		}
	}
	apply("install")
	password := m.Generated["adminPassword"]
	outside := g.gatewaySink(ctx, g.outsideIP)
	g.Names(ctx, records...)
	g.scoreFixture(ctx)
	in := gatewaySMTP{t, g.PublicIP, g.outsideIP, 25}
	in.greeting(mx)
	in.expect(gatewaySender, "unknown@"+mailDomain, "", 550)
	incoming := func(subject, header, body string) string {
		return mailText(gatewaySender, mailAdmin, subject, header, body)
	}
	in.expect(gatewaySender, mailAdmin, incoming("ordinary", "", "Hello."), 250)
	m.waitMail(password, "INBOX", "ordinary")
	in.expect(gatewaySender, mailAdmin, incoming("marked", "X-Mail-Test-Score: yes\r\n", "Hello."), 250)
	if !strings.Contains(strings.ToLower(m.waitMail(password, "Junk", "marked")), "x-spam-level:") {
		t.Fatal("Junk arrived without the gateway's mark")
	}

	// An invented sender at a deliverable domain. Rejections must be made
	// during SMTP, never by sending a delivery failure to this address.
	const invented = "invented@outside.test"
	in.expect(invented, mailAdmin, mailText(mailAdmin, mailAdmin, "forged", "", "Hello."), 554)
	in.expect(invented, mailAdmin, mailFile(gatewaySender, "macro", "table.slk", mailMacro), 250)
	m.waitMail(password, "Junk", "macro")
	const removed = "retired@" + mailDomain
	m.config(map[string]any{"user": []any{
		map[string]any{"email": mailAdmin, "quota_bytes": 1000},
		map[string]any{"email": removed, "password": "fixture-only", "hash_password": true},
	}})
	in.expect(invented, mailAdmin, incoming("overquota", "", bigMail), 250)
	m.waitMail(password, "INBOX", "overquota")
	in.expect(invented, removed, "", 250)
	m.run(ctx, "cd /mailu && docker compose exec -T admin flask mailu user-delete -r "+removed)
	m.config(map[string]any{"user": []any{map[string]any{"email": mailAdmin, "quota_bytes": 10737418240}}})
	g.run(ctx, "cp "+gatewayTemplate+" /run/mail-test-template")
	g.expireRecipient(ctx)
	in.expect(invented, removed, incoming("removed", "", "Hello."), 550)
	g.restoreRecipientTTL(ctx)
	m.settled()
	g.run(ctx, `timeout 60 sh -c 'until postqueue -p | grep -q "queue is empty"; do sleep 1; done'`)
	if len(outside.Messages()) != 0 {
		t.Fatal("mail went to a stranger")
	}

	// Known and unknown to verify(8), not to Mailu: both addresses exist.
	const cold = "abuse@" + mailDomain
	in.expect(gatewaySender, mailAdmin, "", 250)
	if err := m.c.Stop(ctx, nil); err != nil {
		t.Fatal(err)
	}
	in.expect(gatewaySender, mailAdmin, incoming("warm", "", "Hello."), 250)
	retry := incoming("retried", "", "Hello.")
	in.expect(gatewaySender, cold, retry, 450)
	g.run(ctx, `postqueue -j | grep -Fq '`+mailAdmin+`'`)
	if err := m.c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	m.booted(ctx)
	gatewayEventually(t, 3*time.Minute, "mailbox did not restart", func() bool { return m.Health(ctx) })
	g.run(ctx, "postqueue -f")
	m.waitMail(password, "INBOX", "warm")
	gatewayEventually(t, 90*time.Second, "uncached recipient stayed deferred", func() bool {
		return in.send(gatewaySender, cold, retry) == 250
	})
	m.waitMail(password, "INBOX", "retried")

	send := func(subject string) {
		t.Helper()
		if err := m.send(password, mailAdmin, mailOther, mailText(mailAdmin, mailOther, subject, "", "Hello.")); err != nil {
			t.Fatal(err)
		}
	}
	outside.Stop()
	send("waiting")
	g.run(ctx, `timeout 60 sh -c 'until postqueue -j | grep -F "`+mailOther+`" | grep -q delay_reason; do sleep 1; done'`)
	outside.Start()
	g.run(ctx, "postqueue -f")
	m.verifyDKIM(m.waitSink(outside, "waiting"))

	// Keep sending over SMTP during both certificate reloads. Check every
	// accepted message by its unique subject, not just the queue length.
	boxCert, gatewayCert := m.NewCertificate(ctx), g.NewCertificate(ctx)
	stop := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		for i := 1; ; i++ {
			subject := fmt.Sprintf("renew-%04d", i)
			if err := m.send(password, mailAdmin, mailOther, mailText(mailAdmin, mailOther, subject, "", "Hello.")); err != nil {
				t.Errorf("submission during renewal: %v", err)
				done <- i - 1
				return
			}
			select {
			case <-stop:
				done <- i
				return
			case <-time.After(time.Second):
			}
		}
	}()
	var sent int
	func() {
		defer func() { close(stop); sent = <-done }()
		apply("certificate")
	}()
	for i := 1; i <= sent; i++ {
		m.waitSink(outside, fmt.Sprintf("renew-%04d", i))
	}
	if in.serial(g.CA, mx) != gatewayCert.SerialNumber.String() || m.serial("465") != boxCert.SerialNumber.String() {
		t.Fatal("old certificate after renewal")
	}

	relay := m.sink()
	const login = "relay-test-only"
	m.Trust(ctx, relay.StartTLS("relay.test", "sender", login))
	m.route(587, relay)
	m.Values = map[string]any{"domain": mailDomain, "outgoing": "relay", "relayHost": "relay.test", "relayUser": "sender", "relaySpf": "include:relay.test"}
	m.Secrets = apps.Secrets{"relayPassword": login}
	apply("settings")
	send("relayed")
	m.waitSink(relay, "relayed")
	m.Values, m.Secrets = map[string]any{"domain": mailDomain}, nil
	apply("settings")
	send("direct")
	m.waitSink(outside, "direct")
	apply("update")
	send("updated")
	m.verifyDKIM(m.waitSink(outside, "updated"))
	m.waitMail(password, "INBOX", "ordinary")
	outside.mu.Lock()
	defer outside.mu.Unlock()
	if len(outside.messages) != sent+3 || len(relay.Messages()) != 1 {
		t.Fatal("unexpected extra delivery or bounce")
	}
	for _, greeting := range outside.greetings {
		if greeting != mx {
			t.Fatalf("outgoing SMTP greeting %q, want %s", greeting, mx)
		}
	}
}
