package runners

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const (
	runnerCloneTask  = pve.UPID("UPID:node:clone")
	runnerStopTask   = pve.UPID("UPID:node:stop")
	runnerDeleteTask = pve.UPID("UPID:node:delete")
)

type fakeRunnerEffects struct {
	cloneErr, observeErr error
	observation          pve.RunnerObservation
	status               pve.TaskStatus
	history              []string
	beforeClone          func(VM)
	cloning              bool
	cloningErr           error
}

func (f *fakeRunnerEffects) PlanClone(_ context.Context, _ Pool, v VM) (pve.CloneOpts, string, error) {
	f.history = append(f.history, "plan")
	return pve.CloneOpts{Pool: VMGroup, Name: v.BuildName, Target: v.Placement.Node}, "cluster", nil
}
func (f *fakeRunnerEffects) Clone(ctx context.Context, v VM, _ pve.CloneOpts, fence func(context.Context, int) error) (pve.UPID, error) {
	v.VMID = 150 // the next free number
	if err := fence(ctx, v.VMID); err != nil {
		return "", err
	}
	f.history = append(f.history, "clone")
	if f.beforeClone != nil {
		f.beforeClone(v)
	}
	if f.cloneErr != nil {
		return "", f.cloneErr
	}
	return runnerCloneTask, nil
}
func (f *fakeRunnerEffects) CloneRunning(context.Context, VM) (bool, error) {
	return f.cloning, f.cloningErr
}
func (f *fakeRunnerEffects) TaskStatus(_ context.Context, up pve.UPID) (*pve.TaskStatus, error) {
	f.history = append(f.history, string(up))
	return &f.status, nil
}
func (f *fakeRunnerEffects) Observe(context.Context, VM) (pve.RunnerObservation, error) {
	f.history = append(f.history, "observe")
	return f.observation, f.observeErr
}
func (f *fakeRunnerEffects) Prepare(ctx context.Context, _ Pool, _ VM, admit func(context.Context) error) error {
	if err := admit(ctx); err != nil {
		return err
	}
	f.history = append(f.history, "prepare")
	return nil
}
func (f *fakeRunnerEffects) Stop(context.Context, VM) (pve.UPID, error) {
	f.history = append(f.history, "stop")
	return runnerStopTask, nil
}
func (f *fakeRunnerEffects) Delete(context.Context, VM) (pve.UPID, error) {
	f.history = append(f.history, "delete")
	return runnerDeleteTask, nil
}

func runnerWorkerFixture(t *testing.T) (Pool, *VM, func(VM, VM) error) {
	t.Helper()
	p := fixture(t)
	v, err := p.Reserve("test", 0, 1, now)
	if err != nil {
		t.Fatal(err)
	}
	v.Placement = Placement{ServiceID: p.ServiceID, Node: "node", TemplateID: 9000}
	return p, &v, func(want, next VM) error {
		if !reflect.DeepEqual(v, want) {
			t.Fatalf("checkpoint does not match durable VM: got %+v, want %+v", want, v)
		}
		v = next
		return nil
	}
}

func TestRunnerVMReconcileLifecycle(t *testing.T) {
	p, v, checkpoint := runnerWorkerFixture(t)
	f := fakeRunnerEffects{status: pve.TaskStatus{Status: "running"}}
	f.beforeClone = func(intent VM) {
		if v.VMID != intent.VMID || v.Cluster != intent.Cluster || v.VMID == 0 || v.BuildName == "" {
			t.Fatal("uncommitted clone intent")
		}
	}
	admitted := 0
	admit := func(context.Context) error { admitted++; return nil }
	run := func() error { return ReconcileVM(context.Background(), p, *v, &f, checkpoint, admit, now) }
	if err := run(); !errors.Is(err, ErrVMPending) || v.CloneTask != runnerCloneTask || v.Prepared || admitted != 2 {
		t.Fatalf("clone: %+v admit=%d err=%v", *v, admitted, err)
	}
	f.status = pve.TaskStatus{Status: "stopped", ExitStatus: "OK"}
	f.observation = pve.RunnerObservation{UUID: "owned", Stopped: true}
	if err := run(); err != nil || v.UUID != "owned" || !v.Prepared || v.State != Starting || admitted != 3 {
		t.Fatalf("prepare: %+v admit=%d err=%v", *v, admitted, err)
	}
	if err := run(); err != nil || admitted != 3 {
		t.Fatalf("prepared VM was changed: admit=%d err=%v", admitted, err)
	}
	p.State = Draining
	f.observation.Stopped = false
	if err := run(); !errors.Is(err, ErrVMPending) || v.StopTask != runnerStopTask || v.State != Removing || Live([]VM{*v}) != 1 {
		t.Fatalf("stop: %+v err=%v", *v, err)
	}
	f.observation.Stopped = true
	if err := run(); !errors.Is(err, ErrVMPending) || v.StopTask != "" || v.DeleteTask != "" {
		t.Fatalf("stop checkpoint: %+v err=%v", *v, err)
	}
	if err := run(); !errors.Is(err, ErrVMPending) || v.DeleteTask != runnerDeleteTask || Live([]VM{*v}) != 1 {
		t.Fatalf("delete: %+v err=%v", *v, err)
	}
	if err := run(); !errors.Is(err, ErrVMPending) || v.State != Removing {
		t.Fatalf("a successful task alone made an inconsistent inventory go away: %+v err=%v", *v, err)
	}
	f.observation = pve.RunnerObservation{Absent: true}
	if err := run(); err != nil || v.State != Gone || admitted != 3 {
		t.Fatalf("confirmed absence: %+v admit=%d err=%v", *v, admitted, err)
	}
}

