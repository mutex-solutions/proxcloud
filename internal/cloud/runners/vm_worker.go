package runners

import (
	"context"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// ErrVMPending leaves the slot and its template pinned for a later pass. In
// particular, a missing reply to clone is not permission to clone again.
var ErrVMPending = errors.New("runner VM effect not yet proven")

// VMEffects are scoped to the pool's registered provider by the caller. They
// must prove provider generation and VM identity before changing a guest.
// There is deliberately no start, network attach, or guest-agent operation.
type VMEffects interface {
	PlanClone(context.Context, Pool, VM) (pve.CloneOpts, string, error)
	// Clone chooses the VM number, hands it to the fence and sends the request right after.
	Clone(context.Context, VM, pve.CloneOpts, func(context.Context, int) error) (pve.UPID, error)
	// CloneRunning reports a clone of the slot's template that still runs on its node, whoever's it is.
	CloneRunning(context.Context, VM) (bool, error)
	TaskStatus(context.Context, pve.UPID) (*pve.TaskStatus, error)
	Observe(context.Context, VM) (pve.RunnerObservation, error)
	Prepare(context.Context, Pool, VM, func(context.Context) error) error
	Stop(context.Context, VM) (pve.UPID, error)
	Delete(context.Context, VM) (pve.UPID, error)
}

// CloneWait is how long after its request a clone that nobody saw can still appear.
const CloneWait = 10 * time.Minute

// Unproven reports a slot whose clone was asked for more than CloneWait ago and was never seen.
func (v VM) Unproven(now time.Time) bool {
	return v.State != Gone && v.Cluster != "" && v.UUID == "" && !v.CloneAt.IsZero() && !now.Before(v.CloneAt.Add(CloneWait))
}

// heldVM names an error of the provider, so that one VM's trouble does not end the pass of its pool.
func heldVM(check string, err error) error {
	if err == nil || errors.Is(err, ErrBlocked) || errors.Is(err, ErrConflict) || errors.Is(err, ErrVMPending) {
		return err
	}
	return Held(check, err)
}

// Destroyed: err of Observe says that a guest the token cannot see has the VM's number, and the recorded task that
// destroyed this VM ended well. A VM keeps its number for life, so it is gone.
func Destroyed(ctx context.Context, v VM, err error, status func(context.Context, pve.UPID) (*pve.TaskStatus, error)) bool {
	if !errors.Is(err, pve.ErrRunnerNumberHidden) || v.UUID == "" || v.DeleteTask == "" || v.DeleteTask.Node() != v.Placement.Node {
		return false
	}
	s, err := status(ctx, v.DeleteTask)
	return err == nil && s != nil && s.Status == "stopped" && pve.TaskOK(s.ExitStatus)
}

// ReconcileVM advances one reserved slot while the caller holds its VM work
// lock. write commits a compare-and-swap of the step independently of provider
// work; admit rechecks project quota, provider and private group before writes
// that create or configure a guest. Cleanup is independent of admission.
func ReconcileVM(ctx context.Context, p Pool, v VM, pv VMEffects, write func(VM, VM) error, admit func(context.Context) error, now time.Time) error {
	if p.ID == "" || p.ID != v.PoolID || p.ServiceID == "" || p.ServiceID != v.Placement.ServiceID || v.ID == "" || !pve.IsBuildName(v.BuildName) || pv == nil || write == nil || admit == nil {
		return ErrConflict
	}
	commit := func(next VM) error {
		if err := write(v, next); err != nil {
			return err
		}
		v = next
		return nil
	}
	// forget ends a clone that is proven to have made nothing: the next pass plans another one.
	forget := func() error {
		next := v
		next.VMID, next.Cluster, next.CloneTask, next.CloneAt = 0, "", "", time.Time{}
		if v.State == Removing {
			next.State = Gone
		}
		return commit(next)
	}
	next := v
	if v.Job != nil {
		job := *v.Job
		next.Job = &job
	}
	if next.Expire(now) || v.State == Starting && p.State != Active && v.RunnerID == 0 {
		next.State = Removing
		if err := commit(next); err != nil {
			return err
		}
	}
	if v.State != Starting && v.State != Removing {
		return nil
	}
	if v.Cluster == "" {
		if v.VMID != 0 || v.UUID != "" || v.RunnerID != 0 { // an older or incomplete identity, not authority to mutate
			return ErrConflict
		}
		if v.State == Removing {
			next = v
			next.State = Gone // no clone intent was ever committed
			return commit(next)
		}
		if err := admit(ctx); err != nil {
			return err
		}
		opts, cluster, err := pv.PlanClone(ctx, p, v)
		if err != nil {
			return heldVM("plan of the clone", err)
		}
		if cluster == "" || opts.Name != v.BuildName || opts.Pool != VMGroup || opts.Target != v.Placement.Node || opts.Full || opts.Storage != "" {
			return ErrBlocked
		}
		next = v
		next.Cluster = cluster
		up, err := pv.Clone(ctx, next, opts, func(ctx context.Context, id int) error {
			if id < 100 || id == pve.CSIControllerVMID || id == v.Placement.TemplateID {
				return ErrBlocked
			}
			if err := admit(ctx); err != nil {
				return err
			}
			next.VMID, next.CloneAt = id, now.UTC()
			return commit(next) // durable intent is the last operation before the clone request
		})
		if err != nil || up == "" {
			if v.Cluster != "" && pve.CloneMadeNothing(err, v.VMID) {
				if err := forget(); err != nil {
					return err
				}
			}
			if v.Cluster != "" || err == nil {
				return Held("clone request", err)
			}
			return heldVM("clone", err)
		}
		if v.Cluster == "" || up.Node() != v.Placement.Node {
			return ErrVMPending
		}
		next = v
		next.CloneTask = up
		if err := commit(next); err != nil {
			return err
		}
	}
	if v.UUID == "" && v.CloneAt.IsZero() { // an intent of an earlier version: its wait starts now
		next = v
		next.CloneAt = now.UTC()
		if err := commit(next); err != nil {
			return err
		}
	}
	cloneFailed := false
	if v.CloneTask != "" && v.UUID == "" {
		if v.CloneTask.Node() != v.Placement.Node {
			return ErrConflict
		}
		status, err := pv.TaskStatus(ctx, v.CloneTask)
		if err != nil || status == nil || status.Status != "stopped" || status.ExitStatus == "" {
			return errors.Join(ErrVMPending, err)
		}
		cloneFailed = !pve.TaskOK(status.ExitStatus)
		if cloneFailed && pve.CloneMadeNothing(&pve.TaskFailedError{UPID: v.CloneTask, ExitStatus: status.ExitStatus}, v.VMID) {
			return forget() // the number is another guest's by now
		}
	}
	// Asked before the VM is looked for: a clone that ends in between is then seen.
	lost := false
	if v.Unproven(now) {
		running, err := pv.CloneRunning(ctx, v)
		lost = err == nil && !running
	}
	ob, err := pv.Observe(ctx, v)
	if Destroyed(ctx, v, err, pv.TaskStatus) {
		ob, err = pve.RunnerObservation{Absent: true}, nil
	}
	if err != nil {
		return heldVM("check of the VM", err)
	}
	if ob.Absent {
		// Without a known failed clone task or a previously observed generation,
		// absence can be a lost reply to a clone that has not appeared yet.
		if v.UUID == "" && !cloneFailed {
			if lost {
				return forget()
			}
			return ErrVMPending
		}
		next = v
		next.State = Gone
		return commit(next)
	}
	if ob.UUID == "" || v.UUID != "" && ob.UUID != v.UUID {
		return ErrConflict
	}
	if v.UUID == "" {
		next = v
		next.UUID = ob.UUID
		if cloneFailed {
			next.State = Removing
		}
		if err := commit(next); err != nil {
			return err
		}
	}
	if v.State == Starting {
		if v.Prepared {
			if !ob.Stopped {
				return ErrConflict
			}
			return nil
		}
		if !ob.Stopped || v.RunnerID != 0 {
			return ErrConflict
		}
		if err := pv.Prepare(ctx, p, v, admit); err != nil {
			return heldVM("setup of the VM", err)
		}
		next = v
		next.Prepared = true
		return commit(next)
	}
	if v.StopTask != "" || v.DeleteTask != "" {
		up := v.StopTask
		if v.DeleteTask != "" {
			up = v.DeleteTask
		}
		if up.Node() != v.Placement.Node {
			return ErrConflict
		}
		status, err := pv.TaskStatus(ctx, up)
		if err != nil || status == nil || status.Status != "stopped" || status.ExitStatus == "" {
			return errors.Join(ErrVMPending, err)
		}
		if v.DeleteTask != "" && pve.TaskOK(status.ExitStatus) {
			return ErrVMPending // wait for authoritative absence; never delete twice after success
		}
		next = v
		next.StopTask, next.DeleteTask = "", ""
		if err := commit(next); err != nil {
			return err
		}
		return ErrVMPending // retry through a fresh observation
	}
	// Recheck the work lock and removal state immediately before stop/delete.
	if err := commit(v); err != nil {
		return err
	}
	next = v
	if !ob.Stopped {
		next.StopTask, err = pv.Stop(ctx, v)
	} else {
		next.DeleteTask, err = pv.Delete(ctx, v)
	}
	if err != nil || next.StopTask == "" && next.DeleteTask == "" {
		return errors.Join(ErrVMPending, err)
	}
	if next.StopTask.Node() != v.Placement.Node && next.DeleteTask.Node() != v.Placement.Node {
		return ErrVMPending
	}
	if err := commit(next); err != nil {
		return err
	}
	return ErrVMPending
}
