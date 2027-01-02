package coding

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

type scriptBox struct {
	t                 *testing.T
	home, state, work string
}

func newBox(t *testing.T) scriptBox {
	t.Helper()
	if runtime.GOOS != "linux" || os.Geteuid() == 0 {
		t.Skip("run the sandbox script tests as a non-root Linux user")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	b := scriptBox{t, home, home + "/state", home + "/work"}
	t.Setenv("CODING_DIR", b.state)
	t.Setenv("CODING_HOME", home)
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	args, input := Install()
	b.run(0, args, input)
	if info, err := os.Stat(b.state); err != nil || info.Mode().Perm() != 0755 {
		t.Fatal("wrong runner directory mode")
	}
	return b
}

// Leave stdin open until the process exits, just like an exec without EOF.
func (b scriptBox) run(code int, args []string, input []byte) string {
	b.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = b.home
	cmd.WaitDelay = 2 * time.Second
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	w, err := cmd.StdinPipe()
	if err != nil {
		b.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		b.t.Fatal(err)
	}
	_, writeErr := w.Write(input)
	err = cmd.Wait()
	if cmd.ProcessState.ExitCode() != code || code == 0 && (err != nil || writeErr != nil) {
		b.t.Fatalf("expected exit %d, got %v (stdin: %v): %s", code, err, writeErr, stderr.String())
	}
	return out.String()
}

func (b scriptBox) write(name, data string, mode os.FileMode) {
	b.t.Helper()
	if err := os.WriteFile(name, []byte(data), mode); err != nil {
		b.t.Fatal(err)
	}
}

func (b scriptBox) wait(args []string, prefix string) string {
	b.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := b.run(0, args, nil); strings.HasPrefix(got, prefix) {
			return strings.TrimSpace(got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	b.t.Fatalf("did not see %q", prefix)
	return ""
}

func (b scriptBox) noInputOnDisk(values ...string) {
	b.t.Helper()
	err := filepath.WalkDir(b.home, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		for _, value := range values {
			if bytes.Contains(data, []byte(value)) {
				b.t.Errorf("private input in %s", path)
			}
		}
		return err
	})
	if err != nil {
		b.t.Fatal(err)
	}
}

func TestRunnerLifetime(t *testing.T) {
	for _, end := range []string{"stop", "timeout", "success"} {
		t.Run(end, func(t *testing.T) {
			b := newBox(t)
			if err := os.Mkdir(b.work, 0755); err != nil {
				t.Fatal(err)
			}
			if b.run(0, Poll(), nil) != "none\n" {
				t.Fatal("unexpected initial state")
			}
			const key = `sk-private'"\$(false)!!`
			prompt := "\nquotes ' \" $(false) 界\n" + strings.Repeat("λ", 60000) + "\n\n"
			b.write(b.home+"/codex", `#!/bin/sh
set -eu
[ "$PWD" = "$HOME/work" ]
trap 'exit 42' INT
key_digest=$(printf %s "$CODEX_API_KEY" | sha256sum)
prompt_digest=$(sha256sum)
printf 'diagnostic\n' >&2
printf 'ready %s %s %s\n' "$$" "$key_digest" "$prompt_digest"
if [ "$END" = success ]; then exit 0; fi
sleep 15
`, 0755)
			t.Setenv("END", end)
			args, input, err := (Start{Agent: "codex", KeyKind: "openai", Minutes: 10}).Command(key, prompt)
			if err != nil {
				t.Fatal(err)
			}
			if end == "timeout" {
				args[slices.Index(args, "--")-1] = "0.02" // 1.2 seconds
			}
			b.run(0, args, input)
			t.Cleanup(func() { b.run(0, Stop(), nil) })
			b.run(4, args, input)
			b.wait(Events(), "ready ")
			if end == "stop" {
				if b.run(0, Poll(), nil) != "running\n" {
					t.Fatal("agent did not outlive start")
				}
				pid := strings.Fields(b.run(0, Events(), nil))[1]
				ps := b.run(0, []string{"ps", "-p", pid, "-o", "args="}, nil)
				if !strings.Contains(ps, "codex") || strings.Contains(ps, key) || strings.Contains(ps, "quotes") {
					t.Fatal("unexpected process arguments")
				}
				b.noInputOnDisk(key, "quotes '")
				b.run(0, Stop(), nil)
			}
			want := map[string]string{"success": "exit 0", "timeout": "exit 124", "stop": "exit 42"}[end]
			if got := b.wait(Poll(), "exit "); got != want {
				t.Fatalf("got %s, want %s", got, want)
			}
			b.run(4, args, input)
			starts, err := os.ReadFile(b.state + "/starts")
			if err != nil || string(starts) != "start\n" {
				t.Fatal("not exactly one start")
			}
			events := b.run(0, Events(), nil)
			for _, value := range []string{key, prompt} {
				if !strings.Contains(events, fmt.Sprintf("%x", sha256.Sum256([]byte(value)))) {
					t.Fatal("input did not arrive intact")
				}
			}
			if b.run(0, Errors(), nil) != "diagnostic\n" {
				t.Fatal("lost diagnostics")
			}
		})
	}
}

func TestRunnerTails(t *testing.T) {
	b := newBox(t)
	for _, tc := range []struct {
		file string
		args []string
		size int
	}{{"events", Events(), 512 << 10}, {"errors", Errors(), 4 << 10}} {
		data := strings.Repeat("x", tc.size) + "end"
		b.write(b.state+"/"+tc.file, data, 0600)
		if b.run(0, tc.args, nil) != data[3:] {
			t.Errorf("wrong %s tail", tc.file)
		}
	}
}

func (b scriptBox) git(dir string, args ...string) string {
	b.t.Helper()
	return strings.TrimSpace(b.run(0, append([]string{"git", "-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.org"}, args...), nil))
}

func (b scriptBox) clone(source, sha string) {
	b.t.Helper()
	const token = "private-token-$(false)"
	encoded := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	args, input := Clone("owner/sample", sha, token)
	if strings.Contains(strings.Join(args, " "), token) || string(input) != token {
		b.t.Fatal("clone input leaked or missing")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		b.t.Fatal(err)
	}
	b.t.Setenv("REAL_GIT", git)
	b.t.Setenv("SOURCE", source)
	b.t.Setenv("HEADER_DIGEST", fmt.Sprintf("%x", sha256.Sum256([]byte("Authorization: Basic "+encoded))))
	// Verify the environment of just the fetch, then let real Git fetch over file://.
	b.write(b.home+"/git", `#!/bin/sh
set -eu
case " $* " in
    *" fetch "*)
        test "$GIT_CONFIG_COUNT" = 1
        test "$GIT_CONFIG_KEY_0" = http.https://github.com/.extraheader
        test "$(printf %s "$GIT_CONFIG_VALUE_0" | sha256sum | cut -d' ' -f1)" = "$HEADER_DIGEST"
        test "$GIT_TERMINAL_PROMPT:$GIT_LFS_SKIP_SMUDGE" = 0:1
        case " $* " in *"core.hooksPath=/dev/null"*"--depth=50"*"https://github.com/owner/sample.git "*) ;; *) exit 1 ;; esac
        export GIT_CONFIG_COUNT=2 GIT_CONFIG_KEY_1="url.file://$SOURCE.insteadOf" GIT_CONFIG_VALUE_1=https://github.com/owner/sample.git
        ;;
    *) test -z "${GIT_CONFIG_VALUE_0:-}" ;;
esac
exec "$REAL_GIT" "$@"
`, 0755)
	b.run(0, args, input)
	b.noInputOnDisk(token, encoded)
	if b.git(b.work, "rev-parse", "HEAD") != sha {
		b.t.Fatal("wrong commit")
	}
}

func (b scriptBox) patch(sha string) []byte {
	b.t.Helper()
	packed, err := base64.StdEncoding.DecodeString(b.run(0, Diff(sha), nil))
	if err != nil {
		b.t.Fatal(err)
	}
	r, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		b.t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, 4<<20+1))
	if err != nil {
		b.t.Fatal(err)
	}
	return data
}

