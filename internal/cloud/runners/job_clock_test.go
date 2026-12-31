package runners

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// recordedAt is the portal's clock at the completion.
var recordedAt = now.Add(3 * time.Hour)

func TestRunnerTerminalClockThroughDelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*scaleset.JobCompleted)
		mode string
		from func(*scaleset.JobStarted)
		want int
		err  error
	}{
		{name: "start and completion in one message", want: 4},
		{name: "start in an earlier message", mode: "separate", want: 4},
		{name: "completion for another repository", mode: "separate", mut: func(e *scaleset.JobCompleted) { e.RepositoryName = "other" }},
		{name: "completion for another request", mode: "separate", mut: func(e *scaleset.JobCompleted) { e.RunnerRequestID++ }},
		{name: "S1(l) not measured", mode: "no-s1l"},
		{name: "S1(l) measured after the start", mode: "approved-later"},
		{name: "review ended while the job ran", mode: "review-ended", want: 4},
		{name: "started after the review", mode: "review-ended", from: func(e *scaleset.JobStarted) { e.RunnerAssignTime = now.Add(time.Minute) }},
		{name: "start recorded by an older build", mode: "older-build"},
		{name: "repository with its organization", mode: "separate", mut: func(e *scaleset.JobCompleted) { e.RepositoryName = "ACME/repo" }, want: 4},
		{name: "start names the organization", mode: "separate", from: func(e *scaleset.JobStarted) { e.RepositoryName = "acme/repo" }, want: 4},
		{name: "repository of another organization", mode: "separate", mut: func(e *scaleset.JobCompleted) { e.RepositoryName = "other/repo" }},
		{name: "two organizations", from: func(e *scaleset.JobStarted) { e.RepositoryName = "acme/acme/repo" }},
		{name: "GitHub's clock two minutes ahead", mut: func(e *scaleset.JobCompleted) { e.FinishTime = recordedAt.Add(2 * time.Minute) }, want: 182},
		{name: "GitHub's clock too far ahead", mut: func(e *scaleset.JobCompleted) { e.FinishTime = recordedAt.Add(2*time.Minute + 1) }},
		{name: "start ahead of the portal's clock", mode: "separate", from: func(e *scaleset.JobStarted) { e.RunnerAssignTime = now.Add(2 * time.Minute) }, want: 2},
		{name: "start too far ahead", mode: "separate", from: func(e *scaleset.JobStarted) { e.RunnerAssignTime = now.Add(2*time.Minute + 2*time.Second) }},
		{name: "GitHub's clock two minutes behind", mode: "handoff", from: func(e *scaleset.JobStarted) { e.RunnerAssignTime = now.Add(time.Second) }, want: 4},
		{name: "no completion time", mut: func(e *scaleset.JobCompleted) { e.FinishTime = time.Time{} }},
		{name: "no assignment time", mode: "no-assignment"},
		// A wrong identity rejects the delivery.
		{name: "same runner name wrong ID", mut: func(e *scaleset.JobCompleted) { e.RunnerID++ }, err: ErrInvalid},
		{name: "different run", mut: func(e *scaleset.JobCompleted) { e.WorkflowRunID++ }, err: ErrConflict},
		{name: "ambiguous cancellation", mode: "cancel"},
		{name: "missing earlier start event", mode: "no-start"},
		{name: "before handoff", mode: "handoff"},
		{name: "finish before assignment", mut: func(e *scaleset.JobCompleted) { e.FinishTime = now.Add(-time.Second) }},
		{name: "future finish", mut: func(e *scaleset.JobCompleted) { e.FinishTime = now.Add(4 * time.Hour) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixture(t)
			p.Binding.GrantRevision = "grant"
			v := meterRunner(t, p)
			v.Placement = Placement{ServiceID: p.ServiceID, VCPUs: 2, RAMMiB: 8192}
			if tc.mode == "handoff" {
				v.HandoffAt = now.Add(cloud.RunnerClockSkew + time.Second)
			}
			vms := []VM{v}
			result := "succeeded"
			if tc.mode == "cancel" {
				result = "canceled"
			}
			base := scaleset.JobMessageBase{WorkflowRunID: 64, JobID: "opaque", OwnerName: p.Organization, RepositoryName: "repo", RunnerAssignTime: now}
			started := &scaleset.JobStarted{JobMessageBase: base, RunnerName: v.RunnerName, RunnerID: int(v.RunnerID)}
			if tc.mode == "no-assignment" {
				started.RunnerAssignTime = time.Time{}
			}
			if tc.from != nil {
				tc.from(started)
			}
			// GitHub is only known to send the assignment time with the start.
			base.RunnerAssignTime, base.FinishTime = time.Time{}, now.Add(4*time.Minute)
			completed := &scaleset.JobCompleted{JobMessageBase: base, Result: result, RunnerName: v.RunnerName, RunnerID: int(v.RunnerID)}
			if tc.mut != nil {
				tc.mut(completed)
			}
			f := &runnerSessionFake{out: &scaleset.RunnerScaleSetMessage{MessageID: 11, Statistics: &scaleset.RunnerScaleSetStatistic{},
				JobCompletedMessages: []*scaleset.JobCompleted{completed}}}
			switch tc.mode {
			case "no-start":
			case "separate", "approved-later", "review-ended", "older-build":
				until := recordedAt
				switch tc.mode {
				case "approved-later":
					until = time.Time{}
				case "review-ended":
					until = now.Add(time.Minute)
				}
				first, err := scaleMessage(p.ScaleSetID, 0, &scaleset.RunnerScaleSetMessage{MessageID: 10, Statistics: &scaleset.RunnerScaleSetStatistic{},
					JobStartedMessages: []*scaleset.JobStarted{started}}, until)
				if err != nil || p.Apply(first, vms, now.Add(time.Second)) != nil || p.Acknowledge(p.ScaleSetID, 10) != nil {
					t.Fatal("start delivery was refused", err)
				}
				if tc.mode == "approved-later" && vms[0].Job.ClockStart != nil {
					t.Fatal("a job of the trial kept a start that can be billed")
				}
				if tc.mode == "older-build" {
					vms[0].Job.ClockStart.Proven = false
				}
			default:
				f.out.JobStartedMessages = []*scaleset.JobStarted{started}
			}
			session := ScaleSession{sdk: f, set: p.ScaleSetID, fence: allowRunner, until: time.Now().Add(time.Hour), billUntil: recordedAt}
			if tc.mode == "no-s1l" || tc.mode == "review-ended" { // a restart after the review admits no site
				session.billUntil = time.Time{}
			}
			var got int
			commit := func(_ context.Context, _ Pool, m Message) error {
				if f.deleted != 0 {
					t.Fatal("ACK preceded usage recording")
				}
				recorded := recordedAt
				if err := p.Apply(m, vms, recorded); err != nil {
					return err
				}
				if a := jobArchive(p, vms[0], recorded); a != nil {
					got = a.Minutes
				}
				if ProvenJobMinutes(p, vms[0], recorded) != 0 {
					t.Fatal("uncommitted proof exposed as recorded minutes")
				}
				if j := vms[0].Job; j != nil {
					j.RecordedMinutes = got // stand in for successful slot+archive transaction
					if ProvenJobMinutes(p, vms[0], recorded) != tc.want {
						t.Fatal("public view used assignment or missing proof")
					}
					if tc.want > 0 {
						later := p
						later.ScaleSetID++
						later.Binding.GrantRevision = "replacement"
						if ProvenJobMinutes(later, vms[0], recorded) != got {
							t.Fatal("pool changes rewrote recorded minutes")
						}
						j.ClockRejected = true
						if ProvenJobMinutes(p, vms[0], recorded) != 0 {
							t.Fatal("refused archive exposed as verified")
						}
					}
				}
				return nil
			}
			ack := func(_ context.Context, _ Pool) error { return p.Acknowledge(p.ScaleSetID, 11) }
			err := pollMessage(t.Context(), p, &session, commit, ack)
			if tc.err != nil {
				if !errors.Is(err, tc.err) || p.Acknowledged != 0 {
					t.Fatalf("expected delivery refusal, got %v, ack %d", err, p.Acknowledged)
				}
				return
			}
			if err != nil || got != tc.want || p.Acknowledged != 11 {
				t.Fatalf("got %d minutes, ack %d, err %v", got, p.Acknowledged, err)
			}
		})
	}
}