func TestRunnerVMLostCloneResponseNeverDuplicatesOrFrees(t *testing.T) {
	p, v, checkpoint := runnerWorkerFixture(t)
	f := fakeRunnerEffects{cloneErr: errors.New("connection lost"), observation: pve.RunnerObservation{Absent: true}}
	admit := func(context.Context) error { return nil }
	run := func() error { return ReconcileVM(context.Background(), p, *v, &f, checkpoint, admit, now) }
	if err := run(); !errors.Is(err, ErrVMPending) || v.VMID == 0 || v.CloneTask != "" {
		t.Fatalf("expected ambiguous intent: %+v err=%v", *v, err)
	}
	if err := run(); !errors.Is(err, ErrVMPending) || !reflect.DeepEqual(f.history, []string{"plan", "clone", "observe"}) || v.State != Starting {
		t.Fatalf("replayed or freed ambiguous intent: %v %+v err=%v", f.history, *v, err)
	}
	p.State = Draining
	if err := run(); !errors.Is(err, ErrVMPending) || v.State != Removing {
		t.Fatalf("drain freed ambiguous intent: %+v err=%v", *v, err)
	}
	f.observation = pve.RunnerObservation{UUID: "owned", Stopped: true}
	if err := run(); !errors.Is(err, ErrVMPending) || v.UUID != "owned" || v.DeleteTask != runnerDeleteTask {
		t.Fatalf("could not reconcile now-visible clone: %+v err=%v", *v, err)
	}
}

// A clone that Proxmox refused made nothing: the slot takes another number, or is free when it is on its way out.
func TestRunnerVMRefusedCloneReleasesItsNumber(t *testing.T) {
	taken := "unable to create VM 150: config file already exists"
	for name, tc := range map[string]struct {
		answer error  // of the clone request
		task   string // how an accepted clone ended
		freed  bool
	}{
		"number taken":         {answer: &pve.APIError{Status: 500, Message: taken}, freed: true},
		"permission":           {answer: &pve.APIError{Status: 403, Message: "Permission check failed"}, freed: true},
		"number taken in task": {task: taken, freed: true},
		"gateway error":        {answer: &pve.APIError{Status: 595, Message: "Connection timed out"}},
		"another number":       {answer: &pve.APIError{Status: 500, Message: "unable to create VM 151: config file is broken"}},
	} {
		for _, state := range []string{Active, Draining} {
			t.Run(name+" "+state, func(t *testing.T) {
				p, v, checkpoint := runnerWorkerFixture(t)
				f := fakeRunnerEffects{cloneErr: tc.answer, status: pve.TaskStatus{Status: "stopped", ExitStatus: tc.task}, observation: pve.RunnerObservation{Absent: true}}
				run := func() error { return ReconcileVM(context.Background(), p, *v, &f, checkpoint, allowRunner, now) }
				if err := run(); !errors.Is(err, ErrVMPending) && (tc.task == "" || err != nil) {
					t.Fatal(err)
				}
				p.State = state
				if state == Draining {
					_ = run()
				}
				if state == Draining {
					if (v.State == Gone) != tc.freed {
						t.Fatalf("slot on its way out: %+v", *v)
					}
					return
				}
				if (v.VMID == 0 && v.Cluster == "" && v.CloneTask == "" && v.CloneAt.IsZero()) != tc.freed || v.State != Starting {
					t.Fatalf("slot after the refusal: %+v", *v)
				}
				if !tc.freed {
					return
				}
				f = fakeRunnerEffects{}
				if err := run(); !errors.Is(err, ErrVMPending) || v.VMID != 150 || v.CloneTask != runnerCloneTask {
					t.Fatalf("no second clone: %+v, %v", *v, err)
				}
			})
		}
	}
}

