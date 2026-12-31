package project

import (
	"context"
	"errors"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// ReconcileRunnerListener is one bounded pass by a future controller. It is
// not invoked by startup or a request. A lease encloses open, poll, close and
// deregistration, and the existing VM reconciler remains the only VM writer.
func (h *Handler) ReconcileRunnerListener(ctx context.Context, project, pool string) error {
	if h.cloud == nil {
		return runners.ErrBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	s := runners.NewStore(h.cloud.DB())
	return s.WithListener(ctx, project, pool, func(work context.Context, p runners.Pool) error {
		// Always progress already-authorized provider cleanup, even if the
		// GitHub proof has since expired or the App has been uninstalled.
		if err := h.reconcileListenerVMs(work, s, p, false); err != nil {
			return err
		}
		p, err := s.Get(work, project, pool)
		if err != nil {
			return err
		}
		if p.State == runners.Paused && p.Stored == p.Acknowledged {
			return nil
		}
		if p.ScaleSetID <= 0 || (p.State != runners.Active && p.State != runners.Draining && !(p.State == runners.Paused && p.Stored > p.Acknowledged)) {
			return runners.ErrBlocked
		}
		if p.State == runners.Active && h.runnerControllerReady != nil && !h.managedRunnersEnabled() {
			return runners.ErrBlocked
		}
		var sdk *scaleset.Client
		var a runners.Admission
		if p.State == runners.Draining || p.State == runners.Paused {
			sdk, a.Binding, err = h.runnerRemovalSDK(work, p)
		} else {
			sdk, a, err = h.runnerScaleSetSDK(work, p)
		}
		if err != nil {
			return err
		}
		set, err := runners.NewScaleSet(sdk, p, a.Binding)
		if err != nil {
			return err
		}
		if _, err := set.Read(work); err != nil {
			return err
		}
		fence := func(ctx context.Context) error { return h.fenceRunnerSet(ctx, p, a.Binding, s, false, nil) }
		if err := fence(work); err != nil {
			return err
		}
		session, closeSession, err := runners.OpenScaleSession(work, sdk, p.ScaleSetID, "proxcloud-"+p.ID, a.OpenUntil, fence)
		if closeSession != nil {
			defer func() {
				closeCtx, done := context.WithTimeout(context.WithoutCancel(work), 5*time.Second)
				defer done()
				_ = closeSession(closeCtx)
			}()
		}
		if err != nil {
			return err
		}
		if p.State != runners.Paused {
			p, err = s.ObserveSession(work, p, session)
			if err != nil {
				return err
			}
		}
		vms, err := s.VMs(work, project, pool, false)
		if err != nil {
			return err
		}
		session.ReceiveTimeout = runnerReceiveTimeout(p, vms, a.Effective)
		if err := s.PollLocked(work, p, session); err != nil {
			if !errors.Is(err, runners.ErrNoMessage) {
				return err
			}
			// Only an unshortened, empty receive can finish a drain. A local
			// timeout or an ACK is not proof the queue has been read through.
			if p.State == runners.Draining && len(vms) == 0 && session.ReceiveTimeout == 0 {
				return s.FinishDrain(work, p)
			}
		}
		p, err = s.Get(work, project, pool)
		if err != nil {
			return err
		}
		if err := h.reconcileListenerVMs(work, s, p, p.State == runners.Active); err != nil {
			return err
		}
		return h.dispatchRunnerSlot(work, s, p, a, set)
	})
}

func runnerReceiveTimeout(p runners.Pool, vms []runners.VM, effective int) time.Duration {
	if runners.Live(vms) < p.Want(effective) {
		return 5 * time.Second
	}
	for _, v := range vms {
		if v.State == runners.Starting || v.State == runners.Removing {
			return 5 * time.Second
		}
	}
	return 0
}

func (h *Handler) reconcileListenerVMs(ctx context.Context, s *runners.Store, p runners.Pool, prepare bool) error {
	// Provider reconciliation takes its own VM lock; do not route those SQL
	// operations through this pool's listener advisory-lock connection.
	vms, err := s.VMs(ctx, p.ProjectID, p.ID, false)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var first error
	for _, v := range vms {
		if !runnerListenerVMWork(p, v, prepare, now) &&
			!(runnerRuntimeOwnsVM(v) && (v.State == runners.Idle || v.State == runners.Busy)) &&
			!(prepare && h.managedRunnersEnabled() && v.State == runners.Starting) {
			continue
		}
		err := h.ReconcileRunnerVM(pgdoc.WithoutAdvisoryLockSession(ctx), p.ProjectID, p.ID, v.ID)
		if errors.Is(err, runners.ErrVMPending) || errors.Is(err, runners.ErrBlocked) {
			continue // one unproven generation must not stall other VMs
		}
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
	}
	return first
}

func runnerListenerVMWork(p runners.Pool, v runners.VM, prepare bool, now time.Time) bool {
	if v.State == runners.Removing || v.State == runners.Starting && (p.State == runners.Draining || prepare && !v.Prepared) {
		return true
	}
	// First classify without mutating this snapshot. The provider reconciler
	// durably records Expire/LOST under the VM lease before hard-stop/delete.
	if v.Job != nil {
		j := *v.Job
		v.Job = &j
	}
	return v.Expire(now)
}

func (h *Handler) dispatchRunnerSlot(ctx context.Context, s *runners.Store, p runners.Pool, a runners.Admission, set runners.ScaleSet) error {
	vms, err := s.VMs(ctx, p.ProjectID, p.ID, false)
	if err != nil {
		return err
	}
	switch p.State {
	case runners.Active:
		if runners.Live(vms) >= p.Want(a.Effective) {
			return nil
		}
		// One reservation per pass; admission and pool-site caps are re-read
		// by ReserveRunner, not inferred from GitHub's assigned-job statistic.
		_, err := h.ReserveRunner(pgdoc.WithoutAdvisoryLockSession(ctx), p.ProjectID, p.ID)
		return err
	case runners.Draining:
		for _, v := range vms {
			if v.State != runners.Idle || runnerRuntimeOwnsVM(v) {
				// Managed runtime owns deregistration (intent and proof). The
				// pre-runtime listener adapter is only a guarded legacy fallback.
				continue
			}
			if err := set.RemoveIdle(ctx, v, func(ctx context.Context) error { return h.fenceRunnerSet(ctx, p, a.Binding, s, false, &v) }); err != nil {
				return err
			}
			return s.Checkpoint(ctx, p.ProjectID, p.ID, v.ID, runners.Checkpoint{Step: "deregistered", RunnerID: v.RunnerID})
		}
	}
	return nil
}

// ReconcileRunnerScaleSet creates a set for a quiescent paused pool, or removes
// the exact stored set after drain. No set activation or cursor reuse occurs.
// An interrupted create is retried only after proving the name is unused.
func (h *Handler) ReconcileRunnerScaleSet(ctx context.Context, project, pool string, remove bool) error {
	if h.cloud == nil || h.runnerGate == nil || h.runnerLinks == nil {
		return runners.ErrBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	s := runners.NewStore(h.cloud.DB())
	return s.WithListener(ctx, project, pool, func(work context.Context, p runners.Pool) error {
		if err := s.VerifySetQuiescent(work, p); err != nil {
			return err
		}
		if (remove && (p.SetCreatePending || p.Control != runners.DeletePool)) || (!remove && p.Control != runners.ResumePool) {
			return runners.ErrConflict
		}
		if remove && p.ScaleSetID == 0 {
			return nil
		}
		if !remove && !p.SetCreatePending && !h.managedRunnersEnabled() {
			return runners.ErrBlocked
		}
		var sdk *scaleset.Client
		var a runners.Admission
		var err error
		if remove || p.SetCreatePending {
			sdk, a.Binding, err = h.runnerRemovalSDK(work, p)
		} else {
			sdk, a, err = h.runnerScaleSetSDK(work, p)
		}
		if err != nil {
			return err
		}
		set, err := runners.NewScaleSet(sdk, p, a.Binding)
		if err != nil {
			return err
		}
		fence := func(ctx context.Context) error { return h.fenceRunnerSet(ctx, p, a.Binding, s, true, nil) }
		if remove {
			if err := set.Remove(work, fence); err != nil {
				return err
			}
			return s.ConfirmSetRemoved(work, project, pool, p.ScaleSetID)
		}
		if p.SetCreatePending {
			return set.RecoverCreate(work, func(ctx context.Context) error {
				return h.cloud.DB().WithTx(ctx, func(tc context.Context) error {
					if err := fence(tc); err != nil {
						return err
					}
					return s.ClearSetCreate(tc, p)
				})
			})
		}
		if p.ScaleSetID != 0 {
			_, err := set.Read(work)
			return err
		}
		id, err := set.Create(work, func(ctx context.Context) error {
			if err := fence(ctx); err != nil {
				return err
			}
			return s.BeginSetCreate(ctx, p)
		})
		if err != nil {
			return err
		}
		return s.RecordSetCreated(work, p, id)
	})
}

func (h *Handler) runnerScaleSetSDK(ctx context.Context, p runners.Pool) (*scaleset.Client, runners.Admission, error) {
	return h.runnerScaleSetSDKForVM(ctx, p, nil)
}

func (h *Handler) runnerScaleSetSDKForVM(ctx context.Context, p runners.Pool, vm *runners.VM) (*scaleset.Client, runners.Admission, error) {
	a, err := h.resolveRunnerPlacement(ctx, p.ProjectID, p.ID, p.Config, vm)
	if err != nil {
		return nil, a, err
	}
	if !a.VMQualified || a.Binding.GroupID != p.Binding.GroupID || a.Binding.InstallationID != p.Binding.InstallationID || a.Binding.GrantRevision != p.Binding.GrantRevision || a.ScaleSetID != p.ScaleSetID {
		return nil, a, runners.ErrBlocked
	}
	var app *githubapp.Client
	var proof githubapp.RunnerOrganization
	db := h.cloud.DB()
	err = db.WithTx(ctx, func(tc context.Context) error {
		var proj Project
		if ok, err := db.C("project").GetForUpdate(tc, p.ProjectID, &proj); err != nil || !ok {
			return runners.ErrBlocked
		}
		var grant runnerGrant
		var err error
		app, grant, proof, err = h.runnerAuthorization(tc, &proj)
		if err != nil || grant.Revision != a.Binding.GrantRevision || proof.InstallationID != a.Binding.InstallationID {
			return runners.ErrBlocked
		}
		return nil
	})
	if err != nil {
		return nil, a, err
	}
	sdk, err := app.RunnerScaleSetSDK(ctx, proof, p.Group, p.Binding.GroupID)
	return sdk, a, err
}

func (h *Handler) fenceRunnerSet(ctx context.Context, expected runners.Pool, binding runners.Binding, s *runners.Store, quiescent bool, idle *runners.VM) error {
	if time.Since(binding.CheckedAt) < 0 || time.Since(binding.CheckedAt) >= 5*time.Minute {
		return runners.ErrBlocked
	}
	db := h.cloud.DB()
	return db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pveQuotaLock(expected.ServiceID, expected.ProjectID)); err != nil {
			return err
		}
		var proj Project
		if ok, err := db.C("project").GetForUpdate(tc, expected.ProjectID, &proj); err != nil || !ok {
			return runners.ErrBlocked
		}
		if (quiescent && (expected.Control == runners.DeletePool || expected.SetCreatePending)) || expected.State == runners.Draining || (expected.State == runners.Paused && expected.Stored > expected.Acknowledged) {
			if err := h.checkRunnerRemovalRevision(tc, &proj, binding); err != nil {
				return err
			}
			if quiescent {
				return s.VerifySetQuiescent(tc, expected)
			}
			if idle != nil {
				return s.VerifyIdleRemoval(tc, expected, *idle)
			}
			return verifyRunnerPollScope(tc, s, expected)
		}
		if !proj.HasService(expected.ServiceID) {
			return runners.ErrBlocked
		}
		if err := h.checkRunnerRevision(tc, &proj, binding); err != nil {
			return err
		}
		if err := h.sandboxBillingGate(tc, &proj); err != nil {
			return err
		}
		var es externalservice.ExternalService
		if ok, err := db.C("externalService").GetForUpdate(tc, expected.ServiceID, &es); err != nil || !ok || !es.IsProxmox() || es.IsDisabled() {
			return runners.ErrBlocked
		}
		if err := h.runnerReservation(tc, expected); err != nil {
			return err
		}
		if quiescent {
			return s.VerifySetQuiescent(tc, expected)
		}
		if idle != nil {
			return s.VerifyIdleRemoval(tc, expected, *idle)
		}
		return verifyRunnerPollScope(tc, s, expected)
	})
}

func verifyRunnerPollScope(ctx context.Context, s *runners.Store, expected runners.Pool) error {
	current, err := s.Get(ctx, expected.ProjectID, expected.ID)
	if err != nil {
		return err
	}
	if current.ScaleSetID != expected.ScaleSetID || current.Binding != expected.Binding || current.Config != expected.Config || current.State != expected.State || current.Control != expected.Control {
		return runners.ErrConflict
	}
	return nil
}
