package runners

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

const (
	LeaseIntent        = "lease-intent"
	NetworkIntent      = "network-intent"
	BootIntent         = "boot-intent"
	MintIntent         = "mint-intent"
	HandoffIntent      = "handoff-intent"
	Registered         = "registered"
	MintReview         = "mint-review"
	BootFailed         = "boot_timeout"
	IdleSurplus        = "idle_surplus"
	UnconfirmedRemoval = "removed_without_github_confirmation"
)

type RuntimeEffects interface {
	// Plan binds an already reserved address to this exact slot. Idempotent by slot ID.
	Plan(context.Context, Pool, VM) (pve.RunnerAttachment, error)
	// Arm may configure only a stopped owned guest; Boot must read back isolation first.
	Arm(context.Context, Pool, VM, func(context.Context) error) error
	Boot(context.Context, Pool, VM, func(context.Context) error) error
	Verify(context.Context, Pool, VM) (pve.RunnerObservation, error)
	ObserveHost(context.Context, Pool, VM) (pve.RunnerObservation, error)
	GuestReady(context.Context, Pool, VM) error
	Deliver(context.Context, Pool, VM, string) error
	// Cleanup stops/deletes only this generation. Release is called AFTER confirmed absence.
	Cleanup(context.Context, Pool, VM, func(VM, VM) error) error
	Release(context.Context, Pool, VM) error
}

func (v VM) unhandedMint() bool {
	return v.Runtime == MintIntent && v.State == Removing && v.HandoffAt.IsZero() && v.Job == nil
}

func registrationMatches(v VM, r Registration) bool {
	return !r.Absent && r.ID > 0 && r.Name == v.RunnerName && (v.RunnerID == 0 || v.RunnerID == r.ID)
}

// BootExpired uses the persisted boot intent, not the reservation or VM deadline.
func (v VM) BootExpired(now time.Time) bool {
	return v.State == Starting && v.Job == nil && (v.Runtime == BootIntent || v.Runtime == HandoffIntent) &&
		!v.BootAt.IsZero() && !now.Before(v.BootAt.Add(BootWait))
}

// ReconcileRuntime runs under the slot's VM lock. Never replay a start, mint,
// or guest write with an uncertain outcome. The listener may observe BUSY before
// online polling; neither event nor offline observation authorizes a second JIT.
func ReconcileRuntime(ctx context.Context, p Pool, v VM, pv RuntimeEffects, gh RunnerRegistrar, write func(VM, VM) error, admit func(context.Context) error, now func() time.Time, surplus bool) error {
	if gh == nil || admit == nil {
		return ErrBlocked
	}
	return reconcileRuntime(ctx, p, v, pv, gh, write, admit, now, surplus)
}

// ReconcileRuntimeHost enforces local deadlines without booting or contacting GitHub.
func ReconcileRuntimeHost(ctx context.Context, p Pool, v VM, pv RuntimeEffects, write func(VM, VM) error, now func() time.Time) error {
	return reconcileRuntime(ctx, p, v, pv, nil, write, nil, now, false)
}

