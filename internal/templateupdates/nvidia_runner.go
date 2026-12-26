package templateupdates

// nvidia_runner.go: the runner of templateupdate.nvidia/v1 jobs: the lease renewal, fencing, terminal cleanup and dead-job
// pass of the other template jobs. It is a runner of its own because one of its jobs takes many minutes, which an import, or
// the platform run that waits for it, would otherwise wait too.

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

// NvidiaExecutorFactory builds an executor for a payload at run time (PVE access only).
type NvidiaExecutorFactory func(ctx context.Context, p NvidiaPayload) (*NvidiaExecutor, error)

// NvidiaRunner claims only TemplateUpdateNvidia jobs, one at a time.
type NvidiaRunner struct {
	Store    JobStore
	Receipts NvidiaStore
	Build    NvidiaExecutorFactory
	// Lock is the smoke tests' per provider: a job boots its VMs on the same network. A busy one defers the job without
	// spending an attempt.
	Lock  func(ctx context.Context, key string) (release func(), acquired bool, err error)
	Lease time.Duration
	Poll  time.Duration
	Log   *slog.Logger
	// Timeout bounds one acquisition (default 3h).
	Timeout time.Duration
	// Dead / ClaimDead: the dead-job cleanup pass, as Runner's.
	Dead      func(ctx context.Context) ([]string, error)
	ClaimDead func(ctx context.Context, id string, ttl time.Duration) (*durablejobs.Job, error)
	// Follow queues what a newer plain image asks for (Service.FollowNvidia), at most every FollowEvery (default 5m).
	Follow      func(ctx context.Context) error
	FollowEvery time.Duration
	lastFollow  time.Time
	// OnFinish receives a job's final receipt (cmd/api: the audit row, since a follow-up run has no request).
	OnFinish func(rec NvidiaReceipt)
}

// Run polls until ctx ends.
func (r *NvidiaRunner) Run(ctx context.Context) {
	if r.Log == nil {
		r.Log = slog.Default()
	}
	if r.Poll <= 0 {
		r.Poll = 5 * time.Second
	}
	for ctx.Err() == nil {
		did, err := r.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			r.Log.Warn("driver image runner", "err", err)
		}
		pause := r.Poll
		if did {
			// A smoke test that found the lock busy looks again after smokeLockRetry. Without this a row of driver images
			// would keep it from the lock for hours.
			pause += smokeLockRetry
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// RunOnce claims and runs at most one job; did reports whether one was claimed.
func (r *NvidiaRunner) RunOnce(ctx context.Context) (did bool, err error) {
	if r.Log == nil {
		r.Log = slog.Default()
	}
	if r.Lease <= 0 {
		r.Lease = time.Minute
	}
	every := r.FollowEvery
	if every <= 0 {
		every = 5 * time.Minute
	}
	if r.Follow != nil && time.Since(r.lastFollow) >= every {
		r.lastFollow = time.Now()
		if err := r.Follow(ctx); err != nil && ctx.Err() == nil {
			r.Log.Warn("driver images: looking for newer plain images failed; the next look tries again", "err", err)
		}
	}
	j, err := r.Store.ClaimKinds(ctx, r.Lease, []string{durablejobs.TemplateUpdateNvidia})
	if err != nil {
		return false, err
	}
	if j == nil {
		return r.cleanupDead(ctx)
	}
	if r.perform(ctx, j) {
		// The VM in its way may be a dead job's. With more jobs in the row there is always one to claim, so not at the next look.
		_, err = r.cleanupDead(ctx)
	}
	return true, err
}

// perform runs one acquisition. waits: the VM of another job has the smoke-test address.
func (r *NvidiaRunner) perform(parent context.Context, j *durablejobs.Job) (waits bool) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Hour
	}
	work, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	isLost, stopHB := heartbeat(r.Store, r.Lease, work, cancel, j)
	defer stopHB()
	fence := &jobFence{store: r.Store, job: j, lost: isLost}
	p, err := DecodeNvidiaPayload(j.Payload)
	if err != nil {
		r.terminal(parent, j, fence, nil, p, &Permanent{Code: SmokeInvalidPayload, Message: "the job payload failed validation"})
		return false
	}
	var x *NvidiaExecutor
	if r.Lock != nil {
		release, ok, lerr := r.Lock(work, p.LockKey())
		if lerr != nil || !ok {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
			defer cancel()
			if !isLost() {
				_ = r.Store.Defer(ctx, j, smokeLockRetry, "smoke_lock_busy")
			}
			return false
		}
		defer release()
	}
	if x, err = r.Build(work, p); err == nil {
		x.Lock = r.Lock
		err = x.Run(work, j.ID, p, fence)
	}
	var perm *Permanent
	switch {
	case errors.Is(err, ErrStopped) || isLost():
		r.Log.Warn("driver image: lease lost; stopped", "job", j.ID, "epoch", j.Epoch)
	case err == nil:
		r.succeed(parent, j)
	case errors.Is(err, errAddressTaken):
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
		defer cancel()
		r.Log.Info("driver image: waits", "job", j.ID, "why", err)
		_ = r.Store.Defer(ctx, j, smokeLockRetry, "smoke_address_taken")
		return true
	case errors.As(err, &perm):
		r.terminal(parent, j, fence, x, p, perm)
	case j.Attempts >= j.MaxAttempts:
		r.Log.Warn("driver image: the last attempt failed", "job", j.ID, "err", err)
		r.terminal(parent, j, fence, x, p, &Permanent{Code: SmokeAttemptsExhausted, Message: "the image could not be made on any attempt (the provider did not answer, or a step took too long); the API log has the cause"})
	default:
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
		defer cancel()
		if err := r.Store.Fail(ctx, j, durablejobs.Backoff(j.Attempts)+30*time.Second, false, "retryable"); err != nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
			r.Log.Warn("driver image: retry scheduling failed", "job", j.ID, "err", err)
		}
		r.Log.Warn("driver image attempt failed; will retry", "job", j.ID, "attempt", j.Attempts, "err", err)
	}
	return false
}

