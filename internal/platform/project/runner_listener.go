package project

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// ReconcileRunnerListener is one bounded pass by a future controller. It is
// not invoked by startup or a request. A lease encloses open, poll, close and
// deregistration, and the existing VM reconciler remains the only VM writer.
// turn is PoolWork.Turn.
func (h *Handler) ReconcileRunnerListener(ctx context.Context, project, pool string, turn time.Duration) error {
	if h.cloud == nil {
		return runners.ErrBlocked
	}
	ctx, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	s := runners.NewStore(h.cloud.DB())
	return h.withRunnerGitHubListener(ctx, s, project, pool, func(work context.Context, p runners.Pool) (err error) {
		var a runners.Admission
		defer func() {
			// A pass that failed for another reason says nothing about the room at the site.
			why := a.Shortage
			if err != nil {
				why = runners.ShortageOf(err)
			}
			if p.State == runners.Active && (err == nil || why != "") {
				if e := s.NoteShortage(work, p, why); err == nil {
					err = e
				}
			}
			// Standby is not charged while the site has no room for the pool. The store checks the pool itself.
			if p.State == runners.Active && (errors.Is(err, runners.ErrBlocked) || err == nil && a.Effective < 1) {
				if e := s.NoteUnplaced(work, project, pool, time.Now().UTC()); err == nil {
					err = e
				}
			}
		}()
		// Always progress already-authorized provider cleanup, even if the
		// GitHub proof has since expired or the App has been uninstalled.
		if err := h.reconcileListenerVMs(work, s, p, false, false); err != nil {
			return err
		}
		p, err = s.Get(work, project, pool)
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
		if p.State == runners.Draining || p.State == runners.Paused {
			if sdk, a.Binding, err = h.runnerRemovalSDK(work, p); err != nil {
				return h.leaveRunnerSet(work, s, p, err)
			}
		} else if sdk, a, err = h.runnerScaleSetSDK(work, p); err != nil {
			if reason := runnerDrainVerdict(p, a.Binding, err); reason != "" {
				return h.recordRunnerDrain(work, s, p, reason)
			}
			return err
		}
		set, err := runners.NewScaleSet(sdk, p, a.Binding)
		if err != nil {
			return err
		}
		if _, err := set.Read(work); errors.Is(err, runners.ErrSetGone) {
			return h.leaveRemovedSet(work, s, p, err)
		} else if err != nil {
			return err
		}
		if p.State == runners.Draining && p.InstallationLosses != 0 {
			if err := h.recordRunnerDrain(work, s, p, ""); err != nil {
				return err
			}
		}
		fence := func(ctx context.Context) error { return h.fenceRunnerSet(ctx, p, a.Binding, s, false, nil) }
		if err := fence(work); err != nil {
			return err
		}
		var billUntil time.Time
		if g, ok := h.runnerGate.(runners.RunnerClockGate); ok {
			billUntil = g.ClockProvenUntil(p.Config.ServiceID, p.Config.Organization)
		}
		session, closeSession, err := runners.OpenScaleSession(work, sdk, p.ScaleSetID, "proxcloud-"+p.ID, a.OpenUntil, fence, billUntil)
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
		session.ReceiveTimeout = runnerReceiveTimeout(p, vms, a.Effective, turn)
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
		if err := h.reconcileListenerVMs(work, s, p, p.State == runners.Active, false); err != nil {
			return err
		}
		return h.dispatchRunnerSlot(work, s, p, a, set)
	})
}

// leaveRemovedSet drains a pool whose scale set was deleted at GitHub: no job comes to it again, and its queue is gone
// as well. The drain ends once no slot is left; a later resume makes a new set.
func (h *Handler) leaveRemovedSet(ctx context.Context, s *runners.Store, p runners.Pool, cause error) error {
	if p.State != runners.Active {
		if err := s.AbandonSet(ctx, p); !errors.Is(err, runners.ErrConflict) {
			return err
		}
		if p.State != runners.Draining || p.InstallationLosses == 2 {
			return cause // a slot is still held
		}
	}
	return h.recordRunnerDrain(ctx, s, p, runners.DrainSetRemoved)
}

