package runners

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

type runtimeFake struct {
	p                                                                      Pool
	v                                                                      VM
	a                                                                      pve.RunnerAttachment
	status                                                                 Registration
	refuse, notReady, unproved, undelivered, hostStopped                   bool
	plan, verify                                                           error
	writes, boots, mints, guest, deliver, observe, remove, clean, releases int
	clock                                                                  time.Time
	host                                                                   *pve.VMStatus
}

func runtimeFixture(t *testing.T) *runtimeFake {
	p := fixture(t)
	v := VM{ID: "slot", PoolID: p.ID, State: Starting, Prepared: true, VMID: 101, UUID: "generation", Cluster: "cluster", RunnerName: "pc-runner-slot", Placement: Placement{ServiceID: p.ServiceID}, ReservedAt: now, Deadline: now.Add(time.Hour)}
	return &runtimeFake{p: p, v: v, a: pve.RunnerAttachment{Slot: v.ID, Cluster: v.Cluster, UUID: v.UUID, Lease: "generation", CIDR: "10.15.0.0/24", IP: "10.15.0.3", Gateway: "10.15.0.1", Resolver: "8.8.8.8", Deny: "198.51.100.2/32", MAC: "02:00:00:00:00:01"}, clock: now}
}
func (f *runtimeFake) pass(ctx context.Context) error {
	return ReconcileRuntime(ctx, f.p, f.v, f, f, func(old, next VM) error {
		if !reflect.DeepEqual(old, f.v) {
			return ErrConflict
		}
		f.v = next
		f.writes++
		return nil
	}, func(context.Context) error {
		if f.refuse {
			return ErrBlocked
		}
		return nil
	}, func() time.Time { return f.clock }, false)
}
func (f *runtimeFake) Plan(context.Context, Pool, VM) (pve.RunnerAttachment, error) {
	return f.a, f.plan
}
func (f *runtimeFake) Arm(ctx context.Context, _ Pool, _ VM, check func(context.Context) error) error {
	return check(ctx)
}
func (f *runtimeFake) Boot(ctx context.Context, _ Pool, _ VM, check func(context.Context) error) error {
	if e := check(ctx); e != nil {
		return e
	}
	f.boots++
	return nil
}
func (f *runtimeFake) Verify(context.Context, Pool, VM) (pve.RunnerObservation, error) {
	if f.unproved {
		return pve.RunnerObservation{}, ErrBlocked
	}
	if f.verify != nil {
		return pve.RunnerObservation{}, f.verify
	}
	return pve.RunnerObservation{UUID: f.v.UUID}, nil
}
func (f *runtimeFake) ObserveHost(ctx context.Context, p Pool, v VM) (pve.RunnerObservation, error) {
	ob, err := f.Verify(ctx, p, v)
	ob.Stopped, ob.Status = f.hostStopped, f.host
	return ob, err
}
func (f *runtimeFake) GuestReady(context.Context, Pool, VM) error {
	f.guest++
	if f.notReady {
		return ErrVMPending
	}
	return nil
}
func (f *runtimeFake) Mint(context.Context, Pool, VM) (JIT, error) {
	f.mints++
	return JIT{42, f.v.RunnerName, "fixture-encoded"}, nil
}
func (f *runtimeFake) Deliver(_ context.Context, _ Pool, v VM, s string) error {
	if s != "fixture-encoded" || v.RunnerID != 42 || f.v.Runtime != HandoffIntent {
		return ErrConflict
	}
	f.deliver++
	if f.undelivered {
		return errors.New("fixture-encoded")
	}
	return nil
}
func (f *runtimeFake) Observed(context.Context, Pool, VM) (Registration, error) {
	f.observe++
	return f.status, nil
}
func (f *runtimeFake) Remove(_ context.Context, _ Pool, v VM) error {
	if !reflect.DeepEqual(v, f.v) || !v.RemoveIntent || v.RunnerID == 0 {
		panic("missing durable removal identity")
	}
	f.remove++
	return errors.New("ambiguous removal")
}
func (f *runtimeFake) Cleanup(context.Context, Pool, VM, func(VM, VM) error) error {
	f.clean++
	if f.unproved {
		return ErrVMPending
	}
	return nil
}
func (f *runtimeFake) Release(context.Context, Pool, VM) error { f.releases++; return nil }
func TestRunnerRuntimeAtMostOnce(t *testing.T) {
	f := runtimeFixture(t)
	f.refuse = true
	if f.pass(t.Context()) != ErrBlocked || f.writes != 0 {
		t.Fatal("unguarded")
	}
	f.refuse = false
	for _, step := range []string{LeaseIntent, NetworkIntent, BootIntent} {
		if e := f.pass(t.Context()); e != nil || f.v.Runtime != step {
			t.Fatal(step, e)
		}
	}
	f.notReady = true
	if !errors.Is(f.pass(t.Context()), ErrVMPending) || f.mints != 0 {
		t.Fatal("minted before readiness")
	}
	f.notReady = false
	f.undelivered = true
	if e := f.pass(t.Context()); e != ErrVMPending || f.v.Runtime != HandoffIntent || f.v.RunnerID != 42 {
		t.Fatal(e)
	}
	calls := f.guest
	for _, status := range []Registration{{ID: 42, Name: f.v.RunnerName, Online: true}, {ID: 43, Name: f.v.RunnerName, StatusKnown: true, Online: true}, {ID: 42, Name: f.v.RunnerName, StatusKnown: true, Online: true, Busy: true}} {
		f.status = status
		if f.pass(t.Context()) != ErrVMPending || f.v.State != Starting {
			t.Fatal(status)
		}
	}
	f.status = Registration{ID: 42, Name: f.v.RunnerName, StatusKnown: true, Online: true}
	if f.pass(t.Context()) != nil || f.v.State != Idle || f.v.Runtime != Registered || f.boots != 1 || f.guest != calls || f.mints != 1 || f.deliver != 1 {
		t.Fatal(f.v)
	}
	b, _ := json.Marshal(f.v)
	j := JIT{ID: 1, Name: "n", Encoded: "fixture-encoded"}
	q, _ := json.Marshal(j)
	if strings.Contains(string(b)+string(q)+fmt.Sprintf("%+v%#v", j, j), j.Encoded) {
		t.Fatal("credential in receipt or diagnostics")
	}
}

