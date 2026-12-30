package sandbox

import "time"

// FunctionBuildJob identifies one create-only pod. It carries no user
// environment, archive URL, pull secret or push credential.
type FunctionBuildJob struct {
	ProjectID, ServiceID, FunctionID, BuildID, AttemptID string
	RegistryID, Destination, Commit, RootDir, Dockerfile string
	PodUID                                               string
	DispatchedAt                                         time.Time
}

// FunctionBuildObservation is verified against the pod's project, service,
// operation, attempt, commit and destination. The digest comes only from the
// trusted push result; Pending and failed pods must never supply one.
type FunctionBuildObservation struct {
	AttemptID, PodUID, Destination string
	RunningSince, EndedAt          time.Time
	Digest                         string
	Missing, Failed, Retryable     bool
}