// Only the stored grant can give a definitive verdict about this pool.
func runnerDrainVerdict(p runners.Pool, b runners.Binding, err error) runners.DrainReason {
	var policy runnerPolicyError
	if errors.As(err, &policy) {
		return runners.DrainReason(policy)
	}
	if p.Binding.InstallationID != b.InstallationID || b.GrantRevision == "" || p.Binding.GrantRevision != b.GrantRevision {
		return ""
	}
	if errors.Is(err, githubapp.ErrRunnerInstallationLost) {
		return runners.DrainInstallationLost
	}
	var public *githubapp.PublicRunnerGroupError
	if errors.As(err, &public) && p.Binding.GroupID == public.GroupID {
		return runners.DrainPublicGroup
	}
	return ""
}

func (h *Handler) recordRunnerDrain(ctx context.Context, s *runners.Store, p runners.Pool, reason runners.DrainReason) error {
	return h.cloud.DB().WithTx(ctx, func(tc context.Context) error {
		_, err := s.Change(tc, p.ProjectID, p.ID, func(current *runners.Pool, live int) error {
			if current.Binding != p.Binding || current.Config != p.Config || current.State != p.State || current.ScaleSetID != p.ScaleSetID || current.Control != p.Control {
				return runners.ErrConflict
			}
			current.ObserveDrainPolicy(live, reason)
			if h.audit == nil || current.DrainReason == p.DrainReason && current.State == p.State {
				return nil
			}
			ev := audit.SystemEvent()
			ev.EventContext, ev.Action, ev.Outcome = audit.ContextProject, audit.ActionUpdate, audit.OutcomeSuccess
			ev.ProjectID, ev.ResourceID, ev.ResourceType, ev.ResourceDisplayName = p.ProjectID, p.ID, cloudAuditKind(cloud.TypeRunnerPool), p.Name
			ev.ResourceMetadata = map[string]any{"verb": "drain", "reason": current.DrainReason}
			return h.audit.Log(tc, ev)
		})
		return err
	})
}

func runnerReceiveTimeout(p runners.Pool, vms []runners.VM, effective int, turn time.Duration) time.Duration {
	if runners.Live(vms) < p.Want(effective) {
		return runners.ShortReceive
	}
	if runnerSurplusSlot(p, vms, effective) != "" {
		if turn > 0 {
			return min(turn, 15*time.Second)
		}
		return 15 * time.Second
	}
	for _, v := range vms {
		if v.State == runners.Starting || v.State == runners.Removing {
			return runners.ShortReceive
		}
	}
	if p.State == runners.Draining && len(vms) == 0 {
		return 0 // only a full receive proves the queue empty and ends the drain
	}
	return turn
}