func (r *NvidiaRunner) succeed(parent context.Context, j *durablejobs.Job) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
	defer cancel()
	var rec *NvidiaReceipt
	err := r.Store.Complete(ctx, j, func(tc context.Context) (err error) {
		if rec, err = r.Receipts.LoadNvidia(tc, j.ID); err != nil || rec == nil {
			return errors.Join(errors.New("receipt missing"), err)
		}
		rec.Step, rec.Epoch, rec.UpdatedAt = NvidiaSucceeded, j.Epoch, time.Now().UTC()
		return r.Receipts.SaveNvidia(tc, rec)
	})
	if err != nil {
		if !errors.Is(err, durablejobs.ErrLeaseLost) {
			r.Log.Warn("driver image: complete failed", "job", j.ID, "err", err)
		}
		return
	}
	r.finished(rec)
}

func (r *NvidiaRunner) finished(rec *NvidiaReceipt) {
	if rec != nil && r.OnFinish != nil {
		r.OnFinish(*rec)
	}
}

// terminal records the failure (fenced), removes what the job left, then marks the job dead. A lost fence skips the rest:
// another acquisition owns the job.
func (r *NvidiaRunner) terminal(parent context.Context, j *durablejobs.Job, fence *jobFence, x *NvidiaExecutor, p NvidiaPayload, perm *Permanent) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Minute)
	defer cancel()
	var rec *NvidiaReceipt
	if err := fence.Checkpoint(ctx, func(tc context.Context) (err error) {
		if rec, err = r.Receipts.LoadNvidia(tc, j.ID); err != nil || rec == nil {
			return err
		}
		if !rec.done() { // else only what comes after the publish failed
			rec.Step, rec.Code, rec.Message = NvidiaFailed, perm.Code, perm.Message
		}
		rec.Epoch, rec.UpdatedAt = j.Epoch, time.Now().UTC()
		return r.Receipts.SaveNvidia(tc, rec)
	}); err != nil {
		return
	}
	code := perm.Code
	if x != nil && rec != nil {
		if stopped := !r.clean(ctx, fence, x, j.ID, p, rec); stopped {
			return
		}
		if !rec.Cleaned {
			code = "cleanup_pending" // the dead-job pass goes on with it
		}
	}
	if err := r.Store.Fail(ctx, j, 0, true, code); err != nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
		r.Log.Warn("driver image: dead-letter failed", "job", j.ID, "err", err)
	}
	r.Log.Warn("driver image job ended", "job", j.ID, "code", perm.Code, "message", perm.Message)
	r.finished(rec)
}

