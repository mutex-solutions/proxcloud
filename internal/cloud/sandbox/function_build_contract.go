package sandbox

import "time"

const FunctionBuildpacksMethod = "buildpacks"

// FunctionBuildLostAfter is when an attempt without a result counts as lost: its
// pod waited at most four minutes for a machine and its own deadline ended it.
const FunctionBuildLostAfter = BuildTimeout + 5*time.Minute

// FunctionBuildOverDisk is the public reason of a build that was over its own disk limit.
const FunctionBuildOverDisk = "the build needed more disk space than a build may use"

// FunctionBuildJob identifies one create-only pod. It carries no user
// environment, archive URL, pull secret or push credential.
type FunctionBuildJob struct {
	ProjectID, ServiceID, FunctionID, BuildID, AttemptID string
	RegistryID, Destination, Commit, RootDir, Dockerfile string
	PodUID, BuildMethod                                  string
	DispatchedAt                                         time.Time
}

// FunctionBuildObservation is verified against the pod's project, service,
// operation, attempt, commit and destination. The digest comes only from the
// trusted push result; Pending and failed pods must never supply one.
type FunctionBuildObservation struct {
	AttemptID, PodUID, Destination string
	RunningSince, EndedAt          time.Time
	// VerifiedThrough bounds usage independently of the time the pod was
	// read. Pending, Unknown and stale status must not extend a charge.
	VerifiedThrough            time.Time
	Digest                     string
	Missing, Failed, Retryable bool
	// Reason is a fixed public text, never one of the cluster's messages.
	Reason string
}