// After CloneWait, a number without a VM and a node that clones nothing prove that a lost request made nothing.
func TestRunnerVMLostCloneEndsAfterItsWait(t *testing.T) {
	for _, state := range []string{Active, Draining} {
		p, v, checkpoint := runnerWorkerFixture(t)
		f := fakeRunnerEffects{cloneErr: errors.New("connection lost"), observation: pve.RunnerObservation{Absent: true}}
		at := now
		run := func() error { return ReconcileVM(context.Background(), p, *v, &f, checkpoint, allowRunner, at) }
		_ = run()
		v.CloneAt = time.Time{} // stored by an earlier version: the wait starts with the first look
		p.State = state
		held := func(why string) {
			t.Helper()
			if err := run(); !errors.Is(err, ErrVMPending) || v.VMID != 150 || v.State == Gone {
				t.Fatalf("%s: %+v, %v", why, *v, err)
			}
		}
		held("no wait yet")
		at = now.Add(CloneWait - time.Second)
		held("the request can still arrive")
		at, f.cloning = now.Add(CloneWait), true
		held("a clone still runs")
		f.cloning, f.cloningErr = false, errors.New("node unavailable")
		held("the tasks cannot be read")
		f.cloningErr, f.observeErr = nil, pve.ErrRunnerVMIdentity
		held("the number is another guest's")
		f.observeErr = nil
		if err := run(); err != nil || v.VMID != 0 || v.Cluster != "" || (v.State == Gone) != (state == Draining) {
			t.Fatalf("%s pool still holds the slot: %+v, %v", state, *v, err)
		}
	}
}

func TestRunnerVMBlocksUnadmittedAndForeignIdentity(t *testing.T) {
	p, v, checkpoint := runnerWorkerFixture(t)
	f := fakeRunnerEffects{}
	deny := func(context.Context) error { return ErrBlocked }
	run := func() error { return ReconcileVM(context.Background(), p, *v, &f, checkpoint, deny, now) }
	if err := run(); !errors.Is(err, ErrBlocked) || len(f.history) != 0 || v.VMID != 0 {
		t.Fatalf("unadmitted side effect %v err=%v", f.history, err)
	}
	p.State = Draining
	v.Cluster, v.VMID, v.UUID = "cluster", 150, "ours"
	f.observation = pve.RunnerObservation{UUID: "other", Stopped: true}
	if err := run(); !errors.Is(err, ErrConflict) || !reflect.DeepEqual(f.history, []string{"observe"}) || v.State != Removing {
		t.Fatalf("foreign VM touched %v %+v err=%v", f.history, *v, err)
	}
	f.observation = pve.RunnerObservation{}
	f.observeErr = &pve.RunnerCheckError{Check: "its node is not online"}
	if err := run(); !errors.Is(err, ErrVMPending) || !strings.HasSuffix(Reason(err), "check of the VM: its node is not online") || v.State != Removing {
		t.Fatalf("unknown state released %+v err=%v", *v, err)
	}
}

// The token cannot see every guest that takes a freed number. The end of the VM's own destroy task is then the proof.
func TestRunnerVMWhoseNumberAHiddenGuestHas(t *testing.T) {
	ok := pve.TaskStatus{Status: "stopped", ExitStatus: "OK"}
	for _, tc := range []struct {
		name   string
		err    error
		task   pve.UPID
		status pve.TaskStatus
		gone   bool
	}{
		{"destroyed", pve.ErrRunnerNumberHidden, runnerDeleteTask, ok, true},
		{"destroy runs", pve.ErrRunnerNumberHidden, runnerDeleteTask, pve.TaskStatus{Status: "running"}, false},
		{"destroy failed", pve.ErrRunnerNumberHidden, runnerDeleteTask, pve.TaskStatus{Status: "stopped", ExitStatus: "error"}, false},
		{"no destroy", pve.ErrRunnerNumberHidden, "", ok, false},
		{"destroy on another node", pve.ErrRunnerNumberHidden, "UPID:other:delete", ok, false},
		{"another reason", pve.ErrRunnerVMIdentity, runnerDeleteTask, ok, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, v, checkpoint := runnerWorkerFixture(t)
			v.State, v.VMID, v.Cluster, v.UUID, v.DeleteTask = Removing, 150, "cluster", "owned", tc.task
			f := fakeRunnerEffects{observeErr: tc.err, status: tc.status}
			err := ReconcileVM(t.Context(), p, *v, &f, checkpoint, func(context.Context) error { return ErrBlocked }, now)
			if (v.State == Gone) != tc.gone || (err == nil) != tc.gone {
				t.Fatalf("%+v %v", *v, err)
			}
		})
	}
}
