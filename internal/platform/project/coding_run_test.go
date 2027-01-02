package project

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/coding"
)

func TestCodingChangeStoresOnlyCheckedPatch(t *testing.T) {
	const key = "sk-fixture-value"
	pack := func(line string) ([]byte, kamajik8s.ExecResult) {
		t.Helper()
		var raw []byte
		if line != "" {
			raw = fmt.Appendf(nil, "diff --git a/note b/note\nnew file mode 100644\nindex %040d..%s\n--- /dev/null\n+++ b/note\n@@ -0,0 +1 @@\n+%s\n", 0, coding.BlobID([]byte(line+"\n")), line)
		}
		var buf bytes.Buffer
		w := gzip.NewWriter(&buf)
		w.Name = key // not part of the checked patch
		if _, err := w.Write(raw); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return raw, kamajik8s.ExecResult{Stdout: base64.StdEncoding.EncodeToString(buf.Bytes())}
	}
	task := &coding.Task{ID: "task", RepositoryID: 1, Turn: 1, Base: "base"}
	for _, line := range []string{"", "content"} {
		raw, res := pack(line)
		packed, change, reason := codingChange(task, &res, key)
		if change == nil || reason != "" || coding.Contains(packed, key) || change.Digest != coding.Digest(task.RepositoryID, task.ID, task.Turn, task.Base, raw) {
			t.Fatalf("valid change not stored as checked bytes: %s", reason)
		}
		restored, err := coding.Unpack(packed)
		if err != nil || !bytes.Equal(restored, raw) {
			t.Fatal("stored patch differs from the checked patch")
		}
	}
	_, secret := pack(key)
	for _, tc := range []struct {
		res  kamajik8s.ExecResult
		code string
	}{
		{secret, "secret"},
		{kamajik8s.ExecResult{Stdout: "not base64"}, coding.CodeFormat},
		{kamajik8s.ExecResult{ExitCode: 3}, coding.CodeTooLarge},
		{kamajik8s.ExecResult{Truncated: true}, coding.CodeTooLarge},
	} {
		packed, change, reason := codingChange(task, &tc.res, key)
		if packed != nil || change != nil || reason != tc.code {
			t.Errorf("bad patch was not refused as %q: %q", tc.code, reason)
		}
	}
}

func TestCodingTaskTakesABoundedNumberOfTurns(t *testing.T) {
	if err := codingMayFollow(&coding.Task{State: coding.Ready, Turn: codingMaxTurns - 1}, codingMaxTurns-1); err != nil {
		t.Errorf("the last message is refused: %v", err)
	}
	if err := codingMayFollow(&coding.Task{State: coding.Ready, Turn: codingMaxTurns}, codingMaxTurns); err == nil {
		t.Error("a message over the limit is taken")
	}
}