// A slot that never starts says why, and stays as blocked or as pending as before.
func TestRunnerRuntimeNamesTheFailedCheck(t *testing.T) {
	f := runtimeFixture(t)
	f.v.Runtime, f.plan = LeaseIntent, Refused("site network", nil)
	if e := f.pass(t.Context()); !errors.Is(e, ErrBlocked) || !strings.HasSuffix(Reason(e), ": address lease: site network") || f.v.Runtime != LeaseIntent {
		t.Fatal(e)
	}
	f = runtimeFixture(t)
	f.v.Runtime, f.v.Attachment, f.v.BootAt, f.verify = BootIntent, f.a, f.clock, &pve.RunnerCheckError{Check: "the VM's firewall rules"}
	if e := f.pass(t.Context()); !errors.Is(e, ErrVMPending) || errors.Is(e, ErrBlocked) || !strings.HasSuffix(Reason(e), ": check of the started VM: the VM's firewall rules") || f.mints != 0 {
		t.Fatal(e)
	}
	if e := (&Store{}).VerifyVMAdmission(t.Context(), f.p, f.v.ID, Admission{VMQualified: true}); !errors.Is(e, ErrBlocked) || !strings.HasSuffix(Reason(e), "its review or trial has ended") {
		t.Fatal(e)
	}
}
func TestRunnerRuntimeUncertainMint(t *testing.T) {
	for _, found := range []bool{false, true} {
		f := runtimeFixture(t)
		f.v.Runtime = MintIntent
		f.v.Attachment = f.a
		if e := f.pass(t.Context()); e != nil || f.v.State != Removing || f.mints != 0 {
			t.Fatal(e)
		}
		f.unproved = true
		if f.pass(t.Context()) != ErrVMPending || f.observe != 0 || f.releases != 0 {
			t.Fatal("looked up a mint before confirming VM cleanup")
		}
		f.unproved = false
		if found {
			for _, status := range []Registration{
				{ID: 42, Name: "other", StatusKnown: true},
				{ID: 42, Name: f.v.RunnerName, StatusKnown: true, Online: true},
				{ID: 42, Name: f.v.RunnerName, StatusKnown: true, Busy: true},
			} {
				f.status = status
				if f.pass(t.Context()) != ErrVMPending || f.v.RunnerID != 0 || f.remove != 0 || f.releases != 0 {
					t.Fatal("unproven or in-use registration was touched", status)
				}
			}
			f.status = Registration{ID: 42, Name: f.v.RunnerName, StatusKnown: true}
			for i := range 2 {
				if f.pass(t.Context()) != ErrVMPending || f.v.RunnerID != 42 || f.remove != i+1 || f.releases != 0 {
					t.Fatal("did not record exact ID and ask to remove it")
				}
			}
		}
		f.status = Registration{Absent: true}
		if f.pass(t.Context()) != nil || f.v.State != Gone || f.releases != 1 || f.mints != 0 || f.deliver != 0 {
			t.Fatal("unused slot not released after absence proof")
		}
	}
}

