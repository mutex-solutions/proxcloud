package project

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
)

func insertDueProject(t *testing.T, repo *Repo, id string) {
	t.Helper()
	past := time.Now().UTC().Add(-2 * deletionGrace)
	if _, err := repo.Insert(t.Context(), &Project{ID: id, Status: StatusDeleteInProgress, ScheduledForDeletionAt: &past}); err != nil {
		t.Fatal(err)
	}
}

// The first replica's run is cut off while a teardown still finishes a network change, and the database drops all of its
// sessions: no other sweep may start before that teardown has returned.
func TestDeletionSweepOutlivesCronLeaseAndSessions(t *testing.T) {
	other := kamajiGroupsLeaseDB(t)
	name := "sweep_" + pgdoc.NewID()
	db, err := pgdoc.Connect(t.Context(), other.Pool.Config().ConnString()+"&application_name="+name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(context.Background())
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	run, stop := context.WithCancel(ctx)
	repo := NewRepo(db)
	insertDueProject(t, repo, "first")
	started, draining, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	job := NewDeletionJob(repo, resourceDeleterFunc(func(ctx context.Context, id string) error {
		if id == "first" {
			close(started)
			<-ctx.Done()
		} else {
			// The deadline arrives during the late project's non-cancellable SDN apply.
			stop()
			<-ctx.Done()
			close(draining)
			<-finish
		}
		return ctx.Err()
	}), nil)
	job.recheckEvery, job.lease = 10*time.Millisecond, 2*time.Second
	now := time.Now().UTC()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = scheduler.New(lock.New(db)).RunLocked(run, "executeProjectDeletion", 30*time.Minute, 0, now, func(ctx context.Context) {
			_, _ = job.ExecuteAll(ctx)
		})
	}()
	defer func() { stop(); <-done }()
	defer close(finish)
	select {
	case <-started:
		insertDueProject(t, repo, "late")
	case <-ctx.Done():
		t.Fatal("first project did not start")
	}
	select {
	case <-draining:
	case <-ctx.Done():
		t.Fatal("late project did not start")
	}
	var dropped int
	if err := other.Pool.QueryRow(ctx, "SELECT count(pg_terminate_backend(pid)) FROM pg_stat_activity WHERE application_name = $1", name).
		Scan(&dropped); err != nil || dropped == 0 {
		t.Fatalf("dropped %d sessions of the first replica: %v", dropped, err)
	}
	db.Pool.Reset()
	time.Sleep(job.lease + job.lease/4) // only a lease that is still extended lasts this long

	second := NewDeletionJob(NewRepo(other), resourceDeleterFunc(func(context.Context, string) error { return nil }), nil)
	// A manual run and a new cron fire after ShedLock expires must both skip the sweep.
	if _, err := second.ExecuteAll(ctx); !errors.Is(err, ErrDeletionSweepRunning) {
		t.Fatalf("manual run: %v", err)
	}
	var sweepErr error
	ran, err := scheduler.New(lock.New(other)).RunLocked(ctx, "executeProjectDeletion", 30*time.Minute, 0, now.Add(31*time.Minute), func(ctx context.Context) {
		_, sweepErr = second.ExecuteAll(ctx)
	})
	if !ran || err != nil || !errors.Is(sweepErr, ErrDeletionSweepRunning) {
		t.Fatalf("second cron: ran=%v err=%v sweep=%v", ran, err, sweepErr)
	}
	finish <- struct{}{}
	<-done
	if n, err := second.ExecuteAll(ctx); err != nil || n != 2 {
		t.Fatalf("after the first sweep returned: deleted %d, err %v; want 2", n, err)
	}
}

func TestDeletionSweepPicksUpNewProjects(t *testing.T) {
	repo := NewRepo(kamajiGroupsLeaseDB(t))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	insertDueProject(t, repo, "slow")
	started := make(chan string)
	release := make(chan struct{})
	job := NewDeletionJob(repo, resourceDeleterFunc(func(ctx context.Context, id string) error {
		select {
		case started <- id:
		case <-ctx.Done():
			return ctx.Err()
		}
		switch id {
		case "slow":
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		case "failed":
			return errors.New("retry next sweep")
		}
		return nil
	}), nil)
	job.recheckEvery = 10 * time.Millisecond
	var n int
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		n, err = job.ExecuteAll(ctx)
	}()
	defer func() { cancel(); <-done }()

	for _, want := range []string{"slow", "failed", "later"} {
		if want != "slow" {
			insertDueProject(t, repo, want)
		}
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("started %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("did not start %s while slow was running", want)
		}
	}
	for {
		p, err := repo.FindByID(ctx, "later")
		if err != nil {
			t.Fatal(err)
		}
		if p == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	select {
	case id := <-started:
		t.Fatalf("started %s again in the same sweep", id)
	case <-done:
		if n != 2 || err != nil {
			t.Fatalf("deleted %d, err %v; want both slow and later deleted", n, err)
		}
	}
}

