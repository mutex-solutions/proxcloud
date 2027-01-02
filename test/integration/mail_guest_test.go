//go:build integration && guest && mail

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/network"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
)

const mailDir = "../../apps/mail"
const mailAppID = "0123456789ab"

type mailSetup struct {
	Role, Reason       string
	Values             map[string]any
	Secrets, Generated apps.Secrets
	Facts              map[string]apps.RoleFacts
}

type mailGuest struct {
	*guestAgent
	mailSetup
	apps.RoleFacts
	Manifest  apps.Manifest
	outsideIP string // address of the test process on the public bridge
	CA        string
	ca        *x509.Certificate
	caKey     *ecdsa.PrivateKey
	delivered []string
}

func startMailGuest(t *testing.T, s mailSetup) *mailGuest {
	t.Helper()
	return startMailRole(t, s, nil)
}

// Use the shipped archive unless the test substitutes files for a control.
func mailBundle(t *testing.T, role string, dir fs.FS) *apps.Bundle {
	t.Helper()
	if dir == nil {
		catalog, err := apps.Load(appfiles.FS)
		if err != nil {
			t.Fatal(err)
		}
		return catalog["mail"]
	}
	raw, err := os.ReadFile(mailDir + "/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{"mail/app.yaml": {Data: raw}}
	for _, other := range []string{"gateway", "mailbox"} {
		if other != role {
			for _, script := range []string{"apply", "health"} {
				files["mail/"+other+"/"+script] = &fstest.MapFile{Data: []byte("#!/bin/sh\nexit 1\n")}
			}
		}
	}
	err = fs.WalkDir(dir, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("not a regular file: %s", path)
		}
		data, err := fs.ReadFile(dir, path)
		files["mail/"+role+"/"+path] = &fstest.MapFile{Data: data}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := apps.Load(files)
	if err != nil {
		t.Fatal(err)
	}
	return catalog["mail"]
}

// Both roles in a test see the same two networks. Docker detaches the default
// bridge when a user-defined network is added, so create both explicitly.
var mailNetworks sync.Map // *testing.T to []string, private first

func mailBridges(t *testing.T, ctx context.Context) []string {
	if pair, ok := mailNetworks.Load(t); ok {
		return pair.([]string)
	}
	var names []string
	for range 2 {
		n, err := network.New(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = n.Remove(context.Background()) })
		names = append(names, n.Name)
	}
	pair, _ := mailNetworks.LoadOrStore(t, names)
	t.Cleanup(func() { mailNetworks.Delete(t) })
	return pair.([]string)
}

func startMailRole(t *testing.T, s mailSetup, dir fs.FS) *mailGuest {
	t.Helper()
	bundle := mailBundle(t, s.Role, dir)
	image := lbInstallGuest("debian:trixie")
	ctx := budgetAfterPull(t, image, 6*time.Minute)
	networks := mailBridges(t, ctx)
	name := fmt.Sprintf("pc-mail-guest-%s-%d", s.Role, time.Now().UnixNano())
	boot := lbInit("systemd-sysv", "procps", "iproute2", "ca-certificates")
	// Test from the guest bridge, not the runner. Without forwarding, apt
	// can spend the whole boot budget waiting for the very first index.
	boot[2] = `if [ ! -x /sbin/init ]; then
  for try in 1 2 3; do
    timeout 10 bash -c 'exec 3<>/dev/tcp/deb.debian.org/80' && break
    [ "$try" != 3 ] || { echo 'mirror: deb.debian.org did not answer the guest in 3 tries; check bridge forwarding and DNS'; exit 100; }
  done
fi
` + boot[2]
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Name:       name,
			Image:      image,
			Cmd:        boot,
			Privileged: true,
			Tmpfs:      map[string]string{"/run": "", "/run/lock": ""},
			Mounts:     testcontainers.Mounts(testcontainers.VolumeMount("", "/var/lib/docker")),
			Networks:   networks,
		},
		Started: true,
	})
	if c != nil {
		t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	}
	if err != nil {
		t.Fatal(err)
	}
	g := &mailGuest{guestAgent: &guestAgent{t: t, c: c}, mailSetup: s, Manifest: bundle.Manifest}
	g.booted(ctx)
	info, err := c.Inspect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Both roles share the bridge. A sink in the test process can stand in for
	// either peer by listening on the bridge's gateway address.
	private, outside := info.NetworkSettings.Networks[networks[0]], info.NetworkSettings.Networks[networks[1]]
	if private == nil || outside == nil || !private.IPAddress.Is4() || !private.Gateway.Is4() || !outside.IPAddress.Is4() || !outside.Gateway.Is4() {
		t.Fatal("mail guest needs two IPv4 networks")
	}
	g.outsideIP = outside.Gateway.String()
	g.RoleFacts = apps.RoleFacts{PrivateIP: private.IPAddress.String(), PrivateGateway: private.Gateway.String(), PublicIP: outside.IPAddress.String()}
	if g.Facts == nil {
		g.Facts = map[string]apps.RoleFacts{}
	}
	g.Facts[g.Role] = g.RoleFacts
	for _, r := range g.Manifest.Roles {
		if _, ok := g.Facts[r.Name]; !ok {
			g.Facts[r.Name] = apps.RoleFacts{PrivateIP: g.PrivateGateway}
		}
	}
	g.put(ctx, "/root/mail.tar.gz", bundle.Archive, 0600)
	g.run(ctx, `set -eu
umask 077
mkdir -p /etc/proxcloud-app/secrets /etc/proxcloud-app/tls /opt/proxcloud-app/current
tar -xzf /root/mail.tar.gz -C /opt/proxcloud-app/current --wildcards '`+g.Role+`/*'
rm /root/mail.tar.gz`)
	if g.Reason == "" {
		g.Reason = "install"
	}
	g.push(ctx)
	g.CA, _, g.ca, g.caKey = testCert(t, nil, nil, []string{"guest.test"}, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour), true)
	g.Trust(ctx, g.CA)
	g.NewCertificate(ctx)
	g.Names(ctx)
	return g
}

