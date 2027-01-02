package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// deletion.go runs the executeProjectDeletion cron: projects past their deletion grace window get
// their cloud resources cascade-deleted, then the project doc is removed.

type deletionRetry struct {
	NextAt *time.Time `json:"nextAt,omitempty"`
	Step   int        `json:"step,omitempty"`
}

var deletionRetryDelays = [...]time.Duration{10 * time.Minute, 30 * time.Minute, time.Hour}

// errTeardownWaits marks a teardown that only waits for work that is under way and ends by itself.
var errTeardownWaits = errors.New("the deletion job looks again on its next sweep")

// deletionWaits tells an expected wait, which every sweep looks at again, from a failure, which deletionRetryDelays slow down.
func deletionWaits(err error) bool {
	return errors.Is(err, errTeardownWaits) || errors.Is(err, errRegistryDraining) || errors.Is(err, errVaultRemoving) || errors.Is(err, errNetworkBusy)
}

// deletionWaitLimit is how long after its schedule a deletion may wait in silence. A release that hangs, on a finalizer or
// a node that died, looks like one that is under way, so from then on every wait is an error with an alert.
const deletionWaitLimit = 4 * time.Hour

// ResourceDeleter cascades a project's cloud-resource deletion (per-provider delete). The
// production impl deletes each CloudResource via the cloud WriteService; tests use a fake.
// ⚠ This performs LIVE cloud DELETEs.
type ResourceDeleter interface {
	DeleteProjectResources(ctx context.Context, projectID string) error
}

// DeletionJob runs the scheduled project deletions.
type DeletionJob struct {
	repo         *Repo
	deleter      ResourceDeleter
	finalCharge  FinalCharger
	log          *slog.Logger
	now          func() time.Time
	recheckEvery time.Duration
	lease        time.Duration
}

// FinalCharger bills what a project ran up to the moment it left ENABLED (BillingStoppedAt), before its
// resources and its doc are gone: after the cascade no charge pass lists the project any more, so a
// project created and deleted between two hourly passes was never charged. The charge job implements it
// (billingjob.Service.ChargeStoppedProject). It must be safe to repeat: a failed cascade runs it again.
type FinalCharger func(ctx context.Context, p *Project) error

// SetFinalCharger wires the final charge (cmd/api, native billing only). Nil → the cascade alone.
func (j *DeletionJob) SetFinalCharger(f FinalCharger) { j.finalCharge = f }

func NewDeletionJob(repo *Repo, deleter ResourceDeleter, log *slog.Logger) *DeletionJob {
	if log == nil {
		log = slog.Default()
	}
	return &DeletionJob{repo: repo, deleter: deleter, log: log,
		now: func() time.Time { return time.Now().UTC() }, recheckEvery: 30 * time.Second, lease: deletionSweepLease}
}

// deletionsAtOnce is how many projects one sweep tears down side by side. A teardown waits for minutes, for machines to
// stop and for the site's network lock, and one after another each project would wait for all of those before it. It is safe
// on several replicas: the job's lock lets one of them sweep at a time, each project is in a sweep once, a leg touches its
// own project only, and what projects share (network applies, the firewall, a payer's bill) has locks of its own.
const deletionsAtOnce = 4

// deletionSweepLock is not the cron's own lock (executeProjectDeletion): that one ends with the run's time limit, and a
// teardown can still be finishing a network change then.
const deletionSweepLock = "project-deletion-sweep"

// deletionSweepLease is extended until the last teardown returns, also after the run was cancelled. A database that is away
// for most of it cancels the sweep with a sixth of the lease left (ShedLock.HoldWork). By then a network change has ended:
// its own lease, SDNApplyMaxFor, is much shorter. After a crash the next sweep waits this long at most.
const deletionSweepLease = 15 * time.Minute

var ErrDeletionSweepRunning = errors.New("a project deletion sweep is already running")

