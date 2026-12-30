package runners

import (
	"testing"
	"time"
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
			vms := []VM{online(t, p, 1)}
			v := &vms[0]
			v.Placement = Placement{ServiceID: p.ServiceID, VCPUs: 2, RAMMiB: 8192}
			if tt.name == "missing slot reservation" {
				v.ReservedAt = time.Time{}
			}
			start := Event{v.RunnerName, 17, "job", now.Add(tt.start)}
			end := start
			end.At = now.Add(tt.finish)
			msg := Message{ScaleSetID: p.ScaleSetID, ID: 1, Started: []Event{start}, VerifiedJobTimes: tt.verified}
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