func (h *Handler) reconcileListenerVMs(ctx context.Context, s *runners.Store, p runners.Pool, prepare, hostOnly bool) error {
	vms, err := s.VMs(ctx, p.ProjectID, p.ID, false)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	var first error
	for _, v := range vms {
		if !runnerListenerVMWork(p, v, prepare, now) && (hostOnly ||
			!(runnerRuntimeOwnsVM(v) && (v.State == runners.Idle || v.State == runners.Busy)) &&
				!(prepare && h.managedRunnersEnabled() && v.State == runners.Starting)) {
			continue
		}
		err := h.reconcileRunnerVM(ctx, p.ProjectID, p.ID, v.ID, false, hostOnly)
		h.logHeldRunner(ctx, p.ID, v.ID, err)
		if errors.Is(err, runners.ErrVMPending) || errors.Is(err, runners.ErrBlocked) || errors.Is(err, runners.ErrConflict) {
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

// logHeldRunner names the check that keeps a slot from advancing, once until it changes: a pass runs every few seconds.
func (h *Handler) logHeldRunner(ctx context.Context, pool, slot string, err error) {
	why := runners.Reason(err)
	if why == "" {
		if !errors.Is(err, runners.ErrVMPending) { // a wait without a name does not end the last refusal
			h.runnerHeld.Delete(slot)
		}
		return
	}
	if last, _ := h.runnerHeld.Swap(slot, why); last == why {
		return
	}
	level := slog.LevelWarn
	if !errors.Is(err, runners.ErrBlocked) { // every VM waits for its guest once
		level = slog.LevelInfo
	}
	slog.Log(ctx, level, "runner VM held", "pool", pool, "slot", slot, "err", why)
}

func runnerListenerVMWork(p runners.Pool, v runners.VM, prepare bool, now time.Time) bool {
	if v.BootExpired(now) || p.State == runners.Draining && p.InstallationLosses == 2 && v.State == runners.Idle {
		return true
	}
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

// Count inevitable removals as already gone. The idle floor does not shrink
// merely because capacity is constrained or GitHub reports fewer jobs.
func runnerSurplusSlot(p runners.Pool, vms []runners.VM, effective int) string {
	if p.State != runners.Active {
		return ""
	}
	remaining, idle := 0, 0
	var candidate string
	for _, v := range vms {
		if v.State == runners.Removing || v.State == runners.Gone || v.RemoveIntent {
			continue
		}
		remaining++
		if v.State == runners.Idle && v.Job == nil {
			idle++
			if runnerRuntimeOwnsVM(v) {
				candidate = v.ID
			}
		}
	}
	if idle > p.MinIdle && remaining > p.Want(effective) {
		return candidate
	}
	return ""
}

func runnerSurplusDecision(ctx context.Context, p runners.Pool, vms []runners.VM, effective int, now time.Time, read func(context.Context) (*scaleset.RunnerScaleSet, error)) (string, time.Time, error) {
	candidate := runnerSurplusSlot(p, vms, effective)
	if candidate == "" {
		return "", time.Time{}, nil
	}
	if p.SurplusSince.IsZero() {
		return "", now, nil
	}
	if now.Before(p.SurplusSince.Add(runners.SurplusWait)) {
		return "", p.SurplusSince, nil
	}
	fresh, err := read(ctx)
	if err != nil {
		return "", p.SurplusSince, err
	}
	if fresh.Statistics == nil || fresh.Statistics.TotalRunningJobs < 0 || fresh.Statistics.TotalAssignedJobs < fresh.Statistics.TotalRunningJobs {
		return "", p.SurplusSince, runners.ErrVMPending
	}
	p.Assigned = fresh.Statistics.TotalAssignedJobs
	if runnerSurplusSlot(p, vms, effective) == "" {
		return "", time.Time{}, nil
	}
	return candidate, p.SurplusSince, nil
}

func (h *Handler) dispatchRunnerSlot(ctx context.Context, s *runners.Store, p runners.Pool, a runners.Admission, set runners.ScaleSet) error {
	vms, err := s.VMs(ctx, p.ProjectID, p.ID, false)
	if err != nil {
		return err
	}
	switch p.State {
	case runners.Active:
		now := time.Now().UTC()
		candidate, since, err := runnerSurplusDecision(ctx, p, vms, a.Effective, now, set.Read)
		if err != nil {
			return err
		}
		if candidate != "" {
			err := h.reconcileRunnerVM(ctx, p.ProjectID, p.ID, candidate, true, false)
			if errors.Is(err, runners.ErrVMPending) || errors.Is(err, runners.ErrBlocked) {
				return nil
			}
			return err
		}
		if since != p.SurplusSince {
			if _, err := s.Change(ctx, p.ProjectID, p.ID, func(current *runners.Pool, _ int) error {
				if current.State != p.State || current.Config != p.Config || current.ScaleSetID != p.ScaleSetID {
					return runners.ErrConflict
				}
				current.SurplusSince = since
				return nil
			}); err != nil {
				return err
			}
		}
		if now.Before(p.ReserveAfter) || runners.Live(vms) >= p.Want(a.Effective) {
			return nil
		}
		// One reservation per pass; admission and pool-site caps are re-read
		// by ReserveRunner, not inferred from GitHub's assigned-job statistic.
		_, err = h.ReserveRunner(ctx, p.ProjectID, p.ID)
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
	return h.withRunnerGitHubListener(ctx, s, project, pool, func(work context.Context, p runners.Pool) error {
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
			if sdk, a.Binding, err = h.runnerRemovalSDK(work, p); err != nil {
				return h.leaveRunnerSet(work, s, p, err)
			}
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
			if err := set.Remove(work, fence); err != nil && !errors.Is(err, runners.ErrSetGone) {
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
			if errors.Is(err, runners.ErrSetGone) {
				if err := s.AbandonSet(work, p); err != nil {
					return err
				}
				return runners.ErrVMPending // the next pass makes a new set with a fresh admission
			}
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
	// resolveRunnerPlacement has just read this group on GitHub, under the same grant.
	sdk, err := app.RunnerScaleSetSDK(proof)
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
