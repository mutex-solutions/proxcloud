package project

// These functions operate on values. Callers own locks, transactions and
// provider checks. Build states are separate from deployment states.

// functionBuildState is the state of a function_builds record.
type functionBuildState string

const (
	functionBuildQueued     functionBuildState = "QUEUED"
	functionBuildBuilding   functionBuildState = "BUILDING"
	functionBuildBuilt      functionBuildState = "BUILT"
	functionBuildDeploying  functionBuildState = "DEPLOYING"
	functionBuildDeployed   functionBuildState = "DEPLOYED"
	functionBuildFailed     functionBuildState = "FAILED"
	functionBuildSuperseded functionBuildState = "SUPERSEDED"
)

// functionBuildSource is the part of the function's sourceBuild state a pure
// build transition reads: the current revision and the newest build id.
type functionBuildSource struct {
	Revision string
	BuildID  string
}

// functionBuild is the pure subset of a function_builds record needed by the
// transitions. It carries no persistence tags.
type functionBuild struct {
	ID           string
	FunctionID   string
	State        functionBuildState
	Revision     string // frozen source revision, captured when queued
	DeploymentID string
	Digest       string // reported by push, not resolved from a tag
	Reason       string // supplied terminal build failure, not a retry decision
}

// functionBuildSupersedable reports whether queueing a newer commit
// may mark a build SUPERSEDED: only QUEUED, BUILDING or BUILT. DEPLOYING,
// DEPLOYED, FAILED and SUPERSEDED are never rewritten by supersession.
func functionBuildSupersedable(state functionBuildState) bool {
	switch state {
	case functionBuildQueued, functionBuildBuilding, functionBuildBuilt:
		return true
	default:
		return false
	}
}

// supersedeFunctionBuilds marks every older build of functionID in
// QUEUED/BUILDING/BUILT as SUPERSEDED and leaves every other state, and other
// functions, unchanged. The returned slice is a copy; builds is not mutated.
func supersedeFunctionBuilds(builds []functionBuild, functionID string) []functionBuild {
	out := make([]functionBuild, len(builds))
	copy(out, builds)
	if functionID == "" {
		return out
	}
	for i := range out {
		if out[i].FunctionID == functionID && functionBuildSupersedable(out[i].State) {
			out[i].State = functionBuildSuperseded
		}
	}
	return out
}

// queueFunctionBuild queues a build for the current source. The polled
// revision must still be the current source revision and becomes the build's
// frozen revision. On refusal nothing changes. On success candidate starts
// QUEUED without a deployment, digest or failure reason. Every older build of
// the same function in QUEUED/BUILDING/BUILT becomes SUPERSEDED, and
// source.BuildID names candidate. Inputs are not mutated; the returned slice
// replaces builds.
func queueFunctionBuild(source functionBuildSource, builds []functionBuild, candidate functionBuild) (functionBuildSource, []functionBuild, bool) {
	if source.Revision == "" || candidate.ID == "" || candidate.FunctionID == "" || candidate.Revision != source.Revision {
		return source, builds, false
	}
	for i := range builds {
		if builds[i].ID == candidate.ID {
			return source, builds, false
		}
	}
	next := supersedeFunctionBuilds(builds, candidate.FunctionID)
	candidate.State = functionBuildQueued
	candidate.DeploymentID = ""
	candidate.Digest = ""
	candidate.Reason = ""
	next = append(next, candidate)
	source.BuildID = candidate.ID
	return source, next, true
}

// functionBuildHandoverChecks carries the conditions evaluated by the caller
// from the function, link and snapshot inside the claim transaction.
type functionBuildHandoverChecks struct {
	Paused              bool // source paused or auto-deploy paused
	FunctionSuspended   bool
	LinkHoldsRepository bool // link still holds the repository and its linker the manage right
	SettingsMatch       bool // settings still match the snapshot the build was made from
	RolloutBusy         bool // another rollout holds the function
}

// attachFunctionBuildDeployment binds only the current build and revision.
// A busy rollout leaves the build BUILT. The caller decides whether to retry
// or supersede a refused build and records the build ID and commit on the
// deployment in the same claim transaction.
func attachFunctionBuildDeployment(build functionBuild, source functionBuildSource, checks functionBuildHandoverChecks, deploymentID string) (functionBuild, bool) {
	if build.State != functionBuildBuilt || deploymentID == "" || build.ID == "" || source.Revision == "" {
		return build, false
	}
	if source.BuildID != build.ID || build.Revision != source.Revision {
		return build, false
	}
	if checks.Paused || checks.FunctionSuspended || !checks.LinkHoldsRepository || !checks.SettingsMatch || checks.RolloutBusy {
		return build, false
	}
	build.State = functionBuildDeploying
	build.DeploymentID = deploymentID
	return build, true
}

// functionBuildRolloutResult is the named deployment's own outcome, using the
// build-level names DEPLOYED/FAILED rather than the deployment enum.
type functionBuildRolloutResult string

const (
	functionBuildRolloutDeployed functionBuildRolloutResult = "DEPLOYED"
	functionBuildRolloutFailed   functionBuildRolloutResult = "FAILED"
)

// settleFunctionBuildFromDeployment takes a DEPLOYING build to DEPLOYED or
// FAILED only from the state of the deployment it names.
// Another deployment id, another build state (including a repeat or late
// outcome) and any unknown result leave the build unchanged.
func settleFunctionBuildFromDeployment(build functionBuild, deploymentID string, result functionBuildRolloutResult) (functionBuild, bool) {
	if build.State != functionBuildDeploying || build.DeploymentID == "" || build.DeploymentID != deploymentID {
		return build, false
	}
	switch result {
	case functionBuildRolloutDeployed:
		build.State = functionBuildDeployed
		return build, true
	case functionBuildRolloutFailed:
		build.State = functionBuildFailed
		return build, true
	default:
		return build, false
	}
}
