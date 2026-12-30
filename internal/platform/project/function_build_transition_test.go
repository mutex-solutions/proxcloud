package project

import "testing"

// These unit tests use synthetic state, not provider events or stored builds.

func handoverChecks() functionBuildHandoverChecks {
	return functionBuildHandoverChecks{LinkHoldsRepository: true, SettingsMatch: true}
}

func TestFunctionBuildTransitionQueueAndSupersede(t *testing.T) {
	t.Run("queue_replacement", func(t *testing.T) {
		src := functionBuildSource{Revision: "rev-1"}
		old := functionBuild{ID: "bld-old", FunctionID: "fn-0001", Revision: "rev-1"}
		newBuild := functionBuild{ID: "bld-new", FunctionID: "fn-0001", Revision: "rev-1"}

		src1, builds1, ok := queueFunctionBuild(src, nil, old)
		if !ok || src1.BuildID != "bld-old" || len(builds1) != 1 || builds1[0].State != functionBuildQueued {
			t.Fatalf("first queue failed: ok=%v src=%+v builds=%+v", ok, src1, builds1)
		}
		src2, builds2, ok := queueFunctionBuild(src1, builds1, newBuild)
		if !ok || src2.BuildID != "bld-new" || src2.Revision != "rev-1" {
			t.Fatalf("second queue failed: ok=%v src=%+v", ok, src2)
		}
		if len(builds2) != 2 || builds2[0].ID != "bld-old" || builds2[0].State != functionBuildSuperseded {
			t.Fatalf("older queued build not superseded: %+v", builds2)
		}
		if builds2[1].ID != "bld-new" || builds2[1].State != functionBuildQueued || builds2[1].DeploymentID != "" {
			t.Fatalf("new build wrong: %+v", builds2[1])
		}
		if old.State != "" || builds1[0].State != functionBuildQueued {
			t.Fatalf("queue mutated its inputs: old=%+v builds1=%+v", old, builds1)
		}
	})

	t.Run("stale_revision", func(t *testing.T) {
		src := functionBuildSource{Revision: "rev-2", BuildID: "bld-new"}
		builds := []functionBuild{{ID: "bld-new", FunctionID: "fn-0001", State: functionBuildQueued, Revision: "rev-2"}}
		stale := functionBuild{ID: "bld-stale", FunctionID: "fn-0001", Revision: "rev-1"}

		gotSrc, gotBuilds, ok := queueFunctionBuild(src, builds, stale)
		if ok || gotSrc != src || len(gotBuilds) != 1 || gotBuilds[0].ID != "bld-new" ||
			gotBuilds[0].State != functionBuildQueued || gotBuilds[0].Revision != "rev-2" {
			t.Fatalf("stale revision was not refused unchanged: ok=%v src=%+v builds=%+v", ok, gotSrc, gotBuilds)
		}
	})

	t.Run("queue_refusals", func(t *testing.T) {
		src := functionBuildSource{Revision: "rev-1", BuildID: "bld-old"}
		builds := []functionBuild{
			{ID: "bld-old", FunctionID: "fn-0001", State: functionBuildBuilt, Revision: "rev-1"},
			{ID: "bld-shared", FunctionID: "fn-0002", State: functionBuildQueued, Revision: "rev-1"},
		}
		for name, tc := range map[string]struct {
			src    functionBuildSource
			cand   functionBuild
			builds []functionBuild
		}{
			"empty source revision": {functionBuildSource{}, functionBuild{ID: "bld-x", FunctionID: "fn-0001", Revision: "rev-1"}, builds},
			"empty candidate id":    {src, functionBuild{FunctionID: "fn-0001", Revision: "rev-1"}, builds},
			"empty function":        {src, functionBuild{ID: "bld-x", Revision: "rev-1"}, builds},
			"empty candidate rev":   {src, functionBuild{ID: "bld-x", FunctionID: "fn-0001"}, builds},
			"duplicate build id same function": {
				src, functionBuild{ID: "bld-old", FunctionID: "fn-0001", Revision: "rev-1"}, builds,
			},
			// Current helper behavior: IDs are unique across the whole supplied
			// slice, even for another function.
			"duplicate build id other function (characterization)": {
				src, functionBuild{ID: "bld-shared", FunctionID: "fn-0001", Revision: "rev-1"}, builds,
			},
		} {
			before := append([]functionBuild(nil), tc.builds...)
			gotSrc, gotBuilds, ok := queueFunctionBuild(tc.src, tc.builds, tc.cand)
			if ok || gotSrc != tc.src || len(gotBuilds) != len(tc.builds) {
				t.Errorf("%s: expected refusal unchanged, ok=%v src=%+v builds=%+v", name, ok, gotSrc, gotBuilds)
				continue
			}
			for i := range before {
				if gotBuilds[i] != before[i] || tc.builds[i] != before[i] {
					t.Errorf("%s: refusal changed build[%d]: %+v", name, i, gotBuilds[i])
				}
			}
		}
	})

	t.Run("supersede_state_table", func(t *testing.T) {
		builds := []functionBuild{
			{ID: "bld-queued", FunctionID: "fn-0001", State: functionBuildQueued, Revision: "rev-1"},
			{ID: "bld-building", FunctionID: "fn-0001", State: functionBuildBuilding, Revision: "rev-1"},
			{ID: "bld-built", FunctionID: "fn-0001", State: functionBuildBuilt, Revision: "rev-1"},
			{ID: "bld-deploying", FunctionID: "fn-0001", State: functionBuildDeploying, Revision: "rev-1", DeploymentID: "dep-1"},
			{ID: "bld-deployed", FunctionID: "fn-0001", State: functionBuildDeployed, Revision: "rev-1", DeploymentID: "dep-1"},
			{ID: "bld-failed", FunctionID: "fn-0001", State: functionBuildFailed, Revision: "rev-1"},
			{ID: "bld-superseded", FunctionID: "fn-0001", State: functionBuildSuperseded, Revision: "rev-1"},
			{ID: "bld-other-fn", FunctionID: "fn-0002", State: functionBuildQueued, Revision: "rev-1"},
		}
		got := supersedeFunctionBuilds(builds, "fn-0001")
		want := []functionBuildState{
			functionBuildSuperseded, functionBuildSuperseded, functionBuildSuperseded,
			functionBuildDeploying, functionBuildDeployed, functionBuildFailed,
			functionBuildSuperseded, functionBuildQueued,
		}
		for i, state := range want {
			if got[i].State != state {
				t.Errorf("build %s: state %q, want %q", got[i].ID, got[i].State, state)
			}
		}
		if got[3].DeploymentID != "dep-1" || got[4].DeploymentID != "dep-1" {
			t.Errorf("supersede touched deployment links: %+v", got[3:5])
		}
		for i := range builds {
			if i < 3 && builds[i].State == functionBuildSuperseded {
				t.Errorf("supersedeFunctionBuilds mutated input build %s", builds[i].ID)
			}
		}
	})

	t.Run("queue_over_deploying", func(t *testing.T) {
		// When a poll finds a new build, bld-1 stays DEPLOYING, only the
		// waiting states are superseded, and bld-2 becomes the newest build.
		src := functionBuildSource{Revision: "rev-1", BuildID: "bld-1"}
		next := functionBuild{ID: "bld-2", FunctionID: "fn-0001", Revision: "rev-1"}
		src2, after, ok := queueFunctionBuild(src, []functionBuild{
			{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildDeploying, Revision: "rev-1", DeploymentID: "dep-1"},
			{ID: "bld-built", FunctionID: "fn-0001", State: functionBuildBuilt, Revision: "rev-1"},
			{ID: "bld-other", FunctionID: "fn-0002", State: functionBuildBuilding, Revision: "rev-1"},
		}, next)
		if !ok || src2.BuildID != "bld-2" || after[0].State != functionBuildDeploying ||
			after[0].DeploymentID != "dep-1" || after[1].State != functionBuildSuperseded ||
			after[2].State != functionBuildBuilding || after[3].ID != "bld-2" || after[3].State != functionBuildQueued {
			t.Fatalf("queue over DEPLOYING wrong: ok=%v src=%+v builds=%+v", ok, src2, after)
		}
	})
}

