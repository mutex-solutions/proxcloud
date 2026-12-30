package project

import (
	"slices"
	"testing"
)

// Reusing a candidate value must not carry its old outcome into a new build.
func TestFunctionBuildQueueFreshOutcomes(t *testing.T) {
	key := functionBuildKey{FunctionID: "f", BuildID: "new"}
	candidate := functionBuild{ID: key.BuildID, FunctionID: key.FunctionID, Revision: "r", State: functionBuildFailed,
		DeploymentID: "old-deployment", Digest: "old-digest", Reason: "old-reason"}
	src := functionBuildSource{Revision: "r", BuildID: "old"}
	rows := []functionBuild{
		{ID: "old", FunctionID: "f", Revision: "r", State: functionBuildBuilt, Digest: "keep-old"},
		{ID: "failed", FunctionID: "f", Revision: "r", State: functionBuildFailed, Reason: "keep-failure"},
		{ID: "other", FunctionID: "other-f", Revision: "r", State: functionBuildBuilt, Digest: "keep-other"},
	}
	t.Run("duplicate_id_refused_before_normalization", func(t *testing.T) {
		for _, id := range []string{"old", "other"} {
			dup := candidate
			dup.ID = id
			original := dup
			before := slices.Clone(rows)
			next, got, ok := queueFunctionBuild(src, rows, dup)
			if ok || next != src || !slices.Equal(got, before) || !slices.Equal(rows, before) || dup != original {
				t.Fatalf("duplicate %s: source=%+v rows=%+v candidate=%+v", id, next, got, dup)
			}
		}
	})
	for _, tc := range []struct {
		name    string
		success bool
	}{{"success", true}, {"failure", false}} {
		t.Run(tc.name, func(t *testing.T) {
			before := slices.Clone(rows)
			original := candidate
			next, got, ok := queueFunctionBuild(src, rows, candidate)
			if !ok || next != (functionBuildSource{BuildID: "new", Revision: "r"}) || len(got) != len(rows)+1 {
				t.Fatalf("queue: ok=%v source=%+v rows=%+v", ok, next, got)
			}
			wantOld := slices.Clone(before)
			wantOld[0].State = functionBuildSuperseded
			if !slices.Equal(got[:len(rows)], wantOld) || !slices.Equal(rows, before) || candidate != original {
				t.Fatal("queue changed input or historical outcome fields")
			}
			queued := got[len(rows)]
			want := functionBuild{ID: "new", FunctionID: "f", Revision: "r", State: functionBuildQueued}
			if queued != want {
				t.Errorf("queued inherited stale output: got %+v want %+v", queued, want)
			}
			running, ok := markFunctionBuildStarted(queued, next, key, "r", "a")
			if !ok {
				t.Fatal("start refused")
			}
			want.State = functionBuildBuilding
			if running != want {
				t.Errorf("running: got %+v want %+v", running, want)
			}
			var ended, late functionBuild
			var lateChanged bool
			if tc.success {
				ended, ok = markFunctionBuildSucceeded(running, key, "new-digest")
				want.State = functionBuildBuilt
				want.Digest = "new-digest"
				late, lateChanged = markFunctionBuildFailed(ended, key, "late-failure")
			} else {
				ended, ok = markFunctionBuildFailed(running, key, "new-failure")
				want.State = functionBuildFailed
				want.Reason = "new-failure"
				late, lateChanged = markFunctionBuildSucceeded(ended, key, "late-digest")
			}
			if !ok || ended != want {
				t.Errorf("terminal: got %+v want %+v", ended, want)
			}
			if lateChanged || late != ended {
				t.Errorf("late result changed terminal build: %+v", late)
			}
			if got[len(rows)] != queued || !slices.Equal(rows, before) || candidate != original {
				t.Fatal("later transition mutated queue inputs or returned snapshot")
			}
		})
	}
}
