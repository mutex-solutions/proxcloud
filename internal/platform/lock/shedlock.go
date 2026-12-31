// Package lock is a PostgreSQL-backed distributed lock over the `shedLock` table, so the
// scheduled jobs (billing charge cron, JWK rotation, …) never double-run across pods.
// Schema per lock: {_id: name, lockUntil, lockedAt, lockedBy}.
package lock

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const collectionName = "shedLock"

type ShedLock struct {
	db    *pgdoc.DB
	col   *pgdoc.Store
	host  string
	clock *dbClock
}

func New(db *pgdoc.DB) *ShedLock {
	h, _ := os.Hostname()
	if h == "" {
		h = "proxcloud"
	}
	return &ShedLock{db: db, col: db.C(collectionName), host: h, clock: clockOf(db)}
}

// dbClock is the difference between a database's clock and this process's, measured now and then. One per database
// and process: every ShedLock of the process reads the same clock, so a lock one of them releases "now" is free for
// the next one a microsecond later, as it was when they all read the process's own clock.
type dbClock struct {
	mu         sync.Mutex
	offset     time.Duration // the database's clock minus this process's
	askedAt    time.Time
	measured   bool
	refreshing chan struct{}
}

var clocks sync.Map // *pgdoc.DB -> *dbClock

func clockOf(db *pgdoc.DB) *dbClock {
	c, _ := clocks.LoadOrStore(db, &dbClock{})
	return c.(*dbClock)
}

const (
	// clockRefresh is how often the difference to the database's clock is measured again.
	clockRefresh = time.Minute
	// clockJitter is the change of the difference that is taken for noise of the measurement (a round trip) and
	// not applied: a clock that moved back by it would find a lock just released still held.
	clockJitter = 50 * time.Millisecond
)

// Now is the time on the database's clock: this process's clock plus the difference measured against the database
// at most clockRefresh ago. Every pod compares lockUntil with the time it passes to Lock, so two pods whose clocks
// differ by more than a lock's length could hold one lock together, or lock each other out; on the database's clock
// they agree. A database that cannot be asked leaves the last difference in place (zero at first): the process's
// own clock, as before.
func (l *ShedLock) Now(ctx context.Context) time.Time {
	c := l.clock
	c.mu.Lock()
	if ready := c.refreshing; ready != nil {
		// Wait only at startup, before any caller has used this clock. During a refresh
		// keep using the previous offset so an unrelated query cannot stall a release.
		if c.askedAt.IsZero() {
			c.mu.Unlock()
			select {
			case <-ready:
			case <-ctx.Done():
			}
			c.mu.Lock()
		}
	} else if l.db != nil && l.db.Pool != nil && time.Since(c.askedAt) >= clockRefresh && ctx.Err() == nil {
		c.refreshing = make(chan struct{})
		c.mu.Unlock()
		offset, err := l.clockOffset(ctx)
		c.mu.Lock()
		close(c.refreshing)
		c.refreshing = nil
		c.askedAt = time.Now()
		if err != nil {
			c.askedAt = c.askedAt.Add(-clockRefresh + 5*time.Second) // ask again soon, not on every call
		} else if !c.measured || (offset-c.offset).Abs() > clockJitter {
			c.offset, c.measured = offset, true
		}
	}
	now := time.Now().UTC().Add(c.offset)
	c.mu.Unlock()
	return now
}

func (l *ShedLock) clockOffset(ctx context.Context) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := l.db.Pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Release()
	// Measure only the query's round trip, not time queued for a connection.
	var dbNow time.Time
	before := time.Now()
	if err := conn.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&dbNow); err != nil {
		return 0, err
	}
	return dbNow.Sub(before.Add(time.Since(before) / 2)), nil
}

