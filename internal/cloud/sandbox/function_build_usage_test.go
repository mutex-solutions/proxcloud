package sandbox

import (
	"testing"
	"time"
)

func TestFunctionBuildObservationEvidence(t *testing.T) {
	j, site, ss, f := setupFunctionBuild()
	read := time.Date(2026, 11, 10, 0, 5, 0, 0, time.UTC)
	ss.SetNowForTest(func() time.Time { return read })
	p := functionBuildPod(site, j, 10)
	p["metadata"].(map[string]any)["uid"] = "pod"
	p["spec"].(map[string]any)["nodeName"] = "n1"
	j.PodUID = "pod"
	f.core["pods/sbx-build/build-a"] = p
	type M = map[string]any
	start := read.Add(-time.Minute)
	finish := start.Add(7 * time.Second)
	for _, tc := range []struct {
		phase, stage, state string
		want                time.Time
	}{
		{"Pending", "fetch", "running", read},
		{"Running", "kaniko", "running", read},
		{"Running", "kaniko", "terminated", finish},
		{"Pending", "fetch", "terminated", finish},
		{"Unknown", "fetch", "running", time.Time{}},
		{"Running", "other", "running", time.Time{}},
		{"Failed", "kaniko", "terminated", finish},
	} {
		p["status"] = M{"phase": tc.phase, "initContainerStatuses": []any{M{"name": tc.stage, "state": M{tc.state: M{"startedAt": start.Format(time.RFC3339Nano), "finishedAt": finish.Format(time.RFC3339Nano)}}}}}
		o, err := ss.ObserveFunctionBuild(t.Context(), j)
		if err != nil || !o.VerifiedThrough.Equal(tc.want) {
			t.Errorf("%+v: got %+v, %v", tc, o, err)
		}
	}
}

// The pod of a lost machine says "running" for ever. It must not extend the charge, and no cleanup waits for its end.
func TestFunctionBuildLostMachine(t *testing.T) {
	j, site, ss, f := setupFunctionBuild()
	type M = map[string]any
	j.PodUID, j.DispatchedAt = "pod", time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	read := j.DispatchedAt.Add(10 * time.Minute)
	ss.SetNowForTest(func() time.Time { return read })
	p := functionBuildPod(site, j, 10)
	meta := p["metadata"].(M)
	meta["uid"] = "pod"
	p["spec"].(M)["nodeName"] = "n1"
	p["status"] = M{"phase": "Pending", "initContainerStatuses": []any{M{"name": "kaniko", "state": M{"running": M{"startedAt": j.DispatchedAt.Add(time.Minute).Format(time.RFC3339)}}}}}
	f.core["pods/sbx-build/build-a"] = p
	through := func(why string, want time.Time) {
		t.Helper()
		if o, err := ss.ObserveFunctionBuild(t.Context(), j); err != nil || !o.EndedAt.IsZero() || !o.VerifiedThrough.Equal(want) {
			t.Fatalf("%s: %+v, %v", why, o, err)
		}
	}
	through("a machine that answers", read)
	ready := f.nodes
	f.nodes = []map[string]any{cpuNode("n1", 8, 16, false), cpuNode("n2", 8, 16, true)}
	through("a machine that does not answer", time.Time{})
	f.nodes = ready
	// The machine is back when the nodes are read, but the pod was read before that.
	status := p["status"].(M)
	fetched := j.DispatchedAt.Add(50 * time.Second)
	stages := status["initContainerStatuses"].([]any)
	status["initContainerStatuses"] = append([]any{M{"name": "fetch", "state": M{"terminated": M{"startedAt": j.DispatchedAt.Add(10 * time.Second).Format(time.RFC3339), "finishedAt": fetched.Format(time.RFC3339)}}}}, stages...)
	podReady := func(state, reason string) {
		status["conditions"] = []any{M{"type": "Ready", "status": state, "reason": reason}}
	}
	podReady("False", "ContainersNotInitialized")
	through("an init container that runs", read)
	podReady("Unknown", "")
	through("a pod whose readiness is unknown", fetched)
	podReady("False", "NodeLost")
	through("a pod whose condition names a lost machine", fetched)
	delete(status, "conditions")
	status["reason"] = "NodeLost"
	through("a pod of a lost machine", fetched)
	delete(status, "reason")
	read = j.DispatchedAt.Add(FunctionBuildLostAfter)
	through("a build past its own deadline", fetched)
	read = j.DispatchedAt.Add(10 * time.Minute)
	meta["deletionTimestamp"] = "2026-11-10T00:09:00Z"
	through("a pod that is being deleted", fetched)

	if ss.CleanupFunctionBuild(t.Context(), j) == nil {
		t.Fatal("removed a pod whose build may still run")
	}
	read = j.DispatchedAt.Add(FunctionBuildLostAfter)
	other := j
	other.PodUID = "other"
	if ss.CleanupFunctionBuild(t.Context(), other) == nil || f.core["pods/sbx-build/build-a"] == nil {
		t.Fatal("removed a pod that is not the recorded one")
	}
	if err := ss.CleanupFunctionBuild(t.Context(), j); err != nil || f.core["pods/sbx-build/build-a"] != nil {
		t.Fatal("the pod of a lost machine stays", err)
	}
}

func TestFunctionBuildEviction(t *testing.T) {
	j, site, ss, f := setupFunctionBuild()
	j.PodUID = "pod"
	p := functionBuildPod(site, j, 10)
	p["metadata"].(map[string]any)["uid"] = "pod"
	f.core["pods/sbx-build/build-a"] = p
	for message, own := range map[string]bool{
		`Usage of EmptyDir volume "scratch" exceeds the limit "2032Mi". `:                                                   true,
		`Pod ephemeral local storage usage exceeds the total limit of containers 10Gi. `:                                    true,
		`Container kaniko exceeded its local ephemeral storage limit "10Gi". `:                                              true,
		`The node was low on resource: ephemeral-storage. Container kaniko was using 9Gi, request is 10Gi, has larger use.`: false,
		`The node was low on resource: memory. Threshold quantity exceeds the limit`:                                        false,
		``: false,
	} {
		p["status"] = map[string]any{"phase": "Failed", "reason": "Evicted", "message": message}
		o, err := ss.ObserveFunctionBuild(t.Context(), j)
		if err != nil || !o.Failed || o.Retryable == own || (o.Reason == FunctionBuildOverDisk) != own || !own && o.Reason != "" {
			t.Errorf("%s: %+v, %v", message, o, err)
		}
	}
}