// ExecuteAll deletes every project past its grace window. Best-effort
// per project (a single failure doesn't abort the batch). Returns the number deleted.
func (j *DeletionJob) ExecuteAll(ctx context.Context) (int, error) {
	// A row and not a session lock: it outlives a database restart. The lease does not end with ctx, so it is held until
	// every worker has returned.
	held, release, acquired, err := lock.New(j.repo.col.DB()).HoldWork(context.WithoutCancel(ctx), deletionSweepLock, j.lease, 0)
	if err != nil {
		return 0, err
	}
	if !acquired {
		return 0, ErrDeletionSweepRunning
	}
	defer release()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(held, cancel)() // a lost lease starts nothing more and cancels what runs

	projects, err := j.repo.ScheduledForDeletion(ctx, j.now())
	if err != nil || len(projects) == 0 {
		return 0, err
	}
	done := make(chan bool, deletionsAtOnce)
	run := func(p *Project) {
		var deleted bool
		defer func() { // the scheduler's own recover does not reach this goroutine
			if r := recover(); r != nil {
				j.log.Error("project deletion: panic, retrying on the next sweep", "id", p.ID, "panic", r, "stack", string(debug.Stack()))
			}
			done <- deleted
		}()
		warn := time.AfterFunc(10*time.Minute, func() {
			j.log.Warn("project deletion: teardown still running after 10 minutes", "id", p.ID)
		})
		defer warn.Stop()
		deleted = ctx.Err() == nil && j.deleteProject(ctx, p)
	}

	// The lock keeps every other sweep out. Recheck while a teardown is running,
	// but leave every project we tried (including failures) for the next sweep.
	tick := time.NewTicker(j.recheckEvery)
	defer tick.Stop()
	tried := make(map[string]bool)
	running, deleted := 0, 0
	for {
		for running < deletionsAtOnce && len(projects) > 0 && ctx.Err() == nil {
			p := &projects[0]
			projects = projects[1:]
			if !tried[p.ID] {
				tried[p.ID] = true
				running++
				go run(p)
			}
		}
		if running == 0 {
			return deleted, err
		}
		select {
		case ok := <-done:
			running--
			if ok {
				deleted++
			}
		case <-tick.C:
			if running < deletionsAtOnce && ctx.Err() == nil {
				projects, err = j.repo.ScheduledForDeletion(ctx, j.now())
				if err != nil {
					j.log.Warn("project deletion: recheck due projects", "err", err)
				}
			}
		}
	}
}

// deleteProject claims due work, tears down what remains and removes the project only when no resources are left.
func (j *DeletionJob) deleteProject(ctx context.Context, p *Project) bool {
	if p.Status == StatusEnabled || p.Status == StatusDisabled {
		j.log.Debug("project no longer scheduled for deletion (canceled)", "id", p.ID)
		return false
	}
	if err := j.repo.checkNoMigration(ctx, p.ID); err != nil {
		j.log.Warn("project deletion: check open migrations", "id", p.ID, "err", err)
		return false
	}
	if err := j.repo.checkNoMetalLease(ctx, p.ID); err != nil {
		j.log.Warn("project deletion: check Metal hold", "id", p.ID, "err", err)
		return false
	}
	if p.Status == StatusDeleted {
		left, err := j.repo.ResourcesLeft(ctx, p.ID)
		if err != nil {
			j.log.Error("project deletion: count what the teardown left", "id", p.ID, "err", err)
			return false
		}
		if left == 0 {
			return j.removeDoc(ctx, p)
		}
		if p.DeletionRetry != nil && p.DeletionRetry.NextAt == nil {
			return false // the last attempt asked for an operator
		}
		if !p.HasServices() {
			j.recordIncomplete(ctx, p, &incompleteTeardown{left: int(left)}, errors.New("project has no provider bindings"))
			return false
		}
	}
	if p.Status == StatusDeleted || p.DeletionRetry != nil && p.DeletionRetry.NextAt != nil {
		if ok, err := j.repo.resumeDeletion(ctx, p, j.now()); err != nil || !ok {
			if err != nil {
				j.log.Error("project deletion: resume teardown", "id", p.ID, "err", err)
			}
			return false
		}
	}
	if p.Status == StatusScheduledForDeletion {
		claimed, err := j.repo.claimDeletion(ctx, p)
		if err != nil {
			j.log.Error("project deletion: mark in-progress", "id", p.ID, "err", err)
			return false
		}
		if claimed == nil {
			j.log.Info("project deletion: canceled or scheduled again during the sweep", "id", p.ID)
			return false
		}
		p = claimed
	}
	// The last interval is charged while the rows that say what ran are still there. An error keeps the
	// project for the next sweep: deleting first would lose the charge for good. A cycle that needs an
	// operator (its bill is issued already) is the one failure that cannot clear by itself, so it is
	// logged for reconciliation and the deletion goes on.
	if j.finalCharge != nil && p.DeletionRetry == nil {
		if err := j.finalCharge(ctx, p); err != nil {
			if !errors.Is(err, pricing.ErrChargeReconciliation) {
				j.log.Error("project deletion: final charge failed, retrying on the next sweep", "id", p.ID, "err", err)
				return false
			}
			j.log.Error("project deletion: the final interval could not be charged, its cycle needs reconciliation",
				"alert", "project_final_charge_unbilled", "id", p.ID, "billingStoppedAt", p.BillingStoppedAt, "err", err)
		}
	}
	if err := j.deleter.DeleteProjectResources(ctx, p.ID); err != nil {
		var incomplete *incompleteTeardown
		switch {
		case deletionWaits(err): // also after an incomplete attempt: its step stays for the next one that fails
			if at := p.ScheduledForDeletionAt; at != nil && j.now().Sub(*at) > deletionWaitLimit {
				j.log.Error("project deletion: still waits, see whether what it waits for hangs; the next sweep looks again",
					"alert", "project_deletion_incomplete", "id", p.ID, "scheduledForDeletionAt", *at, "err", err)
				return false
			}
			j.log.Info("project deletion: waits for the next sweep", "id", p.ID, "reason", err)
		case errors.As(err, &incomplete), isHeld(err), p.DeletionRetry != nil:
			j.recordIncomplete(ctx, p, incomplete, err)
		default:
			j.log.Error("project deletion: cascade cloud delete failed, retrying on the next sweep", "id", p.ID, "err", err)
		}
		return false
	}
	return j.removeDoc(ctx, p)
}