func TestRunnerRuntimeUncertainRemoval(t *testing.T) {
	f := runtimeFixture(t)
	f.v.Attachment = f.a
	f.v.State, f.v.RunnerID, f.v.Runtime = Removing, 42, HandoffIntent
	f.status = Registration{ID: 42, Name: f.v.RunnerName, StatusKnown: true}
	for i := 0; i < 2; i++ {
		if f.pass(t.Context()) != ErrVMPending {
			t.Fatal(i)
		}
	}
	if f.remove != 2 || f.clean != 0 {
		t.Fatal("removal of the same runner ID not asked for again, or VM ended before it")
	}
	f.status = Registration{Absent: true}
	f.unproved = true
	if f.pass(t.Context()) != ErrVMPending || f.releases != 0 {
		t.Fatal("released with disk unknown")
	}
	f.unproved = false
	if f.pass(t.Context()) != nil || f.v.State != Gone || f.releases != 1 {
		t.Fatal("release not confirmed")
	}
}
func TestRunnerRuntimeCutoffWithoutGitHub(t *testing.T) {
	f := runtimeFixture(t)
	f.v.Runtime = Registered
	f.v.Attachment = f.a
	f.v.State = Busy
	f.v.RunnerID = 42
	f.v.Job = &Job{Deadline: now}
	f.status = Registration{ID: 42, Name: f.v.RunnerName, Busy: true, StatusKnown: true}
	if f.pass(t.Context()) != ErrVMPending || f.clean != 1 || f.v.State != Removing || f.releases != 0 || f.remove != 0 {
		t.Fatal("host cutoff waited on GitHub", f.v)
	}
}
func TestRunnerRuntimeEarlyJob(t *testing.T) {
	f := runtimeFixture(t)
	f.v.Runtime = HandoffIntent
	f.v.RunnerID = 42
	m := Message{ID: 1, ScaleSetID: f.p.ScaleSetID, Started: []Event{{RunnerName: f.v.RunnerName, JobID: "job", RunID: 2}}, RunnerIDs: map[string]int64{f.v.RunnerName: 41}}
	v := []VM{f.v}
	if f.p.Apply(m, v, now) != ErrConflict {
		t.Fatal("wrong identity")
	}
	m.RunnerIDs[f.v.RunnerName] = 42
	if f.p.Apply(m, v, now) != nil || v[0].State != Busy {
		t.Fatal("exact early start not reconciled")
	}
}

