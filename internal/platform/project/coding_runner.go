package project

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

const (
	codingLease        = time.Minute
	codingLookInterval = 10 * time.Second
)

// CodingRunner executes the durable turns of coding tasks. Other job workers do not claim this kind.
type CodingRunner struct {
	Jobs    *durablejobs.Store
	Handler *Handler
	Workers int
	Poll    time.Duration
	Log     *slog.Logger

	starting atomic.Int32 // turns whose start holds a worker
}

func (r *CodingRunner) Enabled() bool { return r.Handler.coding != nil }

// startSlot leaves one worker for looks and saves: a start can wait for its sandbox far longer than the sandbox of a turn
// that has ended lives. A single worker does both.
func (r *CodingRunner) startSlot() bool {
	if int(r.starting.Add(1)) <= max(r.Workers-1, 1) {
		return true
	}
	r.starting.Add(-1)
	return false
}

func (r *CodingRunner) Run(ctx context.Context) {
	if !r.Enabled() {
		return
	}
	log := r.Log
	if log == nil {
		log = slog.Default()
	}
	poll := r.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	var group sync.WaitGroup
	for range max(r.Workers, 1) {
		group.Go(func() {
			for ctx.Err() == nil {
				did, err := r.RunOnce(ctx)
				if err != nil && ctx.Err() == nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
					log.Warn("coding turn could not advance")
				}
				if !did || err != nil {
					select {
					case <-ctx.Done():
					case <-time.After(poll):
					}
				}
			}
		})
	}
	group.Go(func() {
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for ctx.Err() == nil {
			if err := r.sweep(ctx); err != nil && ctx.Err() == nil {
				log.Warn("coding turn sweep incomplete")
			}
			select {
			case <-ctx.Done():
			case <-tick.C:
			}
		}
	})
	group.Wait()
}

// RunOnce claims at most one turn. The job lease covers the step, not the time a command runs in the sandbox.
func (r *CodingRunner) RunOnce(ctx context.Context) (bool, error) {
	if !r.Enabled() {
		return false, nil
	}
	j, err := r.Jobs.ClaimKinds(ctx, codingLease, []string{durablejobs.CodingTurn})
	if err != nil || j == nil {
		return false, err
	}
	var p codingTurnPayload
	if err := durablejobs.DecodePayload(j.Payload, &p, 0); err != nil || p.ProjectID == "" || p.TaskID == "" || p.Turn < 1 || j.Key != codingJobKey(p.TaskID, p.Turn) {
		return true, r.Jobs.Fail(ctx, j, 0, true, "invalid_payload")
	}
	return true, durablejobs.WithLease(ctx, codingLease, func(ctx context.Context) error {
		return r.Jobs.Renew(ctx, j, codingLease)
	}, func(ctx context.Context) error {
		task, err := r.Handler.coding.store.Task(ctx, p.ProjectID, p.TaskID)
		switch {
		case errors.Is(err, coding.ErrNotFound), err == nil && task.Turn != p.Turn:
			return r.Jobs.Complete(ctx, j, nil)
		case err == nil:
			err = (&codingRun{runner: r, h: r.Handler, jobs: r.Jobs, job: j, task: task}).step(ctx)
		}
		if err == nil || ctx.Err() != nil || errors.Is(err, durablejobs.ErrLeaseLost) {
			return err
		}
		if errors.Is(err, errCodingScheduled) {
			return r.Jobs.Defer(ctx, j, codingLookInterval, "project_scheduled")
		}
		// Do not persist or log raw errors: they can come from the sandbox or the repository.
		return r.Jobs.Fail(ctx, j, codingLookInterval, false, "step_failed")
	})
}

// codingTornDown says that the sandboxes belong to the teardown of the project. A scheduled deletion can still be cancelled:
// until it begins, a worker follows the turn or waits with it (see access), and the sweep ends a turn without one.
func codingTornDown(p *Project) bool {
	return p == nil || p.Status == StatusDeleteInProgress || p.Status == StatusDeleted
}

