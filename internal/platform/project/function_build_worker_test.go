package project

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type fakeBuildWorker struct {
	FunctionBuildExecutor
	now      time.Time
	enabled  bool
	offerErr error
}

func (f fakeBuildWorker) Enabled(context.Context, FunctionBuildJob) (bool, error) {
	return f.enabled, f.offerErr
}

func TestFunctionBuildOfferDistinguishesOffFromUnavailable(t *testing.T) {
	fn, b := queuedFixture(t, time.Now().UTC())
	h := &Handler{buildProjects: map[string]bool{fn.ProjectID: true}}
	for _, tc := range []struct {
		worker      fakeBuildWorker
		limit       int
		admit, stop bool
	}{
		{fakeBuildWorker{enabled: true}, 1, true, false},
		{fakeBuildWorker{enabled: true}, 0, false, false}, // no new starts; what runs goes on
		{fakeBuildWorker{}, 0, false, true},
		{fakeBuildWorker{}, 1, false, true},
		{fakeBuildWorker{offerErr: context.DeadlineExceeded}, 1, false, false},
		{fakeBuildWorker{enabled: true, offerErr: context.DeadlineExceeded}, 1, false, false},
	} {
		h.SetFunctionBuildExecutor(tc.worker, tc.limit)
		admit, stop := h.buildOffer(t.Context(), b.job())
		if admit != tc.admit || stop != tc.stop {
			t.Fatal(tc, admit, stop)
		}
	}
}