// Lock tries to acquire the named lock for up to atMostFor (the safety ceiling if the holder
// dies). Returns true iff acquired, in one statement: insert the lock row, or take over an
// existing one only when its lockUntil ≤ now. A live lock hits the conflict arm's WHERE guard
// → zero rows → not acquired (not an error).
func (l *ShedLock) Lock(ctx context.Context, name string, atMostFor time.Duration, now time.Time) (bool, error) {
	body, _, err := pgdoc.Marshal(pgdoc.M{
		"lockUntil": now.Add(atMostFor),
		"lockedAt":  acquisition(now),
		"lockedBy":  l.host,
	})
	if err != nil {
		return false, err
	}
	const sql = `INSERT INTO "shedLock" (id, doc) VALUES ($1, $2)` +
		` ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc` +
		` WHERE ("shedLock".doc->>'lockUntil')::timestamptz <= $3`
	tag, err := l.db.Pool.Exec(ctx, sql, name, body, now)
	if err != nil {
		// Likely a missing table on first use — create it and retry once
		// (mirrors the store's implicit-collection behaviour).
		if e := l.col.Ensure(ctx); e != nil {
			return false, err
		}
		if tag, err = l.db.Pool.Exec(ctx, sql, name, body, now); err != nil {
			return false, err
		}
	}
	return tag.RowsAffected() > 0, nil
}

// Wait is Lock retried for up to wait. It returns the release, or acquired false when the lock stayed busy. The release
// still works once ctx is cancelled.
func (l *ShedLock) Wait(ctx context.Context, name string, atMostFor, wait time.Duration) (release func(), acquired bool, err error) {
	at, _, ok, err := l.waitLock(ctx, name, atMostFor, wait)
	if err != nil || !ok {
		return nil, false, err
	}
	return func() { _ = l.Unlock(context.WithoutCancel(ctx), name, 0, at, l.Now(ctx)) }, true, nil
}

// waitLock is Lock retried for up to wait; at is the acquisition, which Unlock and the extends of Hold name. asked is
// this process's time before the try that got the lock: atMostFor runs from then, not from the database's answer.
func (l *ShedLock) waitLock(ctx context.Context, name string, atMostFor, wait time.Duration) (at, asked time.Time, acquired bool, err error) {
	const step = 100 * time.Millisecond // a server create waits here for the one before it
	for left := wait; ; left -= step {
		asked := time.Now()
		now := l.Now(ctx)
		ok, err := l.Lock(ctx, name, atMostFor, now)
		if err != nil || ok {
			return now, asked, ok, err
		}
		if left <= 0 {
			return now, asked, false, nil
		}
		select {
		case <-ctx.Done():
			return now, asked, false, ctx.Err()
		case <-time.After(step):
		}
	}
}

// Hold is Wait for work whose length nobody knows in advance (a build of minutes, or a pass of seconds): the lock is
// taken for lease only and extended to lease from now every quarter of it, for as long as the holder works. Wait has to
// be given the longest the work can take, and a holder that dies (an API restart) keeps everyone out for all of it;
// here a dead holder stops extending, and the next taker waits lease at most. The release stops the extends and frees
// the lock; so does the end of ctx, without freeing it.
//
// A holder that cannot reach the database for a whole lease loses the lock while it still works, as a holder that
// outlives atMostFor does with Wait. Work that must not run twice at once takes HoldWork.
func (l *ShedLock) Hold(ctx context.Context, name string, lease, wait time.Duration) (release func(), acquired bool, err error) {
	_, release, acquired, err = l.HoldWork(ctx, name, lease, wait)
	return release, acquired, err
}

// HoldSection serializes a provider operation across replicas. The key contains the
// configured endpoint, which must not appear in lock rows, errors or renewal logs.
func (l *ShedLock) HoldSection(ctx context.Context, key string) (context.Context, func(), error) {
	section, _, _ := strings.Cut(key, ":")
	name := fmt.Sprintf("%s:%x", section, sha256.Sum256([]byte(key)))
	work, release, held, err := l.HoldWork(ctx, name, 15*time.Second, time.Minute)
	if err == nil && !held {
		err = fmt.Errorf("%s: another change is running; try again", section)
	}
	return work, release, err
}

