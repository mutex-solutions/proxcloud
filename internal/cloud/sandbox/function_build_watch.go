package sandbox

import (
	"context"
	"errors"
	"slices"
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

// machineAnswers: only the pod's own machine ends its containers' "running". Once that machine is lost, or the
// cluster has given the pod up, the status says "running" for ever and proves nothing. The pod's own word comes
// first: its machine may be back when the nodes are read.
func (s *Service) machineAnswers(ctx context.Context, p map[string]any) bool {
	conds, _ := dig(p, "status", "conditions").([]any)
	if digStr(p, "metadata", "deletionTimestamp") != "" || digStr(p, "status", "reason") == "NodeLost" || slices.ContainsFunc(conds, func(c any) bool {
		m, _ := c.(map[string]any)
		return str(m["type"]) == "Ready" && (str(m["status"]) == "Unknown" || str(m["reason"]) == "NodeLost")
	}) {
		return false
	}
	nodes, err := s.api.ListNodes(ctx)
	return err == nil && slices.ContainsFunc(nodes, func(n map[string]any) bool {
		return digStr(n, "metadata", "name") == digStr(p, "spec", "nodeName") && conditionTrue(n, "Ready")
	})
}

// functionBuildLost: no build can still run in the attempt's pod, whatever its status says.
func (s *Service) functionBuildLost(j FunctionBuildJob) bool {
	return !j.DispatchedAt.IsZero() && s.now().Sub(j.DispatchedAt) >= FunctionBuildLostAfter
}

// overDiskLimit tells an eviction for a limit of the pod itself, which the same build reaches again, from one because
// its machine ran short. These are the kubelet's three messages: an emptyDir, the whole pod, one container.
func overDiskLimit(p map[string]any) bool {
	msg := digStr(p, "status", "message")
	return digStr(p, "status", "reason") == "Evicted" && (strings.Contains(msg, "Usage of EmptyDir volume") && strings.Contains(msg, "exceeds the limit") ||
		strings.Contains(msg, "ephemeral local storage usage exceeds the total limit") || strings.Contains(msg, "exceeded its local ephemeral storage limit"))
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
			if running && !s.functionBuildLost(j) && s.machineAnswers(ctx, p) {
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
	if overDiskLimit(p) {
		o.Reason = FunctionBuildOverDisk
	} else {
		o.Retryable = phase == "Failed" && digStr(p, "status", "reason") == "Evicted"
	}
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

// CleanupFunctionBuild deletes the pod of an attempt that is closed on record. One that has not ended is left alone
// until no build can still run in it: then its machine is lost, and the deletion ends it if that machine comes back.
func (s *Service) CleanupFunctionBuild(ctx context.Context, j FunctionBuildJob) error {
	if j.PodUID == "" {
		return errFunctionBuildIdentity
	}
	p, err := s.functionPod(ctx, j)
	if err != nil || p == nil {
		return err
	}
	phase := digStr(p, "status", "phase")
	if phase != "Succeeded" && phase != "Failed" && !s.functionBuildLost(j) {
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