func TestRunnerRuntimeReconcilesLateEventsAfterShutdown(t *testing.T) {
	for _, tt := range []struct {
		name                string
		busy, cleanup, lost bool
	}{
		{"combined while removing", false, false, false},
		{"combined after cleanup", false, true, false},
		{"completion after cleanup", true, true, false},
		{"completion after site cutoff", true, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := runtimeFixture(t)
			f.v.State, f.v.Runtime, f.v.RunnerID = Idle, Registered, 42
			f.v.Attachment, f.v.ScaleSetID, f.v.HandoffAt = f.a, f.p.ScaleSetID, f.clock
			f.p.MinIdle = 0
			start := &scaleset.JobStarted{JobMessageBase: scaleset.JobMessageBase{JobID: "job", WorkflowRunID: 7, RunnerAssignTime: now}, RunnerID: 42, RunnerName: f.v.RunnerName}
			end := &scaleset.JobCompleted{JobMessageBase: start.JobMessageBase, RunnerID: 42, RunnerName: f.v.RunnerName}
			end.FinishTime = now.Add(time.Second)
			api := &runnerSessionFake{}
			session := &ScaleSession{sdk: api, set: f.p.ScaleSetID, fence: allowRunner, until: time.Now().Add(time.Hour)}
			commits, acks := 0, 0
			poll := func() error {
				return pollMessage(t.Context(), f.p, session, func(_ context.Context, _ Pool, m Message) error {
					vms := []VM{f.v}
					if err := f.p.Apply(m, vms, f.clock); err != nil {
						return err
					}
					f.v = vms[0]
					commits++
					return nil
				}, func(_ context.Context, p Pool) error {
					if int64(api.deleted) != p.Stored || commits != acks+1 {
						t.Fatal("acknowledgement out of order")
					}
					acks++
					return f.p.Acknowledge(p.ScaleSetID, p.Stored)
				})
			}
			delivery := &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1, TotalRunningJobs: 1}, JobStartedMessages: []*scaleset.JobStarted{start}}
			api.out = delivery
			if tt.busy {
				if err := poll(); err != nil || f.v.State != Busy {
					t.Fatal("initial start", err)
				}
				delivery.JobStartedMessages = nil
				delivery.MessageID++
			}
			f.hostStopped, f.status, f.clock = true, Registration{Absent: true}, now.Add(time.Minute)
			if tt.lost {
				f.v.Deadline = f.clock // an explicit site cutoff, not inferred from host status
			}
			if err := f.pass(t.Context()); err != nil || !tt.lost && f.v.State != Removing {
				t.Fatal("host stop was not reconciled", f.v.State, err)
			}
			if tt.cleanup && f.v.State != Gone {
				if err := f.pass(t.Context()); err != nil || f.v.State != Gone {
					t.Fatal("cleanup", err)
				}
			}
			if tt.busy {
				if a := jobArchive(f.p, f.v, f.clock); a == nil || a.Minutes != 0 || a.Lost != tt.lost {
					t.Fatalf("wrong zero before completion: %+v", a)
				}
			}
			delivery.Statistics = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1} // a subsequent job is waiting
			delivery.JobCompletedMessages = []*scaleset.JobCompleted{end}
			before := f.v
			start.RunnerID, end.RunnerID = 43, 43
			if err := poll(); err != ErrConflict || f.p.Stored == int64(delivery.MessageID) || !reflect.DeepEqual(f.v, before) {
				t.Fatal("foreign runner changed the ledger", err)
			}
			start.RunnerID, end.RunnerID = 42, 42
			f.v.ScaleSetID++
			if err := poll(); err != ErrConflict || f.p.Stored == int64(delivery.MessageID) {
				t.Fatal("foreign set changed the ledger", err)
			}
			f.v.ScaleSetID--
			if err := poll(); err != nil || f.v.State != before.State || f.v.Job == nil || !f.v.Job.Completed || f.v.Job.Lost != tt.lost || !f.v.Job.Finish.Equal(end.FinishTime) {
				t.Fatal("late delivery did not settle the same job", f.v.Job, err)
			}
			api.out = nil
			if err := poll(); err != ErrNoMessage || commits != delivery.MessageID || acks != commits {
				t.Fatal("delivery did not commit and acknowledge once", commits, acks, err)
			}
			if f.v.State != Gone {
				if err := f.pass(t.Context()); err != nil || f.v.State != Gone {
					t.Fatal("completed VM remained live", err)
				}
			}
			if _, err := f.p.Reserve("next", Live([]VM{f.v}), f.p.Max, now); err != nil {
				t.Fatal("late delivery blocked the next job", err)
			}
			if a := jobArchive(f.p, f.v, f.clock); a == nil || a.Lost != tt.lost || a.Minutes != 0 {
				t.Fatalf("late event reversed site loss or fabricated usage: %+v", a)
			}
		})
	}
}

func TestRunnerRuntimeLateLease(t *testing.T) {
	f := runtimeFixture(t)
	f.clock = f.v.ReservedAt.Add(BootWait + time.Minute)
	for _, step := range []string{LeaseIntent, NetworkIntent, BootIntent} {
		if err := f.pass(t.Context()); err != nil || f.v.State != Starting || f.v.Runtime != step {
			t.Fatal(step, err, f.v)
		}
	}
	if f.v.Attachment != f.a || f.boots != 1 || !f.v.BootAt.Equal(f.clock) {
		t.Fatal("late clone did not get its lease and full boot window", f.v)
	}
}

