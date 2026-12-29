package templateupdates

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// JobStore is the subset of *durablejobs.Store the runner uses (a fake in unit tests).
type JobStore interface {
	ClaimKinds(ctx context.Context, ttl time.Duration, kinds []string) (*durablejobs.Job, error)
	Renew(ctx context.Context, j *durablejobs.Job, ttl time.Duration) error
	Checkpoint(ctx context.Context, j *durablejobs.Job, fn func(context.Context) error) error
	Complete(ctx context.Context, j *durablejobs.Job, fn func(context.Context) error) error
	Fail(ctx context.Context, j *durablejobs.Job, delay time.Duration, permanent bool, code string) error
	Defer(ctx context.Context, j *durablejobs.Job, delay time.Duration, code string) error
}

// jobFence binds a Checkpoint to one acquisition.
type jobFence struct {
	store JobStore
	job   *durablejobs.Job
	lost  func() bool
}

func (f *jobFence) Epoch() int64 { return f.job.Epoch }
func (f *jobFence) Checkpoint(ctx context.Context, fn func(context.Context) error) error {
	if f.lost() {
		return durablejobs.ErrLeaseLost
	}
	return f.store.Checkpoint(ctx, f.job, fn)
}

// A newer worker must see the original receipts. Write a failure only if the
// payload is broken or the wait has expired.
func (f *jobFence) payloadFailure(parent context.Context, log *slog.Logger, err error) *Permanent {
	code, delay := f.job.PayloadFailure(err, log)
	if delay > 0 {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
		defer cancel()
		if err := f.store.Defer(ctx, f.job, delay, code); err != nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
			log.Warn("template job deferral failed", "job", f.job.ID)
		}
		return nil
	}
	if code == durablejobs.PayloadTimeout {
		return &Permanent{Code: code, Message: "the job still needs a newer worker after 24 hours"}
	}
	return &Permanent{Code: code, Message: "the job payload failed validation"}
}

// ExecutorFactory builds the executor for a payload at run time: the provider's PVE client and a
// GitHub client from the CURRENT integration token (tokens never enter payloads or receipts).
type ExecutorFactory func(ctx context.Context, p VMPayload) (*Executor, error)

// Runner claims only TemplateUpdateVM jobs, one at a time, renewing the lease while the
// executor runs. Losing the lease cancels the executor's context and every further step is
// refused by the fence.
type Runner struct {
	Store    JobStore
	Receipts Receipts
	Build    ExecutorFactory
	Lease    time.Duration
	Poll     time.Duration
	Log      *slog.Logger
	// Timeout bounds one acquisition's work (default 2h); must exceed one upload+import.
	Timeout time.Duration
	// UploadLock, when set, serializes uploads per (service, node, import storage) across API
	// replicas (cmd/api: a PostgreSQL session advisory lock). It is handed to every executor; a busy
	// lock makes the attempt retry later.
	UploadLock func(ctx context.Context, key string) (release func(), acquired bool, err error)
	// Dead lists dead template-update jobs whose receipt has not been cleaned up yet; with
	// ClaimDead it lets the runner clean up after jobs that died without running their cleanup
	// (e.g. the last attempt's lease expired). Optional.
	Dead      func(ctx context.Context) ([]string, error)
	ClaimDead func(ctx context.Context, id string, ttl time.Duration) (*durablejobs.Job, error)
	// BuildCleanup builds an executor for cleanup only (PVE access, no GitHub client): cleanup must
	// not depend on the GitHub integration. nil = Build.
	BuildCleanup ExecutorFactory

	// ── smoke tests (smoke.go; nil BuildSmoke = smoke jobs are not claimed) ──
	Smokes     SmokeStore
	BuildSmoke SmokeExecutorFactory
	// SmokeLock serializes smoke tests per provider across replicas (one test VM at a time on a
	// provider's smoke network). A busy lock defers the job without spending an attempt.
	SmokeLock func(ctx context.Context, key string) (release func(), acquired bool, err error)
	// DeadSmoke lists dead smoke jobs whose test VM may be left (cleaned like dead imports).
	DeadSmoke func(ctx context.Context) ([]string, error)
	// SmokeTimeout bounds one smoke acquisition (default 1h).
	SmokeTimeout time.Duration
	// OnImported runs after an import job succeeded (cmd/api: enqueue its automatic smoke test).
	// Best effort, outside the job's transaction: a failure never fails the import.
	OnImported func(ctx context.Context, importID string)
}

