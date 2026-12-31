package s3meter

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublishReplicasRotationRestartAndGap(t *testing.T) {
	ctx := t.Context()
	archive, spool := t.TempDir(), t.TempDir()
	for _, dir := range []string{archive, spool} {
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	const topic = "gateway"
	started := at(t, "2026-12-31T23:59:59Z")
	a := line(1, started, "sample", "GET", "object", 206, 29)
	b := line(2, started, "sample", "HEAD", "object", 200, 19)
	c := line(3, started, "sample", "PUT", "object", 200, 9)
	row := func(offset int, raw string) string {
		b, err := json.Marshal(map[string]any{"topic": topic, "partition": 0, "offset": offset, "payload": strings.TrimSuffix(raw, "\n")})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	publish := func(in io.Reader, want int64) {
		t.Helper()
		if next, err := Publish(ctx, topic, archive, spool, in); err != nil || next != want {
			t.Fatalf("publish: next=%d want=%d err=%v", next, want, err)
		}
	}
	// Rows 0 and 1 came from the two original pods. After a reader restart
	// the same partition contains a retry and a record from a replacement.
	publish(strings.NewReader(row(0, a)+row(1, b)), 2)
	publish(nil, 2)
	if next, err := Publish(ctx, topic, archive, spool, strings.NewReader(row(3, c))); next != 2 || err == nil || !strings.Contains(err.Error(), "offset gap") {
		t.Fatalf("lost broker record not detected: next=%d err=%v", next, err)
	}
	publish(strings.NewReader(row(2, a)+row(3, c)), 4)
	// Crash after committing the archive cursor but before linking the spool.
	dir, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := archiveSegment(dir, "000000000003-0000000000000000004-0000000000000000005-gateway.ndjson", []byte(b)); err != nil {
		t.Fatal(err)
	}
	publish(nil, 5)

	seen := map[string]bool{}
	consume := func(ctx context.Context, r io.Reader) (ReplayResult, error) {
		return replay(ctx, r, testHost, func(_ context.Context, e event) (outcome, error) {
			inserted := !seen[e.ID]
			seen[e.ID] = true
			return outcome{inserted: inserted, attributed: true}, nil
		})
	}
	commit := func(context.Context, Checkpoint) error { return nil }
	var cp, first Checkpoint
	var duplicates int64
	for seq := int64(1); seq <= 3; seq++ {
		next, ok, err := collectNext(ctx, spool, cp, consume, commit)
		if err != nil || !ok || next.Sequence != seq {
			t.Fatalf("collect: checkpoint=%+v ready=%v error=%v", next, ok, err)
		}
		duplicates += next.Duplicates
		cp = next
		if seq == 1 {
			first = cp
		}
	}
	if len(seen) != 3 || duplicates != 2 {
		t.Fatalf("got %d events, %d duplicates", len(seen), duplicates)
	}
	if err := os.Remove(filepath.Join(spool, "000000000002.ndjson")); err != nil {
		t.Fatal(err)
	}
	publish(nil, 5)
	if _, ok, err := collectNext(ctx, spool, first, consume, commit); ok || err == nil || !strings.Contains(err.Error(), "missing segment") {
		t.Fatalf("lost spool segment not detected: ready=%v err=%v", ok, err)
	}
	if err := os.Remove(filepath.Join(archive, "000000000003-0000000000000000004-0000000000000000005-gateway.ndjson")); err != nil {
		t.Fatal(err)
	}
	if _, err := Publish(ctx, topic, archive, spool, nil); err == nil || !strings.Contains(err.Error(), "spool is ahead") {
		t.Fatalf("lost publisher checkpoint not detected: %v", err)
	}
}