func reconcileRuntime(ctx context.Context, p Pool, v VM, pv RuntimeEffects, gh RunnerRegistrar, write func(VM, VM) error, admit func(context.Context) error, now func() time.Time, surplus bool) error {
	if pv == nil || write == nil || now == nil || !v.Prepared || p.ID == "" || p.ID != v.PoolID || v.ID == "" || v.RunnerName != "pc-runner-"+v.ID || v.VMID < 100 || v.UUID == "" || v.Cluster == "" || p.ServiceID != v.Placement.ServiceID || p.Binding.InstallationID <= 0 || p.Binding.GroupID <= 0 || p.ScaleSetID <= 0 {
		return ErrBlocked
	}
	commit := func(next VM) error {
		if e := write(v, next); e != nil {
			return e
		}
		v = next
		return nil
	}
	x := v
	if x.Job != nil {
		j := *x.Job
		x.Job = &j
	}
	if p.unreachable() && v.Job == nil && v.State == Idle && v.RunnerID > 0 {
		x.State, x.RetireReason = Removing, UnconfirmedRemoval
		if e := commit(x); e != nil {
			return e
		}
	}
	if x.Expire(now()) || (p.State != Active && v.State == Starting && v.Runtime != HandoffIntent) {
		x.State = Removing
		if e := commit(x); e != nil {
			return e
		}
	}
	if v.State == Gone {
		return nil
	}
	if v.State == Removing {
		if v.Job != nil && v.Job.Sample != nil {
			// The guest takes a moment to power off after its job: a last look at what the job read and wrote.
			ob, e := pv.ObserveHost(ctx, p, v)
			if e == nil && ob.UUID == v.UUID && !ob.Absent && !ob.Stopped {
				if x, changed := v.observeIO(ob.Status, now()); changed {
					if e := commit(x); e != nil {
						return e
					}
				}
			}
		}
		return retireRuntime(ctx, p, v, pv, gh, write, now())
	}
	if gh == nil {
		// A handed-off runner may already have a job that has not been read yet.
		// Without GitHub, only its hard cutoff above can force retirement.
		if !v.BootExpired(now()) || v.Runtime == HandoffIntent {
			return nil
		}
		x.State, x.RetireReason = Removing, BootFailed
		if err := commit(x); err != nil {
			return err
		}
		return retireRuntime(ctx, p, v, pv, nil, write, now())
	}
	if v.State == Idle || v.State == Busy {
		ob, e := pv.ObserveHost(ctx, p, v)
		if e != nil || (!ob.Absent && ob.UUID != v.UUID) {
			return ErrVMPending
		}
		if ob.Absent || ob.Stopped {
			// The one-job guest powers itself off. Host status cannot tell us
			// whether a matching GitHub completion is still in the queue.
			x.State = Removing
			return commit(x)
		}
		if v.State == Busy && v.Job != nil {
			if x, changed := v.observeIO(ob.Status, now()); changed {
				return commit(x)
			}
			return nil
		}
		if v.State == Idle && (p.State == Draining || surplus || v.RemoveIntent || !now().Before(v.ReservedAt.Add(IdleLife))) {
			r, e := gh.Observed(ctx, p, v)
			if e != nil {
				return ErrVMPending
			}
			if v.RemoveIntent && r.Absent && r.ID == 0 && r.Name == "" && !r.Online && !r.Busy {
				x.State = Removing
				return commit(x)
			}
			// An intent whose request was lost or never sent is asked for again: the same ID is never another runner.
			if !registrationMatches(v, r) || !r.StatusKnown || r.Busy {
				return ErrVMPending
			}
			x.RemoveIntent = true
			if surplus {
				x.RetireReason = IdleSurplus
			}
			if e = commit(x); e != nil {
				return e
			}
			if e = gh.Remove(ctx, p, v); e != nil {
				return ErrVMPending
			}
			x.State = Removing
			return commit(x)
		}
		return nil
	}
	if v.State == Starting && (v.Runtime == BootIntent || v.Runtime == HandoffIntent) && v.BootAt.IsZero() && p.State == Active {
		// Older records lacked a boot timestamp. Do not infer one from clone time.
		x.BootAt = now().UTC()
		return commit(x)
	}
	if v.State == Starting && (v.Runtime == HandoffIntent || v.BootExpired(now())) {
		if v.Runtime == HandoffIntent {
			r, e := gh.Observed(ctx, p, v)
			if e == nil && registrationMatches(v, r) && r.StatusKnown {
				if r.Busy {
					return ErrVMPending // let the listener apply the job start
				}
				if r.Online && p.State == Active {
					if e = x.Online(r.ID); e != nil {
						return e
					}
					x.Runtime = Registered
					return commit(x)
				}
			}
			if !v.BootExpired(now()) && p.State == Active {
				return ErrVMPending
			}
		}
		x.State = Removing
		if p.State == Active {
			x.RetireReason = BootFailed
		}
		if e := commit(x); e != nil {
			return e
		}
		return retireRuntime(ctx, p, v, pv, gh, write, now())
	}

	if v.State != Starting || p.State != Active || v.Deadline.IsZero() {
		return ErrBlocked
	}
	guard := func(c context.Context) error {
		if !now().Before(v.Deadline) || v.BootExpired(now()) {
			return ErrBlocked
		}
		if e := admit(c); e != nil {
			return e
		}
		return commit(v)
	}
	if e := guard(ctx); e != nil {
		return e
	}
	switch v.Runtime {
	case "":
		x = v
		x.Runtime = LeaseIntent
		return commit(x)
	case LeaseIntent:
		a, e := pv.Plan(ctx, p, v)
		if e != nil {
			// A slow clone can outlast BootWait before its first lease request.
			if v.Job == nil && v.Attachment.Lease == "" && !v.ReservedAt.IsZero() && !now().Before(v.ReservedAt.Add(BootWait)) {
				x.State, x.RetireReason = Removing, BootFailed
				return commit(x)
			}
			return Refused("address lease", e)
		}
		if !a.Valid(v.ID, v.Cluster, v.UUID) {
			return Refused("address lease is not valid for this VM", nil)
		}
		x = v
		x.Attachment = a
		x.Runtime = NetworkIntent
		return commit(x)
	case NetworkIntent:
		if !v.Attachment.Valid(v.ID, v.Cluster, v.UUID) {
			return Refused("address lease is not valid for this VM", nil)
		}
		if e := pv.Arm(ctx, p, v, guard); e != nil {
			return Refused("network and firewall setup", e)
		}
		if e := guard(ctx); e != nil {
			return e
		}
		x = v
		x.Runtime, x.BootAt = BootIntent, now().UTC()
		if e := commit(x); e != nil {
			return e
		}
		if e := pv.Boot(ctx, p, v, guard); e != nil {
			return Held("boot", e)
		}
		return nil
	case BootIntent:
		ob, e := pv.Verify(ctx, p, v)
		if e != nil {
			return Held("check of the started VM", e)
		}
		if ob.UUID != v.UUID || ob.Absent || ob.Stopped {
			return Held("the VM is stopped, gone or replaced after its start", nil)
		}
		if e = pv.GuestReady(ctx, p, v); e != nil {
			return Held("the guest is not ready", e)
		}
		if e = guard(ctx); e != nil {
			return e
		}
		ob, e = pv.Verify(ctx, p, v)
		if e != nil || ob.Stopped || ob.Absent || ob.UUID != v.UUID {
			return Refused("check of the VM before its registration", e)
		}
		x = v
		x.Runtime = MintIntent
		if e = commit(x); e != nil {
			return e
		}
		j, e := gh.Mint(ctx, p, v)
		if errors.Is(e, ErrConflict) {
			x = v
			x.State = Removing
			x.Runtime = MintReview
			return commit(x)
		}
		if e != nil || j.ID <= 0 || j.Name != v.RunnerName || j.Encoded == "" || len(j.Encoded) > 45000 || strings.ContainsAny(j.Encoded, "\r\n\x00") {
			return ErrVMPending
		}
		// Persist the returned registration ID BEFORE the only permitted guest write.
		x = v
		x.RunnerID = j.ID
		x.Runtime = HandoffIntent
		x.HandoffAt = now().UTC()
		if e = commit(x); e != nil {
			return e
		}
		if e = guard(ctx); e != nil {
			return e
		}
		ob, e = pv.Verify(ctx, p, v)
		if e != nil || ob.Stopped || ob.Absent || ob.UUID != v.UUID {
			return Refused("check of the VM before the handoff", e)
		}
		if e = guard(ctx); e != nil {
			return e
		}
		if e = pv.Deliver(ctx, p, v, j.Encoded); e != nil {
			return ErrVMPending
		}
		return nil
	case MintIntent:
		// An interrupted mint never delivered a credential. Dispose of the one-job guest, not a second mint.
		x = v
		x.State = Removing
		return commit(x)
	default:
		return ErrConflict
	}
}