func TestFunctionBuildTransitionAttachDeployment(t *testing.T) {
	src := functionBuildSource{Revision: "rev-1", BuildID: "bld-1"}
	built := functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildBuilt, Revision: "rev-1"}

	t.Run("attach", func(t *testing.T) {
		got, ok := attachFunctionBuildDeployment(built, src, handoverChecks(), "dep-1")
		if !ok || got.State != functionBuildDeploying || got.DeploymentID != "dep-1" {
			t.Fatalf("handover attach failed: ok=%v build=%+v", ok, got)
		}
		if built.State != functionBuildBuilt || built.DeploymentID != "" {
			t.Fatalf("attach mutated input build: %+v", built)
		}
	})

	t.Run("wait_for_running_rollout", func(t *testing.T) {
		// Local precondition: RolloutBusy is supplied by the caller; this does
		// not observe the preceding rollout ending. The waiting build is bld-2.
		built2 := functionBuild{ID: "bld-2", FunctionID: "fn-0001", State: functionBuildBuilt, Revision: "rev-1"}
		src2 := functionBuildSource{Revision: "rev-1", BuildID: "bld-2"}
		checks := handoverChecks()
		checks.RolloutBusy = true
		busy, ok := attachFunctionBuildDeployment(built2, src2, checks, "dep-2")
		if ok || busy != built2 {
			t.Fatalf("busy rollout must leave bld-2 BUILT unchanged: ok=%v build=%+v", ok, busy)
		}
		checks.RolloutBusy = false
		got, ok := attachFunctionBuildDeployment(busy, src2, checks, "dep-2")
		if !ok || got.State != functionBuildDeploying || got.DeploymentID != "dep-2" {
			t.Fatalf("attach bld-2 to dep-2 failed: ok=%v build=%+v", ok, got)
		}
	})

	t.Run("wait_for_resume", func(t *testing.T) {
		// Local precondition: FunctionSuspended is supplied by the caller for
		// the suspended/resumed states; no suspend/resume event is replayed.
		checks := handoverChecks()
		checks.FunctionSuspended = true
		waiting, ok := attachFunctionBuildDeployment(built, src, checks, "dep-1")
		if ok || waiting != built {
			t.Fatalf("suspended function must leave BUILT unchanged: ok=%v build=%+v", ok, waiting)
		}
		checks.FunctionSuspended = false
		got, ok := attachFunctionBuildDeployment(waiting, src, checks, "dep-1")
		if !ok || got.State != functionBuildDeploying || got.DeploymentID != "dep-1" {
			t.Fatalf("resumed handover failed: ok=%v build=%+v", ok, got)
		}
	})

	t.Run("handover_refusals", func(t *testing.T) {
		cases := map[string]struct {
			build functionBuild
			src   functionBuildSource
			check functionBuildHandoverChecks
			depID string
		}{
			"superseded_not_current": {
				functionBuild{ID: "bld-old", FunctionID: "fn-0001", State: functionBuildSuperseded, Revision: "rev-1"},
				functionBuildSource{Revision: "rev-1", BuildID: "bld-new"}, handoverChecks(), "dep-old-forbidden",
			},
			"attach_revision_mismatch": {
				built, functionBuildSource{Revision: "rev-2", BuildID: "bld-1"}, handoverChecks(), "dep-1",
			},
			"not current build": {
				built, functionBuildSource{Revision: "rev-1", BuildID: "bld-other"}, handoverChecks(), "dep-1",
			},
			"paused": {
				built, src, functionBuildHandoverChecks{LinkHoldsRepository: true, SettingsMatch: true, Paused: true}, "dep-1",
			},
			"link no longer holds repository": {
				built, src, functionBuildHandoverChecks{SettingsMatch: true}, "dep-1",
			},
			"settings differ from snapshot": {
				built, src, functionBuildHandoverChecks{LinkHoldsRepository: true}, "dep-1",
			},
			"empty deployment id": {built, src, handoverChecks(), ""},
			"not BUILT (QUEUED)": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildQueued, Revision: "rev-1"},
				src, handoverChecks(), "dep-1",
			},
			"not BUILT (BUILDING)": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildBuilding, Revision: "rev-1"},
				src, handoverChecks(), "dep-1",
			},
			"not BUILT (DEPLOYING)": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildDeploying, Revision: "rev-1", DeploymentID: "dep-0"},
				src, handoverChecks(), "dep-1",
			},
			"not BUILT (DEPLOYED)": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildDeployed, Revision: "rev-1", DeploymentID: "dep-0"},
				src, handoverChecks(), "dep-1",
			},
			"not BUILT (FAILED)": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildFailed, Revision: "rev-1"},
				src, handoverChecks(), "dep-1",
			},
			"empty source revision": {
				built, functionBuildSource{BuildID: "bld-1"}, handoverChecks(), "dep-1",
			},
		}
		for name, tc := range cases {
			got, ok := attachFunctionBuildDeployment(tc.build, tc.src, tc.check, tc.depID)
			if ok || got != tc.build {
				t.Errorf("%s: expected unchanged refusal, ok=%v build=%+v", name, ok, got)
			}
		}
	})
}

