package project

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// AppRunner advances work submitted by the app API, independently of maintenance.
type AppRunner struct {
	Jobs        *durablejobs.Store
	Handler     *Handler
	Workers     int
	Poll, Lease time.Duration
	Log         *slog.Logger
}

func (r *AppRunner) Run(ctx context.Context) {
	var workers sync.WaitGroup
	work := func(interval time.Duration, once func(context.Context) (bool, error)) {
		workers.Go(func() {
			for ctx.Err() == nil {
				did, err := once(ctx)
				if err != nil && ctx.Err() == nil {
					cmp.Or(r.Log, slog.Default()).Warn("app runner could not advance a job")
				}
				if did && err == nil {
					continue
				}
				t := time.NewTimer(interval)
				select {
				case <-ctx.Done():
					t.Stop()
				case <-t.C:
				}
			}
		})
	}
	work(time.Minute, r.maintain)
	for range r.Workers {
		work(r.Poll, r.RunOnce)
	}
	workers.Wait()
}

func (r *AppRunner) RunOnce(ctx context.Context) (bool, error) {
	j, err := r.Jobs.ClaimKinds(ctx, r.Lease, []string{durablejobs.AppRun})
	if err != nil || j == nil {
		return false, err
	}
	return true, r.run(ctx, j, false)
}

// maintain ends the dead jobs first, then makes the passes of the apps.
func (r *AppRunner) maintain(ctx context.Context) (bool, error) {
	did, err := r.CleanupDead(ctx)
	if did && err == nil {
		return true, nil // there may be another
	}
	for _, pass := range r.Handler.appPasses {
		pass(ctx)
	}
	return false, err
}

// CleanupDead finishes one exhausted acquisition. Busy apps and held projects
// keep their dead job for a later pass rather than resuming it as ordinary work.
func (r *AppRunner) CleanupDead(ctx context.Context) (bool, error) {
	var id string
	err := r.Handler.appInstances.DB().Pool.QueryRow(ctx, `SELECT id::text FROM durable_job
		WHERE kind=$1 AND state='dead' AND next_at<=clock_timestamp()
		ORDER BY finished_at LIMIT 1`, durablejobs.AppRun).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	j, err := r.Jobs.ClaimDead(ctx, id, r.Lease)
	if err != nil || j == nil {
		return false, err
	}
	return true, r.run(ctx, j, true)
}

func (r *AppRunner) run(ctx context.Context, j *durablejobs.Job, dead bool) error {
	return durablejobs.WithLease(ctx, r.Lease, func(ctx context.Context) error {
		return r.Jobs.Renew(ctx, j, r.Lease)
	}, func(ctx context.Context) error {
		return r.Handler.runApp(ctx, r.Jobs, j, dead)
	})
}

type appWork struct {
	*Handler
	jobs *durablejobs.Store
	job  *durablejobs.Job
	in   appInstance
	row  *cloud.CloudResource
	app  *appRow
	proj *Project
	es   *externalservice.ExternalService
	ps   *pve.Service
	b    *apps.Bundle
}

const (
	appOperatorSays = "An operator has to look at this server. Contact support."
	appReadySays    = "The app is ready. Check its DNS tasks if a name does not work yet."
)

var errAppFirewall = errors.New("the app location's firewall is not enforcing")

