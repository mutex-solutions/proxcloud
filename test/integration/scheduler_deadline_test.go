//go:build integration

package integration

import (
	"context"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
)

// A run gets a context that ends before its lock can be taken by another pod, and its lock is released whatever
// ended the run: a job that hangs no longer runs on beside the next pod's copy of it.
func TestSchedulerRunHasADeadlineAndStopsWithTheProcess(t *testing.T) {
	db := freshPG(t)
	l := lock.New(db)
	s := scheduler.New(l)

	// atMostFor 2 s: the run is cut at 1.8 s, and the job sees why.
	var deadline time.Duration
	var cause error
	start := time.Now()
	ran, err := s.RunLocked(context.Background(), "hangs", 2*time.Second, 0, l.Now(context.Background()), func(ctx context.Context) {
		d, _ := ctx.Deadline()
		deadline = time.Until(d)
		<-ctx.Done() // a job that never returns by itself
		cause = ctx.Err()
	})
	if err != nil || !ran || cause != context.DeadlineExceeded {
		t.Fatalf("ran=%v err=%v cause=%v", ran, err, cause)
	}
	if took := time.Since(start); took < 1500*time.Millisecond || took > 2*time.Second || deadline > 1800*time.Millisecond {
		t.Fatalf("the run took %s with %s to its deadline, want it cut just before the lock's 2 s", took, deadline)
	}
	// The lock was released though the run's context had ended: the next fire runs.
	if ran, err := s.RunLocked(context.Background(), "hangs", 2*time.Second, 0, l.Now(context.Background()), func(context.Context) {}); err != nil || !ran {
		t.Fatalf("the lock of a run that was cut was not released: ran=%v err=%v", ran, err)
	}

	// A process that stops tells the job that is running, and waits for it.
	started, ended := make(chan struct{}, 1), make(chan error, 8)
	if err := s.Register(scheduler.Job{Name: "sweep", Spec: "* * * * * *", AtMostFor: time.Minute, Fn: func(ctx context.Context) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		ended <- ctx.Err()
	}}); err != nil {
		t.Fatal(err)
	}
	s.Start()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the job never fired")
	}
	grace, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	stop := time.Now()
	if !s.Shutdown(grace) {
		t.Fatal("the cancelled job did not return")
	}
	if took := time.Since(stop); took < 250*time.Millisecond || took > 3*time.Second {
		t.Fatalf("shutdown took %s: want the grace, then a cancel the job follows", took)
	}
	select {
	case err := <-ended:
		if err != context.Canceled {
			t.Fatalf("the job ended with %v", err)
		}
	default:
		t.Fatal("shutdown returned before the job did")
	}
}

// The lock's clock is the database's: two pods whose own clocks differ agree on when a lock ends.
func TestShedLockNowIsTheDatabaseClock(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	l := lock.New(db)
	var dbNow time.Time
	if err := db.Pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&dbNow); err != nil {
		t.Fatal(err)
	}
	if d := l.Now(ctx).Sub(dbNow); d < -time.Second || d > time.Second {
		t.Fatalf("Now is %s off the database's clock", d)
	}
}