func TestRunnerPatch(t *testing.T) {
	b := newBox(t)
	source := t.TempDir()
	b.git(source, "init", "-q")
	for _, name := range []string{"changed", "deleted", "committed"} {
		b.write(source+"/"+name, "old\n", 0644)
	}
	b.git(source, "add", "-A")
	b.git(source, "commit", "-qm", "base")
	sha := b.git(source, "rev-parse", "HEAD")
	b.git(source, "commit", "--allow-empty", "-qm", "later")
	b.clone(source, sha)
	if len(b.patch(sha)) != 0 {
		t.Fatal("non-empty initial patch")
	}
	b.write(b.work+"/committed", "committed\n", 0644)
	b.git(b.work, "commit", "-qam", "during turn")
	b.write(b.work+"/changed", "changed\n", 0644)
	b.write(b.work+"/new ü", "new\n", 0755)
	if err := os.Remove(b.work + "/deleted"); err != nil {
		t.Fatal(err)
	}
	b.write(b.work+"/.gitattributes", "changed diff=unsafe filter=unsafe\n", 0644)
	for _, config := range []string{"diff.external", "diff.unsafe.textconv", "filter.unsafe.clean", "core.fsmonitor"} {
		b.git(b.work, "config", config, "touch \"$HOME/ran\"")
	}
	if err := os.MkdirAll(b.work+"/.git/hooks", 0755); err != nil {
		t.Fatal(err)
	}
	b.write(b.work+"/.git/hooks/post-index-change", "#!/bin/sh\ntouch \"$HOME/ran\"\n", 0755)
	patch := b.patch(sha)
	for _, part := range []string{"+committed\n", "+changed\n", "new file mode 100755", "+++ b/new ü", "+new\n", "deleted file mode 100644", "--- a/deleted\n+++ /dev/null"} {
		if !bytes.Contains(patch, []byte(part)) {
			t.Errorf("patch lacks %q", part)
		}
	}
	if _, err := os.Stat(b.home + "/ran"); !os.IsNotExist(err) {
		t.Fatal("ran a checkout program")
	}
	if err := os.Rename(b.work+"/.git", b.home+"/old-git"); err != nil {
		t.Fatal(err)
	}
	b.write(b.work+"/.git", "broken\n", 0644)
	if !bytes.Equal(b.patch(sha), patch) {
		t.Fatal("diff depended on the agent's .git")
	}
	t.Run("follow-up", func(t *testing.T) {
		// Use the original Git binary, not the first box's fetch wrapper.
		t.Setenv("PATH", strings.TrimPrefix(os.Getenv("PATH"), b.home+":"))
		next := newBox(t)
		next.clone(source, sha)
		args, in, err := ApplyPatch(patch)
		if err != nil {
			t.Fatal(err)
		}
		next.run(0, args, in)
		if !bytes.Equal(next.patch(sha), patch) || next.git(next.work, "diff", "--name-only") != "" {
			t.Fatal("patch and index did not round trip")
		}
		next.run(2, args, in)
	})
	for _, data := range []string{strings.Repeat("x", 5<<20), base64.StdEncoding.EncodeToString(randomBytes(t, 1100<<10))} {
		b.write(b.work+"/large", data, 0644)
		if out := b.run(3, Diff(sha), nil); out != "" {
			t.Fatal("oversized patch returned partial data")
		}
	}
	if _, _, err := ApplyPatch(randomBytes(t, 1100<<10)); err == nil {
		t.Fatal("accepted oversized compressed input")
	}
}