// SmokeExecutorFactory builds a smoke executor for a payload at run time (PVE access only).
type SmokeExecutorFactory func(ctx context.Context, p SmokePayload) (*SmokeExecutor, error)

// Run polls until ctx ends.
func (r *Runner) Run(ctx context.Context) {
	if r.Log == nil {
		r.Log = slog.Default()
	}
	if r.Poll <= 0 {
		r.Poll = 5 * time.Second
	}
	for ctx.Err() == nil {
		did, err := r.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			r.Log.Warn("template update runner", "err", err)
		}
		if did {
			continue
		}
		t := time.NewTimer(r.Poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// RunOnce claims and runs at most one job; did reports whether a job was claimed.
func (r *Runner) RunOnce(ctx context.Context) (did bool, err error) {
	if r.Log == nil {
		r.Log = slog.Default()
	}
	if r.Lease <= 0 {
		r.Lease = time.Minute
	}
	kinds := []string{durablejobs.TemplateUpdateVM}
	if r.BuildSmoke != nil && r.Smokes != nil {
		kinds = append(kinds, durablejobs.TemplateUpdateSmoke)
	}
	j, err := r.Store.ClaimKinds(ctx, r.Lease, kinds)
	if err != nil {
		return false, err
	}
	if j == nil {
		did, err := r.cleanupDead(ctx)
		if did || err != nil || r.BuildSmoke == nil || r.Smokes == nil {
			return did, err
		}
		return r.cleanupDeadSmoke(ctx)
	}
	if j.Kind == durablejobs.TemplateUpdateSmoke {
		r.performSmoke(ctx, j)
		return true, nil
	}
	r.perform(ctx, j)
	return true, nil
}

func (r *Runner) perform(parent context.Context, j *durablejobs.Job) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Hour
	}
	work, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	isLost, stopHB := r.heartbeat(work, cancel, j)
	defer stopHB()

	fence := &jobFence{store: r.Store, job: j, lost: isLost}
	p, err := DecodeVMPayload(j.Payload)
	if err != nil {
		if perm := fence.payloadFailure(parent, r.Log, err); perm != nil {
			r.terminal(parent, j, fence, nil, VMPayload{}, perm)
		}
		return
	}
	x, err := r.Build(work, p)
	if err == nil && r.UploadLock != nil {
		x.UploadLock = func(ctx context.Context) (func(), error) {
			release, ok, err := r.UploadLock(ctx, p.UploadLockKey())
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errors.New("another upload to this import storage is running; retrying later")
			}
			return release, nil
		}
	}
	if err != nil {
		var perm *Permanent
		if errors.As(err, &perm) {
			r.terminal(parent, j, fence, nil, p, perm)
			return
		}
		if j.Attempts >= j.MaxAttempts {
			r.terminal(parent, j, fence, nil, p, &Permanent{Code: "executor_unavailable", Message: "the provider or the GitHub integration was unavailable on every attempt"})
			return
		}
		r.retry(parent, j, fence, p, "executor_unavailable")
		return
	}
	err = x.Run(work, j.ID, p, fence)
	switch {
	case err == nil:
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
		defer ccancel()
		if isLost() {
			return
		}
		e := r.Store.Complete(cctx, j, func(tc context.Context) error {
			rec, err := r.Receipts.Load(tc, j.ID)
			if err != nil || rec == nil {
				return errors.New("receipt missing")
			}
			rec.Step, rec.Epoch, rec.UpdatedAt, rec.Code, rec.Message = StepSucceeded, j.Epoch, time.Now().UTC(), "", "Imported as a new template"
			return r.Receipts.Save(tc, rec)
		})
		if e != nil && !errors.Is(e, durablejobs.ErrLeaseLost) {
			r.Log.Warn("template update: complete failed", "job", j.ID)
		}
		if e == nil && r.OnImported != nil {
			r.OnImported(cctx, j.ID)
		}
	case errors.Is(err, ErrStopped) || isLost():
		r.Log.Warn("template update: lease lost; stopped", "job", j.ID, "epoch", j.Epoch)
	default:
		var perm *Permanent
		if errors.As(err, &perm) {
			r.terminal(parent, j, fence, x, p, perm)
			return
		}
		if j.Attempts >= j.MaxAttempts {
			message := "the update failed on every attempt"
			var rate *RateLimitError
			if errors.Is(err, errImageNotPublic) {
				message = errImageNotPublic.Message
			} else if errors.As(err, &rate) && rate.anonymous {
				message = rate.Error()
			}
			r.terminal(parent, j, fence, x, p, &Permanent{Code: "attempts_exhausted", Message: message})
			return
		}
		r.retry(parent, j, fence, p, "retryable")
	}
}