func (h *Handler) runApp(ctx context.Context, jobs *durablejobs.Store, j *durablejobs.Job, dead bool) error {
	id, runID, _ := strings.Cut(j.Key, "/")
	deferJob := func(ctx context.Context, delay time.Duration, code string) error {
		if dead {
			return jobs.Fail(ctx, j, max(delay, time.Minute), true, code)
		}
		return jobs.Defer(ctx, j, delay, code)
	}
	work, release, held, err := h.appLock(ctx, id, 0)
	if err != nil {
		return err
	}
	if !held {
		return deferJob(ctx, 10*time.Second, "app_busy")
	}
	defer release()
	ctx = work

	w := appWork{Handler: h, jobs: jobs, job: j}
	found, err := h.appInstances.Get(ctx, id, &w.in)
	if err != nil {
		return err
	}
	if !found || w.in.Run.JobID != j.ID || w.in.Run.ID != runID {
		return jobs.Complete(ctx, j, nil)
	}
	w.row, err = h.cloud.FindByID(ctx, w.in.RowID)
	if err != nil {
		return err
	}
	if w.row == nil {
		return jobs.Complete(ctx, j, nil)
	}
	w.app, err = appOfRow(w.row)
	if err != nil || w.app.ID != id || !resourceOwnedBy(w.row, w.in.ProjectID) || w.row.ServiceID != w.in.ServiceID {
		return cloud.ErrRowGone
	}
	if w.app.Status == "DELETING" {
		return jobs.Complete(ctx, j, nil)
	}
	w.in.Opened = w.in.Opened || w.app.Installed // installed before opened was recorded
	w.proj, err = h.svc.repo.FindByID(ctx, w.in.ProjectID)
	if err != nil {
		return err
	}
	if w.proj == nil || w.proj.Status == StatusDeleteInProgress || w.proj.Status == StatusDeleted {
		return jobs.Complete(ctx, j, nil)
	}

	run := &w.in.Run
	phase, ok := appPhases[run.Phase]
	now := time.Now().UTC()
	if !run.BusyAt.IsZero() {
		wait := min(max(now.Sub(run.BusyAt), 0), appBusyLimit-run.BusyFor)
		run.Since, run.BusyFor, run.BusyAt = run.Since.Add(wait), run.BusyFor+wait, time.Time{}
		if err := w.checkpoint(ctx); err != nil {
			return err
		}
	}
	suspended := w.proj.Status == StatusDisabled || w.proj.Status == StatusScheduledForDeletion
	var guests []appRole // the servers that this step works on
	switch {
	case run.Phase == "rules" || run.Phase == "open":
		guests = w.app.Roles
	case phase.provider && run.Phase != "server" && run.Role >= 0 && run.Role < len(w.app.Roles):
		guests = w.app.Roles[run.Role : run.Role+1]
	}
	for _, role := range guests {
		if suspended {
			break
		}
		server, err := h.cloud.FindByID(ctx, role.ServerRowID)
		if err != nil {
			return err
		}
		// A failed resume leaves the mark until the retry. A stale mark must not hide a lost or replaced VM.
		if role.matchesServer(server, w.proj.ID, w.in.ServiceID) && server.PausedBySuspension && w.proj.HasService(w.in.ServiceID) {
			suspended = true
			if w.provider(ctx) == nil {
				check := pve.WithServerIdentity(h.bindServer(ctx, w.proj, role.ServerID), role.UUID)
				vm, err := w.ps.ResolveVM(check, w.proj.ID, role.ServerID)
				suspended = vm != nil || err != nil && !errors.Is(err, pve.ErrOtherVM) && !errors.Is(err, pve.ErrNotInProject)
			}
		}
	}
	if suspended {
		if run.HeldAt.IsZero() {
			run.HeldAt = now
			if err := w.checkpoint(ctx); err != nil {
				return err
			}
		}
		return deferJob(ctx, 10*time.Minute, "app_project_held")
	}
	if !run.HeldAt.IsZero() {
		run.Since = run.Since.Add(max(now.Sub(run.HeldAt), 0))
		run.HeldAt = time.Time{}
		run.RetryTimeout = run.RetryTimeout || run.Phase == "apply" && run.Attempt > 0 && run.ApplyExit == nil
		if err := w.checkpoint(ctx); err != nil {
			return err
		}
		// Let a terminal cleanup and other effects begin on a fresh claim.
		return deferJob(ctx, 0, "app_resumed")
	}
	if !ok {
		return w.end(ctx, "The app has an unknown step. Contact support.")
	}
	if dead {
		return w.end(ctx, phase.failure)
	}
	if run.Phase == "done" {
		return w.end(ctx, "")
	}
	if !w.proj.HasService(w.in.ServiceID) {
		return w.end(ctx, phase.failure)
	}
	w.b, err = h.appBundle(ctx, &w.in)
	if err != nil {
		if now.Sub(run.Since) >= phase.limit {
			return w.end(ctx, phase.failure)
		}
		return w.stepError(ctx, err, phase)
	}
	if run.Role < 0 || run.Role >= len(w.app.Roles) || len(w.app.Roles) != len(w.b.Manifest.Roles) ||
		w.app.Roles[run.Role].Name != w.b.Manifest.Roles[run.Role].Name {
		return w.end(ctx, appOperatorSays)
	}
	if phase.provider {
		err = w.provider(ctx)
	}
	applying := run.Phase == "apply" && run.ApplyExit == nil
	limit := phase.limit
	if applying {
		limit = w.applyTimeout()
	}
	timedOut := now.Sub(run.Since) >= limit
	if timedOut && (!applying || run.Attempt == 0 || run.BootID == "") {
		// The deadline may have passed between polls. Check for a lock without starting work past it.
		for _, role := range guests {
			if err != nil || run.BusyFor >= appBusyLimit {
				break
			}
			err = w.roleVM(ctx, role, func(ctx context.Context, g pve.AppGuest) error {
				vm, err := w.ps.ResolveVM(ctx, g.ProjectID, g.ServerID)
				if err == nil && vm != nil && vm.Lock != "" {
					return pve.ErrAppGuestLocked
				}
				return err
			})
		}
		if !appServerBusy(err) {
			if applying {
				return w.recordApply(ctx, pve.AppResult{Exit: 124})
			}
			return w.end(ctx, phase.failure)
		}
	} else if err == nil {
		err = phase.step(&w, ctx)
	}
	if err == nil {
		return nil
	}
	if appServerBusy(err) && run.BusyFor < appBusyLimit {
		// Leave one poll to read the actual result after a lock first seen at the deadline.
		run.BusyAt = now
		if timedOut {
			run.BusyAt = run.Since.Add(limit - 30*time.Second)
		}
		if err := w.checkpoint(ctx); err != nil {
			return err
		}
		return w.pause(ctx, 30*time.Second, "app_server_busy")
	}
	if run.ApplyExit == nil && applying && (timedOut || run.Attempt > 0 && errors.Is(err, pve.ErrOtherVM)) &&
		ctx.Err() == nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
		// Remove one-time values even if an ended attempt cannot be read back.
		return w.recordApply(ctx, pve.AppResult{Exit: 124})
	}
	return w.stepError(ctx, err, phase)
}

