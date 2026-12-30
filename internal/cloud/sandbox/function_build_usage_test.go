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