// clean runs Cleanup and saves what it found: false when the fence was lost.
func (r *NvidiaRunner) clean(ctx context.Context, fence *jobFence, x *NvidiaExecutor, id string, p NvidiaPayload, rec *NvidiaReceipt) bool {
	warns := x.Cleanup(ctx, fence, id, p, rec)
	if stopped(warns) {
		return false
	}
	return fence.Checkpoint(ctx, func(tc context.Context) error {
		rec.Warnings, rec.Cleaned, rec.UpdatedAt = mergeWarnings(rec.Warnings, warns), len(warns) == 0, time.Now().UTC()
		if rec.Step == NvidiaPublished { // the write that publishes had landed
			rec.Step = NvidiaSucceeded
		}
		return r.Receipts.SaveNvidia(tc, rec)
	}) == nil
}

// cleanupDead is Runner.cleanupDead for these jobs: a job can die with its last lease, without any cleanup.
func (r *NvidiaRunner) cleanupDead(ctx context.Context) (bool, error) {
	if r.Dead == nil || r.ClaimDead == nil {
		return false, nil
	}
	ids, err := r.Dead(ctx)
	if err != nil || len(ids) == 0 {
		return false, err
	}
	j, err := r.ClaimDead(ctx, ids[0], r.Lease)
	if err != nil || j == nil {
		return false, err
	}
	work, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	isLost, stopHB := heartbeat(r.Store, r.Lease, work, cancel, j)
	defer stopHB()
	fence := &jobFence{store: r.Store, job: j, lost: isLost}
	end := func(code string) { _ = r.Store.Fail(context.WithoutCancel(work), j, 0, true, code) }
	p, perr := DecodeNvidiaPayload(j.Payload)
	rec, err := r.Receipts.LoadNvidia(work, j.ID)
	if err != nil {
		end("cleanup_pending")
		return false, nil
	}
	if rec == nil {
		end("cleaned_up")
		return false, nil
	}
	before := rec.Step
	if !rec.done() && before != NvidiaFailed {
		rec.Step, rec.Code, rec.Message = NvidiaFailed, SmokeJobDead, "The job ended without a result. What it had made was removed; add the driver again"
	}
	x, err := r.Build(work, p)
	var perm *Permanent
	switch {
	case perr != nil, errors.As(err, &perm):
		// Nothing is left that could be asked: said once, and never tried again.
		why := "its payload is not readable"
		if perr == nil {
			why = perm.Message
		}
		if fence.Checkpoint(work, func(tc context.Context) error {
			rec.Warnings, rec.Cleaned, rec.UpdatedAt = mergeWarnings(rec.Warnings, []string{"nothing could be cleaned up (" + why + "): remove a leftover pc-tu-smoke- VM or template by hand"}), true, time.Now().UTC()
			return r.Receipts.SaveNvidia(tc, rec)
		}) != nil {
			return false, nil
		}
	case err != nil:
		end("cleanup_pending")
		return false, nil
	default:
		if !r.clean(work, fence, x, j.ID, p, rec) || isLost() {
			return false, nil
		}
		if !rec.Cleaned {
			end("cleanup_pending")
			return false, nil
		}
	}
	end("cleaned_up")
	r.Log.Warn("driver image: cleaned up after a dead job", "job", j.ID)
	if rec.Step != before { // else its end was told already
		r.finished(rec)
	}
	return true, nil
}