func (w *appWork) provider(ctx context.Context) error {
	var err error
	w.es, err = w.esSvc.Get(ctx, w.in.ServiceID)
	if err != nil {
		return err
	}
	w.ps, err = w.pveFor(w.es)
	if w.ps == nil && err == nil {
		return errLocationOff
	}
	return err
}

const appBusyLimit = 2 * time.Hour // one backup, including the wait for the node's backup lock

func appServerBusy(err error) bool {
	return errors.Is(err, errServerActionBusy) || errors.Is(err, pve.ErrAppGuestLocked)
}

type appPhase struct {
	step     func(*appWork, context.Context) error
	limit    time.Duration
	failure  string
	provider bool
}

var appPhases = map[string]appPhase{
	"server":      {(*appWork).server, 2 * time.Hour, appServerFailure, true},
	"rules":       {(*appWork).rules, 30 * time.Minute, "The app's firewall could not be set up. Ask the operator to check it and try again.", true},
	"boot":        {(*appWork).boot, 30 * time.Minute, "A server did not finish starting. Check the server and try again.", true},
	"address":     {(*appWork).address, 20 * time.Minute, "The app's public address could not be set up. Check the network and try again.", true},
	"name":        {(*appWork).name, time.Hour, "The cloud name could not be set up. Ask the operator to check DNS and try again.", false},
	"certificate": {(*appWork).certificate, 7 * 24 * time.Hour, "The certificate was not issued. Check its DNS tasks and try again.", false},
	"apply":       {(*appWork).apply, 10 * time.Minute, "The app could not be installed. Check its installation log and try again.", true},
	"health":      {(*appWork).health, 10 * time.Minute, "The app did not pass its health check. Check its server and try again.", true},
	"open":        {(*appWork).rules, 10 * time.Minute, "The app's ports could not be opened. Ask the operator to check the firewall and try again.", true},
	"dns":         {(*appWork).dns, 10 * time.Minute, "The app's DNS records could not be saved. Check DNS and try again.", false},
	"done":        {nil, 0, "The app run did not finish. Try again.", false},
}

func (w *appWork) stepError(ctx context.Context, err error, phase appPhase) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, durablejobs.ErrLeaseLost) {
		return err
	}
	if (errors.Is(err, pve.ErrOtherVM) || errors.Is(err, pve.ErrNotInProject)) && w.vpnGone(ctx) {
		return w.end(ctx, vpnGone)
	}
	if errors.Is(err, pve.ErrOtherVM) {
		return w.end(ctx, appOperatorSays)
	}
	var conflict errMailName
	if errors.As(err, &conflict) {
		w.app.Todo = nil // discard even the earlier preview if the name changed hands
		return w.end(ctx, conflict.Error())
	}
	code := "app_step_retry"
	// Provider and guest errors can contain secrets. Log a fixed reason, not their text.
	switch {
	case errors.Is(err, errAppFirewall):
		code = "app_firewall_wait"
	case errors.Is(err, pve.ErrAppNetworks):
		code = "app_invalid_blocked_networks"
	}
	slog.Warn("app step will retry", "app", w.app.ID, "phase", w.app.Step, "reason", code)
	return w.pause(ctx, 30*time.Second, code)
}