func TestFunctionBuildTransitionSettleFromDeployment(t *testing.T) {
	first := functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildDeploying, Revision: "rev-1", DeploymentID: "dep-1"}
	next := functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildDeploying, Revision: "rev-1", DeploymentID: "dep-0002"}

	t.Run("settle_success", func(t *testing.T) {
		got, ok := settleFunctionBuildFromDeployment(first, "dep-1", functionBuildRolloutDeployed)
		if !ok || got.State != functionBuildDeployed || got.DeploymentID != "dep-1" {
			t.Fatalf("deployed settle failed: ok=%v build=%+v", ok, got)
		}
	})

	t.Run("settle_failure", func(t *testing.T) {
		// Helper only settles the build state. The function's serving image and
		// deployment, and the failure reason, are outside this helper/caller.
		got, ok := settleFunctionBuildFromDeployment(first, "dep-1", functionBuildRolloutFailed)
		if !ok || got.State != functionBuildFailed || got.DeploymentID != "dep-1" {
			t.Fatalf("failed settle failed: ok=%v build=%+v", ok, got)
		}
	})

	t.Run("settle_and_refuse_late_results", func(t *testing.T) {
		deployed, ok := settleFunctionBuildFromDeployment(next, "dep-0002", functionBuildRolloutDeployed)
		if !ok || deployed.State != functionBuildDeployed || deployed.DeploymentID != "dep-0002" {
			t.Fatalf("deploy settle failed: ok=%v build=%+v", ok, deployed)
		}
		// No late result can change a terminal build.
		for name, tc := range map[string]struct {
			build  functionBuild
			depID  string
			result functionBuildRolloutResult
		}{
			"duplicate_deployed_local":           {deployed, "dep-0002", functionBuildRolloutDeployed},
			"unknown_deployment_dep_9999_local":  {deployed, "dep-9999", functionBuildRolloutDeployed},
			"wrong_serving_id_dep_serve_1_local": {deployed, "dep-serve-1", functionBuildRolloutFailed},
			"late_failed_on_dep_0002_local":      {deployed, "dep-0002", functionBuildRolloutFailed},
		} {
			got, changed := settleFunctionBuildFromDeployment(tc.build, tc.depID, tc.result)
			if changed || got != tc.build {
				t.Errorf("%s: expected unchanged refusal, changed=%v build=%+v", name, changed, got)
			}
		}
	})

	t.Run("settle_refusals", func(t *testing.T) {
		cases := map[string]struct {
			build  functionBuild
			depID  string
			result functionBuildRolloutResult
		}{
			"empty deployment id":              {next, "", functionBuildRolloutDeployed},
			"wrong id while deploying":         {next, "dep-9999", functionBuildRolloutDeployed},
			"other serving id while deploying": {next, "dep-serve-1", functionBuildRolloutFailed},
			"unknown result":                   {next, "dep-0002", "ACTIVE"},
			"already failed": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildFailed, Revision: "rev-1", DeploymentID: "dep-0002"},
				"dep-0002", functionBuildRolloutDeployed,
			},
			"not yet deployed": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildBuilt, Revision: "rev-1"},
				"dep-0002", functionBuildRolloutDeployed,
			},
			"deploying without deployment": {
				functionBuild{ID: "bld-1", FunctionID: "fn-0001", State: functionBuildDeploying, Revision: "rev-1"},
				"dep-0002", functionBuildRolloutDeployed,
			},
		}
		for name, tc := range cases {
			got, changed := settleFunctionBuildFromDeployment(tc.build, tc.depID, tc.result)
			if changed || got != tc.build {
				t.Errorf("%s: expected unchanged refusal, changed=%v build=%+v", name, changed, got)
			}
		}
	})
}