func retireRuntime(ctx context.Context, p Pool, v VM, pv RuntimeEffects, gh RunnerRegistrar, write func(VM, VM) error, now time.Time) error {
	if v.Runtime == LeaseIntent {
		if e := pv.Cleanup(ctx, p, v, write); e != nil {
			return e
		}
		if e := write(v, v); e != nil {
			return e
		}
		if e := pv.Release(ctx, p, v); e != nil {
			return ErrVMPending
		}
		x := v
		x.State = Gone
		return write(v, x)
	}
	if !v.Attachment.Valid(v.ID, v.Cluster, v.UUID) {
		return ErrBlocked
	}
	// A mint without a handoff cannot have delivered a credential. Confirm
	// the exact VM and disks are gone before resolving its registration by name.
	mint := v.unhandedMint()
	if mint {
		if e := pv.Cleanup(ctx, p, v, write); e != nil {
			return e
		}
	}
	// For other registrations, detach first unless the host deadline requires
	// immediate cleanup. Hold the slot until both sides are confirmed gone.
	clean := v.Runtime == NetworkIntent || v.Runtime == BootIntent || v.Runtime == MintReview || v.RetireReason == UnconfirmedRemoval
	if !clean && gh != nil {
		r, e := gh.Observed(ctx, p, v)
		if e == nil && r == (Registration{Absent: true}) && (v.RunnerID > 0 || mint) {
			clean = true
		}
		if e == nil && (v.RunnerID > 0 || mint) && registrationMatches(v, r) && r.StatusKnown && !r.Busy && (!mint || !r.Online) {
			x := v
			x.RunnerID, x.RemoveIntent = r.ID, true
			if e = write(v, x); e != nil {
				return e
			}
			_ = gh.Remove(ctx, p, x)
			if !v.RemoveIntent {
				return ErrVMPending // a later read proves removal; a 404 alone is not proof
			}
			// Asked again. A GitHub that keeps refusing does not hold the VM past its deadline below.
		}
	}
	if !clean && p.unreachable() {
		// Nobody will confirm this registration. A one-job guest that is off or gone has no job left to wait for.
		ob, e := pv.ObserveHost(ctx, p, v)
		clean = e == nil && (ob.Absent || ob.UUID == v.UUID && ob.Stopped)
	}
	if !mint {
		cutoff := v.Deadline
		if v.Job != nil && !v.Job.Deadline.IsZero() && v.Job.Deadline.Before(cutoff) {
			cutoff = v.Job.Deadline
		}
		if !clean && now.Before(cutoff) {
			return ErrVMPending
		}
		if e := pv.Cleanup(ctx, p, v, write); e != nil {
			return e
		}
	}
	if !clean && !p.unreachable() {
		return ErrVMPending
	}
	if e := write(v, v); e != nil {
		return e
	}
	if e := pv.Release(ctx, p, v); e != nil {
		return ErrVMPending
	}
	x := v
	x.State = Gone
	return write(v, x)
}
