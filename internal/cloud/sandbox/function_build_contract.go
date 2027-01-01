package sandbox

import "time"

const FunctionBuildpacksMethod = "buildpacks"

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
}