func TestRunnerRuntimeLeaseTimeout(t *testing.T) {
	f := runtimeFixture(t)
	f.v.Runtime, f.plan = LeaseIntent, ErrBlocked
	f.clock = f.v.ReservedAt.Add(BootWait - time.Nanosecond)
	if err := f.pass(t.Context()); !errors.Is(err, ErrBlocked) || f.v.State != Starting || f.clean != 0 {
		t.Fatal(err, f.v)
	}
	f.clock = f.v.ReservedAt.Add(BootWait)
	if err := f.pass(t.Context()); err != nil || f.v.State != Removing || f.v.RetireReason != BootFailed || f.clean != 0 {
		t.Fatal(err, f.v)
	}
	f.unproved = true
	if err := f.pass(t.Context()); err != ErrVMPending || f.v.State != Removing || f.releases != 0 {
		t.Fatal(err, f.v)
	}
	f.unproved = false
	if err := f.pass(t.Context()); err != nil || f.v.State != Gone || f.releases != 1 || f.boots != 0 {
		t.Fatal(err, f.v)
	}
}

func TestRunnerRuntimeBootTimeoutReleasesOnlyAfterProof(t *testing.T) {
	for _, handedOff := range []bool{false, true} {
		f := runtimeFixture(t)
		f.v.Runtime, f.v.Attachment, f.v.BootAt = BootIntent, f.a, f.clock
		f.notReady = true
		if handedOff {
			f.v.Runtime, f.v.RunnerID = HandoffIntent, 42
			f.status = Registration{ID: 42, Name: f.v.RunnerName, StatusKnown: true, Busy: true}
		}
		f.clock = f.v.BootAt.Add(BootWait - time.Nanosecond)
		if err := f.pass(t.Context()); !errors.Is(err, ErrVMPending) || f.v.State != Starting || f.clean != 0 {
			t.Fatal("boot window ended too soon", err)
		}
		f.clock = f.v.BootAt.Add(BootWait)
		if handedOff {
			if err := f.pass(t.Context()); err != ErrVMPending || f.v.State != Starting || f.clean != 0 {
				t.Fatal("busy registration was retired", err)
			}
			f.status.Busy = false
			if err := f.pass(t.Context()); err != ErrVMPending || f.v.State != Removing || f.remove != 1 || f.clean != 0 {
				t.Fatal("registration cleanup was not attempted first", err)
			}
			f.status = Registration{Absent: true}
		}
		if err := f.pass(t.Context()); err != nil || f.v.State != Gone || f.v.RetireReason != BootFailed || f.releases != 1 || f.v.Deadline != now.Add(time.Hour) {
			t.Fatal("timed out slot was not released after proof", err, f.v)
		}
	}
}

func TestRunnerRuntimeSurplusRespectsConcurrentPickup(t *testing.T) {
	f := runtimeFixture(t)
	f.v.State, f.v.Runtime, f.v.RunnerID, f.v.Attachment = Idle, Registered, 42, f.a
	f.status = Registration{ID: 42, Name: f.v.RunnerName, StatusKnown: true, Online: true}
	err := ReconcileRuntime(t.Context(), f.p, f.v, f, f, func(old, next VM) error {
		if !reflect.DeepEqual(f.v, old) {
			return ErrConflict
		}
		f.v = next
		return nil
	}, allowRunner, func() time.Time { return f.clock }, true)
	// The registrar refused after the observation. An earlier idle observation
	// must never permit the worker to stop the VM following that refusal.
	if !errors.Is(err, ErrVMPending) || f.remove != 1 || f.clean != 0 || f.v.State != Idle || f.v.RetireReason != IdleSurplus {
		t.Fatal("surplus cleanup bypassed registration removal", err, f.v)
	}
	f.status.Busy = true
	if err := f.pass(t.Context()); err != ErrVMPending || f.remove != 1 || f.clean != 0 {
		t.Fatal("busy runner was touched after removal failure", err)
	}
}