func (g *mailGuest) put(ctx context.Context, path string, data []byte, mode int64) {
	g.t.Helper()
	if err := g.c.CopyToContainer(ctx, data, path, mode); err != nil {
		g.t.Fatal(err)
	}
}

func (g *mailGuest) Trust(ctx context.Context, ca string) {
	g.put(ctx, fmt.Sprintf("/usr/local/share/ca-certificates/mail-%d.crt", time.Now().UnixNano()), []byte(ca), 0644)
	g.run(ctx, "update-ca-certificates")
}

func (g *mailGuest) NewCertificate(ctx context.Context) *x509.Certificate {
	names := g.Manifest.CertificateNames(g.Role, g.Values)
	cert, key, leaf, _ := testCert(g.t, g.ca, g.caKey, names, time.Now().Add(-time.Minute), time.Now().Add(12*time.Hour), false)
	g.put(ctx, "/etc/proxcloud-app/tls/fullchain.pem", []byte(cert+g.CA), 0600)
	g.put(ctx, "/etc/proxcloud-app/tls/privkey.pem", []byte(key), 0600)
	return leaf
}

func (g *mailGuest) push(ctx context.Context) {
	values, secrets, problems := g.Manifest.CheckForm(g.Values, g.Secrets)
	if len(problems) != 0 {
		g.t.Fatal(problems)
	}
	generated, err := g.Manifest.Generate(g.Generated, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	g.Values, g.Secrets, g.Generated = values, secrets, generated
	env, err := g.Manifest.Env(g.Role, apps.Facts{ID: mailAppID, Reason: g.Reason, Roles: g.Facts, Values: values, Generated: generated})
	if err != nil {
		g.t.Fatal(err)
	}
	g.put(ctx, "/etc/proxcloud-app/env", []byte(env), 0600)
	files, _ := g.Manifest.SecretFiles(g.Role, secrets, generated)
	// A settings change can hide the relay password.
	for _, key := range g.delivered {
		if _, keep := files[key]; !keep {
			g.run(ctx, "rm -f /etc/proxcloud-app/secrets/"+key)
		}
	}
	g.delivered = nil
	for key, value := range files {
		g.put(ctx, "/etc/proxcloud-app/secrets/"+key, []byte(value), 0600)
		g.delivered = append(g.delivered, key)
	}
}

// Exec keeps output in memory. A failed script is not permission to log it.
func (g *mailGuest) Exec(ctx context.Context, cmd string) (int, string) {
	code, r, err := g.c.Exec(ctx, []string{"sh", "-c", cmd}, tcexec.Multiplexed())
	if err != nil {
		return -1, err.Error()
	}
	out, err := io.ReadAll(r)
	if err != nil {
		return -1, err.Error()
	}
	return code, string(out)
}

func (g *mailGuest) Apply(ctx context.Context, reason string) (int, string) {
	if reason != "" {
		g.Reason = reason
	}
	g.push(ctx)
	return g.Exec(ctx, "exec /bin/sh /opt/proxcloud-app/current/"+g.Role+"/apply")
}

// closedDNS checks that a fresh install names the closed port before it downloads anything.
func (g *mailGuest) closedDNS(ctx context.Context) {
	g.t.Helper()
	// Docker mounts the file, so write into it.
	g.run(ctx, "cp /etc/resolv.conf /run/mail-test-resolv && echo 'nameserver 127.0.0.1' > /etc/resolv.conf")
	code, log := g.Apply(ctx, "install")
	if code == 0 || !strings.Contains(log, "cannot look up public names") || !strings.Contains(log, "UDP and TCP port 53") {
		g.t.Fatalf("install without DNS exited %d without the reason:\n%s", code, log)
	}
	g.run(ctx, "cat /run/mail-test-resolv > /etc/resolv.conf")
}

func (g *mailGuest) Health(ctx context.Context) bool {
	code, _ := g.Exec(ctx, "exec timeout 20 /bin/sh /opt/proxcloud-app/current/"+g.Role+"/health")
	return code == 0
}

// Names replaces the test records. Accept resource records in zone-file syntax
// and explicit local-zone directives (for example, a zone that refuses queries).
func (g *mailGuest) Names(ctx context.Context, records ...string) {
	var b strings.Builder
	b.WriteString("server:\n")
	for _, zone := range []string{"test.", "2.0.192.in-addr.arpa.", "100.51.198.in-addr.arpa.", "113.0.203.in-addr.arpa."} {
		fmt.Fprintf(&b, "  local-zone: %q nodefault\n  domain-insecure: %q\n", zone, zone)
	}
	for _, rr := range records {
		if !strings.HasPrefix(rr, "local-zone:") && !strings.HasPrefix(rr, "local-data:") {
			// Backslash-escaping the double quotes of a TXT value changes its wire text.
			rr = "local-data: '" + rr + "'"
		}
		fmt.Fprintln(&b, "  "+rr)
	}
	dir := "/etc/unbound/unbound.conf.d"
	restart := "if systemctl is-active --quiet unbound; then systemctl restart unbound; fi"
	if g.Role == "mailbox" {
		dir = "/mailu/resolver.d"
		restart = `set -e
if command -v docker >/dev/null; then
  id=$(docker ps -q --filter label=com.docker.compose.service=resolver)
  if [ -n "$id" ]; then docker restart "$id"; fi
fi`
	}
	g.run(ctx, "mkdir -p "+dir)
	g.put(ctx, dir+"/90-test.conf", []byte(b.String()), 0644)
	g.run(ctx, restart)
}

// Argv samples the guest PID namespace, which includes children of its Docker
// daemon. Keep distinct command lines in memory, never in a file or test log.
func (g *mailGuest) Argv(ctx context.Context) func() func(string) bool {
	flag := fmt.Sprintf("/run/mail-watch-%d", time.Now().UnixNano())
	done := make(chan string, 1)
	go func() {
		code, out := g.Exec(ctx, `exec perl -e '
local $/;
open my $ready, ">", $ARGV[0] or die;
close $ready;
while (-e $ARGV[0]) {
    for my $path (glob "/proc/[0-9]*/cmdline") {
        open my $f, "<", $path or next;
        my $cmd = <$f>;
        print $cmd, "\0" if length($cmd) && !$seen{$cmd}++;
    }
    select undef, undef, undef, 0.020;
}' `+flag)
		if code != 0 {
			out = ""
		}
		done <- out
	}()
	g.run(ctx, `timeout 10 sh -c 'until test -f `+flag+`; do sleep 0.02; done'`)
	return func() func(string) bool {
		g.run(ctx, "rm "+flag)
		lines := <-done
		if lines == "" {
			g.t.Fatal("command line watcher failed")
		}
		return func(secret string) bool { return secret != "" && strings.Contains(lines, secret) }
	}
}

// smtpSink accepts deliveries in memory only. Stop closes existing connections
// too, so a sender cannot reuse a cached connection while the receiver is down.
type smtpSink struct {
	t    *testing.T
	Addr string

	mu        sync.Mutex
	listener  net.Listener
	active    map[net.Conn]bool
	refused   map[string]bool
	messages  []string
	greetings []string // EHLO or HELO for each accepted message
	tls       *tls.Config
	plain     string
	attempts  int
}

func newSMTPSink(t *testing.T, addr string) *smtpSink {
	t.Helper()
	s := &smtpSink{t: t, Addr: addr, active: map[net.Conn]bool{}, refused: map[string]bool{}}
	s.Start()
	t.Cleanup(s.Stop)
	return s
}

// StartTLS requires AUTH PLAIN over verified TLS for delivery. The caller can
// install the returned CA in the sending guest, or leave it untrusted.
func (s *smtpSink) StartTLS(name, user, password string) string {
	now := time.Now()
	pem, _, ca, key := testCert(s.t, nil, nil, []string{"relay-ca.test"}, now.Add(-time.Hour), now.Add(24*time.Hour), true)
	leaf, private, _, _ := testCert(s.t, ca, key, []string{name}, now.Add(-time.Minute), now.Add(12*time.Hour), false)
	pair, err := tls.X509KeyPair([]byte(leaf), []byte(private))
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tls = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	s.plain = base64.StdEncoding.EncodeToString([]byte("\x00" + user + "\x00" + password))
	return pem
}

func (s *smtpSink) AuthAttempts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attempts
}

