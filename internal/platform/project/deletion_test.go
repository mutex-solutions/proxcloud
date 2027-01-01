package project

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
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

// The management API can fail the Application delete while its orphan list is healthy.
// That used to leave a DELETED project that the sweep would never retry.
func TestProjectDeletionRetriesIncompleteTeardown(t *testing.T) {
	for _, tc := range []struct {
		name, start     string
		manual, unowned bool
	}{
		{"legacy resumes automatically", StatusDeleted, false, false},
		{"operator skips backoff", StatusDeleteInProgress, true, false},
		{"ownership refusal waits for operator", StatusDeleted, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db := t.Context(), kamajiGroupsLeaseDB(t)
			repo := NewRepo(db)
			svc := NewService(repo, nil, nil, nil, nil)
			cr := cloud.NewRepo(db)
			es := externalservice.NewService(externalservice.NewRepo(db), nil)
			h := NewHandler(svc, nil, nil, nil, nil, nil, cr, es, nil, nil, "")
			kube := &teardownKube{}
			h.SetKamaji(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
				return kamaji.NewWithAPI(kube, kamaji.Config{ArgoNamespace: "argocd"}, es.ID), nil
			})
			if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": "k8s", "type": "CLOUD", "config": pgdoc.M{"provider": "kamaji"}}); err != nil {
				t.Fatal(err)
			}
			services := []any{pgdoc.M{"serviceId": "k8s"}}
			var poolDeletes atomic.Int32
			if !tc.unowned {
				// The pool is a cluster dependency even when no release is pending yet.
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api2/json/pools/pc-p":
						_, _ = io.WriteString(w, `{"data":{"poolid":"pc-p","members":[]}}`)
					case r.Method == http.MethodDelete && r.URL.Path == "/api2/json/pools/pc-p":
						poolDeletes.Add(1)
						_, _ = io.WriteString(w, `{"data":null}`)
					case r.Method == http.MethodGet:
						_, _ = io.WriteString(w, `{"data":[]}`)
					default:
						t.Errorf("unexpected Proxmox write: %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusBadRequest)
					}
				}))
				t.Cleanup(srv.Close)
				if _, err := db.C("externalService").InsertOne(ctx, pgdoc.M{"_id": "compute", "type": "CLOUD", "config": pgdoc.M{"provider": "proxmox"}}); err != nil {
					t.Fatal(err)
				}
				services = append(services, pgdoc.M{"serviceId": "compute"})
				h.sdnLock = lock.New(db)
				h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
					return pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "test", Secret: "test"}, es.ID, "")
				})
			}
			now := time.Now().UTC().Truncate(time.Second)
			past := now.Add(-time.Hour)
			if _, err := repo.Insert(ctx, &Project{ID: "p", Status: tc.start, ScheduledForDeletionAt: &past, Services: services}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.C("cloudResource").InsertOne(ctx, pgdoc.M{"_id": "row", "projectId": "p", "serviceId": "k8s", "externalId": "cluster", "type": cloud.TypeKubernetesCluster}); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			charges := 0
			sweep := func(want int) {
				t.Helper()
				// A fresh job knows nothing about previous attempts unless it reads the document.
				job := NewDeletionJob(NewRepo(db), resourceDeleterFunc(h.TeardownProject), slog.New(slog.NewJSONHandler(&logs, nil)))
				job.now = func() time.Time { return now }
				job.SetFinalCharger(func(context.Context, *Project) error { charges++; return nil })
				if n, err := job.ExecuteAll(ctx); err != nil || n != want {
					t.Fatalf("sweep removed %d, want %d: %v", n, want, err)
				}
			}
			for i, delay := range []time.Duration{10 * time.Minute, 30 * time.Minute, time.Hour, time.Hour} {
				sweep(0)
				if n := poolDeletes.Load(); n != 0 {
					t.Fatalf("attempt %d: Proxmox pool deleted before the cluster: %d deletes", i+1, n)
				}
				p, err := repo.FindByID(ctx, "p")
				next := now.Add(delay)
				if err != nil || p == nil || p.Status != StatusDeleteInProgress || p.DeletionRetry == nil || p.DeletionRetry.NextAt == nil || !p.DeletionRetry.NextAt.Equal(next) {
					t.Fatalf("attempt %d: want next retry at %s, got %+v, %v", i+1, next, p, err)
				}
				now = next.Add(-time.Second)
				sweep(0)
				if kube.deletes != i+1 || strings.Count(logs.String(), `"alert":"project_deletion_incomplete"`) != i+1 || !strings.Contains(logs.String(), next.Format(time.RFC3339)) {
					t.Fatalf("attempt %d: got %d delete calls, logs %s", i+1, kube.deletes, &logs)
				}
				if i < 3 {
					now = next
				}
			}
			if tc.unowned {
				// A foreign Application still matching the cached name must not be deleted or polled.
				kube.foreign = true
				now = now.Add(time.Second)
				sweep(0)
				p, err := repo.FindByID(ctx, "p")
				if err != nil || p == nil || p.Status != StatusDeleted || p.DeletionRetry == nil || p.DeletionRetry.NextAt != nil {
					t.Fatalf("want an operator hold, got %+v, %v", p, err)
				}
				now = now.Add(24 * time.Hour)
				sweep(0)
				if kube.reads != 5 || kube.deletes != 4 || strings.Count(logs.String(), `"alert":"project_deletion_incomplete"`) != 5 {
					t.Fatalf("foreign application was polled or deleted: %d reads, %d deletes, logs %s", kube.reads, kube.deletes, &logs)
				}
			}
			kube.foreign, kube.ready = false, true
			if tc.manual {
				if p, accepted, err := svc.DeleteNowIdempotent(ctx, "p"); err != nil || !accepted || p.Status != StatusDeleteInProgress {
					t.Fatalf("operator retry: %+v, %v, %v", p, accepted, err)
				}
			} else {
				now = now.Add(time.Second) // backoff ends without an operator request
			}
			sweep(1)
			if !tc.unowned && poolDeletes.Load() != 1 {
				t.Fatal("Proxmox pool was not deleted after the cluster")
			}
			wantCharges := 0
			if tc.start != StatusDeleted {
				wantCharges = 1
			}
			if p, err := repo.FindByID(ctx, "p"); err != nil || p != nil || charges != wantCharges || kube.deletes != 5 {
				t.Fatalf("recovered: project %+v, err %v, charges %d, deletes %d", p, err, charges, kube.deletes)
			}
		})
	}
}