// heartbeat renews j's lease every third of it until work ends; a refused renewal (lease lost)
// cancels work. isLost reports that; stop cancels work and waits for the goroutine.
func (r *Runner) heartbeat(work context.Context, cancel context.CancelFunc, j *durablejobs.Job) (isLost func() bool, stop func()) {
	return heartbeat(r.Store, r.Lease, work, cancel, j)
}

func heartbeat(store JobStore, lease time.Duration, work context.Context, cancel context.CancelFunc, j *durablejobs.Job) (isLost func() bool, stop func()) {
	var mu sync.Mutex
	lost := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(lease / 3)
		defer t.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-t.C:
				rc, rcancel := context.WithTimeout(work, lease/3)
				err := store.Renew(rc, j, lease)
				rcancel()
				if errors.Is(err, durablejobs.ErrLeaseLost) {
					mu.Lock()
					lost = true
					mu.Unlock()
					cancel()
					return
				}
			}
		}
	}()
	return func() bool { mu.Lock(); defer mu.Unlock(); return lost }, func() { cancel(); <-done }
}

func (r *Runner) retry(parent context.Context, j *durablejobs.Job, fence *jobFence, p VMPayload, code string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Second)
	defer cancel()
	if fence.lost() {
		return
	}
	if err := r.Store.Fail(ctx, j, durablejobs.Backoff(j.Attempts)+30*time.Second, false, code); err != nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
		r.Log.Warn("template update: retry scheduling failed", "job", j.ID)
	}
	r.Log.Warn("template update attempt failed; will retry", "job", j.ID, "attempt", j.Attempts, "code", code)
}

// terminal records the failure in the receipt (fenced), then cleans up ONLY this job's own
// resources, then marks the job dead. A lost fence skips cleanup: another acquisition owns it.
func (r *Runner) terminal(parent context.Context, j *durablejobs.Job, fence *jobFence, x *Executor, p VMPayload, perm *Permanent) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 10*time.Minute)
	defer cancel()
	var rec *Receipt
	err := fence.Checkpoint(ctx, func(tc context.Context) error {
		got, err := r.Receipts.Load(tc, j.ID)
		if err != nil {
			return err
		}
		if got == nil {
			return nil
		}
		got.Step, got.Epoch, got.UpdatedAt, got.Code, got.Message = StepFailed, j.Epoch, time.Now().UTC(), perm.Code, perm.Message
		rec = got
		return r.Receipts.Save(tc, got)
	})
	if err != nil {
		return
	}
	if x != nil && rec != nil {
		warns := x.Cleanup(ctx, fence, j.ID, p, rec)
		if !stopped(warns) {
			// Cleanup ran to the end: the dead-job pass has nothing left to do for this one.
			_ = fence.Checkpoint(ctx, func(tc context.Context) error {
				rec.Warnings, rec.Cleaned = append(rec.Warnings, warns...), true
				return r.Receipts.Save(tc, rec)
			})
		}
	}
	if err := r.Store.Fail(ctx, j, 0, true, perm.Code); err != nil && !errors.Is(err, durablejobs.ErrLeaseLost) {
		r.Log.Warn("template update: dead-letter failed", "job", j.ID)
	}
	r.Log.Warn("template update failed", "job", j.ID, "code", perm.Code)
}

