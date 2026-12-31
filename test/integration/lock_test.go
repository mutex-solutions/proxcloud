//go:build integration

package integration

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// TestShedLock verifies the distributed lock (ShedLock): first acquire wins, a held lock blocks, and
// lockAtLeastFor keeps it held past unlock until the minimum interval elapses.
func TestShedLock(t *testing.T) {
	ctx := context.Background()
	l := lock.New(freshPG(t))
	now := time.Now().UTC().Truncate(time.Millisecond)

	// 1. first acquire (upsert) wins.
	if ok, err := l.Lock(ctx, "charge", 5*time.Minute, now); err != nil || !ok {
		t.Fatalf("first lock: ok=%v err=%v", ok, err)
	}
	// 2. while held (lockUntil=now+5m), a second worker is blocked.
	if ok, err := l.Lock(ctx, "charge", 5*time.Minute, now.Add(time.Second)); err != nil || ok {
		t.Fatalf("held lock should block: ok=%v err=%v", ok, err)
	}
	// 3. release with lockAtLeastFor=30s (acquired at `now`).
	if err := l.Unlock(ctx, "charge", 30*time.Second, now, now.Add(2*time.Second)); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	// 4. still blocked before now+30s (lockAtLeastFor floor).
	if ok, _ := l.Lock(ctx, "charge", 5*time.Minute, now.Add(10*time.Second)); ok {
		t.Fatal("lockAtLeastFor should still block at now+10s")
	}
	// 5. acquirable after the floor (now+40s > now+30s).
	if ok, err := l.Lock(ctx, "charge", 5*time.Minute, now.Add(40*time.Second)); err != nil || !ok {
		t.Fatalf("re-lock after lockAtLeastFor: ok=%v err=%v", ok, err)
	}
	// 6. a different lock name is independent.
	if ok, err := l.Lock(ctx, "sendBill", 5*time.Minute, now.Add(40*time.Second)); err != nil || !ok {
		t.Fatalf("independent lock: ok=%v err=%v", ok, err)
	}
}