func (j *DeletionJob) recordIncomplete(ctx context.Context, p *Project, incomplete *incompleteTeardown, cause error) {
	status := StatusDeleted // manual-only remnants: teardown has already marked the project
	retry := deletionRetry{}
	if p.DeletionRetry != nil {
		retry.Step = p.DeletionRetry.Step
	}
	if incomplete == nil || incomplete.retry {
		status = StatusDeleteInProgress
		step := min(max(retry.Step, 0), len(deletionRetryDelays)-1)
		next := j.now().Add(deletionRetryDelays[step])
		retry.NextAt = &next
		retry.Step = min(step+1, len(deletionRetryDelays)-1)
	}
	ok, err := j.repo.col.SetFieldsOne(ctx, pgdoc.M{"_id": p.ID, "status": status}, pgdoc.M{"deletionRetry": retry}, nil)
	if err != nil {
		j.log.Error("project deletion: record incomplete teardown", "id", p.ID, "err", err)
		return
	}
	if !ok {
		return
	}
	// A Kubernetes error body can echo credentials. Keep the status, not the body.
	var apiErr *kamajik8s.APIError
	if errors.As(cause, &apiErr) {
		cause = fmt.Errorf("kubernetes api: %d", apiErr.Status)
	}
	attrs := []slog.Attr{slog.String("alert", "project_deletion_incomplete"), slog.String("id", p.ID), slog.Any("err", cause)}
	if incomplete != nil {
		attrs = append(attrs, slog.Int("resources", incomplete.left))
	}
	msg := "project deletion: teardown incomplete; no automatic retry, resolve the blocker and retry through the Admin API"
	if retry.NextAt != nil {
		msg = "project deletion: teardown incomplete; automatic retry scheduled"
		attrs = append(attrs, slog.Time("nextAttemptAt", *retry.NextAt))
	}
	j.log.LogAttrs(ctx, slog.LevelError, msg, attrs...)
}

func (j *DeletionJob) removeDoc(ctx context.Context, p *Project) bool {
	if err := j.repo.Delete(ctx, p.ID); err != nil {
		j.log.Error("project deletion: remove doc", "id", p.ID, "err", err)
		return false
	}
	j.log.Info("project deleted", "id", p.ID)
	return true
}
