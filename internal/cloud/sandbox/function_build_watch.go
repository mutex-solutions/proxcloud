package sandbox

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
)

// HasStage restricts both usage evidence and logs to this method's containers.
func (j FunctionBuildJob) HasStage(name string) bool {
	switch name {
	case "fetch", "prepare-output", "push":
		return true
	case "kaniko":
		return j.BuildMethod == ""
	case "run-image", "creator":
		return j.BuildMethod == FunctionBuildpacksMethod
	}
	return false
}

func (s *Service) functionPod(ctx context.Context, j FunctionBuildJob) (map[string]any, error) {
	if j.ServiceID != s.serviceID || !validFunctionJob(j) {
		return nil, errFunctionBuildIdentity
	}
	p, err := s.api.GetCore(ctx, "pods", BuildNamespace, buildName(j.AttemptID))
	if err != nil || p == nil {
		return nil, err
	}
	if !ownsFunctionPod(j, p) {
		return nil, errFunctionBuildIdentity
	}
	return p, nil
}
func (s *Service) ObserveFunctionBuild(ctx context.Context, j FunctionBuildJob) (FunctionBuildObservation, error) {
	o := FunctionBuildObservation{AttemptID: j.AttemptID, Destination: j.Destination}
	readAt := s.now().UTC()
	p, err := s.functionPod(ctx, j)
	if err != nil {
		return o, err
	}
	if p == nil {
		o.Missing = true
		return o, nil
	}
	o.PodUID = digStr(p, "metadata", "uid")
	var end time.Time
	var running bool
	for _, key := range []string{"initContainerStatuses", "containerStatuses"} {
		for _, stage := range containerStatuses(p, key) {
			if !j.HasStage(str(stage["name"])) {
				continue
			}
			for _, state := range []string{"running", "terminated"} {
				start, _ := time.Parse(time.RFC3339Nano, digStr(stage, "state", state, "startedAt"))
				if state == "running" && !start.IsZero() && !start.After(readAt) {
					running = true
				}
				if !start.IsZero() && (o.RunningSince.IsZero() || start.Before(o.RunningSince)) {
					o.RunningSince = start
				}
			}
			done, _ := time.Parse(time.RFC3339Nano, digStr(stage, "state", "terminated", "finishedAt"))
			if done.After(end) {
				end = done
			}
		}
	}
	phase := digStr(p, "status", "phase")
	if phase != "Failed" && phase != "Succeeded" {
		// Kubernetes reports Pending while an init container runs. A pending
		// image pull after it, on the other hand, proves only its finish.
		if phase == "Running" || phase == "Pending" {
			o.VerifiedThrough = end
			if running {
				o.VerifiedThrough = readAt
			}
		}
		return o, nil
	}
	o.EndedAt = end
	o.VerifiedThrough = end
	if end.IsZero() {
		if !o.RunningSince.IsZero() {
			return o, errors.New("terminal function build has no final interval")
		}
		o.EndedAt = s.now().UTC() /* no observed container, thus no billable interval */
	}
	if phase == "Succeeded" {
		for _, cs := range containerStatuses(p, "containerStatuses") {
			if str(cs["name"]) != "push" {
				continue
			}
			term, _ := dig(cs, "state", "terminated").(map[string]any)
			if term["exitCode"] == nil || intOf(term["exitCode"]) != 0 {
				continue
			}
			ref := strings.TrimSpace(str(term["message"]))
			repo, _, _ := strings.Cut(j.Destination, ":proxcloud-b-")
			prefix, d, has := strings.Cut(ref, "@")
			if has && (prefix == repo || prefix == j.Destination) && pushedDigest.MatchString(d) {
				o.Digest = d
			}
		}
	}
	o.Failed = o.Digest == ""
	o.Retryable = phase == "Failed" && digStr(p, "status", "reason") == "Evicted"
	return o, nil
}
func (s *Service) StopFunctionBuild(ctx context.Context, j FunctionBuildJob) error {
	if j.PodUID == "" {
		return errFunctionBuildIdentity
	}
	p, err := s.functionPod(ctx, j)
	if p == nil || err != nil {
		return err
	}
	phase := digStr(p, "status", "phase")
	if phase == "Failed" || phase == "Succeeded" {
		return nil
	}
	api, ok := s.api.(interface {
		MergePatchCore(context.Context, string, string, string, map[string]any) error
		DeleteUnscheduledPod(context.Context, string, string, string, string) error
	})
	rv := digStr(p, "metadata", "resourceVersion")
	if !ok || rv == "" {
		return errFunctionBuildIdentity
	}
	if (phase == "" || phase == "Pending") && digStr(p, "spec", "nodeName") == "" && digStr(p, "status", "startTime") == "" {
		return api.DeleteUnscheduledPod(ctx, BuildNamespace, buildName(j.AttemptID), j.PodUID, rv)
	}
	return api.MergePatchCore(ctx, "pods", BuildNamespace, buildName(j.AttemptID), map[string]any{"metadata": map[string]any{"uid": j.PodUID, "resourceVersion": rv}, "spec": map[string]any{"activeDeadlineSeconds": int64(1)}})
}
func (s *Service) CleanupFunctionBuild(ctx context.Context, j FunctionBuildJob) error {
	if j.PodUID == "" {
		return errFunctionBuildIdentity
	}
	p, err := s.functionPod(ctx, j)
	if err != nil || p == nil {
		return err
	}
	phase := digStr(p, "status", "phase")
	if phase != "Succeeded" && phase != "Failed" {
		return errors.New("function build is not terminal")
	}
	api, ok := s.api.(coreUIDDeleter)
	if !ok {
		return errFunctionBuildIdentity
	}
	return api.DeleteCoreUID(ctx, "pods", BuildNamespace, buildName(j.AttemptID), j.PodUID)
}
func (s *Service) FunctionBuildLogs(ctx context.Context, j FunctionBuildJob) ([]BuildLogStage, error) {
	if j.PodUID == "" {
		return nil, errFunctionBuildIdentity
	}
	p, err := s.functionPod(ctx, j)
	if err != nil || p == nil {
		return nil, errFunctionBuildIdentity
	}
	reader, ok := s.api.(buildPrefixReader)
	if !ok {
		return nil, errors.New("function build logs unavailable")
	}
	var out []BuildLogStage
	for _, key := range []string{"initContainerStatuses", "containerStatuses"} {
		for _, cs := range containerStatuses(p, key) {
			name := str(cs["name"])
			if !j.HasStage(name) {
				continue
			}
			if dig(cs, "state", "terminated") == nil && dig(cs, "state", "running") == nil {
				continue
			}
			text, cut, err := reader.PodLogPrefix(ctx, BuildNamespace, buildName(j.AttemptID), name, BuildStageLogBytes)
			stage := BuildLogStage{Phase: name, Unavailable: err != nil, Truncated: cut}
			if err == nil {
				if len(text) > BuildStageLogBytes {
					text = text[:BuildStageLogBytes]
					stage.Truncated = true
				}
				for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
					line = strings.Map(func(r rune) rune {
						if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
							return -1
						}
						return r
					}, line)
					stage.Lines = append(stage.Lines, RedactBuildText(line))
				}
			}
			out = append(out, stage)
		}
	}
	// pods/log accepts a name, not UID; reject the complete capture if the name
	// was rebound while any of the requests were in flight.
	if after, err := s.functionPod(ctx, j); err != nil || after == nil {
		return nil, errFunctionBuildIdentity
	}
	return out, nil
}
