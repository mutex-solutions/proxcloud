package coding

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxPacked = 768 << 10 // base64 fits the 1 MiB exec output stream
	MaxPrompt = 128 << 10
)

//go:embed run.sh
var script string

// Install and the commands below read exactly their payload, not up to EOF:
// the sandbox exec stream can stay open until the command exits.
func Install() ([]string, []byte) {
	return []string{"sh", "-c", `set -eu
	d=${CODING_DIR:-/tmp/proxcloud-coding}
	mkdir -m 0755 "$d"
	head -c "$1" > "$d/run.sh"
	test "$(wc -c < "$d/run.sh")" -eq "$1"
	chmod 0755 "$d/run.sh"`, "install", strconv.Itoa(len(script))}, []byte(script)
}

func runner(args ...string) []string {
	return append([]string{"sh", "-c", `exec sh "${CODING_DIR:-/tmp/proxcloud-coding}/run.sh" "$@"`, "run.sh"}, args...)
}

func Clone(fullName, sha, token string) ([]string, []byte) {
	return runner("clone", fullName, sha, strconv.Itoa(len(token))), []byte(token)
}

func ApplyPatch(patch []byte) ([]string, []byte, error) {
	if len(patch) > 4<<20 {
		return nil, nil, errors.New("patch too large")
	}
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(patch); err != nil {
		return nil, nil, err
	}
	if err := w.Close(); err != nil {
		return nil, nil, err
	}
	if buf.Len() > 1<<20 {
		return nil, nil, errors.New("compressed patch too large for sandbox input")
	}
	return runner("apply", strconv.Itoa(buf.Len())), buf.Bytes(), nil
}

// Command keeps the key and prompt out of both the command line and Start.
func (s Start) Command(key, prompt string) ([]string, []byte, error) {
	a, ok := AgentByID(s.Agent)
	if !ok || !slices.Contains(a.Keys, s.KeyKind) {
		return nil, nil, errors.New("unsupported agent and key combination")
	}
	if err := ValidKey(s.KeyKind, key); err != nil {
		return nil, nil, err
	}
	if err := ValidModel(s.Agent, s.Model); err != nil {
		return nil, nil, err
	}
	if len(prompt) == 0 || len(prompt) > MaxPrompt || !utf8.ValidString(prompt) {
		return nil, nil, errors.New("invalid prompt")
	}
	if s.Minutes < 1 || s.Minutes > 60 {
		return nil, nil, errors.New("invalid time limit")
	}

	variable := strings.ToUpper(s.KeyKind) + "_API_KEY"
	var cmd []string
	switch s.Agent {
	case "claude":
		cmd = []string{"claude", "-p", "--output-format", "stream-json", "--verbose", "--dangerously-skip-permissions"}
		if s.Model != "" {
			cmd = append(cmd, "--model", s.Model)
		}
	case "codex":
		variable = "CODEX_API_KEY"
		cmd = []string{"codex", "exec", "--json", "--sandbox", "danger-full-access"}
		if s.Model != "" {
			cmd = append(cmd, "-m", s.Model)
		}
		cmd = append(cmd, "-")
	case "opencode":
		cmd = []string{"opencode", "run", "--format", "json", "--auto", "-m", s.Model}
	case "dsh":
		cmd = []string{"dsh", "--profile", "headless", "--permission-mode", "danger-full-access", "--json", "-"}
	}
	argv := runner("start", variable, strconv.Itoa(len(key)), strconv.Itoa(len(prompt)), strconv.Itoa(s.Minutes), "--")
	return append(argv, cmd...), []byte(key + prompt), nil
}

func Poll() []string           { return runner("poll") }
func Stop() []string           { return runner("stop") }
func Events() []string         { return runner("events") }
func Errors() []string         { return runner("errors") }
func Diff(sha string) []string { return runner("diff", sha) }
