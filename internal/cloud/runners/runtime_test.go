package runners

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"reflect"
	"strings"
	"testing"
	"time"
)

type runtimeFake struct {
	p                                                                      Pool
	v                                                                      VM
	a                                                                      pve.RunnerAttachment
	status                                                                 Registration
	refuse, notReady, unproved, undelivered                                bool
	writes, boots, mints, guest, deliver, observe, remove, clean, releases int
	clock                                                                  time.Time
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
	}, func() time.Time { return f.clock })
}
func (f *runtimeFake) Plan(context.Context, Pool, VM) (pve.RunnerAttachment, error) { return f.a, nil }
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
	return pve.RunnerObservation{UUID: f.v.UUID}, nil
}
func (f *runtimeFake) ObserveHost(ctx context.Context, p Pool, v VM) (pve.RunnerObservation, error) {
	return f.Verify(ctx, p, v)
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
	if f.pass(t.Context()) != ErrVMPending || f.mints != 0 {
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
			for range 2 {
				if f.pass(t.Context()) != ErrVMPending || f.v.RunnerID != 42 || f.remove != 1 || f.releases != 0 {
					t.Fatal("did not record exact ID and attempt removal once")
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
	if f.remove != 1 {
		t.Fatal("removal replayed")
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
