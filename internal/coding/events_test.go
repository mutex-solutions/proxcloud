package coding

import (
	"bytes"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestReadEvents(t *testing.T) {
	// Scripted sessions, with generated IDs, timestamps and usage omitted.
	const answer = "STORY-OK long. The long command ended."
	for _, tt := range []struct{ agent, want, before, closing, failure string }{
		{"claude", "Scripted model", `{"type":"assistant","message":{"content":[{"type":"text","text":"Scripted model"}]}}`,
			`{"stop_reason":"end_turn","type":"result","subtype":"success","is_error":false,"result":"Scripted model"}`,
			`{"type":"result","subtype":"success","is_error":true,"result":"private details"}`},
		{"codex", answer, `{"type":"turn.started"}
{"type":"item.completed","item":{"type":"agent_message","text":"earlier"}}
{"type":"item.completed","item":{"type":"agent_message","text":"STORY-OK long. The long command ended."}}
{"type":"item.completed","item":{"type":"command_execution","text":"not the answer"}}`,
			`{"type":"turn.completed","usage":{"input_tokens":100}}`,
			`{"type":"turn.failed","error":{"message":"private details"}}`},
		// opencode-ai 1.19.5: an intermediate step_finish ends a tool call, not the turn.
		{"opencode", answer, `{"type":"step_start","part":{"type":"step-start"}}
{"type":"tool_use","part":{"type":"tool","tool":"bash","state":{"status":"completed"}}}
{"type":"step_finish","part":{"reason":"tool-calls","type":"step-finish"}}
{"type":"step_start","part":{"type":"step-start"}}
{"type":"text","part":{"type":"text","text":"STORY-OK long. The long command ended."}}`,
			`{"type":"step_finish","part":{"reason":"stop","type":"step-finish","tokens":{"total":120},"cost":0}}`,
			`{"type":"error","error":{"name":"UnknownError","data":{"message":"private details"}}}`},
		{"dsh", answer, `{"type":"text","text":"STORY-OK long. The long command ended."}
{"type":"status","phase":"turn_end","turn":1,"reason":{"kind":"completed"}}`,
			`{"type":"final","reason":{"kind":"completed"},"text":"STORY-OK long. The long command ended."}`,
			`{"type":"final","reason":{"kind":"failed"}}`},
	} {
		t.Run(tt.agent, func(t *testing.T) {
			prefix := "ut line\"}\n" + tt.before + "\n{broken\n"
			if r := ReadEvents(tt.agent, []byte(prefix)); r.Done || r.Problem != "" {
				t.Errorf("missing closing event: %+v", r)
			}
			r := ReadEvents(tt.agent, []byte(prefix+tt.closing+"\n{\"type\":\"new\"}\n"))
			if !r.Done || r.Text != tt.want || r.Problem != "" {
				t.Errorf("wrong answer: %+v", r)
			}
			r = ReadEvents(tt.agent, []byte(prefix+tt.failure))
			if r.Done || r.Problem == "" || strings.Contains(r.Problem+r.Text, "private details") {
				t.Error("lost error or exposed provider details")
			}
		})
	}
}

func TestEventBounds(t *testing.T) {
	junk := bytes.Repeat([]byte{0xff}, 1<<20)
	if ReadEvents("codex", junk) != (Result{}) {
		t.Fatal("accepted junk")
	}
	line := `{"type":"final","reason":{"kind":"completed"},"text":"` + strings.Repeat("界", 50000) + `"}`
	r := ReadEvents("dsh", append(junk, "\n"+line...))
	if !r.Done || len(r.Text) != (64<<10)-1 || !utf8.ValidString(r.Text) {
		t.Errorf("wrong UTF-8 cut: done=%v, bytes=%d", r.Done, len(r.Text))
	}
}

func TestFollowUpPrompt(t *testing.T) {
	if got := Prompt("first", nil, "", ""); got != "first" {
		t.Fatal(got)
	}
	earlier := []string{"old" + strings.Repeat("z", MaxPrompt), "second", "third"}
	got := Prompt("task", earlier, "answer", "latest")
	if strings.Contains(got, "old") || !strings.HasSuffix(got, "latest") {
		t.Fatal("kept the oldest message or lost the new request")
	}
	for _, part := range []string{"task", "second", "third", "answer", "already in the work tree", "latest"} {
		var ok bool
		if _, got, ok = strings.Cut(got, part); !ok {
			t.Fatalf("missing or out of order: %q", part)
		}
	}
	got = Prompt(strings.Repeat("t", 32<<10), earlier, strings.Repeat("界", MaxPrompt), strings.Repeat("m", 32<<10))
	if len(got) > MaxPrompt || !utf8.ValidString(got) || !strings.HasPrefix(got, strings.Repeat("t", 32<<10)) || !strings.HasSuffix(got, strings.Repeat("m", 32<<10)) {
		t.Fatal("follow-up exceeded the byte limit or truncated the task or new request")
	}
}
