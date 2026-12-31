package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/sandboxenv"
)

func TestRunExecKillsTheCommandsProcessGroupAtTheLimit(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	// The writer is a child of the shell: killing the shell alone would leave it running, with the pipe open.
	code := runExec(200*time.Millisecond, []string{"sh", "-c", `(sleep 5; echo late) & wait`})
	os.Stdout = stdout
	w.Close()
	out, err := io.ReadAll(r) // ends once nothing the command started holds the pipe
	if code != sandboxenv.ExecTimedOut || err != nil || len(out) != 0 {
		t.Fatalf("code %d, output %q (%v): want %d and nothing written after the kill", code, out, err, sandboxenv.ExecTimedOut)
	}
}

func TestRunExecAnswersWithTheCommandsOwnCode(t *testing.T) {
	if code := runExec(time.Minute, []string{"sh", "-c", "exit 7"}); code != 7 {
		t.Fatalf("exit code %d, want 7", code)
	}
	if code := runExec(time.Minute, []string{"sh", "-c", "kill -TERM $$"}); code != 128+15 {
		t.Fatalf("signalled command: %d, want 143", code)
	}
	if code := runExec(time.Minute, []string{"no-such-binary-xyz"}); code != sandboxenv.ExecFailed {
		t.Fatalf("missing executable: %d, want %d", code, sandboxenv.ExecFailed)
	}
}

// A command sees the image's and the caller's variables, not the sandbox's own.
func TestRunExecHidesTheSandboxsOwnEnvironment(t *testing.T) {
	t.Setenv("PROXCLOUD_ENVD_ACCESS_TOKEN", "token")
	t.Setenv("KUBERNETES_SERVICE_HOST", "192.0.2.1")
	t.Setenv("CALLERS", "a b")
	check := `[ "$CALLERS" = "a b" ] && [ -n "$PATH" ] && ! env | grep -E '^(PROXCLOUD|KUBERNETES)_'`
	if code := runExec(time.Minute, []string{"sh", "-c", check}); code != 0 {
		t.Fatalf("exit code %d: the command sees the sandbox's own variables, or not its caller's", code)
	}
}

func TestExecModeNeedsALimitAndACommandAndIsNeverPID1(t *testing.T) {
	for _, tc := range []struct {
		args []string
		pid  int
		want string
	}{
		{[]string{"-exec", "1m0s", "sh", "-c", "true"}, 42, "-exec"},
		{[]string{"-exec", "1m0s", "sh"}, 1, ""},
		{[]string{"-exec", "1m0s"}, 42, ""},
		{[]string{"-exec", "soon", "sh"}, 42, ""},
		{[]string{"-exec", "0s", "sh"}, 42, ""},
		{[]string{"-ready", "-exec"}, 42, "-ready -exec"},
		{[]string{"-ready", "-exec"}, 1, ""},
		{[]string{"-ready", "other"}, 42, ""},
	} {
		if m, err := runMode(tc.args, tc.pid); m != tc.want || (err == nil) != (tc.want != "") {
			t.Fatalf("%v pid=%d: mode %q, %v", tc.args, tc.pid, m, err)
		}
	}
}

// The portal recognises a sandbox-init without -exec by what it writes for arguments it does not know.
func TestUnknownArgumentsStartWithThePrefixThePortalReads(t *testing.T) {
	_, err := runMode([]string{"-no-such-mode", "x"}, 42)
	if err == nil || !strings.HasPrefix("sandbox-init: "+err.Error(), sandboxenv.ExecUnknownPrefix) {
		t.Fatalf("main writes %q, want the prefix %q", err, sandboxenv.ExecUnknownPrefix)
	}
}