func TestDeletionRetryLogsTeardownError(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		err        error
	}{
		{"local blocker", `"err":"function builds still stopping"`, errors.New("function builds still stopping")},
		{"provider refusal", `"err":"kubernetes api: 403"`, &kamajik8s.APIError{Status: http.StatusForbidden, Message: "sensitive provider response"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, repo := t.Context(), NewRepo(kamajiGroupsLeaseDB(t))
			insertDueProject(t, repo, "p")
			now := time.Now().UTC().Truncate(time.Second)
			if ok, err := repo.col.SetByID(ctx, "p", pgdoc.M{"deletionRetry": deletionRetry{Step: 1, NextAt: &now}}, nil); err != nil || !ok {
				t.Fatalf("seed retry: %v, %v", ok, err)
			}
			var logs bytes.Buffer
			job := NewDeletionJob(repo, resourceDeleterFunc(func(context.Context, string) error { return tc.err }), slog.New(slog.NewJSONHandler(&logs, nil)))
			job.now = func() time.Time { return now }
			if n, err := job.ExecuteAll(ctx); err != nil || n != 0 {
				t.Fatalf("sweep removed %d: %v", n, err)
			}
			got := logs.String()
			if !strings.Contains(got, tc.want) || !strings.Contains(got, `"nextAttemptAt":"`+now.Add(30*time.Minute).Format(time.RFC3339)+`"`) ||
				strings.Contains(got, `"resources"`) || strings.Contains(got, "sensitive provider response") {
				t.Fatalf("want retry time and safe error without an unknown resource count, got %s", got)
			}
		})
	}
}

type teardownKube struct {
	kamaji.K8sAPI
	ready, foreign bool
	reads, deletes int
}

func (k *teardownKube) GetApplication(context.Context, string, string) (map[string]any, error) {
	k.reads++
	labels := pgdoc.M{kamaji.LabelManagedBy: kamaji.ManagedByValue, kamaji.LabelService: "k8s", kamaji.LabelProject: "p"}
	if k.foreign {
		labels[kamaji.LabelProject] = "other"
	}
	return map[string]any{"metadata": map[string]any{"name": "cluster", "namespace": "argocd", "labels": map[string]any(labels)},
		"spec": map[string]any{"destination": map[string]any{"namespace": kamaji.NamespaceFor("p")}}}, nil
}

func (k *teardownKube) DeleteApplication(context.Context, string, string) error {
	k.deletes++
	if !k.ready {
		return errors.New("temporarily unavailable")
	}
	return nil
}

func (*teardownKube) ListSecrets(context.Context, string, string) ([]map[string]any, error) {
	return nil, nil
}

func (*teardownKube) ListApplications(context.Context, string, string) ([]map[string]any, error) {
	return nil, nil
}

