package runners

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// PoolWork is a persisted pool reference, never an instruction from the browser.
// InstallationID is used only to share backoff between pools of the same App.
type PoolWork struct {
	PoolID, ProjectID string
	InstallationID    int64
	// Pending: a VM of the pool is on its way in or out, so its next pass must not wait for the long polls of others.
	Pending bool
	// HostOnly checks owned VM deadlines without making GitHub calls.
	HostOnly bool
	// Turn is the longest receive of this pass, set by the controller. Zero lets GitHub hold an empty poll for as long as
	// it wants.
	Turn time.Duration
}

// WorkSource returns a bounded page in increasing PoolID order, strictly after
// the supplied cursor. It must not include idle paused pools without an intent.
type WorkSource interface {
	RunnerWork(context.Context, string, int) ([]PoolWork, error)
}

// PassFunc reconciles one persisted pool. It must take the site's cross-replica
// lease before external work and re-read the pool, grant and admission there.
type PassFunc func(context.Context, PoolWork) error

const (
	ControllerWorkers       = 4
	ControllerPage          = 64
	ControllerInterval      = 5 * time.Second
	ShortReceive            = 5 * time.Second  // while a VM of the pool is on its way in or out
	longPoll                = 50 * time.Second // how long GitHub holds an empty poll
	controllerPassTimeout   = 2 * time.Minute
	controllerHistoryWindow = 30 * time.Minute
	hostCheckInterval       = time.Minute
)

// RetryAfterError contains a sanitized provider retry delay, not response
// data. Its installation-wide hold applies to every pool of that App grant.
type RetryAfterError struct {
	After time.Duration
	Until time.Time // absolute when already recorded, so a read does not extend the hold
}

func (e *RetryAfterError) Error() string { return "runner installation rate limited" }

func (e *RetryAfterError) Deadline(now time.Time) time.Time {
	if !e.Until.IsZero() {
		return e.Until
	}
	if e.After <= 0 {
		return now.Add(time.Minute)
	}
	return now.Add(e.After)
}

// ErrLeaseBusy means this pool's reconciliation is already under a lease.
// Its short delay does not spend the pool's failure backoff.
var ErrLeaseBusy = errors.New("runner pool is already being reconciled")

type retryWindow struct {
	until, hostUntil time.Time
	tries            int
}

// Controller schedules bounded long-poll/cleanup passes. The single dispatch
// loop owns cursor and backoffs. Pools of one installation run side by side and
// share only its rate-limit hold; a free worker goes first to an installation
// that has none. A quiet pool's pass lasts as long as GitHub holds the poll, so
// quiet pools never take the last worker.
// Persistence, cross-replica leases and the quota/cap checks live in the Pass.
//
// ponytail: Workers bounds the polls because each holds one of the 8 lock
// connections of the process. With more quiet pools than workers they take
// shorter turns; hold the leases on one shared session to poll them all at once.
type Controller struct {
	Source   WorkSource
	Pass     PassFunc
	Log      *slog.Logger
	Workers  int
	Interval time.Duration
}

type controllerState struct {
	after         string
	nextPage      time.Time
	queue         []PoolWork
	pool          map[string]retryWindow
	installations map[int64]time.Time
	inFlight      map[string]PoolWork
	quiet, seen   int // pools without pending work in the last full scan, and in this one so far
}

func newControllerState() *controllerState {
	return &controllerState{
		pool:          make(map[string]retryWindow),
		installations: make(map[int64]time.Time),
		inFlight:      make(map[string]PoolWork),
	}
}

type passResult struct {
	work PoolWork
	err  error
}