func (w *appWork) save(tc context.Context, change func(context.Context) error) error {
	var cur appInstance
	found, err := w.appInstances.GetForUpdate(tc, w.in.ID, &cur)
	if err != nil {
		return err
	}
	if !found || cur.Run.JobID != w.job.ID || cur.RowID != w.row.ID || cur.ProjectID != w.proj.ID || cur.ServiceID != w.row.ServiceID {
		return durablejobs.ErrLeaseLost
	}
	row, err := w.cloud.FindByID(tc, w.row.ID)
	if err != nil {
		return err
	}
	a, err := appOfRow(row)
	if err != nil || a.Status == "DELETING" || a.ID != cur.ID || row.ProjectID != cur.ProjectID || row.ServiceID != cur.ServiceID {
		return durablejobs.ErrLeaseLost
	}
	if change != nil {
		if err := change(tc); err != nil {
			return err
		}
	}
	if _, err := w.appInstances.Replace(tc, cur.ID, &w.in); err != nil {
		return err
	}
	return w.appSave(tc, row, w.app)
}

func (w *appWork) checkpoint(ctx context.Context) error {
	return w.jobs.Checkpoint(ctx, w.job, func(tc context.Context) error { return w.save(tc, nil) })
}

func (w *appWork) pause(ctx context.Context, delay time.Duration, code string) error {
	return w.jobs.Defer(ctx, w.job, delay, code)
}

func (w *appWork) saved(ctx context.Context, delay time.Duration) error {
	if err := w.checkpoint(ctx); err != nil {
		return err
	}
	return w.pause(ctx, delay, "app_pending")
}

func (w *appWork) phase(next string, role int) {
	run := &w.in.Run
	run.Phase, run.Role, run.Since = next, role, time.Now().UTC()
	run.BootID, run.Attempt, run.TLSFile, run.ApplyExit, run.RetryTimeout = "", 0, "", nil, false
	w.app.Step, w.app.Message = next, ""
	w.app.Status = "INSTALLING"
	if w.app.Installed {
		w.app.Status = "UPDATING"
	}
}

func (w *appWork) nextRole(ctx context.Context, next string) error {
	if i := w.in.Run.Role + 1; i < len(w.app.Roles) {
		since := w.in.Run.Since
		w.phase(w.in.Run.Phase, i)
		w.in.Run.Since = since
	} else {
		w.phase(next, 0)
	}
	return w.saved(ctx, 0)
}

func (in *appInstance) actor() *user.User {
	return &user.User{Sub: in.By, FirstName: in.ByName, ServiceAccount: in.ByServiceAccount, Credential: in.Credential}
}

func (in *appInstance) runEvent(p *Project, row *cloud.CloudResource) audit.AuditEvent {
	action := "CLOUD_RESOURCE_CREATE"
	if in.Run.Action != "" {
		action = "CLOUD_RESOURCE_ACTION"
	}
	ev := newCloudResourceEvent(in.actor(), p, action, in.Run.Action, row)
	if in.Run.Action == vpnNetworksAction {
		system := audit.SystemEvent()
		ev.Actor, ev.RequestInterface = system.Actor, system.RequestInterface
	}
	ev.ResourceMetadata["jobId"] = in.Run.JobID
	if len(in.Run.Fields) > 0 {
		ev.ResourceMetadata["fields"] = in.Run.Fields
	}
	return ev
}

func (w *appWork) end(ctx context.Context, fault string) error {
	ev := w.in.runEvent(w.proj, w.row)
	w.in.Run.JobID, w.in.Run.VPN = "", nil
	if fault == "" {
		w.in.Applied = nil
		w.app.Status, w.app.Step, w.app.Message, w.app.Installed = "RUNNING", "", appReadySays, true
	} else {
		if w.app.Installed && fault != vpnGone {
			fault += " The app may still run with its old settings."
		}
		w.app.Status, w.app.Message = "FAILED", fault
	}
	return w.jobs.Complete(ctx, w.job, func(tc context.Context) error {
		if err := w.save(tc, nil); err != nil {
			return err
		}
		if w.audit == nil {
			return nil
		}
		if fault != "" {
			ev.Outcome, ev.ErrorMessage = audit.OutcomeFailure, fault
		}
		return w.audit.Log(tc, ev)
	})
}
