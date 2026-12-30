package project

import "testing"

func TestFunctionBuildAttemptTransitions(t *testing.T) {
	queued := functionBuild{ID: "b", FunctionID: "f", Revision: "r", State: functionBuildQueued}
	src := functionBuildSource{BuildID: "b", Revision: "r"}
	key := functionBuildKey{FunctionID: "f", BuildID: "b"}
	building := queued
	building.State = functionBuildBuilding
	for _, tc := range []struct {
		name         string
		key          functionBuildKey
		src          functionBuildSource
		rev, attempt string
	}{
		{"matched", key, src, "r", "a"}, {"missing attempt", key, src, "r", ""}, {"missing revision", key, src, "", "a"},
		{"wrong frozen revision", key, functionBuildSource{BuildID: "b", Revision: "r2"}, "r2", "a"},
		{"stale source revision", key, functionBuildSource{BuildID: "b", Revision: "r2"}, "r", "a"},
		{"not current build", key, functionBuildSource{BuildID: "new", Revision: "r"}, "r", "a"},
		{"wrong function", functionBuildKey{"other", "b"}, src, "r", "a"}, {"wrong build", functionBuildKey{"f", "other"}, src, "r", "a"},
		{"empty function", functionBuildKey{"", "b"}, src, "r", "a"}, {"empty build", functionBuildKey{"f", ""}, src, "r", "a"},
	} {
		t.Run("start/"+tc.name, func(t *testing.T) {
			got, ok := markFunctionBuildStarted(queued, tc.src, tc.key, tc.rev, tc.attempt)
			want := queued
			accept := tc.name == "matched"
			if accept {
				want = building
			}
			if got != want || ok != accept {
				t.Fatalf("got %+v %t, want %+v %t", got, ok, want, accept)
			}
		})
	}
	for _, op := range []struct {
		name  string
		fn    func(functionBuild, functionBuildKey, string) (functionBuild, bool)
		state functionBuildState
	}{
		{"success", markFunctionBuildSucceeded, functionBuildBuilt}, {"failure", markFunctionBuildFailed, functionBuildFailed},
	} {
		t.Run(op.name, func(t *testing.T) {
			for _, tc := range []struct {
				k       functionBuildKey
				payload string
				accept  bool
			}{
				{key, "opaque payload", true}, {key, "", false}, {functionBuildKey{"other", "b"}, "value", false}, {functionBuildKey{"f", "other"}, "value", false}, {functionBuildKey{}, "value", false},
			} {
				got, ok := op.fn(building, tc.k, tc.payload)
				want := building
				if tc.accept {
					want.State = op.state
					if op.state == functionBuildBuilt {
						want.Digest = tc.payload
					} else {
						want.Reason = tc.payload
					}
				}
				if ok != tc.accept || got != want {
					t.Errorf("%+v: got %+v %t want %+v %t", tc, got, ok, want, tc.accept)
				}
			}
		})
	}
	t.Run("state_refusals_preserve_all_fields", func(t *testing.T) {
		for _, s := range []functionBuildState{"", functionBuildQueued, functionBuildBuilding, functionBuildBuilt, functionBuildDeploying, functionBuildDeployed, functionBuildFailed, functionBuildSuperseded} {
			b := queued
			b.State = s
			b.Digest = "original digest"
			b.Reason = "original reason"
			b.DeploymentID = "original dep"
			if s != functionBuildQueued {
				if got, ok := markFunctionBuildStarted(b, src, key, "r", "a"); ok || got != b {
					t.Errorf("start on %q changed %+v", s, got)
				}
			}
			if s != functionBuildBuilding {
				if got, ok := markFunctionBuildSucceeded(b, key, "late digest"); ok || got != b {
					t.Errorf("success on %q changed %+v", s, got)
				}
				if got, ok := markFunctionBuildFailed(b, key, "late reason"); ok || got != b {
					t.Errorf("failure on %q changed %+v", s, got)
				}
			}
		}
	})
}