// A removal that was stored but maybe never sent is asked for again while GitHub still lists the same idle runner.
func TestRunnerRuntimeAsksAgainForALostRemoval(t *testing.T) {
	for _, state := range []string{Idle, Removing} {
		f := runtimeFixture(t)
		f.p.State = Draining
		f.v.State, f.v.Runtime, f.v.RunnerID, f.v.Attachment, f.v.RemoveIntent = state, Registered, 42, f.a, true
		f.status = Registration{ID: 42, Name: f.v.RunnerName, StatusKnown: true, Online: true, Busy: true}
		if err := f.pass(t.Context()); err != ErrVMPending || f.remove != 0 {
			t.Fatal("asked to remove a busy runner", err)
		}
		f.status.Busy, f.status.ID = false, 43
		if err := f.pass(t.Context()); err != ErrVMPending || f.remove != 0 {
			t.Fatal("asked to remove another runner", err)
		}
		f.status.ID = 42
		if err := f.pass(t.Context()); err != ErrVMPending || f.remove != 1 || f.clean != 0 {
			t.Fatalf("%s: %d removals, %v", state, f.remove, err)
		}
		f.clock = f.v.Deadline // GitHub keeps refusing: the VM ends all the same, its slot waits
		for range 2 {
			_ = f.pass(t.Context())
		}
		if f.clean == 0 || f.v.State != Removing || f.releases != 0 {
			t.Fatalf("%s: overdue VM kept by GitHub's refusal: %+v", state, f.v)
		}
	}
}

func TestRunnerRuntimeDisconnectedLeavesBusyAndLosesLatePickup(t *testing.T) {
	f := runtimeFixture(t)
	f.v.State, f.v.Runtime, f.v.RunnerID, f.v.Attachment = Busy, Registered, 42, f.a
	f.v.HandoffAt, f.v.ScaleSetID = now, f.p.ScaleSetID
	f.p.ObserveDrainPolicy(1, DrainInstallationLost)
	f.p.ObserveDrainPolicy(1, DrainInstallationLost)
	if err := f.pass(t.Context()); err != nil || f.v.State != Busy || f.clean != 0 {
		t.Fatal("busy runner did not keep running", err)
	}
	f.v.State = Idle
	if err := f.pass(t.Context()); err != nil || f.v.State != Gone || f.v.RetireReason != UnconfirmedRemoval || f.clean != 1 || f.remove != 0 || f.releases != 1 {
		t.Fatal("owned disconnected idle runner was not reclaimed", err, f.v)
	}
	vms := []VM{f.v}
	m := Message{ID: 1, ScaleSetID: f.p.ScaleSetID, Started: []Event{{RunnerName: f.v.RunnerName, JobID: "job", RunID: 2, At: now}}, RunnerIDs: map[string]int64{f.v.RunnerName: 42}}
	if err := f.p.Apply(m, vms, now); err != nil || vms[0].Job == nil || !vms[0].Job.Lost || vms[0].State != Gone {
		t.Fatal("job discovered after unconfirmed cleanup was not lost", err)
	}
}

// Without the installation or the set nobody confirms a registration: the proof of the host alone frees the slot.
func TestRunnerRuntimeReleasesUnreachableRunner(t *testing.T) {
	for _, tc := range []struct {
		name, state, runtime string
		stopped, overdue     bool
		losses               int
		want                 string
	}{
		{"one loss, overdue", Busy, Registered, true, true, 1, Removing},
		{"job ended", Removing, Registered, true, false, 2, Gone},
		{"job may still run", Removing, Registered, false, false, 2, Removing},
		{"busy and overdue", Busy, Registered, false, true, 2, Gone},
		{"handed over and overdue", Starting, HandoffIntent, false, true, 2, Gone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := runtimeFixture(t)
			f.v.State, f.v.Runtime, f.v.RunnerID, f.v.Attachment, f.hostStopped = tc.state, tc.runtime, 42, f.a, tc.stopped
			for range tc.losses {
				f.p.ObserveDrainPolicy(1, DrainSetRemoved)
			}
			if tc.overdue {
				f.clock = f.v.Deadline
			}
			f.unproved = true
			if _ = f.pass(t.Context()); f.v.State == Gone || f.releases != 0 {
				t.Fatal("released a slot whose VM is not proven gone")
			}
			f.unproved = false
			if _ = f.pass(t.Context()); f.v.State != tc.want || (f.releases == 1) != (tc.want == Gone) {
				t.Fatalf("%s after %d releases, want %s", f.v.State, f.releases, tc.want)
			}
		})
	}
}