// TestFunctionBuildTransitionScopeLimits characterizes caller/input scope; it
// does not prove function selection in a product transaction.
func TestFunctionBuildTransitionScopeLimits(t *testing.T) {
	// source and handover checks carry no FunctionID, and settle takes only a
	// build plus deployment id/outcome. Two separate calls for two functions
	// with the same ids both succeed; the caller/store must select the right
	// function record. This is a requirement boundary, not product behavior.
	src := functionBuildSource{Revision: "rev-1", BuildID: "bld-shared"}
	checks := handoverChecks()
	for _, fn := range []string{"fn-0001", "fn-0002"} {
		b := functionBuild{ID: "bld-shared", FunctionID: fn, State: functionBuildBuilt, Revision: "rev-1"}
		attached, ok := attachFunctionBuildDeployment(b, src, checks, "dep-shared")
		if !ok || attached.FunctionID != fn {
			t.Fatalf("attach scope characterization %s: ok=%v build=%+v", fn, ok, attached)
		}
		settled, ok := settleFunctionBuildFromDeployment(attached, "dep-shared", functionBuildRolloutDeployed)
		if !ok || settled.FunctionID != fn || settled.State != functionBuildDeployed {
			t.Fatalf("settle scope characterization %s: ok=%v build=%+v", fn, ok, settled)
		}
	}

	// Supersession is partitioned by FunctionID, not by build ID.
	rows := []functionBuild{
		{ID: "same-id", FunctionID: "fn-0001", State: functionBuildQueued, Revision: "rev-1"},
		{ID: "same-id", FunctionID: "fn-0002", State: functionBuildQueued, Revision: "rev-1"},
	}
	got := supersedeFunctionBuilds(rows, "fn-0001")
	if got[0].State != functionBuildSuperseded || got[1].State != functionBuildQueued {
		t.Fatalf("supersede partition broke: %+v", got)
	}
}
