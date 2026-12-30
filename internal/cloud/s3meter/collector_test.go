package s3meter

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectorCheckpointRecovery(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	c := Checkpoint{Source: "replica-a"}
	get := line(10, at(t, "2026-12-31T23:59:59Z"), "sample", "GET", "object", 206, 519)
	content := "[NOTICE] startup\n" + get
	if err := os.WriteFile(filepath.Join(dir, "000000000001.ndjson"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	seen := map[string]event{}
	save := func(_ context.Context, e event) (outcome, error) {
		_, dup := seen[e.ID]
		seen[e.ID] = e
		return outcome{inserted: !dup, attributed: true}, nil
	}
	consume := func(ctx context.Context, r io.Reader) (ReplayResult, error) { return replay(ctx, r, testHost, save) }
	crash := errors.New("checkpoint not committed")
	before, ok, err := collectNext(ctx, dir, c, consume, func(context.Context, Checkpoint) error { return crash })
	if !errors.Is(err, crash) || ok || before != c || len(seen) != 1 {
		t.Fatalf("crash: %+v %v %v", before, ok, err)
	}
	var stored Checkpoint
	commit := func(_ context.Context, next Checkpoint) error { stored = next; return nil }
	next, ok, err := collectNext(ctx, dir, before, consume, commit)
	if err != nil || !ok || stored != next || next.Sequence != 1 || next.Duplicates != 1 || next.Skipped != 1 || next.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(content))) || len(seen) != 1 {
		t.Fatalf("restart: %+v %v %v", next, ok, err)
	}
	if err := verifyCheckpoint(dir, stored); err != nil {
		t.Fatal(err)
	}
	if err := verifyCheckpoint(t.TempDir(), stored); err == nil {
		t.Fatal("missing checkpoint anchor accepted")
	}
	wrong := stored
	wrong.SHA256 = "different"
	if err := verifyCheckpoint(dir, wrong); err == nil {
		t.Fatal("changed checkpoint anchor accepted")
	}
	wait, ok, err := collectNext(ctx, dir, stored, consume, commit)
	if err != nil || ok || wait != stored {
		t.Fatalf("caught up: %+v %v %v", wait, ok, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "000000000003.ndjson"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	wait, ok, err = collectNext(ctx, dir, stored, consume, commit)
	if err == nil || !strings.Contains(err.Error(), "missing segment") || ok || wait != stored {
		t.Fatalf("gap: %+v %v %v", wait, ok, err)
	}
}

func TestCollectorRejectsUnsafeOrIncompleteSegment(t *testing.T) {
	for _, kind := range []string{"symlink", "writable", "truncated", "bad-record", "oversize", "directory"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "000000000001.ndjson")
			var err error
			switch kind {
			case "symlink":
				err = os.Symlink("other", path)
			case "writable":
				err = os.WriteFile(path, nil, 0600)
				if err == nil {
					err = os.Chmod(path, 0666)
				}
			case "truncated":
				err = os.WriteFile(path, []byte("[NOTICE]"), 0600)
			case "bad-record":
				err = os.WriteFile(path, []byte("{\n"), 0600)
			case "oversize":
				err = os.WriteFile(path, nil, 0600)
				if err == nil {
					err = os.Truncate(path, segmentLimit+1)
				}
			case "directory":
				err = os.Mkdir(path, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			c := Checkpoint{Source: "test"}
			got, ok, err := collectNext(t.Context(), dir, c, func(ctx context.Context, r io.Reader) (ReplayResult, error) { return replay(ctx, r, testHost, nil) }, func(context.Context, Checkpoint) error { t.Fatal("advanced checkpoint"); return nil })
			if err == nil || ok || got != c {
				t.Fatalf("unsafe: %+v %v %v", got, ok, err)
			}
		})
	}
}