func (s *smtpSink) Messages() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

func (s *smtpSink) Refuse(rcpt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refused[strings.ToLower(rcpt)] = true
}

func (s *smtpSink) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		_ = s.listener.Close()
		s.listener = nil
	}
	for c := range s.active {
		_ = c.Close()
	}
}

func (s *smtpSink) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener != nil {
		return
	}
	ln, err := net.Listen("tcp", s.Addr)
	if err != nil {
		s.t.Fatal(err)
	}
	s.listener, s.Addr = ln, ln.Addr().String()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			if s.listener != ln {
				s.mu.Unlock()
				_ = c.Close()
				return
			}
			s.active[c] = true
			go s.serve(c, s.tls, s.plain)
			s.mu.Unlock()
		}
	}()
}

func (s *smtpSink) serve(c net.Conn, cfg *tls.Config, plain string) {
	defer func() {
		_ = c.Close()
		s.mu.Lock()
		delete(s.active, c)
		s.mu.Unlock()
	}()
	_ = c.SetDeadline(time.Now().Add(2 * time.Minute))
	wire := textproto.NewConn(c)
	greeting, secure, authorized, recipient := "", false, cfg == nil, false
	reply := "220 sink.test ESMTP"
	for reply == "" || wire.PrintfLine("%s", reply) == nil {
		line, err := wire.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		reply = "250 OK"
		switch strings.ToUpper(verb) {
		case "EHLO":
			greeting = arg
			reply = "250-sink.test\r\n250 8BITMIME"
			if cfg != nil && !secure {
				reply = "250-sink.test\r\n250 STARTTLS"
			} else if secure {
				reply = "250-sink.test\r\n250 AUTH PLAIN"
			}
		case "STARTTLS":
			if secure || cfg == nil {
				reply = "454 TLS unavailable"
				continue
			}
			if wire.PrintfLine("220 Ready") != nil {
				return
			}
			conn := tls.Server(c, cfg)
			if conn.Handshake() != nil {
				return
			}
			wire, greeting, secure, reply = textproto.NewConn(conn), "", true, ""
		case "AUTH":
			s.mu.Lock()
			s.attempts++
			s.mu.Unlock()
			reply = "535 Authentication failed"
			if secure && arg == "PLAIN "+plain {
				authorized, reply = true, "235 Authenticated"
			}
		case "MAIL":
			recipient = false
			if greeting == "" {
				// The mail app's mailbox server requires a greeting as well.
				reply = "503 5.5.1 Error: send HELO/EHLO first"
			} else if !authorized {
				reply = "530 Authentication required"
			}
		case "RCPT":
			_, addr, _ := strings.Cut(arg, "<")
			addr, _, _ = strings.Cut(addr, ">")
			s.mu.Lock()
			refused := s.refused[strings.ToLower(addr)]
			s.mu.Unlock()
			if refused || addr == "" {
				reply = "550 5.1.1 Unknown recipient"
			} else {
				recipient = true
			}
		case "DATA":
			if !authorized || !recipient {
				reply = "503 Need an accepted recipient"
				continue
			}
			if wire.PrintfLine("354 Send message") != nil {
				return
			}
			data, err := wire.ReadDotBytes()
			if err != nil {
				return
			}
			// DotReader removes stuffing and converts CRLF to LF. Restore the
			// wire line endings for signature checks.
			s.mu.Lock()
			s.greetings = append(s.greetings, greeting)
			s.messages = append(s.messages, strings.ReplaceAll(string(data), "\n", "\r\n"))
			s.mu.Unlock()
			recipient = false
		case "RSET":
			recipient = false
		case "HELO":
			greeting = arg
		case "NOOP":
		case "QUIT":
			_ = wire.PrintfLine("221 Bye")
			return
		default:
			reply = "502 Command not implemented"
		}
	}
}

