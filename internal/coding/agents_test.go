package coding

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestAgentCommands(t *testing.T) {
	keys := map[string]string{
		"anthropic": "sk-ant-api-sample", "openai": "sk-openai-sample",
		"openrouter": "sk-or-v1-sample", "deepseek": "sk-deepseek-sample",
	}
	for _, k := range KeyKinds() {
		if k.Title == "" || k.Help == "" || ValidKey(k.ID, keys[k.ID]) != nil {
			t.Errorf("invalid key kind %q", k.ID)
		}
	}
	for _, a := range Agents() {
		if a.Template != a.ID || a.Title == "" || a.ModelRequired != (a.ID == "opencode") {
			t.Errorf("unexpected agent: %+v", a)
		}
		for _, kind := range a.Keys {
			if !slices.ContainsFunc(KeyKinds(), func(k KeyKind) bool { return k.ID == kind }) {
				t.Errorf("missing key kind %s for %s", kind, a.ID)
			}
		}
	}
	if len(Agents()) != 4 || len(KeyKinds()) != len(keys) {
		t.Fatal("incomplete catalog")
	}
	const opencode = "opencode run --format json --auto -m "
	for _, tt := range []struct{ agent, kind, variable, model, cmd string }{
		{"claude", "anthropic", "ANTHROPIC_API_KEY", "", "claude -p --output-format stream-json --verbose --dangerously-skip-permissions"},
		{"claude", "anthropic", "ANTHROPIC_API_KEY", "opus", "claude -p --output-format stream-json --verbose --dangerously-skip-permissions --model opus"},
		{"codex", "openai", "CODEX_API_KEY", "", "codex exec --json --sandbox danger-full-access -"},
		{"codex", "openai", "CODEX_API_KEY", "example-2", "codex exec --json --sandbox danger-full-access -m example-2 -"},
		{"opencode", "anthropic", "ANTHROPIC_API_KEY", "anthropic/x", opencode + "anthropic/x"},
		{"opencode", "openai", "OPENAI_API_KEY", "openai/x", opencode + "openai/x"},
		{"opencode", "openrouter", "OPENROUTER_API_KEY", "openrouter/example/x", opencode + "openrouter/example/x"},
		{"opencode", "deepseek", "DEEPSEEK_API_KEY", "deepseek/x", opencode + "deepseek/x"},
		{"dsh", "deepseek", "DEEPSEEK_API_KEY", "", "dsh --profile headless --permission-mode danger-full-access --json -"},
	} {
		s := Start{tt.agent, tt.model, tt.kind, 30}
		key, prompt := keys[tt.kind], "test 🙂"
		args, input, err := s.Command(key, prompt)
		want := fmt.Sprintf("start %s %d %d 30 -- %s", tt.variable, len(key), len(prompt), tt.cmd)
		i := slices.Index(args, "start")
		if err != nil || i < 0 || !slices.Equal(args[i:], strings.Fields(want)) || string(input) != key+prompt {
			t.Errorf("wrong command or input for %s/%s: %v", tt.agent, tt.kind, err)
		}
		for _, value := range []string{key, prompt} {
			if strings.Contains(fmt.Sprint(s, args), value) {
				t.Error("command exposes input")
			}
		}
	}
}

func TestCommandValidation(t *testing.T) {
	for _, value := range []string{"", "sk-1234", "bad-prefix", "sk-123 4", "sk-123\n4", "sk-123\x7f4", "sk-秘密", "sk-" + strings.Repeat("k", 510)} {
		if err := ValidKey("openai", value); err == nil || value != "" && strings.Contains(err.Error(), value) {
			t.Error("invalid key accepted or exposed")
		}
	}
	for _, n := range []int{8, 512} {
		if err := ValidKey("openai", "sk-"+strings.Repeat("~", n-3)); err != nil {
			t.Error(err)
		}
	}
	if ValidKey("other", "sk-sample") == nil || ValidKey("anthropic", "sk-sample") == nil || ValidKey("openrouter", "sk-sample") == nil {
		t.Error("missing key provider or prefix accepted")
	}
	for _, model := range []string{"-m", "a b", "$(cmd)", "x\n", strings.Repeat("a", 101)} {
		if ValidModel("codex", model) == nil {
			t.Errorf("accepted model %q", model)
		}
	}
	if ValidModel("codex", "a.b_c:@-/1") != nil || ValidModel("opencode", "model") == nil || ValidModel("opencode", "openai/") == nil ||
		ValidModel("dsh", "") != nil || ValidModel("dsh", "deepseek-chat") == nil {
		t.Error("wrong model syntax")
	}
	for _, s := range []Start{
		{"claude", "", "openai", 30}, {"unknown", "", "openai", 30}, {"opencode", "", "openai", 30},
		{"codex", "--flag", "openai", 30}, {"codex", "", "openai", 0}, {"codex", "", "openai", 61},
	} {
		if args, in, err := s.Command("sk-secret", "private prompt"); err == nil || args != nil || in != nil || strings.Contains(err.Error(), "sk-secret") || strings.Contains(err.Error(), "private prompt") {
			t.Errorf("unsafe command for %+v", s)
		}
	}
}
