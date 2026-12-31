package project

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

func TestRunnerListenerShortensReceiveForPendingWork(t *testing.T) {
	p, a, _ := runnerFixture(t)
	p.State, p.ScaleSetID = runners.Active, 42
	for _, tt := range []struct {
		name, state string
		floor, jobs int
		want        time.Duration
	}{
		{"opening demand", "", 0, 1, 5 * time.Second},
		{"idle floor", "", 1, 0, 5 * time.Second},
		{"boot", runners.Starting, 1, 0, 5 * time.Second},
		{"cleanup", runners.Removing, 0, 0, 5 * time.Second},
		{"quiet", runners.Idle, 1, 0, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p.MinIdle, p.Assigned = tt.floor, tt.jobs
			var vms []runners.VM
			if tt.state != "" {
				vms = append(vms, runners.VM{State: tt.state})
			}
			if got := runnerReceiveTimeout(p, vms, a.Effective); got != tt.want {
				t.Fatalf("receive timeout = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestRunnerListenerCleanupIsIndependentOfAdmission(t *testing.T) {
	p, _, now := runnerFixture(t)
	p.State = runners.Active
	v := runners.VM{State: runners.Busy, Deadline: now.Add(time.Minute), Job: &runners.Job{Deadline: now.Add(time.Hour)}}
	if runnerListenerVMWork(p, v, false, now) {
		t.Fatal("unexpired busy job was selected for cleanup")
	}
	if !runnerListenerVMWork(p, v, false, now.Add(time.Minute)) || v.Job.Lost {
		t.Fatal("deadline must select cleanup without changing the original snapshot")
	}
	p.State = runners.Draining
	v.State = runners.Idle
	if runnerListenerVMWork(p, v, false, now) {
		t.Fatal("ordinary idle cleanup requires explicit GitHub deregistration")
	}
	v.State, v.Prepared = runners.Starting, true
	if !runnerListenerVMWork(p, v, false, now) {
		t.Fatal("an unregistered prepared VM must drain")
	}
	p.State = runners.Active
	if runnerListenerVMWork(p, v, true, now) {
		t.Fatal("already prepared VM should not stall other slots")
	}
	if runnerRuntimeOwnsVM(v) {
		t.Fatal("an unstamped legacy VM unexpectedly has a durable runtime owner")
	}
	v.Runtime = "boot-intent"
	if !runnerRuntimeOwnsVM(v) {
		t.Fatal("durable runtime ownership must not depend on adapter readiness")
	}
}