func TestMailGuest(t *testing.T) {
	ctx := t.Context()
	dir := fstest.MapFS{
		"apply": {Data: []byte(`#!/bin/sh
set -eu
. /etc/proxcloud-app/env
printf '%s %s %s\n' "$APP_ROLE" "$APP_REASON" "$FORM_MXHOST"
`)},
		"health": {Data: []byte(`#!/bin/sh
set -eu
cd /etc/proxcloud-app
test -s tls/fullchain.pem && test -s tls/privkey.pem && test -s secrets/subscriptionKey && test ! -e secrets/dkim
`)},
	}
	g := startMailRole(t, mailSetup{Role: "gateway", Values: map[string]any{"domain": "example.test"}, Secrets: apps.Secrets{"subscriptionKey": "fixture-only"}}, dir)
	g.Names(ctx, "mx.example.test. IN A "+g.PublicIP, `example.test. IN TXT "v=spf1 -all"`, "1.2.0.192.in-addr.arpa. IN PTR mx.example.test.")
	g.run(ctx, lbInstall("unbound", "bind9-dnsutils"))
	g.run(ctx, "systemctl restart unbound")
	if g.run(ctx, "dig @127.0.0.1 +short mx.example.test A") != g.PublicIP || g.run(ctx, "dig @127.0.0.1 +short example.test TXT") != `"v=spf1 -all"` || g.run(ctx, "dig @127.0.0.1 +short -x 192.0.2.1") != "mx.example.test." {
		t.Fatal("test records not available before apply")
	}
	g.Names(ctx, "mx.example.test. IN A 192.0.2.2")
	if g.run(ctx, "dig @127.0.0.1 +short mx.example.test A") != "192.0.2.2" {
		t.Fatal("resolver did not pick up changed test records")
	}
	stop := g.Argv(ctx)
	if code, log := g.Apply(ctx, "settings"); code != 0 || log != "gateway settings mx.example.test\n" || !g.Health(ctx) {
		t.Fatal("mail role did not receive its settings, files or certificate")
	}
	if code, _ := g.Exec(ctx, "sh -c 'sleep 0.2; :' argv-control"); code != 0 {
		t.Fatal("could not run watcher control")
	}
	if seen := stop(); !seen("argv-control") || seen(g.Secrets["subscriptionKey"]) {
		t.Fatal("watcher missed the control or a secret reached a command line")
	}
	s := newSMTPSink(t, net.JoinHostPort(g.PrivateGateway, "0"))
	_, port, _ := net.SplitHostPort(s.Addr)
	g.run(ctx, `timeout 5 bash -c 'exec 3<>/dev/tcp/`+g.PrivateGateway+`/`+port+`; read -r code msg <&3; test "$code" = 220'`)
}

