package project

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
)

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