func TestRunnerDiffAttributes(t *testing.T) {
	b := newBox(t)
	source := t.TempDir()
	b.git(source, "init", "-q")
	b.write(source+"/.gitattributes", "*.lock -diff\n*.snap binary\n", 0644)
	for _, name := range []string{"a.lock", "b.snap"} {
		b.write(source+"/"+name, "old\n", 0644)
	}
	b.git(source, "add", "-A")
	b.git(source, "commit", "-qm", "base")
	sha := b.git(source, "rev-parse", "HEAD")
	b.clone(source, sha)
	b.write(b.work+"/a.lock", "new\n", 0644)
	b.write(b.work+"/b.snap", "new\n", 0644)
	p, err := ParsePatch(b.patch(sha))
	if err != nil || len(p.Files()) != 2 {
		t.Fatal("missing text edits", err)
	}
	b.write(b.work+"/a.lock", "new\x00\n", 0644)
	if _, err := ParsePatch(b.patch(sha)); err == nil || err.(*PatchError).Code != CodeBinary {
		t.Fatal("expected a binary refusal", err)
	}
}

func TestRunnerNestedRepositories(t *testing.T) {
	b := newBox(t)
	lib, source := t.TempDir(), t.TempDir()
	b.git(lib, "init", "-q")
	b.write(lib+"/file", "library\n", 0644)
	b.git(lib, "add", "file")
	b.git(lib, "commit", "-qm", "library")
	b.git(source, "init", "-q")
	b.git(source, "submodule", "add", "-q", lib, "deps/lib")
	b.write(source+"/tracked", "old\n", 0644)
	b.git(source, "add", "tracked")
	b.git(source, "commit", "-qm", "base")
	sha := b.git(source, "rev-parse", "HEAD")
	b.clone(source, sha)
	b.git(b.work, "submodule", "update", "--init")
	b.write(b.work+"/tracked", "edited\n", 0644)
	b.git(b.work, "clone", "-q", lib, "copy")
	b.git(b.work, "init", "-q", "starter")
	b.write(b.work+"/starter/file", "new\n", 0644)

	patch := string(b.patch(sha))
	for _, part := range []string{"+edited\n", "+++ b/copy/file\n", "+library\n", "+++ b/starter/file\n", "+new\n"} {
		if !strings.Contains(patch, part) {
			t.Errorf("patch lacks %q", part)
		}
	}
	if strings.Count(patch, "diff --git ") != 3 || strings.Contains(patch, "mode 160000") {
		t.Fatal("patch included Git metadata or a submodule change")
	}
	if b.git(b.work+"/deps/lib", "rev-parse", "HEAD") != b.git(lib, "rev-parse", "HEAD") {
		t.Fatal("base submodule no longer initialized")
	}

	// The Git directory of the submodule is lost together with the checkout's.
	if err := os.RemoveAll(b.work + "/.git"); err != nil {
		t.Fatal(err)
	}
	if again := string(b.patch(sha)); again != patch {
		t.Fatalf("patch changed after the checkout lost its Git metadata:\n%s", again)
	}
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return buf
}
