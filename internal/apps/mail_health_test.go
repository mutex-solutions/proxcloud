package apps

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

// mailTool puts a command on the guest.
func mailTool(t *testing.T, g *lbguesttest.Guest, name, body string) {
	t.Helper()
	g.Write("bin/"+name, "#!/bin/bash\nR='"+g.Path("")+"'\n"+body+"\n")
	if err := os.Chmod(g.Path("bin/"+name), 0o755); err != nil {
		t.Fatal(err)
	}
}

func needPython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("python3 is required in CI")
		}
		t.Skip("python3 is not installed")
	}
}

func mailFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := appfiles.FS.ReadFile("mail/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// swap replaces a text that the script must hold once.
func swap(t *testing.T, script, from, to string) string {
	t.Helper()
	if strings.Count(script, from) != 1 {
		t.Fatalf("the script holds %q %d times", from, strings.Count(script, from))
	}
	return strings.Replace(script, from, to, 1)
}

// mailServer answers MAIL, a recipient named postmaster and any other recipient with the given codes.
func mailServer(t *testing.T, mail, postmaster, other int) (port string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				fmt.Fprint(c, "220 mail.example.org ESMTP\r\n")
				for lines := bufio.NewScanner(c); lines.Scan(); {
					code, line := 250, strings.ToLower(lines.Text())
					switch {
					case line == "quit":
						code = 221
					case strings.HasPrefix(line, "ehlo"):
						fmt.Fprint(c, "250-mail.example.org\r\n")
					case strings.HasPrefix(line, "mail"):
						code = mail
					case strings.HasPrefix(line, "rcpt") && mail != 250:
						code = 503
					case strings.HasPrefix(line, "rcpt to:<postmaster@example.org>"):
						code = postmaster
					case strings.HasPrefix(line, "rcpt"):
						code = other
					}
					fmt.Fprintf(c, "%d answer\r\n", code)
				}
			}()
		}
	}()
	_, port, _ = net.SplitHostPort(l.Addr().String())
	return port
}

// The accounts in Mailu are the customer's, postmaster too: an app without it is as healthy as one that has it.
func TestMailHealthWithoutPostmaster(t *testing.T) {
	t.Parallel()
	needPython(t)
	g := lbguesttest.New(t)
	g.Write("/mailu/compose.yaml", "")
	g.Write("/etc/proxcloud-app/env", "FORM_DOMAIN=example.org\nFORM_WEBHOST=mail.example.org\nROLE_MAILBOX_PRIVATE_IP=127.0.0.1\n")
	// One healthy container, one certificate, and no alias for every name.
	mailTool(t, g, "docker", `case "$*" in "compose config --services") echo smtp;; "compose ps "*) echo "smtp healthy";; *) exit 1;; esac`)
	mailTool(t, g, "openssl", `case "$*" in "x509 -noout"*) cat >/dev/null;; esac
echo same`)
	mailbox := swap(t, mailFile(t, "mailbox/health"), "cd /mailu\n", "cd '"+g.Path("mailu")+"'\n")
	// Of the gateway's check only the question to the mailbox server: the rest needs the gateway itself.
	_, gateway, _ := strings.Cut(mailFile(t, "gateway/health"), "<<'PY'\n")
	gateway, _, found := strings.Cut(gateway, "\nwith smtplib.SMTP(local_hostname=")
	if !found {
		t.Fatal("the gateway's check has another form")
	}
	for _, tc := range []struct {
		name                    string
		mail, postmaster, other int
		mailbox, gateway        bool
	}{
		{"as installed", 250, 250, 550, true, true},
		{"postmaster removed", 250, 550, 550, true, true},
		{"postmaster forwarded", 250, 251, 550, true, true},
		{"no clear answer", 250, 451, 550, false, false},
		{"no sender", 451, 250, 550, false, false},
		{"takes every name", 250, 250, 250, false, true},
	} {
		port := mailServer(t, tc.mail, tc.postmaster, tc.other)
		exit, _, stderr := g.Run("bash", swap(t, mailbox, "/dev/tcp/$ROLE_MAILBOX_PRIVATE_IP/25", "/dev/tcp/$ROLE_MAILBOX_PRIVATE_IP/"+port))
		if (exit == 0) != tc.mailbox {
			t.Errorf("%s: mailbox exit %d, want healthy=%t: %s", tc.name, exit, tc.mailbox, stderr)
		}
		exit, _, stderr = g.Run("sh", `exec python3 -c "$@"`, "sh", swap(t, gateway, "smtplib.SMTP(mailbox, 25,", "smtplib.SMTP(mailbox, "+port+","),
			"mx.example.org", "example.org", "192.0.2.1", "192.0.2.2", "127.0.0.1")
		if (exit == 0) != tc.gateway {
			t.Errorf("%s: gateway exit %d, want healthy=%t: %s", tc.name, exit, tc.gateway, stderr)
		}
	}
}