// TestShedLockReleaseOnlyItsOwn: a holder past atMostFor has lost the lock, and its late release must not free the next
// owner's. A second lock shows the same on what Wait returns, with the times it really uses.
func TestShedLockReleaseOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	l := lock.New(db)
	// A zone and nanoseconds, as a caller may pass them: an owner must still recognise its own lock.
	first := time.Now().In(time.FixedZone("x", 3600)).Add(-time.Hour)
	if ok, err := l.Lock(ctx, "a", time.Minute, first); err != nil || !ok {
		t.Fatalf("first owner: ok=%v err=%v", ok, err)
	}
	if err := l.Unlock(ctx, "a", 0, first, first.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, err := l.Lock(ctx, "a", time.Minute, first.Add(2*time.Second)); err != nil || !ok {
		t.Fatalf("an owner's release must free it: ok=%v err=%v", ok, err)
	}

	// The lock from first+2s expires; a second owner takes it, on the same host.
	second := first.Add(5 * time.Minute)
	if ok, err := l.Lock(ctx, "a", 30*time.Minute, second); err != nil || !ok {
		t.Fatalf("second owner: ok=%v err=%v", ok, err)
	}
	// The first owner finishes late.
	if err := l.Unlock(ctx, "a", 0, first.Add(2*time.Second), second.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, err := l.Lock(ctx, "a", time.Minute, second.Add(2*time.Second)); err != nil || ok {
		t.Fatalf("a late release must not free the next owner's lock: ok=%v err=%v", ok, err)
	}
	// Nor does the second owner's own release go missing.
	if err := l.Unlock(ctx, "a", 0, second, second.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, err := l.Lock(ctx, "a", time.Minute, second.Add(4*time.Second)); err != nil || !ok {
		t.Fatalf("the owner's release must free it: ok=%v err=%v", ok, err)
	}

	// Another replica's lock, taken at the same instant, is not this one's either.
	if _, err := db.C("shedLock").SetByID(ctx, "a", pgdoc.M{"lockedBy": "other-host"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := l.Unlock(ctx, "a", 0, second.Add(4*time.Second), second.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if ok, err := l.Lock(ctx, "a", time.Minute, second.Add(6*time.Second)); err != nil || ok {
		t.Fatalf("another host's release must not free it: ok=%v err=%v", ok, err)
	}

	short, ok, err := l.Wait(ctx, "w", time.Millisecond, 0)
	if err != nil || !ok {
		t.Fatalf("wait: ok=%v err=%v", ok, err)
	}
	time.Sleep(50 * time.Millisecond)
	next, ok, err := l.Wait(ctx, "w", time.Minute, 2*time.Second)
	if err != nil || !ok {
		t.Fatalf("after expiry: ok=%v err=%v", ok, err)
	}
	short() // late
	if _, ok, err := l.Wait(ctx, "w", time.Minute, 0); err != nil || ok {
		t.Fatalf("Wait's late release must not free the next owner's lock: ok=%v err=%v", ok, err)
	}
	next()
	if rel, ok, err := l.Wait(ctx, "w", time.Minute, time.Second); err != nil || !ok {
		t.Fatalf("Wait's own release must free it: ok=%v err=%v", ok, err)
	} else {
		rel()
	}
}

// TestShedLockWait: Wait gives up when the lock stays busy, and its release lets the next caller in.
func TestShedLockWait(t *testing.T) {
	ctx := context.Background()
	l := lock.New(freshPG(t))
	release, ok, err := l.Wait(ctx, "w", time.Minute, 0)
	if err != nil || !ok {
		t.Fatalf("free lock: ok=%v err=%v", ok, err)
	}
	if _, ok, err := l.Wait(ctx, "w", time.Minute, time.Second); err != nil || ok {
		t.Fatalf("busy lock: ok=%v err=%v", ok, err)
	}
	go func() { time.Sleep(600 * time.Millisecond); release() }()
	release2, ok, err := l.Wait(ctx, "w", time.Minute, 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("after release: ok=%v err=%v", ok, err)
	}
	release2()
}

// TestShedLockHoldOutlivesItsLeaseAndADeadHolderDoesNot is N2-3 of the v0.11.0-rc.1 drill at the lock: a cluster's
// converge took its lock for the longest a pass can take (20 minutes), the API was restarted in the middle of one, and
// the lock stayed held for all of it. A lock taken with Hold lasts a lease: a holder that works longer keeps it by
// extending it, and one that died (its context ended, its release never ran) loses it one lease later.
func TestShedLockHoldOutlivesItsLeaseAndADeadHolderDoesNot(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	const lease = 900 * time.Millisecond
	holder, other := lock.New(db), lock.New(db)

	alive, die := context.WithCancel(ctx)
	defer die()
	release, ok, err := holder.Hold(alive, "lbc-c1", lease, 0)
	if err != nil || !ok {
		t.Fatalf("hold: ok=%v err=%v", ok, err)
	}
	// Three leases of work: nobody else gets in.
	for end := time.Now().Add(3 * lease); time.Now().Before(end); time.Sleep(lease / 4) {
		if _, ok, err := other.Hold(ctx, "lbc-c1", lease, 0); err != nil || ok {
			t.Fatalf("a working holder lost its lock after its first lease: ok=%v err=%v", ok, err)
		}
	}
	// The holder dies. Its lock is free within one lease and a margin, not after the 20 minutes its work could take.
	die()
	died := time.Now()
	taken, ok, err := other.Hold(ctx, "lbc-c1", lease, 3*lease)
	if err != nil || !ok {
		t.Fatalf("a dead holder's lock was not taken over within three leases: ok=%v err=%v", ok, err)
	}
	if waited := time.Since(died); waited > 2*lease {
		t.Fatalf("the dead holder's lock lasted %s, want about one lease (%s)", waited, lease)
	}
	// The dead holder's release, should it still run, frees nothing of the new owner's.
	release()
	if _, ok, _ := holder.Hold(ctx, "lbc-c1", lease, 0); ok {
		t.Fatal("a late release of the dead holder freed the next owner's lock")
	}
	// A release frees the lock at once, and stops the extends: nothing holds it afterwards.
	taken()
	again, ok, err := holder.Hold(ctx, "lbc-c1", lease, 0)
	if err != nil || !ok {
		t.Fatalf("after a release: ok=%v err=%v", ok, err)
	}
	again()
	time.Sleep(lease / 2) // an extend still running would push lockUntil out again
	if ok, err := other.Lock(ctx, "lbc-c1", lease, time.Now().UTC()); err != nil || !ok {
		t.Fatalf("the lock was held after its release: ok=%v err=%v", ok, err)
	}
}

// The same short UPDATE must free the lock whether the work finishes early, just before its deadline or just after.
func TestShedLockReleaseAroundDeadline(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	if err := db.C("shedLock").Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// With the database an hour behind, a release using process time would leave the lock held.
	if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION slow_release() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_sleep(CASE WHEN NEW.id LIKE 'blocked%' THEN 0.6 ELSE 0.07 END); RETURN NEW; END $$;
		CREATE TRIGGER slow_release BEFORE UPDATE ON "shedLock" FOR EACH ROW EXECUTE FUNCTION slow_release();
		CREATE FUNCTION public.clock_timestamp() RETURNS timestamptz LANGUAGE sql AS $$
			SELECT pg_catalog.clock_timestamp() - interval '1 hour' $$;
		DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = public, pg_catalog', current_database()); END $$`); err != nil {
		t.Fatal(err)
	}
	db.Pool.Reset()
	l := lock.New(db)
	for _, tt := range []struct {
		name    string
		left    time.Duration
		blocked bool
	}{
		{"early", 300 * time.Millisecond, false},
		{"just before", 35 * time.Millisecond, false},
		{"just after", 0, false},
		{"blocked before", 35 * time.Millisecond, true},
		{"blocked after", 0, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			run, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
			defer cancel()
			_, release, ok, err := l.HoldWork(run, tt.name, 30*time.Second, 0)
			if err != nil || !ok {
				t.Fatalf("hold: ok=%v err=%v", ok, err)
			}
			deadline, _ := run.Deadline()
			if tt.left == 0 {
				<-run.Done()
			} else {
				time.Sleep(time.Until(deadline) - tt.left)
			}
			start := time.Now()
			release()
			if tt.left > 0 && !start.Before(deadline) {
				t.Fatal("missed the pre-deadline window")
			}
			if took := time.Since(start); took < 70*time.Millisecond || took > 300*time.Millisecond {
				t.Errorf("release with %s left took %s", deadline.Sub(start), took)
			}
			var held bool
			err = db.Pool.QueryRow(ctx, `SELECT (doc->>'lockUntil')::timestamptz > clock_timestamp() FROM "shedLock" WHERE id=$1`, tt.name).Scan(&held)
			if err != nil || held != tt.blocked {
				t.Errorf("release with %s left: held=%v, want %v: %v", deadline.Sub(start), held, tt.blocked, err)
			}
		})
	}
}

func TestShedLockReleaseWithClockRefreshDue(t *testing.T) {
	for _, tt := range []struct {
		name string
		left time.Duration
	}{{"before", 75 * time.Millisecond}, {"after", 0}} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, db := t.Context(), freshPG(t)
			if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION public.clock_timestamp() RETURNS timestamptz LANGUAGE sql AS $$
				SELECT pg_catalog.clock_timestamp() FROM pg_sleep(0.5) $$;
				DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET search_path = public, pg_catalog', current_database()); END $$`); err != nil {
				t.Fatal(err)
			}
			db.Pool.Reset()
			l := lock.New(db)
			// Fail the first sample so a retry is due in five seconds, before the first lease extension.
			sample, stop := context.WithTimeout(ctx, 100*time.Millisecond)
			defer stop()
			l.Now(sample)
			if sample.Err() != context.DeadlineExceeded {
				t.Fatal("expected the slow clock query to time out")
			}
			run, cancel := context.WithTimeout(ctx, 5500*time.Millisecond)
			defer cancel()
			_, release, ok, err := l.HoldWork(run, tt.name, 30*time.Second, 0)
			if err != nil || !ok {
				t.Fatalf("hold: ok=%v err=%v", ok, err)
			}
			deadline, _ := run.Deadline()
			if tt.left == 0 {
				<-run.Done()
			} else {
				time.Sleep(time.Until(deadline) - tt.left)
			}
			start := time.Now()
			release()
			if tt.left > 0 && !start.Before(deadline) {
				t.Fatal("missed the pre-deadline window")
			}
			if took := time.Since(start); took > 300*time.Millisecond {
				t.Errorf("release waited %s for the clock", took)
			}
			var until time.Time
			if err := db.Pool.QueryRow(ctx, `SELECT (doc->>'lockUntil')::timestamptz FROM "shedLock" WHERE id=$1`, tt.name).Scan(&until); err != nil {
				t.Fatal(err)
			}
			if remaining := time.Until(until); remaining > 0 {
				t.Errorf("release with %s left kept the lock for another %s", deadline.Sub(start), remaining)
			}
		})
	}
}

