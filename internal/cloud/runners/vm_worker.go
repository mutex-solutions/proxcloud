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
	Clone(context.Context, VM, pve.CloneOpts, func(context.Context) error) (pve.UPID, error)
	TaskStatus(context.Context, pve.UPID) (*pve.TaskStatus, error)
	Observe(context.Context, VM) (pve.RunnerObservation, error)
	Prepare(context.Context, Pool, VM, func(context.Context) error) error
	Stop(context.Context, VM) (pve.UPID, error)
	Delete(context.Context, VM) (pve.UPID, error)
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
			return err
		}
		if cluster == "" || opts.NewID < 100 || opts.NewID == pve.CSIControllerVMID || opts.NewID == v.Placement.TemplateID || opts.Name != v.BuildName || opts.Pool != VMGroup || opts.Target != v.Placement.Node || opts.Full || opts.Storage != "" {
			return ErrBlocked
		}
		next = v
		next.VMID, next.Cluster = opts.NewID, cluster
		up, err := pv.Clone(ctx, next, opts, func(ctx context.Context) error {
			if err := admit(ctx); err != nil {
				return err
			}
			return commit(next) // durable intent is the last operation before the clone request
		})
		if err != nil || up == "" {
			if v.Cluster != "" || err == nil {
				return errors.Join(ErrVMPending, err)
			}
			return err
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
	}
	ob, err := pv.Observe(ctx, v)
	if err != nil {
		return err
	}
	if ob.Absent {
		// Without a known failed clone task or a previously observed generation,
		// absence can be a lost reply to a clone that has not appeared yet.
		if v.UUID == "" && !cloneFailed {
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
			return err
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