// cleanupRetryAfter throttles a dead job whose cleanup could not run (provider unreachable): the
// dead-job pass skips it until this long after its last attempt (DeadUncleaned).
const cleanupRetryAfter = 10 * time.Minute

// cleanupDead re-acquires one dead job whose receipt is not marked cleaned and runs Cleanup under
// that fenced, heartbeat-renewed acquisition: a job can die without its cleanup having run (its last
// attempt's lease expired). Cleanup only touches VMs in pc-templates that still carry the job's
// ownership tag and this job's import files; a finished template is never touched.
//
// did is true only when the job reached a final state (cleaned, or permanently unreachable);
// "nothing claimable" and "try again later" return false so Run sleeps (no hot loop).
func (r *Runner) cleanupDead(ctx context.Context) (bool, error) {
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
	isLost, stopHB := r.heartbeat(work, cancel, j)
	defer stopHB()
	fence := &jobFence{store: r.Store, job: j, lost: isLost}
	later := func(code string) (bool, error) {
		// Back to dead with a throttle marker; DeadUncleaned skips it for cleanupRetryAfter.
		_ = r.Store.Fail(context.WithoutCancel(work), j, 0, true, code)
		return false, nil
	}
	finish := func(warns []string, msg string) bool {
		err := fence.Checkpoint(work, func(tc context.Context) error {
			rec, err := r.Receipts.Load(tc, j.ID)
			if err != nil || rec == nil {
				return err
			}
			switch rec.Step {
			case StepSucceeded:
			case StepTemplated:
				rec.Step, rec.Message = StepSucceeded, "Imported as a new template (the job ended before acknowledging)"
			default:
				rec.Step = StepFailed
				if rec.Code == "" {
					rec.Code, rec.Message = "job_dead", msg
				}
			}
			rec.Cleaned, rec.Warnings, rec.UpdatedAt = true, append(rec.Warnings, warns...), time.Now().UTC()
			return r.Receipts.Save(tc, rec)
		})
		if err != nil {
			return false
		}
		_ = r.Store.Fail(context.WithoutCancel(work), j, 0, true, "cleaned_up")
		return true
	}
	p, err := DecodeVMPayload(j.Payload)
	if err != nil {
		return finish([]string{"the job payload is invalid; nothing could be cleaned up"}, "the job ended without completing"), nil
	}
	rec, err := r.Receipts.Load(work, j.ID)
	if err != nil {
		return later("cleanup_pending")
	}
	build := r.BuildCleanup
	if build == nil {
		build = r.Build
	}
	x, err := build(work, p)
	if err != nil {
		var perm *Permanent
		if errors.As(err, &perm) {
			// The provider is gone for good: whatever the job left there is unreachable. Record it
			// once and stop retrying.
			r.Log.Warn("template update: dead job's leftovers are unreachable; not retrying cleanup", "job", j.ID, "code", perm.Code)
			return finish([]string{"cleanup impossible (" + perm.Code + "): " + perm.Message + "; remove any leftover VM/import file by hand"},
				"the job ended without completing"), nil
		}
		r.Log.Info("template update: dead job cleanup deferred", "job", j.ID, "retryAfter", cleanupRetryAfter.String())
		return later("cleanup_pending")
	}
	warns := x.Cleanup(work, fence, j.ID, p, rec)
	if stopped(warns) || isLost() {
		return false, nil // another acquisition owns it now
	}
	if !finish(warns, "the job ended without completing; its leftovers were cleaned up") {
		return false, nil
	}
	r.Log.Warn("template update: cleaned up after a dead job", "job", j.ID)
	return true, nil
}

