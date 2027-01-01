package coding

import (
	"bytes"
	"encoding/json"
	"strings"
)

type Result struct {
	Done    bool // The agent reported success, independently of its exit code.
	Text    string
	Problem string
}

// ReadEvents reads only the last answer and the closing event. Tool output
// and provider error details are not answers and can contain credentials.
func ReadEvents(agent string, tail []byte, secrets ...string) Result {
	const limit = 512 << 10
	if len(tail) > limit {
		tail = tail[len(tail)-limit:]
	}
	var r Result
	for line := range bytes.SplitSeq(tail, []byte{'\n'}) {
		var e struct {
			Type, Subtype, Result, Text string
			IsError                     *bool `json:"is_error"`
			Item                        struct{ Type, Text string }
			Part                        struct{ Text, Reason string }
			Reason                      struct{ Kind string }
		}
		if len(line) == 0 || json.Unmarshal(line, &e) != nil {
			continue // includes a partial first line
		}
		switch {
		case agent == "claude" && e.Type == "result":
			r.Done = e.Subtype == "success" && e.IsError != nil && !*e.IsError
			if r.Done {
				r.Text = e.Result
			}
		case agent == "codex" && e.Type == "item.completed" && e.Item.Type == "agent_message":
			r.Text = e.Item.Text
			continue
		case agent == "codex" && (e.Type == "turn.completed" || e.Type == "turn.failed"):
			r.Done = e.Type == "turn.completed"
		case agent == "opencode" && e.Type == "text":
			r.Text = e.Part.Text
			continue
		case agent == "opencode" && e.Type == "step_finish" && e.Part.Reason != "tool-calls":
			r.Done = e.Part.Reason == "stop"
		case agent == "dsh" && e.Type == "final":
			r.Done = e.Reason.Kind == "completed"
			r.Text = e.Text
		case agent == "codex" && e.Type == "turn.started", agent == "opencode" && e.Type == "step_start":
			r = Result{}
			continue
		case e.Type == "error":
			r.Done = false
		default:
			continue
		}
		r.Problem = ""
		if !r.Done {
			r.Problem = "agent_failed"
		}
	}
	if len(secrets) != 0 {
		r.Text = Redact(r.Text, secrets...)
	}
	r.Text = clipText(r.Text, 64<<10)
	return r
}

func clipText(s string, size int) string {
	return strings.ToValidUTF8(s[:min(len(s), size)], "")
}

// Prompt starts a fresh session. Reserve room for the task and the new
// request before selecting the newest complete messages that fit.
func Prompt(task string, earlier []string, lastSummary, message string) string {
	if message == "" {
		return clipText(task, MaxPrompt)
	}
	const previous = "\n\nEarlier message:\n"
	const answer = "\n\nLast answer:\n"
	const followUp = "\n\nThe earlier change is already in the work tree.\n\nNew message:\n"
	message = clipText(message, MaxPrompt-len(answer)-len(followUp))
	left := MaxPrompt - len(answer) - len(followUp) - len(message)
	task = clipText(task, left)
	left -= len(task)
	lastSummary = clipText(lastSummary, min(64<<10, left))
	left -= len(lastSummary)
	first := len(earlier)
	for first > 0 && len(earlier[first-1]) <= left-len(previous) {
		first--
		left -= len(previous) + len(earlier[first])
	}
	var b strings.Builder
	b.WriteString(task)
	for _, text := range earlier[first:] {
		b.WriteString(previous)
		b.WriteString(strings.ToValidUTF8(text, ""))
	}
	b.WriteString(answer)
	b.WriteString(lastSummary)
	b.WriteString(followUp)
	b.WriteString(message)
	return b.String()
}
