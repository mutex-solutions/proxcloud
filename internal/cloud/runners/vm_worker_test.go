package runners

import (
	"context"
	"errors"
	"reflect"
	"testing"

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
}

func (f *fakeRunnerEffects) PlanClone(_ context.Context, _ Pool, v VM) (pve.CloneOpts, string, error) {
	f.history = append(f.history, "plan")
	return pve.CloneOpts{NewID: 150, Pool: VMGroup, Name: v.BuildName, Target: v.Placement.Node}, "cluster", nil
}
func (f *fakeRunnerEffects) Clone(ctx context.Context, v VM, _ pve.CloneOpts, fence func(context.Context) error) (pve.UPID, error) {
	if err := fence(ctx); err != nil {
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
	f.observeErr = errors.New("node unavailable")
	if err := run(); err == nil || v.State != Removing {
		t.Fatalf("unknown state released %+v err=%v", *v, err)
	}
}