func TestRunnerRuntimeSamplesDiskOfItsJob(t *testing.T) {
	disk := func(uptime, read, write int64) *pve.VMStatus {
		return &pve.VMStatus{Uptime: uptime, DiskRead: &read, DiskWrite: &write}
	}
	for name, tc := range map[string]struct {
		late   time.Duration // of the first pass after the job's start
		passes []*pve.VMStatus
		ended  bool // the start and the end came in one message, before any pass
		want   *JobIO
	}{
		"two deltas":       {passes: []*pve.VMStatus{disk(10, 100, 7), disk(20, 150, 7), disk(30, 400, 9)}, want: &JobIO{300, 2}},
		"no change":        {passes: []*pve.VMStatus{disk(10, 100, 7), disk(20, 100, 7)}, want: &JobIO{}},
		"one sample":       {passes: []*pve.VMStatus{disk(10, 100, 7)}},
		"counters missing": {passes: []*pve.VMStatus{disk(10, 100, 7), disk(20, 150, 8), {Uptime: 30}, disk(40, 900, 9)}},
		"counters reset":   {passes: []*pve.VMStatus{disk(10, 100, 7), disk(20, 150, 8), disk(30, 20, 9), disk(40, 900, 9)}},
		"reboot":           {passes: []*pve.VMStatus{disk(10, 100, 7), disk(5, 150, 8), disk(15, 900, 9)}},
		"late first pass":  {late: time.Hour, passes: []*pve.VMStatus{disk(10, 100, 7), disk(20, 150, 8)}},
		"over at once":     {ended: true, passes: []*pve.VMStatus{disk(10, 100, 7), disk(20, 150, 8)}},
	} {
		t.Run(name, func(t *testing.T) {
			f := runtimeFixture(t)
			f.v.State, f.v.Runtime, f.v.RunnerID, f.v.Attachment, f.v.Deadline = Busy, Registered, 42, f.a, now.Add(5*time.Hour)
			f.v.Job = &Job{RunID: 1, JobID: "j", Start: now, Deadline: now.Add(4 * time.Hour)}
			if tc.ended {
				f.v.State, f.v.Job.Completed = Removing, true
			}
			f.clock = now.Add(tc.late)
			for _, f.host = range tc.passes {
				f.clock = f.clock.Add(time.Second)
				if err := f.pass(t.Context()); err != nil && err != ErrVMPending {
					t.Fatal(err)
				}
			}
			if j := f.v.Job; !reflect.DeepEqual(j.IO, tc.want) || j.Minutes() != 0 {
				t.Fatalf("job I/O %+v, want %+v", j.IO, tc.want)
			}
		})
	}
}

func TestRunnerRuntimeSamplesOnceMoreAfterTheJob(t *testing.T) {
	read, write := int64(100), int64(7)
	f := runtimeFixture(t)
	f.v.State, f.v.Runtime, f.v.RunnerID, f.v.Attachment = Busy, Registered, 42, f.a
	f.v.Job = &Job{RunID: 1, JobID: "j", Start: now}
	f.host = &pve.VMStatus{Uptime: 10, DiskRead: &read, DiskWrite: &write}
	if err := f.pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	v := f.v
	v.State = Removing
	f.v, read, write, f.host.Uptime = v, 164, 9, 20
	if err := f.pass(t.Context()); err != ErrVMPending || f.v.Job.IO == nil || *f.v.Job.IO != (JobIO{64, 2}) {
		t.Fatalf("%v, job I/O %+v", err, f.v.Job.IO)
	}
	f.hostStopped, f.host = true, &pve.VMStatus{DiskRead: new(int64), DiskWrite: new(int64)}
	if err := f.pass(t.Context()); err != ErrVMPending || f.v.Job.IO == nil || *f.v.Job.IO != (JobIO{64, 2}) {
		t.Fatalf("a stopped VM changed the total: %v, %+v", err, f.v.Job.IO)
	}
}