func TestShedLockReleaseDuringClockRefresh(t *testing.T) {
	ctx, db := t.Context(), freshPG(t)
	// Give this database a distinct clock so a refresh that just returns process time cannot pass.
	if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION public.clock_timestamp() RETURNS timestamptz LANGUAGE sql AS $$
		SELECT pg_catalog.clock_timestamp() + interval '1 hour' $$`); err != nil {
		t.Fatal(err)
	}
	l := lock.New(db)
	cfg := db.Pool.Config()
	cfg.ConnConfig.RuntimeParams["search_path"] = "public,pg_catalog"
	db.Pool.Close()
	l.Now(ctx) // failed sample: the next refresh is due in five seconds instead of a minute
	started := make(chan struct{})
	type refresh struct{}
	cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
		if ctx.Value(refresh{}) != nil {
			close(started)
			_, err := conn.Exec(ctx, "SELECT pg_sleep(1.5)")
			return true, err
		}
		return true, nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	db.Pool = pool
	run, cancel := context.WithTimeout(ctx, 5500*time.Millisecond)
	defer cancel()
	var releases []func()
	for _, name := range []string{"before", "after"} {
		_, release, ok, err := l.HoldWork(run, name, 30*time.Second, 0)
		if err != nil || !ok {
			t.Fatalf("hold: ok=%v err=%v", ok, err)
		}
		releases = append(releases, release)
	}
	time.Sleep(5 * time.Second)
	refreshed := make(chan time.Time, 1)
	go func() { refreshed <- lock.New(db).Now(context.WithValue(ctx, refresh{}, true)) }()
	select {
	case <-started:
	case <-run.Done():
		t.Fatal("clock refresh did not start before the work deadline")
	}
	inventory, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	if now := l.Now(inventory); run.Err() != nil || time.Since(now).Abs() > 200*time.Millisecond {
		t.Error("a concurrent clock reader did not return the cached time before the work deadline")
	}
	releases[0]()
	if run.Err() != nil {
		t.Error("release waited for the refresh past the work deadline")
	}
	<-run.Done()
	releases[1]()
	var free int
	if err := db.Pool.QueryRow(inventory, `SELECT count(*) FROM "shedLock" WHERE (doc->>'lockUntil')::timestamptz <= pg_catalog.clock_timestamp()`).Scan(&free); err != nil || free != 2 {
		t.Errorf("before inventory deadline: %d locks free, want 2: %v", free, err)
	}
	// Waiting for a connection is not part of the clock query's round trip.
	now := <-refreshed
	var dbNow time.Time
	if err := db.Pool.QueryRow(ctx, "SELECT public.clock_timestamp()").Scan(&dbNow); err != nil {
		t.Fatal(err)
	}
	if delta := now.Sub(dbNow); delta.Abs() > 200*time.Millisecond || l.Now(ctx).Sub(dbNow).Abs() > 200*time.Millisecond {
		t.Errorf("refreshed clock off by %s, cached time %v, database time %v", delta, l.Now(ctx), dbNow)
	}
}

// The context HoldWork gives the work lasts as long as the lock: past a lease while it is extended, to the end when
// the lock is released or someone else has it, and no longer than a lease when the database does not answer.
func TestShedLockHoldWorkEndsWithItsLock(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	l := lock.New(db)
	const lease = 3 * time.Second
	hold := func(name string) (context.Context, func()) {
		t.Helper()
		work, release, ok, err := l.HoldWork(ctx, name, lease, 0)
		if err != nil || !ok {
			t.Fatalf("%s: ok=%v err=%v", name, ok, err)
		}
		return work, release
	}
	ended := func(what string, work context.Context) {
		t.Helper()
		select {
		case <-work.Done():
		case <-time.After(lease):
			t.Fatalf("%s: the work goes on", what)
		}
	}

	work, release := hold("released")
	time.Sleep(2 * lease)
	if work.Err() != nil {
		t.Fatal("work that holds its lock was ended")
	}
	release()
	ended("released", work)

	// The work's ctx can pin an advisory lock session, which one long statement keeps busy: the renewals run beside it.
	if err := db.WithTryAdvisoryLock(ctx, "pinned", func(pinned context.Context) error {
		work, release, ok, err := l.HoldWork(pinned, "beside", lease, 0)
		if err != nil || !ok {
			return fmt.Errorf("ok=%v err=%v", ok, err)
		}
		defer release()
		return db.WithTx(work, func(ctx context.Context) error {
			tx, err := db.Tx(ctx)
			if err == nil {
				_, err = tx.Exec(ctx, "SELECT pg_sleep($1)", (2 * lease).Seconds())
			}
			return err
		})
	}); err != nil {
		t.Fatalf("work on a pinned session: %v", err)
	}

	work, release = hold("taken")
	if _, err := db.C("shedLock").SetByID(ctx, "taken", pgdoc.M{"lockedBy": "other-host"}, nil); err != nil {
		t.Fatal(err)
	}
	ended("taken by another", work)
	release()

	// One extend that fails is tried again in time: the lock is this holder's until its lease is over.
	for _, sql := range []string{
		`CREATE FUNCTION no_extend() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'away'; END $$`,
		`CREATE TRIGGER no_extend BEFORE UPDATE ON "shedLock" FOR EACH ROW EXECUTE FUNCTION no_extend()`,
	} {
		if _, err := db.Pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	work, release = hold("one extend fails")
	time.Sleep(lease * 2 / 5)
	if _, err := db.Pool.Exec(ctx, `DROP FUNCTION no_extend CASCADE`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(lease)
	if work.Err() != nil {
		t.Fatal("one failed extend ended the work")
	}
	release()

	// A grant that comes when its lease is all but over is none, and leaves the lock free.
	late, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = late.Rollback(ctx) }()
	if _, err := late.Exec(ctx, `LOCK TABLE "shedLock" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(lease, func() { _ = late.Rollback(ctx) })
	if _, _, ok, err := l.HoldWork(ctx, "late", lease, 0); err == nil || ok {
		t.Fatalf("a grant after a whole lease: ok=%v err=%v", ok, err)
	}
	_, release = hold("late")
	release()

	work, release = hold("cut off")
	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a failed check must not leave the table locked
	if _, err := tx.Exec(ctx, `LOCK TABLE "shedLock" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ended("no answer from the database", work)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	release()
}