func codingJobKey(task string, turn int) string { return task + "/" + strconv.Itoa(turn) }

const codingLiveJob = `(state='pending' OR (state='running' AND (lease_until>clock_timestamp() OR attempts<max_attempts)))`

// sweep handles turns no worker can claim (for example after the last lease expires).
func (r *CodingRunner) sweep(ctx context.Context) error {
	db := r.Handler.cloud.DB()
	return db.WithTryAdvisoryLock(ctx, "coding-turn-sweep", func(ctx context.Context) error {
		rows, err := db.Pool.Query(ctx, `SELECT t.doc->>'projectId',t.id,(t.doc->>'turn')::int FROM coding_tasks t WHERE
			CASE WHEN t.doc->>'state' IN ('queued','starting','working','saving') THEN
				(t.doc->>'deadline')::timestamptz <= clock_timestamp()-interval '10 minutes' OR
				(t.doc->>'state' IN ('queued','starting') AND (t.doc->>'updatedAt')::timestamptz <= clock_timestamp()-interval '30 minutes')
			ELSE t.doc ? 'sandboxId' END
			AND NOT EXISTS (SELECT 1 FROM durable_job WHERE kind=$1 AND key=t.id||'/'||(t.doc->>'turn') AND `+codingLiveJob+`)
			ORDER BY (t.doc->>'updatedAt')::timestamptz`, durablejobs.CodingTurn)
		if err != nil {
			return err
		}
		tasks, err := pgx.CollectRows(rows, pgx.RowToStructByPos[codingTurnPayload])
		if err != nil {
			return err
		}
		var failed error
		for _, p := range tasks {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := r.sweepTurn(ctx, p); err != nil {
				failed = err
			}
		}
		return failed
	})
}

var errCodingTurnChanged = errors.New("coding turn no longer needs this step")

func (r *CodingRunner) sweepTurn(ctx context.Context, p codingTurnPayload) error {
	h := r.Handler
	proj, err := h.svc.repo.FindByID(ctx, p.ProjectID)
	if err != nil || codingTornDown(proj) {
		return err // teardown owns the sandbox
	}
	store, db := h.coding.store, h.cloud.DB()
	t, err := store.Change(ctx, p.ProjectID, p.TaskID, func(ctx context.Context, t *coding.Task) error {
		if t.Turn != p.Turn {
			return errCodingTurnChanged
		}
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM durable_job WHERE kind=$1 AND key=$2 AND `+codingLiveJob+`)`,
			durablejobs.CodingTurn, codingJobKey(t.ID, t.Turn)).Scan(&live); err != nil {
			return err
		}
		if live {
			return errCodingTurnChanged
		}
		if t.Unfinished() {
			pastDeadline := t.Deadline != nil && time.Since(*t.Deadline) >= 10*time.Minute
			abandonedStart := (t.State == coding.Queued || t.State == coding.Starting) && time.Since(t.UpdatedAt) >= 30*time.Minute
			if !pastDeadline && !abandonedStart {
				return errCodingTurnChanged
			}
			t.State, t.Reason, t.PollFailedAt = coding.Failed, "interrupted", nil
		}
		return nil
	})
	if errors.Is(err, errCodingTurnChanged) || errors.Is(err, coding.ErrNotFound) {
		return nil
	}
	if err != nil || t.SandboxID == "" {
		return err
	}
	if err := h.deleteCodingSandbox(ctx, proj, t); err != nil {
		return err
	}
	_, err = store.Change(ctx, p.ProjectID, p.TaskID, func(_ context.Context, cur *coding.Task) error {
		if cur.Turn != t.Turn || cur.SandboxID != t.SandboxID {
			return errCodingTurnChanged
		}
		cur.SandboxID = ""
		return nil
	})
	return err
}