func TestDeletionSweepStopsWithoutItsLease(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	repo := NewRepo(db)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	insertDueProject(t, repo, "first")
	var late atomic.Bool
	job := NewDeletionJob(repo, resourceDeleterFunc(func(work context.Context, id string) error {
		if id != "first" {
			late.Store(true)
			return nil
		}
		if ok, err := db.C("shedLock").SetFieldsOne(ctx, pgdoc.M{"_id": deletionSweepLock}, pgdoc.M{"lockedBy": "another replica"}, nil); err != nil || !ok {
			t.Errorf("take the lease over: %v %v", ok, err)
		}
		<-work.Done()
		insertDueProject(t, repo, "late")
		time.Sleep(100 * time.Millisecond) // several rechecks
		return work.Err()
	}), nil)
	job.recheckEvery, job.lease = 10*time.Millisecond, 2*time.Second
	if n, err := job.ExecuteAll(ctx); n != 0 || ctx.Err() != nil || late.Load() {
		t.Fatalf("deleted %d, err %v, test context %v, started another project: %v", n, err, ctx.Err(), late.Load())
	}
}

func TestDeletionClaimsOnlyTheSelectedSchedule(t *testing.T) {
	db := kamajiGroupsLeaseDB(t)
	ctx, repo := t.Context(), NewRepo(db)
	svc := NewService(repo, nil, nil, nil, nil)
	past := time.Now().UTC().Add(-2 * deletionGrace)
	for _, id := range []string{"again", "same"} {
		p, err := repo.Insert(ctx, &Project{ID: id, Name: "old", Status: StatusEnabled})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.ScheduleDeletion(ctx, p, false); err != nil {
			t.Fatal(err)
		}
		if _, err := db.C("project").SetByID(ctx, id, pgdoc.M{"scheduledForDeletionAt": past, "billingStoppedAt": past}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var charged []*Project
	torn := 0
	job := NewDeletionJob(repo, resourceDeleterFunc(func(context.Context, string) error { torn++; return nil }), nil)
	job.SetFinalCharger(func(_ context.Context, p *Project) error { charged = append(charged, p); return nil })
	due, err := repo.ScheduledForDeletion(ctx, time.Now().UTC())
	if err != nil || len(due) != 2 {
		t.Fatal(due, err)
	}
	selected := map[string]*Project{due[0].ID: &due[0], due[1].ID: &due[1]}

	p, err := svc.CancelDeletion(ctx, "again")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = svc.ScheduleDeletion(ctx, p, false); err != nil {
		t.Fatal(err)
	}
	if job.deleteProject(ctx, selected["again"]) || torn != 0 || len(charged) != 0 {
		t.Fatalf("a stale selection started the teardown: torn %d, charged %d", torn, len(charged))
	}
	if p, err = repo.FindByID(ctx, "again"); err != nil || p == nil || p.Status != StatusScheduledForDeletion ||
		!p.ScheduledForDeletionAt.After(past) || !p.BillingStoppedAt.After(past) {
		t.Fatalf("the new schedule was overwritten: %+v %v", p, err)
	}

	stopped := past.Add(time.Minute).Truncate(time.Millisecond)
	if _, err := db.C("project").SetByID(ctx, "same", pgdoc.M{"name": "new", "billingStoppedAt": stopped}, nil); err != nil {
		t.Fatal(err)
	}
	if !job.deleteProject(ctx, selected["same"]) || torn != 1 || len(charged) != 1 {
		t.Fatalf("the selected schedule was not claimed: torn %d, charged %d", torn, len(charged))
	}
	if got := charged[0]; got.Name != "new" || got.Status != StatusDeleteInProgress || !got.BillingStoppedAt.Equal(stopped) {
		t.Fatalf("charged a stale project: %+v", got)
	}
}