func TestMailSMTPSink(t *testing.T) {
	s := newSMTPSink(t, "127.0.0.1:0")
	s.Refuse("unknown@example.test")
	c, err := smtp.Dial(s.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Text.PrintfLine("MAIL FROM:<>"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Text.ReadResponse(503); err != nil {
		t.Fatalf("MAIL before a greeting: %v", err)
	}
	if c.Mail("sender@example.test") != nil || c.Rcpt("unknown@example.test") == nil {
		t.Fatal("recipient refusal")
	}
	s.Stop()
	if c.Noop() == nil {
		t.Fatal("connection survived stop")
	}
	s.Start()
	const host, user, password = "relay.test", "sender", "test-only"
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM([]byte(s.StartTLS(host, user, password)))
	for _, name := range []string{"wrong.test", host} {
		c, err := smtp.Dial(s.Addr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		err = c.StartTLS(&tls.Config{RootCAs: roots, ServerName: name})
		if name != host {
			if err == nil || s.AuthAttempts() != 0 {
				t.Fatal("unexpected login or accepted a certificate for another host")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Auth(smtp.PlainAuth("", user, password, "127.0.0.1")); err != nil {
			t.Fatal(err)
		}
		if c.Mail("sender@example.test") != nil || c.Rcpt("user@example.test") != nil {
			t.Fatal("delivery refused")
		}
		w, err := c.Data()
		if err != nil {
			t.Fatal(err)
		}
		const message = "Subject: test\r\n\r\n.test\r\n"
		if _, err := io.WriteString(w, message); err != nil || w.Close() != nil || s.AuthAttempts() != 1 || !slices.Equal(s.Messages(), []string{message}) {
			t.Fatal("authenticated delivery failed or wire message changed")
		}
	}
}
