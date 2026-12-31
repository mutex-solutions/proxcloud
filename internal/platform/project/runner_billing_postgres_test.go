package project

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// clockedSite admits every pool and bills the jobs that start before until.
type clockedSite struct {
	openRunnerSite
	until time.Time
}

func (c clockedSite) ClockProvenUntil(string, string) time.Time { return c.until }

// queue is GitHub's message queue of scale set 42: one delivery per pass, until it is deleted.
func (s *runnerSite) queue(pool string) func(any) {
	s.Helper()
	next, id := "", 7
	github := http.DefaultTransport
	set := fmt.Sprintf(`{"id":42,"name":%q,"runnerGroupId":99,"labels":[{"name":%q}],"RunnerSetting":{"disableUpdate":true}}`, pool, pool)
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		status, body := 200, ""
		switch route := r.Method + " " + r.URL.Path; {
		case route == "GET /_apis/runtime/runnerscalesets/42":
			body = set
		case route == "POST /_apis/runtime/runnerscalesets/42/sessions":
			body = `{"sessionId":"6f0f3a52-6d3c-4a1c-9f0e-0c7f7f1f0a11","runnerScaleSet":` + set + `,"messageQueueUrl":"https://fixture.actions.githubusercontent.com/queue","messageQueueAccessToken":"fixture","statistics":{}}`
		case strings.HasPrefix(route, "DELETE /_apis/runtime/runnerscalesets/42/sessions/"):
			status = 204
		case route == "GET /queue" && next == "":
			status = 202
		case route == "GET /queue":
			body = next
		case route == fmt.Sprintf("DELETE /queue/%d", id):
			status, next = 204, ""
		default:
			return github.RoundTrip(r)
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
	})
	s.Cleanup(func() { http.DefaultTransport = github })
	return func(event any) {
		s.Helper()
		events, err := json.Marshal([]any{event})
		s.must(err)
		id++
		message, err := json.Marshal(map[string]any{"messageId": id, "messageType": "RunnerScaleSetJobMessages", "body": string(events), "statistics": map[string]any{}})
		s.must(err)
		next = string(message)
	}
}

// From GitHub's two events to the total that the invoice reads. The completion comes to a process that no longer has a
// reviewed site, and GitHub's clock is a minute ahead of the portal's.
func TestRunnerJobIsBilledFromGitHubsEvents(t *testing.T) {
	began := time.Now().UTC().Add(-4 * time.Minute).Truncate(time.Second)
	finished := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
	want := (runners.Job{Start: began, Finish: finished, Completed: true, Deadline: finished}).Minutes()
	for _, tc := range []struct {
		name            string
		atStart, atEnd  time.Time // the site's verdict when each event comes
		repo, completed string
		billed          bool
	}{
		{"review ended while the job ran", began.Add(time.Second), time.Time{}, "app", "acme/app", true},
		{"started when the review had ended", began, began, "app", "app", false},
		{"approved after a start on trial", time.Time{}, finished.Add(time.Hour), "app", "app", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRunnerSite(t)
			s.register("g1")
			revision := s.connect()
			host, pass := s.controlled()
			_, err := s.db.C("project").SetFields(t.Context(), pgdoc.M{"_id": "p"}, pgdoc.M{"billingProfileId": "payer"}, nil)
			s.must(err)
			s.must(s.db.C("billingProfile").Upsert(t.Context(), "payer", map[string]any{"status": "ACTIVE"}))
			p := s.active("pool", 14, revision)
			v := s.slot(p, runners.Idle, time.Now().Add(8*time.Hour))
			v.ReservedAt, v.HandoffAt = began.Add(-2*time.Minute), began.Add(-time.Minute)
			v.Placement.VCPUs, v.Placement.RAMMiB = 2, 8192
			s.must(s.db.C("runner_vm").Upsert(t.Context(), v.ID, v))

			// Another organization has billed a job on its own runner 73.
			other := cloud.RunnerJobArchive{SlotID: "other", PoolID: "other", ProjectID: "p", ServiceID: "other", JobID: "job", RunID: 64,
				At: finished, Start: began, Finish: finished, Minutes: want, VCPUs: 2, RAMMiB: 8192, VerifiedStart: true, ClockID: strings.Repeat("1", 64),
				Conclusion: "succeeded", StartDelivery: 1, EndDelivery: 2, RunnerID: 73, ScaleSetID: 42, InstallationID: p.Binding.InstallationID + 1}
			if n, err := s.h.cloud.RecordRunnerJob(t.Context(), other); err != nil || n != want {
				t.Fatalf("other organization: %d minutes, %v", n, err)
			}

			deliver := s.queue(p.Name)
			event := func(kind scaleset.MessageType, repo string) scaleset.JobMessageBase {
				return scaleset.JobMessageBase{JobMessageType: scaleset.JobMessageType{MessageType: kind}, OwnerName: "acme", RepositoryName: repo, JobID: "job", WorkflowRunID: 64}
			}
			start := scaleset.JobStarted{RunnerID: 73, RunnerName: v.RunnerName, JobMessageBase: event(scaleset.MessageTypeJobStarted, tc.repo)}
			start.RunnerAssignTime = began
			s.h.runnerGate = clockedSite{until: tc.atStart}
			deliver(start)
			err = pass("pool")
			if j := s.vm().Job; j == nil || (j.ClockStart != nil) != tc.billed {
				t.Fatalf("start: %+v, last pass %v", j, err)
			}

			end := scaleset.JobCompleted{RunnerID: 73, RunnerName: v.RunnerName, Result: "succeeded", JobMessageBase: event(scaleset.MessageTypeJobCompleted, tc.completed)}
			end.FinishTime = finished
			s.h.runnerGate = clockedSite{until: tc.atEnd}
			deliver(end)
			err = pass("pool")
			if j := s.vm().Job; j == nil || !j.Completed || !j.Finish.Equal(finished) {
				t.Fatalf("completion: %+v, last pass %v", j, err)
			}
			host.gone = true
			s.h.SetRunnerRuntime(NewRunnerSiteLeases(s.db, &qualifiedRunnerSite{h: s.h}), absentRunner{s.h.SDKRunnerRegistrar()})
			for range 3 {
				err = pass("pool")
			}
			if got := s.vm(); got.State != runners.Gone {
				t.Fatalf("the VM stayed: %+v, last pass %v", got, err)
			}

			now := time.Now().UTC().Add(time.Second)
			from, until := now.Add(-time.Hour), now.Add(time.Hour)
			rows, err := s.h.cloud.FindRunnerJobArchives(t.Context(), "payer", p.ServiceID, from, until)
			s.must(err)
			if !tc.billed {
				if len(rows) != 0 || s.vm().Job.RecordedMinutes != 0 {
					t.Fatalf("billed: %+v", rows)
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("%d archives", len(rows))
			}
			if b := billingresource.RunnerJobTotal(rows[0], "payer", from, until, now); b == nil || b.Values[billingresource.RunnerCPUMin] != float64(2*want) {
				t.Fatalf("invoice total of %d minutes: %+v from %+v", want, b, rows[0])
			}
		})
	}
}
