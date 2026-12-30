package project

// The caller must already have matched the provider observation to the right
// attempt. The build key checks record scope only; it cannot distinguish two
// attempts of one build. These helpers neither dispatch nor close an attempt.
type functionBuildKey struct {
	FunctionID string
	BuildID    string
}

func (k functionBuildKey) matches(b functionBuild) bool {
	return k.FunctionID != "" && k.FunctionID == b.FunctionID && k.BuildID != "" && k.BuildID == b.ID
}

// Reflect an already accepted start on the current queued build. Checking a
// nonempty attempt ID is not admission, authentication or persisted deduplication.
func markFunctionBuildStarted(b functionBuild, source functionBuildSource, k functionBuildKey, revision, attemptID string) (functionBuild, bool) {
	if b.State != functionBuildQueued || !k.matches(b) || attemptID == "" || revision == "" ||
		revision != b.Revision || revision != source.Revision || k.BuildID != source.BuildID {
		return b, false
	}
	b.State = functionBuildBuilding
	return b, true
}

func markFunctionBuildSucceeded(b functionBuild, k functionBuildKey, digest string) (functionBuild, bool) {
	if b.State != functionBuildBuilding || !k.matches(b) || digest == "" {
		return b, false
	}
	b.State = functionBuildBuilt
	b.Digest = digest
	return b, true
}

// Call only for a terminal build failure, not for a retryable attempt end.
func markFunctionBuildFailed(b functionBuild, k functionBuildKey, reason string) (functionBuild, bool) {
	if b.State != functionBuildBuilding || !k.matches(b) || reason == "" {
		return b, false
	}
	b.State = functionBuildFailed
	b.Reason = reason
	return b, true
}