func (c Controller) Run(ctx context.Context) error {
	if c.Source == nil || c.Pass == nil {
		return ErrBlocked
	}
	if c.Interval <= 0 {
		c.Interval = ControllerInterval
	}
	if c.Workers < 1 || c.Workers > ControllerPage {
		c.Workers = ControllerWorkers
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
	state := newControllerState()
	done := make(chan passResult, c.Workers)
	var workers sync.WaitGroup
	defer workers.Wait()
	tick := time.NewTicker(c.Interval)
	defer tick.Stop()
	for ctx.Err() == nil {
		now := time.Now()
		if state.shouldRead(now) {
			read, stop := context.WithTimeout(ctx, c.Interval)
			page, err := c.Source.RunnerWork(read, state.after, ControllerPage)
			stop()
			if err == nil {
				err = state.addPage(page, now, c.Interval)
			}
			if err != nil && ctx.Err() == nil {
				state.nextPage = now.Add(c.Interval)
				c.Log.Warn("runner controller could not read the work queue")
			}
		}
		for _, work := range state.take(now, c.Workers) {
			workers.Go(func() {
				pass, stop := context.WithTimeout(ctx, controllerPassTimeout)
				defer stop()
				done <- passResult{work, c.Pass(pass, work)}
			})
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		case result := <-done:
			var conflict *scaleSetNameConflict
			if errors.As(result.err, &conflict) {
				c.Log.Warn("runner scale set name is in use; verify the set in GitHub and remove it if unused", "pool", result.work.PoolID, "scale_set_id", conflict.id)
			} else if why := Reason(result.err); why != "" {
				c.Log.Warn("runner pool refused", "pool", result.work.PoolID, "err", why)
			}
			state.finish(time.Now(), c.Interval, result)
		}
	}
	return nil
}

func (s *controllerState) shouldRead(now time.Time) bool {
	return len(s.queue) < ControllerPage && !now.Before(s.nextPage)
}

func (s *controllerState) addPage(page []PoolWork, now time.Time, interval time.Duration) error {
	last := s.after
	if len(page) > ControllerPage {
		return ErrInvalid
	}
	for _, work := range page {
		if work.PoolID <= last || work.ProjectID == "" || work.InstallationID < 1 {
			return ErrInvalid
		}
		last = work.PoolID
	}
	for _, work := range page {
		hostOnly, eligible := s.eligible(work, now)
		if !work.Pending && !hostOnly {
			s.seen++
		}
		if _, running := s.inFlight[work.PoolID]; running || !eligible ||
			slices.ContainsFunc(s.queue, func(q PoolWork) bool { return q.PoolID == work.PoolID }) {
			continue
		}
		// Queued references stay bounded. Entries not admitted to this page
		// get another turn when the keyset scan wraps, not a duplicate slot.
		if len(s.queue) >= 2*ControllerPage {
			break
		}
		s.queue = append(s.queue, work)
	}
	if len(page) < ControllerPage {
		s.after = ""
		s.nextPage = now.Add(interval)
		s.quiet, s.seen = s.seen, 0
	} else {
		s.after = last
	}
	for id, state := range s.pool {
		if now.Sub(state.until) > controllerHistoryWindow && now.Sub(state.hostUntil) > controllerHistoryWindow {
			delete(s.pool, id)
		}
	}
	for id, until := range s.installations {
		if !now.Before(until) {
			delete(s.installations, id)
		}
	}
	return nil
}

func (s *controllerState) eligible(work PoolWork, now time.Time) (hostOnly, ready bool) {
	retry := s.pool[work.PoolID]
	if now.Before(s.installations[work.InstallationID]) {
		return true, !now.Before(retry.hostUntil)
	}
	return false, !now.Before(retry.until)
}

func (s *controllerState) take(now time.Time, workers int) []PoolWork {
	var out []PoolWork
	polling, slots := 0, max(1, workers-1)
	used := make(map[int64]bool, len(s.inFlight))
	for _, work := range s.inFlight {
		used[work.InstallationID] = true
		if !work.Pending && !work.HostOnly {
			polling++
		}
	}
	for _, second := range []bool{false, true} {
		s.queue = slices.DeleteFunc(s.queue, func(q PoolWork) bool {
			hostOnly, eligible := s.eligible(q, now)
			if !eligible {
				return true // rediscover after the backoff; never block other pages
			}
			poll := !q.Pending && !hostOnly
			if len(s.inFlight) >= workers || poll && polling >= slots || used[q.InstallationID] && !second {
				return false
			}
			q.HostOnly = hostOnly
			switch {
			case hostOnly: // no receive
			case q.Pending:
				q.Turn = ShortReceive
			case s.quiet > slots: // a full round takes about one long poll: no more requests than polling all at once
				q.Turn = max(ShortReceive, longPoll*time.Duration(slots)/time.Duration(s.quiet))
			}
			if poll {
				polling++
			}
			s.inFlight[q.PoolID] = q
			used[q.InstallationID] = true
			out = append(out, q)
			return true
		})
	}
	return out
}

func (s *controllerState) finish(now time.Time, interval time.Duration, result passResult) {
	work := result.work
	delete(s.inFlight, work.PoolID)
	retry := s.pool[work.PoolID]
	retry.hostUntil = now.Add(hostCheckInterval)
	if work.HostOnly {
		s.pool[work.PoolID] = retry
		return
	}
	var limit *RetryAfterError
	switch {
	case result.err == nil:
		retry.tries, retry.until = 0, now.Add(interval)
	case errors.As(result.err, &limit):
		retry.until = limit.Deadline(now)
		if retry.until.After(s.installations[work.InstallationID]) {
			s.installations[work.InstallationID] = retry.until
		}
	case errors.Is(result.err, ErrLeaseBusy):
		retry.until = now.Add(interval)
	case errors.Is(result.err, ErrNotFound):
		delete(s.pool, work.PoolID)
		return
	default:
		retry.tries = min(retry.tries+1, 7)
		retry.until = now.Add(min(5*time.Minute, interval<<uint(retry.tries-1)))
	}
	s.pool[work.PoolID] = retry
}