// HoldWork is Hold with a context for the work: it ends with the release, when the lock is found lost, and five sixths
// of a lease after the last extend that held was asked for, before another taker can have the lock. Two extends in a
// row can fail before that. A lock the database granted later than that is given back, and is an error: its lease is
// all but over before the work begins.
func (l *ShedLock) HoldWork(ctx context.Context, name string, lease, wait time.Duration) (work context.Context, release func(), acquired bool, err error) {
	at, asked, ok, err := l.waitLock(ctx, name, lease, wait)
	if err != nil || !ok {
		return nil, nil, false, err
	}
	// The renewals run beside the work, so never on an advisory lock session that the work's ctx pins.
	own := pgdoc.WithoutAdvisoryLockSession(ctx)
	// Still try to free the lock after cancellation, but don't let a blocked UPDATE hold up a timed pass.
	// Allow one short round trip on either side of the deadline. On failure the lease expires normally.
	unlock := func() {
		budget := 5 * time.Second
		if d, ok := ctx.Deadline(); ok {
			budget = min(budget, max(time.Until(d), 100*time.Millisecond))
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(own), budget)
		defer cancel()
		// Use the cached database offset so a due refresh can't spend the UPDATE's budget.
		l.clock.mu.Lock()
		now := time.Now().UTC().Add(l.clock.offset)
		l.clock.mu.Unlock()
		_ = l.Unlock(cleanup, name, 0, at, now)
	}
	safe := lease * 5 / 6
	left := safe - time.Since(asked)
	if left <= 0 {
		unlock()
		return nil, nil, false, fmt.Errorf("lock %s: the database took %s to grant it, of a lease of %s", name, time.Since(asked).Round(time.Millisecond), lease)
	}
	work, cancel := context.WithCancel(ctx)
	expire := time.AfterFunc(left, cancel)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(lease / 4)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			began := time.Now()
			try, giveUp := context.WithTimeout(own, lease/4) // one that gets no answer must not take the place of the next
			owned, err := l.col.SetFieldsOne(try, pgdoc.M{"_id": name, "lockedBy": l.host, "lockedAt": acquisition(at)},
				pgdoc.M{"lockUntil": l.Now(ctx).Add(lease)}, nil)
			giveUp()
			if err != nil {
				slog.Warn("lock: extend a held lock, tried again", "lock", name, "err", err)
			} else if !owned { // it expired and someone took it: nothing left to extend
				slog.Warn("lock: a holder lost its lock while it worked", "lock", name, "acquiredAt", at)
				cancel()
				return
			} else {
				expire.Reset(safe - time.Since(began))
			}
		}
	}()
	var once sync.Once
	return work, func() {
		once.Do(func() {
			expire.Stop()
			cancel()
			close(stop)
			<-done
			unlock()
		})
	}, true, nil
}

// Forget removes the row of a lock that nobody holds, for names that are not used again.
func (l *ShedLock) Forget(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := l.col.DeleteOne(ctx, pgdoc.M{"_id": name, "lockUntil": pgdoc.M{"$lte": l.Now(ctx)}}); err != nil {
		slog.Warn("lock: remove the row of a released lock", "lock", name, "err", err)
	}
}

// HeldSince reports whether anyone held the lock at since (a time of Now) or later. A holder's work ends before its
// lease does, so false says that nothing done under the lock is newer than since.
func (l *ShedLock) HeldSince(ctx context.Context, name string, since time.Time) (bool, error) {
	// Two processes read the database's clock with an error of clockJitter each.
	return l.col.Exists(ctx, pgdoc.M{"_id": name, "lockUntil": pgdoc.M{"$gt": since.Add(-2 * clockJitter)}})
}

// Unlock releases the named lock, honouring atLeastFor: lockUntil is set to the later of
// (acquiredAt + atLeastFor) and now — so a job that finished fast can't be re-run before its
// minimum interval.
//
// It releases only the acquisition it was given: a holder that outlived atMostFor no longer owns the row, and writing to it
// would free the next owner's lock. Who owns a row is who wrote lockedBy and lockedAt, the same now the caller passed to Lock.
func (l *ShedLock) Unlock(ctx context.Context, name string, atLeastFor time.Duration, acquiredAt, now time.Time) error {
	until := now
	if floor := acquiredAt.Add(atLeastFor); floor.After(until) {
		until = floor
	}
	owned, err := l.col.SetFieldsOne(ctx, pgdoc.M{"_id": name, "lockedBy": l.host, "lockedAt": acquisition(acquiredAt)}, pgdoc.M{"lockUntil": until}, nil)
	if err == nil && !owned {
		slog.Warn("lock: a holder outlived its lock and held nothing to release", "lock", name, "acquiredAt", acquiredAt)
	}
	return err
}

// acquisition is an acquisition time as stored and compared: the database keeps microseconds, and a compare rounding either
// side differently would read an owner's own lock as someone else's.
func acquisition(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