// ── receipts on pgdoc ─────────────────────────────────────────────────────────────────────────

// ReceiptCollection holds one receipt per job (id = durable job id).
const ReceiptCollection = "templateUpdate"

// PGReceipts stores receipts in pgdoc. Inside Checkpoint the context carries the job
// transaction, so receipt writes commit atomically with the fence check.
type PGReceipts struct{ DB *pgdoc.DB }

// Ensure creates the receipt table (call at startup: EnqueueVM reads it inside a transaction,
// where pgdoc cannot auto-create a missing table).
func (s PGReceipts) Ensure(ctx context.Context) error { return s.DB.C(ReceiptCollection).Ensure(ctx) }

func (s PGReceipts) Load(ctx context.Context, id string) (*Receipt, error) {
	var r Receipt
	found, err := s.DB.C(ReceiptCollection).Get(ctx, id, &r)
	if err != nil || !found {
		return nil, err
	}
	return &r, nil
}

func (s PGReceipts) Save(ctx context.Context, r *Receipt) error {
	return s.DB.C(ReceiptCollection).Upsert(ctx, r.ID, r)
}

// Recent lists the newest receipts (history for the admin page).
func (s PGReceipts) Recent(ctx context.Context, limit int64) ([]Receipt, error) {
	out := []Receipt{}
	err := s.DB.C(ReceiptCollection).Find(ctx, nil, &out, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime)), pgdoc.Limit(limit))
	return out, err
}

// DeadUncleaned lists ids of DEAD template-update jobs whose receipt is not marked cleaned and
// whose last error is not already "cleaned_up" (oldest first). A job whose cleanup was deferred
// ("cleanup_pending") is listed again only cleanupRetryAfter after that attempt.
func (s PGReceipts) DeadUncleaned(ctx context.Context) ([]string, error) {
	return deadUncleaned(ctx, s.DB, durablejobs.TemplateUpdateVM, ReceiptCollection)
}

// deadUncleaned is DeadUncleaned for the jobs of one kind, whose receipts are in table.
func deadUncleaned(ctx context.Context, db *pgdoc.DB, kind, table string) ([]string, error) {
	if err := db.C(table).Ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := db.Pool.Query(ctx, `SELECT j.id::text FROM durable_job j JOIN `+pgx.Identifier{table}.Sanitize()+` t ON t.id=j.id::text
	 WHERE j.kind=$1 AND j.state='dead' AND j.last_error<>'cleaned_up' AND coalesce((t.doc->>'cleaned')::boolean,false)=false
	 AND (j.last_error<>'cleanup_pending' OR j.finished_at IS NULL OR j.finished_at < clock_timestamp()-$2*interval '1 microsecond')
	 ORDER BY j.finished_at NULLS FIRST LIMIT 20`, kind, cleanupRetryAfter.Microseconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Uncleaned lists receipt ids that are not marked cleaned (candidates for the dead-job pass; the
// caller intersects with dead jobs).
func (s PGReceipts) Uncleaned(ctx context.Context, limit int64) ([]string, error) {
	var out []Receipt
	if err := s.DB.C(ReceiptCollection).Find(ctx, pgdoc.M{"cleaned": pgdoc.M{"$ne": true}}, &out, pgdoc.Limit(limit)); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out))
	for _, r := range out {
		ids = append(ids, r.ID)
	}
	return ids, nil
}

// ByKey lists receipts of the same service/node/digest (dedup on enqueue).
func (s PGReceipts) ByKey(ctx context.Context, serviceID, node, digest string) ([]Receipt, error) {
	out := []Receipt{}
	err := s.DB.C(ReceiptCollection).Find(ctx, pgdoc.M{"payload.serviceId": serviceID, "payload.node": node, "payload.digest": digest}, &out)
	return out, err
}
