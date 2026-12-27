package pve

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

// Every script that reaches an appliance opens by masking sshd: the install of a new one, and each apply, which is
// how an appliance of an older release gets it (R4-o1 of v0.11.1-rc.2).
func TestEveryPushMasksSSH(t *testing.T) {
	const masks = "disable --now ssh.service ssh.socket\nmask --now ssh.service ssh.socket\n"
	// The line as the shell runs it: both units are disabled, then masked, and it answers 0 whatever systemctl says.
	for _, shell := range lbguesttest.Shells() {
		g := lbguesttest.New(t)
		asks := func(when, want string) {
			t.Helper()
			g.Unstub("systemctl-calls")
			if exit, _, stderr := g.Run(shell, lbNoSSH+"exit 0"); exit != 0 {
				t.Fatalf("%s, %s: the line that masks sshd: exit %d %s", shell, when, exit, stderr)
			}
			if calls, _ := os.ReadFile(g.Path("stub/systemctl-calls")); string(calls) != want {
				t.Errorf("%s, %s: the line that masks sshd asked systemctl:\n%swant:\n%s", shell, when, calls, want)
			}
		}
		asks("the first push", masks)
		// The two commands reload the guest's systemd four times: once the units are off, no push repeats them.
		asks("every push after it", "")
		// Anything of it undone is done again.
		for _, unit := range []string{"ssh.service", "ssh.socket"} { // Ubuntu's sshd listens by the socket, its service inactive
			g.Stub("active", unit+"\n")
			asks(unit+" runs", masks)
			g.Unstub("active")
			g.Remove("/etc/systemd/system/" + unit)
			asks(unit+" is not masked", masks)
		}
		if err := os.Symlink("/usr/lib/systemd/system/ssh.service", g.Path("/etc/systemd/system/sshd.service")); err != nil {
			t.Fatal(err)
		}
		asks("sshd's alias is back", masks)
	}
	for name, script := range map[string]string{"haproxy apply": haproxyReload, "keepalived apply": lbKeepalivedApply, "udp apply": lvsApply} {
		if !strings.HasPrefix(script, lbNoSSH) {
			t.Errorf("the %s does not open with the mask of sshd", name)
		}
	}
	for name, script := range map[string]string{"install": haproxyInstall, "pair install": lbPairInstall, "udp install": lvsInstall} {
		if !strings.HasPrefix(script, "flock -n -o /run/proxcloud-lb-install.lock sh -c '"+lbNoSSH) {
			t.Errorf("the %s does not open with the mask of sshd, under the lock of the installs", name)
		}
	}
}

// A push starts the install whenever the packages are missing and apt-get does not run yet, and masking sshd comes
// before apt-get: on a guest whose systemd is slow, every push of that time started one more, all of them waited for
// systemd, and an install of 20 seconds took ten minutes. Now one install runs, whatever asks for another.
func TestOneInstallAtATime(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock on this machine")
	}
	for _, shell := range lbguesttest.Shells() {
		t.Run(shell, func(t *testing.T) {
			g := lbguesttest.New(t)
			lines := func(file string) int {
				raw, _ := os.ReadFile(g.Path("stub/" + file))
				return strings.Count(string(raw), "\n")
			}
			run := func(script string) chan struct{} {
				done := make(chan struct{})
				go func() { defer close(done); g.Run(shell, script) }()
				return done
			}
			ended := func(what string, done chan struct{}) {
				t.Helper()
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Errorf("%s did not end; systemctl was asked %d times, want 1", what, lines("systemctl-calls"))
				}
			}
			g.Stub("systemctl-busy", "")
			first := run(lbPairInstall)
			for end := time.Now().Add(10 * time.Second); lines("systemctl-calls") == 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the install did not start")
				}
			}
			var more []chan struct{}
			for _, script := range []string{lbPairInstall, haproxyInstall, lvsInstall} {
				more = append(more, run(script))
			}
			for _, done := range more {
				ended("an install started while one waits for systemd", done)
			}
			if n := lines("systemctl-calls"); n != 1 {
				t.Errorf("systemctl was asked %d times while the first install waits for it, want 1", n)
			}
			g.Unstub("systemctl-busy")
			for _, done := range append(more, first) {
				ended("an install", done)
			}
			if n := lines("apt-calls"); n != 2 {
				t.Errorf("apt-get ran %d times, want an update and one install", n)
			}
			// The lock went with the install, and not with the process apt-get left behind: the next one that is needed runs.
			ended("the next install", run(lbPairInstall))
			if n := lines("apt-calls"); n != 4 {
				t.Errorf("apt-get ran %d times after another install, want 4", n)
			}
		})
	}
}