func (f fakeBuildWorker) Observe(_ context.Context, j FunctionBuildJob) (FunctionBuildObservation, error) {
	return FunctionBuildObservation{AttemptID: j.AttemptID, PodUID: "pod", Destination: j.Destination, RunningSince: f.now.Add(-time.Minute), EndedAt: f.now, Digest: "sha256:" + strings.Repeat("c", 64)}, nil
}
func queuedFixture(t *testing.T, now time.Time) (*functionDoc, *buildRecord) {
	t.Helper()
	_, fn := buildFixture(t)
	b, ok := fn.SourceBuild.applyHead(fn, *fn.SourceBuild, strings.Repeat("a", 40), "validator", nil, now)
	if !ok || b == nil {
		t.Fatal("head did not queue")
	}
	b.RegistryID, b.RegistryHost = "reg", "registry.example.invalid"
	return fn, b
}
func TestFunctionBuildAdmissionLimits(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	fn, b := queuedFixture(t, now)
	open := buildRecord{OpenAttempt: "open", ProjectID: fn.ProjectID, ServiceID: fn.ServiceID, FunctionID: "other"}
	same := open
	same.FunctionID = fn.ID
	history := buildRecord{ProjectID: fn.ProjectID, FunctionID: "deleted"}
	for range 20 {
		history.Attempts = append(history.Attempts, buildAttempt{DispatchedAt: now.Add(-time.Minute)})
	}
	for _, tc := range []struct {
		limit int
		rows  []buildRecord
	}{{0, nil}, {1, []buildRecord{open}}, {3, []buildRecord{open, open}}, {3, []buildRecord{same}}, {3, []buildRecord{history}}} {
		if b.admit(fn, tc.rows, tc.limit, now) || b.OpenAttempt != "" || b.State != functionBuildQueued {
			t.Fatal("admitted", tc)
		}
	}
	history.Attempts[0].DispatchedAt = now.Add(-time.Hour)
	// A build at another location does not hold this one.
	elsewhere := buildRecord{OpenAttempt: "open", ProjectID: "q", ServiceID: "another", FunctionID: "other"}
	b.Reason = buildWaitsTurn
	if !b.admit(fn, []buildRecord{history, elsewhere}, 1, now) || b.Reason != "" || b.activeAttempt() == nil || b.admit(fn, nil, 1, now) {
		t.Fatal(b)
	}
}
func TestFunctionBuildDigestRollout(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	fn, b := queuedFixture(t, now.Add(-time.Minute))
	if !b.admit(fn, nil, 1, now.Add(-time.Minute)) {
		t.Fatal("not admitted")
	}
	job := b.job()
	if job.Destination != "registry.example.invalid/p/functions/"+fn.ID+":proxcloud-b-"+job.AttemptID || job.Commit != fn.SourceBuild.Head {
		t.Fatal(job)
	}
	h := &Handler{}
	h.SetFunctionBuildExecutor(fakeBuildWorker{now: now}, 1)
	evidence, _ := h.buildExecutor.Observe(t.Context(), job)
	for _, change := range []func(*FunctionBuildObservation){func(o *FunctionBuildObservation) { o.AttemptID = "wrong" }, func(o *FunctionBuildObservation) { o.Destination = "elsewhere" }, func(o *FunctionBuildObservation) { o.Digest = "latest" }, func(o *FunctionBuildObservation) { o.Failed = true }, func(o *FunctionBuildObservation) { o.EndedAt = time.Time{} }} {
		o := evidence
		change(&o)
		if b.observe(o, now) || b.digestImage() != "" {
			t.Fatal("accepted invalid evidence", o)
		}
	}
	if !b.observe(evidence, now) || b.State != functionBuildBuilt || b.activeAttempt() != nil || b.observe(evidence, now) {
		t.Fatal(b)
	}
	body, id, err := pgdoc.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var restored buildRecord
	if err := pgdoc.Unmarshal(body, id, &restored); err != nil {
		t.Fatal(err)
	}
	b = &restored
	if got := b.job(); got.AttemptID != job.AttemptID || got.PodUID != evidence.PodUID || got.Destination != job.Destination {
		t.Fatal("lost attempt identity after terminal observation", got)
	}
	if b.digestImage() != "registry.example.invalid/p/functions/"+fn.ID+"@"+evidence.Digest {
		t.Fatal(b.digestImage())
	}
	dep := &functionDeployment{ID: "dep", ProjectID: fn.ProjectID, FunctionID: fn.ID, RegistryID: b.RegistryID, State: depDeploying, Pinning: true, Snapshot: function.Snapshot{Image: b.digestImage()}}
	for _, change := range []func(*functionDoc){func(cur *functionDoc) { cur.SourceBuild = nil }, func(cur *functionDoc) { cur.SourceBuild.reset(false) }, func(cur *functionDoc) { cur.SourceBuild.Paused = true }, func(cur *functionDoc) { cur.Port++ }, func(cur *functionDoc) { cur.Suspended = true }, func(cur *functionDoc) { cur.DeployingID = "another" }, func(cur *functionDoc) { cur.SourceBuild.BuildID = "another" }} {
		cur := *fn
		s := *fn.SourceBuild
		cur.SourceBuild = &s
		change(&cur)
		if b.bindDeployment(&cur, fn, dep) || b.State != functionBuildBuilt || dep.BuildID != "" {
			t.Fatal("stale claim")
		}
	}
	bad := *dep
	bad.Image = job.Destination
	if b.bindDeployment(fn, fn, &bad) {
		t.Fatal("mutable tag")
	}
	if !b.bindDeployment(fn, fn, dep) || dep.BuildID != b.ID || dep.Commit != b.Commit || b.DeploymentID != dep.ID || b.State != functionBuildDeploying {
		t.Fatal(b, dep)
	}
	other := *dep
	other.ID = "other"
	if b.settle(&other, depActive, now) || b.settle(dep, depDeploying, now) || !b.settle(dep, depActive, now) || b.State != functionBuildDeployed || b.settle(dep, depFailed, now) {
		t.Fatal(b)
	}
}
func TestFunctionBuildSupersessionAndBilling(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	fn, b := queuedFixture(t, now)
	if !b.admit(fn, nil, 1, now) {
		t.Fatal("admission")
	}
	a := b.activeAttempt()
	j := b.job()
	row := cloud.CloudResource{Data: a.usage(fn.ID), CreatedAt: &now}
	if keep, changed := (&sandbox.SyncProvider{}).KeepUnread(&row); !keep || changed {
		t.Fatal("generic sync archived attempt")
	}
	sandbox.MarkVanished(&row, now.Add(time.Minute))
	if row.Data["runningSince"] != nil {
		t.Fatal("pending pod was billed")
	}
	o := FunctionBuildObservation{AttemptID: j.AttemptID, Destination: j.Destination, PodUID: "pod", RunningSince: now, VerifiedThrough: now.Add(time.Minute)}
	if !b.observe(o, now.Add(time.Minute)) {
		t.Fatal("start")
	}
	o.PodUID = "another"
	if b.observe(o, now.Add(2*time.Minute)) {
		t.Fatal("replacement")
	}
	b.State = functionBuildSuperseded
	o.PodUID = "pod"
	o.Missing = true
	if !b.observe(o, now.Add(time.Hour)) || !a.EndedAt.Equal(now.Add(time.Minute)) || b.State != functionBuildSuperseded || b.OpenAttempt != "" {
		t.Fatal(b)
	}
	usage := a.usage(fn.ID)
	if usage["runningSince"] != now.Format(time.RFC3339) || usage["endedAt"] != now.Add(time.Minute).Format(time.RFC3339) || usage["kind"] != "function-build" || usage["status"] != sandbox.StatusDeleted {
		t.Fatal(usage)
	}
}
func TestFunctionBuildLostDispatchRetries(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	fn, b := queuedFixture(t, now)
	ids := map[string]bool{}
	for i := range 3 {
		if !b.admit(fn, nil, 1, now) {
			t.Fatal(b)
		}
		j := b.job()
		if ids[j.AttemptID] {
			t.Fatal("reused identity")
		}
		ids[j.AttemptID] = true
		o := FunctionBuildObservation{Missing: true, AttemptID: j.AttemptID, Destination: j.Destination}
		if b.observe(o, now) {
			t.Fatal("closed in-flight dispatch")
		}
		now = now.Add(3 * time.Minute)
		if !b.observe(o, now) {
			t.Fatal("lost dispatch")
		}
		if i < 2 { // an outage of a few minutes must not use up every attempt
			wait := []time.Duration{5 * time.Minute, 20 * time.Minute}[i]
			if b.admit(fn, nil, 1, now.Add(wait-time.Second)) {
				t.Fatal("no pause after attempt", i+1)
			}
			now = now.Add(wait)
		}
	}
	if b.admit(fn, nil, 1, now) || b.State != functionBuildFailed || len(b.Attempts) != 3 {
		t.Fatal(b)
	}
}
func TestFunctionBuildLogsBounded(t *testing.T) {
	stages := []sandbox.BuildLogStage{
		{Phase: "fetch", Lines: []string{"token=never-store", "ok\x00\x1b", strings.Repeat("x", sandbox.BuildStageLogBytes)}},
		{Phase: "run-image", Lines: []string{"pull failed", "token=never-store"}},
		{Phase: "creator", Lines: []string{"compile failed\x00", "Authorization: Bearer never-store"}},
		{Phase: "kaniko", Lines: []string{"not a Buildpacks stage"}},
		{Phase: "private", Lines: []string{"hidden"}},
	}
	logs, complete := archiveBuildLogs(FunctionBuildJob{BuildMethod: sandbox.FunctionBuildpacksMethod}, stages)
	if !complete || len(logs) != 3 || !logs[0].Truncated || strings.ContainsAny(logs[0].Text, "\x00\x1b") || strings.Contains(logs[0].Text, "never-store") {
		t.Fatal(logs)
	}
	if logs[1].Phase != "run-image" || logs[1].Text != "pull failed\ntoken=[REDACTED]\n" || logs[2].Phase != "creator" || logs[2].Text != "compile failed\nAuthorization: Bearer [REDACTED]\n" {
		t.Fatal(logs)
	}
	raw, _ := json.Marshal(buildRecord{Attempts: []buildAttempt{{Log: logs}}}.buildView)
	if strings.Contains(string(raw), "stages") {
		t.Fatal(string(raw))
	}
	api := chi.NewRouter()
	(&Handler{}).Routes(api)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, httptest.NewRequest("GET", "/project/p/functions/fn-1234567890abcdef/builds/b/log", nil))
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
}

// A build over its own disk limit fails the same way each time: it is not run, and charged, again.
func TestFunctionBuildOverDiskEndsTheBuild(t *testing.T) {
	now := time.Unix(10000, 0).UTC()
	for _, reason := range []string{sandbox.FunctionBuildOverDisk, ""} {
		fn, b := queuedFixture(t, now)
		if !b.admit(fn, nil, 1, now) {
			t.Fatal("admission")
		}
		j := b.job()
		o := FunctionBuildObservation{AttemptID: j.AttemptID, Destination: j.Destination, PodUID: "pod", RunningSince: now, EndedAt: now.Add(time.Minute), Failed: true, Retryable: reason == "", Reason: reason}
		if !b.observe(o, now.Add(time.Minute)) {
			t.Fatal("not observed")
		}
		if reason == "" && b.State != functionBuildQueued || reason != "" && (b.State != functionBuildFailed || b.Reason != reason || b.Attempts[0].Reason != reason) {
			t.Fatal(b.State, b.Reason)
		}
	}
}
