package runners

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestRunnerJobMeter(t *testing.T) {
	for _, tt := range []struct {
		name                string
		start, finish, seen time.Duration
		verified, expire    bool
		want                int
		lost                bool
	}{
		{"subminute ceiling", 0, time.Second, time.Minute, true, false, 1, false},
		{"whole minute", 0, time.Minute, time.Minute, true, false, 1, false},
		{"fractional minute", 0, time.Minute + 1, 2 * time.Minute, true, false, 2, false},
		{"late delivery", 0, 20 * time.Minute, 40 * time.Minute, true, false, 20, false},
		{"future finish", 0, 20 * time.Minute, 19 * time.Minute, true, false, 0, false},
		{"unqualified source", 0, 20 * time.Minute, 40 * time.Minute, false, false, 0, false},
		{"missing slot reservation", 0, 20 * time.Minute, 40 * time.Minute, true, false, 0, false},
		{"customer deadline", 0, 12 * time.Hour, 13 * time.Hour, true, true, 390, false},
		{"site cuts late pickup", 6 * time.Hour, 11*time.Hour + 31*time.Minute, 24 * time.Hour, true, true, 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := fixture(t)
			p.Binding.GrantRevision = "grant"
			vms := []VM{meterRunner(t, p)}
			v := &vms[0]
			v.Placement = Placement{ServiceID: p.ServiceID, VCPUs: 2, RAMMiB: 8192}
			if tt.name == "missing slot reservation" {
				v.ReservedAt = time.Time{}
			}
			start := Event{v.RunnerName, 17, "job", now.Add(tt.start)}
			end := start
			end.At = now.Add(tt.finish)
			msg := Message{ScaleSetID: p.ScaleSetID, ID: 1, Started: []Event{start}, RunnerIDs: map[string]int64{v.RunnerName: v.RunnerID}}
			request := JobClockRequest{Set: p.ScaleSetID, Delivery: msg.ID, Runner: v.RunnerID, Run: start.RunID, RunnerName: v.RunnerName, Org: p.Organization, Repository: "repo", JobID: start.JobID}
			msg.startClocks = []clockDelivery{{request: request}}
			if err := p.Apply(msg, vms, start.At); err != nil {
				t.Fatal(err)
			}
			if got := jobArchive(p, *v, now.Add(tt.seen)); got != nil {
				t.Fatalf("running job projected: %+v", got)
			}
			if tt.expire && !v.Expire(now.Add(11*time.Hour+30*time.Minute)) {
				t.Fatal("expected expiry")
			}
			if err := p.Acknowledge(p.ScaleSetID, msg.ID); err != nil {
				t.Fatal(err)
			}
			msg.ID++
			msg.Started = nil
			msg.Completed = []Event{end}
			msg.startClocks = nil
			request.Delivery++
			msg.endClocks = []clockDelivery{{request: request, result: "succeeded"}}
			if tt.verified {
				msg.endClocks[0].proof = JobClockProof{JobClockRequest: request, RepositoryID: 88, Result: "succeeded", Started: start.At, Finished: end.At}
			}
			if err := p.Apply(msg, vms, now.Add(tt.seen)); err != nil {
				t.Fatal(err)
			}
			if tt.want == 0 {
				v.State = Gone
			}
			got := jobArchive(p, *v, now.Add(tt.seen))
			if got == nil || got.Minutes != tt.want || got.Lost != tt.lost || got.VCPUs != 2 || got.RAMMiB != 8192 {
				t.Fatalf("archive = %+v; want %d minutes, lost=%v", got, tt.want, tt.lost)
			}
		})
	}
}

func TestRunnerUsageProviderGeneration(t *testing.T) {
	p := fixture(t)
	v := meterRunner(t, p)
	es := externalservice.ExternalService{ID: p.ServiceID, Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
		Config: map[string]any{"provider": "proxmox", "region": "r"}}
	v.ProviderRevision = externalservice.RawPVEObservationGeneration(&es)
	if !runnerUsageProvider(es, p, v) {
		t.Fatal("matching persisted provider generation was rejected")
	}
	es.Config["region"] = "other"
	if runnerUsageProvider(es, p, v) {
		t.Fatal("changed generation authorized usage")
	}
	es.Config["region"] = "r"
	es.Status = externalservice.StatusDisabled
	if runnerUsageProvider(es, p, v) {
		t.Fatal("disabled provider authorized usage")
	}
}

func TestRunnerRecordedClockReplayDoesNotReadRetiredProvider(t *testing.T) {
	// A settled job must be a no-op before any provider/history read. A nil
	// store makes an accidental read fail the test, not hide it behind a fake.
	s := &Store{}
	p := fixture(t)
	v := meterRunner(t, p)
	v.Job = &Job{Completed: true, RecordedMinutes: 1}
	if err := s.archiveJob(t.Context(), p, v, now.Add(time.Hour)); err != nil || v.Job.RecordedMinutes != 1 || v.Job.ClockRejected {
		t.Fatalf("recorded proof reopened: %+v, %v", v.Job, err)
	}
}

func meterRunner(t *testing.T, p Pool) VM {
	t.Helper()
	v := online(t, p, 1)
	v.Prepared, v.Runtime, v.HandoffAt = true, Registered, now
	v.VMID, v.Cluster, v.ProviderRevision = 101, "cluster", "revision"
	v.Attachment = runtimeFixture(t).a
	v.Attachment.Slot, v.Attachment.Cluster, v.Attachment.UUID = v.ID, v.Cluster, v.UUID
	return v
}
