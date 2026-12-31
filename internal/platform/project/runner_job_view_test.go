package project

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

func TestRunnerJobViewKeepsLifecycleSeparate(t *testing.T) {
	var job runners.Job
	if err := json.Unmarshal([]byte(`{"runId":7,"jobId":"j1","completed":true,"clockStart":{"Grant":"private"},"clockEnd":{"Result":"failed"},"siteCutoff":"2026-12-31T10:00:00Z","clockRejected":true,"ioSample":{"uptime":5},"ioUnknown":true}`), &job); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	job.Start, job.Finish, job.Deadline = now.Add(-4*time.Minute), now, now.Add(time.Hour)
	if job.Minutes() != 4 || job.ClockStart == nil || job.ClockEnd == nil {
		t.Fatal("fixture must include both private receipts and lifecycle minutes")
	}
	v := runners.VM{ID: "slot", PoolID: "pool", Job: &job}
	for _, rejected := range []bool{true, false} {
		if !rejected {
			job.ClockStart, job.ClockEnd, job.ClockRejected = nil, nil, false
		}
		view := runnerJobSummary(runners.Pool{ID: "pool"}, v, now)
		if len(view) != 3 || view["vmId"] != "slot" || view["provenMinutes"] != 0 {
			t.Fatal("exposed unproven execution minutes or an unexpected field")
		}
		raw, err := json.Marshal(view["job"])
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatal(err)
		}
		want := []string{"completed", "deadline", "finish", "jobId", "lost", "runId", "start"}
		if !slices.Equal(slices.Sorted(maps.Keys(wire)), want) || wire["jobId"] != "j1" || wire["completed"] != true || wire["lost"] != false {
			t.Fatal("unexpected customer job projection")
		}
	}
	job.Repository, job.Result, job.WaitSeconds, job.IO = "acme/app", "failed", new(int64(0)), &runners.JobIO{ReadBytes: 5}
	raw, err := json.Marshal(runnerJobSummary(runners.Pool{ID: "pool"}, v, now)["job"])
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"repository":"acme/app"`, `"result":"failed"`, `"waitSeconds":0`, `"io":{"readBytes":5,"writtenBytes":0}`} {
		if !strings.Contains(string(raw), field) {
			t.Errorf("%s is missing in %s", field, raw)
		}
	}
}
