package runners

import (
	"context"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

type fakeJobClock func(context.Context, JobClockRequest) (JobClockProof, error)

func (f fakeJobClock) TerminalJobClock(ctx context.Context, req JobClockRequest) (JobClockProof, error) {
	return f(ctx, req)
}

func TestRunnerTerminalClockThroughDelivery(t *testing.T) {
	for _, tc := range []struct {
		name string
		mut  func(*JobClockProof)
		mode string
		want int
	}{
		{name: "independent provider clock", want: 1},
		{name: "SDK only", mode: "absent"},
		{name: "source failure", mode: "error"},
		{name: "same runner name wrong ID", mut: func(p *JobClockProof) { p.Runner++ }},
		{name: "different set", mut: func(p *JobClockProof) { p.Set++ }},
		{name: "different delivery", mut: func(p *JobClockProof) { p.Delivery++ }},
		{name: "different run", mut: func(p *JobClockProof) { p.Run++ }},
		{name: "different repository", mut: func(p *JobClockProof) { p.Repository = "other" }},
		{name: "different request", mut: func(p *JobClockProof) { p.Request++ }},
		{name: "ambiguous cancellation", mode: "cancel"},
		{name: "missing earlier start event", mode: "no-start"},
		{name: "before handoff", mode: "handoff"},
		{name: "start preceding queue assignment", mut: func(p *JobClockProof) { p.Started = now.Add(-time.Second) }},
		{name: "future finish", mut: func(p *JobClockProof) { p.Finished = now.Add(4 * time.Hour) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixture(t)
			p.Binding.GrantRevision = "grant"
			v := meterRunner(t, p)
			v.Placement = Placement{ServiceID: p.ServiceID, VCPUs: 2, RAMMiB: 8192}
			if tc.mode == "handoff" {
				v.HandoffAt = now.Add(time.Second)
			}
			vms := []VM{v}
			result := "succeeded"
			if tc.mode == "cancel" {
				result = "canceled"
			}
			base := scaleset.JobMessageBase{WorkflowRunID: 64, JobID: "opaque", OwnerName: p.Organization, RepositoryName: "repo", RunnerAssignTime: now, FinishTime: now.Add(4 * time.Minute)}
			f := &runnerSessionFake{out: &scaleset.RunnerScaleSetMessage{MessageID: 11, Statistics: &scaleset.RunnerScaleSetStatistic{},
				JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: base, Result: result, RunnerName: v.RunnerName, RunnerID: int(v.RunnerID)}}}}
			if tc.mode != "no-start" {
				f.out.JobStartedMessages = []*scaleset.JobStarted{{JobMessageBase: base, RunnerName: v.RunnerName, RunnerID: int(v.RunnerID)}}
			}
			session := ScaleSession{sdk: f, set: p.ScaleSetID, fence: allowRunner, until: time.Now().Add(time.Hour)}
			if tc.mode != "absent" {
				session.clock = fakeJobClock(func(_ context.Context, req JobClockRequest) (JobClockProof, error) {
					if tc.mode == "error" {
						return JobClockProof{}, ErrBlocked
					}
					proof := JobClockProof{JobClockRequest: req, RepositoryID: 88, Result: result, Started: now.Add(3 * time.Minute), Finished: now.Add(3*time.Minute + time.Second)}
					if tc.mut != nil {
						tc.mut(&proof)
					}
					return proof, nil
				})
			}
			var got int
			commit := func(_ context.Context, _ Pool, m Message) error {
				if f.deleted != 0 {
					t.Fatal("ACK preceded usage recording")
				}
				recorded := now.Add(3 * time.Hour)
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
					if tc.want > 0 && j.Minutes() != 4 {
						t.Fatal("fixture did not distinguish four assignment minutes from one proven minute")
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
			if err := pollMessage(t.Context(), p, &session, commit, ack); err != nil || got != tc.want || p.Acknowledged != 11 {
				t.Fatalf("got %d minutes, ack %d, err %v", got, p.Acknowledged, err)
			}
		})
	}
}
