package apps

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The mail gateway delivers a mail whose virus scan failed. The check that runs before the scan must
// not answer for such a mail until the gateway has given up on it.
func TestMailCustomCheck(t *testing.T) {
	bin := t.TempDir()
	for name, script := range map[string]string{
		"clamdscan": "#!/bin/sh\n[ \"$3\" = /spool/mail ] || exit 9\necho scan >> \"$CALLS\"\nprintf '%s\\n' \"$OUTPUT\"\nexit \"$CODE\"\n",
		"sleep":     "#!/bin/sh\n",
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, code, output, seconds, want string
		exit                              int
	}{
		{"clean", "0", "/spool/mail: OK", "0", "v1\nOK\n", 0},
		{"virus", "1", "/spool/mail: Eicar-Test-Signature FOUND", "0", "v1\nVIRUS: Eicar-Test-Signature\n", 0},
		{"virus without a name", "1", "", "0", "v1\nVIRUS: unknown\n", 0},
		{"heuristic", "1", "/spool/mail: Heuristics.Encrypted.Zip FOUND", "0", "v1\nOK\n", 0},
		// Bash counts on from SECONDS: begin one second before the end.
		{"access denied", "2", "/spool/mail: Access denied. ERROR", "121", "", 1},
		{"no scanner", "2", "ERROR: Could not connect to clamd", "121", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := filepath.Join(t.TempDir(), "calls")
			cmd := exec.Command("bash", "../../apps/mail/gateway/custom-check", "v1", "/spool/mail")
			cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "CALLS=" + calls, "CODE=" + tc.code, "OUTPUT=" + tc.output, "SECONDS=" + tc.seconds}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, _ := cmd.Output()
			if string(out) != tc.want || cmd.ProcessState.ExitCode() != tc.exit {
				t.Fatalf("exit %d, %q; want %d, %q", cmd.ProcessState.ExitCode(), out, tc.exit, tc.want)
			}
			if tc.exit != 0 {
				if log, err := os.ReadFile(calls); err != nil || strings.Count(string(log), "scan") < 2 {
					t.Errorf("did not try again: %q, %v", log, err)
				}
				if !strings.Contains(stderr.String(), tc.output) {
					t.Errorf("the log does not say why: %q", stderr.String())
				}
			}
		})
	}
}
