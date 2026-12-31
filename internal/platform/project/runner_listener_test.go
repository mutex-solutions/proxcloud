package project

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

func TestRunnerListenerShortensReceiveForPendingWork(t *testing.T) {
	p, a, _ := runnerFixture(t)
	p.State, p.ScaleSetID = runners.Active, 42
	for _, tt := range []struct {
		name, state string
		floor, jobs int
		want, turn  time.Duration
	}{
		{"opening demand", "", 0, 1, 5 * time.Second, 0},
		{"idle floor", "", 1, 0, 5 * time.Second, 20 * time.Second},
		{"boot", runners.Starting, 1, 0, 5 * time.Second, 0},
		{"cleanup", runners.Removing, 0, 0, 5 * time.Second, 0},
		{"quiet", runners.Idle, 1, 0, 0, 0},
		{"quiet beside many others", runners.Idle, 1, 0, 20 * time.Second, 20 * time.Second},
		{"surplus beside many others", runners.Idle, 0, 0, 7 * time.Second, 7 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p.MinIdle, p.Assigned = tt.floor, tt.jobs
			var vms []runners.VM
			if tt.state != "" {
				vms = append(vms, runners.VM{State: tt.state})
			}
			if got := runnerReceiveTimeout(p, vms, a.Effective, tt.turn); got != tt.want {
				t.Fatalf("receive timeout = %s, want %s", got, tt.want)
			}
		})
	}
	p.State = runners.Draining
	if got := runnerReceiveTimeout(p, nil, a.Effective, 20*time.Second); got != 0 {
		t.Fatalf("a shortened receive of %s never ends a drain", got)
	}
}

func TestRunnerListenerLogsWhyASlotIsHeld(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	var h Handler
	lease := runners.Refused("address lease", runners.Refused("site network", nil))
	fence := runners.Held("check of the started VM", &pve.RunnerCheckError{Check: "the VM's firewall rules"})
	for _, err := range []error{lease, lease, runners.ErrVMPending, lease, fence, fence, errors.Join(runners.ErrVMPending, errors.New("dummy-credential")), nil, lease} {
		h.logHeldRunner(t.Context(), "pool-1", "slot-1", err)
	}
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[0], "address lease: site network") ||
		!strings.Contains(lines[1], "level=INFO") || !strings.Contains(lines[1], "the VM's firewall rules") || !strings.Contains(lines[2], "address lease") || strings.Contains(logs.String(), "dummy-credential") {
		t.Fatalf("want one line per change of the reason:\n%s", logs.String())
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

func TestRunnerListenerSurplusNeedsFreshDemand(t *testing.T) {
	p, a, now := runnerFixture(t)
	p.State, p.ScaleSetID, p.MinIdle, p.Max, a.Effective = runners.Active, 42, 1, 3, 3
	vms := []runners.VM{{ID: "floor", State: runners.Idle, Runtime: runners.Registered}, {ID: "spare", State: runners.Idle, Runtime: runners.Registered}}
	reads, assigned := 0, 1
	read := func(context.Context) (*scaleset.RunnerScaleSet, error) {
		reads++
		return &scaleset.RunnerScaleSet{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}, nil
	}
	if id, since, err := runnerSurplusDecision(t.Context(), p, vms, a.Effective, now, read); err != nil || id != "" || !since.Equal(now) || reads != 0 {
		t.Fatal("new surplus did not start a quiet window", id, since, err)
	}
	p.SurplusSince = now
	if id, _, err := runnerSurplusDecision(t.Context(), p, vms, a.Effective, now.Add(runners.SurplusWait-time.Nanosecond), read); err != nil || id != "" || reads != 0 {
		t.Fatal("checked demand before the surplus window", id, err)
	}
	if id, since, err := runnerSurplusDecision(t.Context(), p, vms, a.Effective, now.Add(runners.SurplusWait), read); err != nil || id != "" || !since.IsZero() || reads != 1 {
		t.Fatal("new demand did not cancel the shrink", id, since, err)
	}
	assigned = 0
	if id, _, err := runnerSurplusDecision(t.Context(), p, vms, a.Effective, now.Add(runners.SurplusWait), read); err != nil || id != "spare" || reads != 2 {
		t.Fatal("quiet excess was not reclaimed after a fresh read", id, err)
	}
}

func TestRunnerListenerPolicyVerdicts(t *testing.T) {
	p, _, _ := runnerFixture(t)
	p.State, p.ScaleSetID, p.Binding.GrantRevision = runners.Active, 42, "original-grant"
	apply := func(err error) {
		if reason := runnerDrainVerdict(p, p.Binding, err); reason != "" {
			p.ObserveDrainPolicy(1, reason)
		}
	}
	apply(context.DeadlineExceeded)
	apply(&githubapp.StatusError{Status: http.StatusTooManyRequests})
	if p.State != runners.Active || p.DrainReason != "" {
		t.Fatal("an unavailable verdict changed state", p.State, p.DrainReason)
	}
	active := p
	apply(&githubapp.PublicRunnerGroupError{GroupID: p.Binding.GroupID})
	if p.State != runners.Draining || p.DrainReason != runners.DrainPublicGroup {
		t.Fatal("public group did not drain", p.State, p.DrainReason)
	}
	p.ObserveDrainPolicy(1, "") // GitHub is private again; existing drain still applies.
	if p.State != runners.Draining || p.DrainReason != runners.DrainPublicGroup {
		t.Fatal("a private group automatically resumed", p.State, p.DrainReason)
	}
	p = active
	apply(githubapp.ErrRunnerInstallationLost)
	if p.State != runners.Draining || p.DrainReason != runners.DrainInstallationLost || p.InstallationLosses != 1 {
		t.Fatal("first installation loss did not start a guarded drain", p)
	}
	p.ObserveDrainPolicy(1, "")
	apply(githubapp.ErrRunnerInstallationLost)
	if p.InstallationLosses != 1 {
		t.Fatal("successful access did not clear loss streak")
	}
	apply(githubapp.ErrRunnerInstallationLost)
	if p.DrainReason != runners.DrainInstallationDisconnected || p.InstallationLosses != 2 {
		t.Fatal("second confirmed loss did not allow disconnected cleanup", p)
	}
	p = active
	var h Handler
	apply(h.runnerProjectPolicy(t.Context(), &Project{Status: StatusDisabled}))
	if p.State != runners.Draining || p.DrainReason != runners.DrainBillingSuspended {
		t.Fatal("billing suspension did not drain", p.State, p.DrainReason)
	}
	p = active
	apply(h.runnerProjectPolicy(t.Context(), &Project{Status: StatusDisabled, DisabledByOperator: true}))
	if p.State != runners.Draining || p.DrainReason != runners.DrainProjectDisabled {
		t.Fatal("project disable did not drain", p.State, p.DrainReason)
	}
}
