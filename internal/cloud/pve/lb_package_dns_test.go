package pve

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

// Run the actual asynchronous install and the next ready check. No DNS lookup or apt access is needed:
// apt's own diagnostics are the evidence, and the command must never return their contents to the caller.
func TestLBPackageDNSRetry(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("no flock on this machine")
	}
	for _, shell := range lbguesttest.Shells() {
		for _, tc := range []struct {
			name, ready, install, step, diagnostic string
		}{
			{"single", haproxyReady, haproxyInstall, "update", "W: Failed to fetch http://mirror.invalid/InRelease  Temporary failure resolving 'mirror.invalid'"},
			{"pair", lbPairReady, lbPairInstall, "install", "E: Failed to fetch https://mirror.invalid/package.deb  Could not resolve 'mirror.invalid'"},
			{"udp", lvsReady, lvsInstall, "install", "Error: Failed to fetch https://mirror.invalid/package.deb  Temporary failure resolving 'mirror.invalid'"},
		} {
			t.Run(shell+"/"+tc.name, func(t *testing.T) {
				ps, g, _ := preparedGuest(t, shell)
				g.Stub("dpkg-haproxy", "\n")
				g.Stub("apt-"+tc.step+"-stderr", tc.diagnostic+"\n")
				g.Stub("apt-install-fails", "")
				if exit, out, stderr := g.Run(shell, tc.install); exit != 100 || out != "" || stderr != "" {
					t.Fatalf("failed install: exit %d, out %q, err %q", exit, out, stderr)
				}
				check := func(want error, calls int) {
					t.Helper()
					err := ps.lbReady(t.Context(), "n1", 100, tc.ready, tc.install)
					if !errors.Is(err, want) || (err != nil && (!errors.Is(err, ErrLBNotReady) || strings.Contains(err.Error(), "mirror.invalid"))) {
						t.Fatalf("ready: %v, want %v", err, want)
					}
					if want == ErrLBPackageDNS && LBHoldClass(err) != "package-dns" {
						t.Fatalf("hold class %s", LBHoldClass(err))
					}
					if got := stubLines(g, "apt-calls"); len(got) != calls {
						t.Fatalf("apt calls %v, want %d", got, calls)
					}
				}
				g.Stub("pgrep", "apt-get\n")
				check(ErrLBPackageDNS, 2) // a previous error must not start a second install
				g.Unstub("dpkg-haproxy")
				check(nil, 2) // installed wins over a stale flag and a busy package manager
				g.Stub("dpkg-haproxy", "\n")
				g.Unstub("pgrep")
				g.Stub("apt-"+tc.step+"-stderr", "E: Failed to fetch http://mirror.invalid/pkg  Connection refused\n")
				check(ErrLBPackageDNS, 4) // report the previous failure but still retry
				check(ErrLBInstalling, 6) // an unrelated error replaces it
				g.Stub("apt-"+tc.step+"-stderr", tc.diagnostic+"\n")
				check(ErrLBInstalling, 8)
				g.Unstub("apt-install-fails")
				check(ErrLBPackageDNS, 10)
				check(ErrLBInstalling, 12) // a successful install clears the flag even with a warning
			})
		}
	}
}
