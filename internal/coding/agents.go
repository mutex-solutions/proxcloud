// Package coding prepares a single coding task turn in a disposable sandbox.
package coding

import (
	"errors"
	"regexp"
	"strings"
)

type Agent struct {
	ID            string   `json:"id"`
	Title         string   `json:"title"`
	Template      string   `json:"-"`
	Keys          []string `json:"keyKinds"`
	ModelRequired bool     `json:"modelRequired"`
	ModelFixed    bool     `json:"modelFixed,omitempty"` // its command takes no model
}

type KeyKind struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Help  string `json:"help"`
}

func Agents() []Agent {
	return []Agent{
		{"claude", "Claude Code", "claude", []string{"anthropic"}, false, false},
		{"codex", "Codex", "codex", []string{"openai"}, false, false},
		{"opencode", "OpenCode", "opencode", []string{"anthropic", "openai", "openrouter", "deepseek"}, true, false},
		{"dsh", "DeepSeek Harness", "dsh", []string{"deepseek"}, false, true},
	}
}

func AgentByID(id string) (Agent, bool) {
	for _, a := range Agents() {
		if a.ID == id {
			return a, true
		}
	}
	return Agent{}, false
}

func KeyKinds() []KeyKind {
	return []KeyKind{
		{ID: "anthropic", Title: "Anthropic", Help: "Create an API key under API Keys in the Claude Console."},
		{ID: "openai", Title: "OpenAI", Help: "Create a project API key on the OpenAI Platform API keys page."},
		{ID: "openrouter", Title: "OpenRouter", Help: "Create an API key under Keys in OpenRouter settings."},
		{ID: "deepseek", Title: "DeepSeek", Help: "Create an API key on the DeepSeek Platform API keys page."},
	}
}

func ValidKey(kind, value string) error {
	if strings.HasPrefix(value, "sk-ant-oat") {
		return errors.New("use an API key instead of a sign-in token")
	}
	prefix := map[string]string{"anthropic": "sk-ant-", "openai": "sk-", "openrouter": "sk-or-v1-", "deepseek": "sk-"}[kind]
	if prefix == "" || len(value) < 8 || len(value) > 512 || !strings.HasPrefix(value, prefix) || len(value) == len(prefix) {
		return errors.New("invalid API key for this provider")
	}
	for i := range len(value) {
		if value[i] < '!' || value[i] > '~' {
			return errors.New("an API key must contain only printable ASCII characters without spaces")
		}
	}
	return nil
}

var modelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,99}$`)

func ValidModel(agent, model string) error {
	a, ok := AgentByID(agent)
	if !ok {
		return errors.New("unknown coding agent")
	}
	if a.ModelFixed && model != "" {
		return errors.New(a.Title + " chooses its model itself. Leave the model out")
	}
	if a.ModelRequired {
		if _, name, ok := strings.Cut(model, "/"); !ok || name == "" {
			return errors.New("specify the model as provider/model")
		}
	}
	if model != "" && !modelName.MatchString(model) {
		return errors.New("invalid model name")
	}
	return nil
}

type Start struct {
	Agent, Model, KeyKind string
	Minutes               int
}