func (*teardownKube) GetNamespace(context.Context, string) (map[string]any, error) {
	return nil, nil
}

// The last interval is charged from the rows that the teardown removes: while the charge fails, nothing may be torn down.
func TestDeletionWaitsForItsFinalCharge(t *testing.T) {
	ctx, repo := t.Context(), NewRepo(kamajiGroupsLeaseDB(t))
	insertDueProject(t, repo, "p")
	torn, chargeErr := 0, errors.New("database away")
	job := NewDeletionJob(repo, resourceDeleterFunc(func(context.Context, string) error { torn++; return nil }), nil)
	job.SetFinalCharger(func(context.Context, *Project) error { return chargeErr })
	if n, err := job.ExecuteAll(ctx); n != 0 || err != nil || torn != 0 {
		t.Fatalf("went on without the final charge: deleted %d, torn down %d, %v", n, torn, err)
	}
	if p, err := repo.FindByID(ctx, "p"); err != nil || p == nil || p.Status != StatusDeleteInProgress {
		t.Fatalf("the project is not kept for the next sweep: %+v %v", p, err)
	}
	chargeErr = nil
	if n, err := job.ExecuteAll(ctx); n != 1 || err != nil || torn != 1 {
		t.Fatalf("the next sweep: deleted %d, torn down %d, %v", n, torn, err)
	}
}

// The sweep read the project as due. A deletion cancelled and scheduled again meanwhile has its own days of grace.
func TestSweepLeavesAProjectThatIsNotDueAnyMore(t *testing.T) {
	ctx, repo := t.Context(), NewRepo(kamajiGroupsLeaseDB(t))
	due, later := time.Now().UTC().Add(-2*deletionGrace).Truncate(time.Second), time.Now().UTC().Truncate(time.Second)
	torn := 0
	job := NewDeletionJob(repo, resourceDeleterFunc(func(context.Context, string) error { torn++; return nil }), nil)
	for name, now := range map[string]pgdoc.M{
		"cancelled":               {"status": StatusEnabled, "scheduledForDeletionAt": nil},
		"cancelled and disabled":  {"status": StatusDisabled, "scheduledForDeletionAt": nil},
		"cancelled and scheduled": {"status": StatusScheduledForDeletion, "scheduledForDeletionAt": later},
	} {
		if _, err := repo.Insert(ctx, &Project{ID: name, Status: StatusScheduledForDeletion, ScheduledForDeletionAt: &due}); err != nil {
			t.Fatal(err)
		}
		read, err := repo.FindByID(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := repo.col.SetByID(ctx, name, now, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if job.deleteProject(ctx, read) || torn != 0 {
			t.Errorf("%s: torn down %d times", name, torn)
		}
		if p, err := repo.FindByID(ctx, name); err != nil || p == nil || p.Status != now["status"] {
			t.Errorf("%s: left as %+v %v", name, p, err)
		}
	}
}

// Both can begin after a deletion was scheduled, so the sweep and the removal of the document ask again.
func TestDeletionWaitsForMigrationsAndMetal(t *testing.T) {
	ctx, db := t.Context(), kamajiGroupsLeaseDB(t)
	repo := NewRepo(db)
	insertDueProject(t, repo, "p")
	torn, lease := 0, ""
	repo.SetMetalBlockingLease(func(context.Context, string) (string, error) { return lease, nil })
	job := NewDeletionJob(repo, resourceDeleterFunc(func(context.Context, string) error { torn++; return nil }), nil)
	held := func(what string) {
		t.Helper()
		if n, err := job.ExecuteAll(ctx); n != 0 || err != nil || torn != 0 {
			t.Errorf("%s: deleted %d, torn down %d, %v", what, n, torn, err)
		}
	}
	if err := db.C("pveMigration").Upsert(ctx, "m", pgdoc.M{"projectId": "p", "state": "ready"}); err != nil {
		t.Fatal(err)
	}
	held("open migration")
	if err := db.C("pveMigration").Upsert(ctx, "m", pgdoc.M{"projectId": "p", "state": "live"}); err != nil {
		t.Fatal(err)
	}
	lease = "ml-1"
	held("metal lease")
	if err := repo.Delete(ctx, "p"); err == nil {
		t.Error("the document went under a metal lease")
	}
	if p, err := repo.FindByID(ctx, "p"); err != nil || p == nil {
		t.Fatal("the project is gone", err)
	}
	lease = ""
	if n, err := job.ExecuteAll(ctx); n != 1 || err != nil || torn != 1 {
		t.Errorf("nothing holds it: deleted %d, torn down %d, %v", n, torn, err)
	}
}
