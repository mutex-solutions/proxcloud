//go:build integration

package main

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// timerDB is a PostgreSQL of this test's own (the other databases of this package are opt-in and CI has none).
func timerDB(t *testing.T) *pgdoc.DB {
	t.Helper()
	c, err := tcpostgres.Run(t.Context(), "postgres:17-alpine", tcpostgres.BasicWaitStrategies())
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	dsn, err := c.ConnectionString(t.Context(), "sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db, err := pgdoc.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	return db
}

// The maintenance jobs run on a site whose scheduler is off, and then no charge job starts with them. Their own switch
// stops them and leaves the scheduler alone.
func TestMaintenanceRunsWithBillingOff(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	l := lock.New(timerDB(t))
	for _, tc := range []struct {
		name                   string
		schedulerOn, off       bool
		wantCharge, wantUpkeep bool
	}{
		{"scheduler off, as installed", false, false, false, true},
		{"scheduler on", true, false, true, true},
		{"a restored database", false, true, false, false},
		{"maintenance off alone", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var charges, upkeep atomic.Int32
			job := func(name string, n *atomic.Int32) scheduler.Job {
				return scheduler.Job{Name: t.Name() + name, Spec: "* * * * * *", AtMostFor: time.Minute, Fn: func(context.Context) { n.Add(1) }}
			}
			sched, maintenance := scheduler.New(l), scheduler.New(l)
			if err := sched.Register(job("charge", &charges)); err != nil {
				t.Fatal(err)
			}
			if err := maintenance.Register(job("upkeep", &upkeep)); err != nil {
				t.Fatal(err)
			}
			var cfg config.Config
			cfg.Jobs.SchedulerEnabled, cfg.Jobs.MaintenanceOff = tc.schedulerOn, tc.off
			startTimers(&cfg, sched, maintenance, log)
			time.Sleep(3500 * time.Millisecond)
			drainTimers(t.Context(), log, sched, maintenance)
			if (charges.Load() > 0) != tc.wantCharge || (upkeep.Load() > 0) != tc.wantUpkeep {
				t.Errorf("%d charge runs and %d maintenance runs", charges.Load(), upkeep.Load())
			}
		})
	}
}

// A stop waits for a maintenance job that runs, and starts none after it.
func TestStopDrainsMaintenance(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	l := lock.New(timerDB(t))
	started, finished := make(chan struct{}, 8), atomic.Int32{}
	maintenance := scheduler.New(l)
	if err := maintenance.Register(scheduler.Job{Name: "slow", Spec: "* * * * * *", AtMostFor: time.Minute, Fn: func(ctx context.Context) {
		started <- struct{}{}
		select {
		case <-time.After(2 * time.Second):
			finished.Add(1)
		case <-ctx.Done():
		}
	}}); err != nil {
		t.Fatal(err)
	}
	startTimers(&config.Config{}, scheduler.New(l), maintenance, log)
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	drainTimers(ctx, log, scheduler.New(l), maintenance)
	if finished.Load() != 1 {
		t.Fatalf("the stop did not wait for the job: %d finished", finished.Load())
	}
	time.Sleep(1500 * time.Millisecond)
	if n := len(started); n != 0 {
		t.Errorf("%d runs after the stop", n)
	}
}

// upkeepCluster is a database cluster with nothing but the backup Secret of one database.
type upkeepCluster struct {
	dbaas.K8sAPI
	sweeps *atomic.Int32
}

func (upkeepCluster) ListApplications(context.Context, string, string) ([]map[string]any, error) {
	return nil, nil
}

func (c upkeepCluster) ListSecretsAllNamespaces(context.Context, string) ([]map[string]any, error) {
	c.sweeps.Add(1)
	return []map[string]any{{"metadata": map[string]any{"name": dbaas.BackupSecretName("pc-d-aaaaaaa1"), "namespace": dbaas.NamespaceFor("p1"),
		"labels": map[string]any{dbaas.LabelProject: "p1"}}}}, nil
}

// A site with the scheduler off, as installed, cleans up after deleted databases and gives its backup buckets their rules
// all the same, by the jobs that main registers.
func TestBackupUpkeepRunsWithBillingOff(t *testing.T) {
	db := timerDB(t)
	if _, err := db.C("externalService").InsertOne(t.Context(), pgdoc.M{"_id": "db", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "dbaas"}}); err != nil {
		t.Fatal(err)
	}
	var sweeps, rules, keys atomic.Int32
	services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	databases := syncjob.New(project.NewRepo(db), services, cloud.NewRepo(db), nil).WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		return dbaas.NewWithAPI(upkeepCluster{sweeps: &sweeps}, dbaas.Config{
			Backup: dbaas.BackupConfig{LimitedKeys: true},
			SharedKey: func(context.Context, string, func(context.Context) ([]string, error)) (string, string, error) {
				keys.Add(1)
				return "", "", nil
			},
			BackupProjects: func(context.Context) ([]string, error) { return []string{"p1"}, nil },
			ExpireBackups:  func(context.Context, string, []string, time.Time) error { rules.Add(1); return nil },
		}, es.ID), nil
	})
	if _, err := databases.Run(t.Context()); err != nil || sweeps.Load() != 0 || rules.Load() != 0 {
		t.Fatalf("the services sync does it, which needs the scheduler: %v, %d sweeps, %d buckets", err, sweeps.Load(), rules.Load())
	}
	var jobs []scheduler.Job
	for _, j := range maintenanceJobs(nil, nil, nil, nil, databases, nil, nil, nil) {
		if j.Name == "databaseSweep" || j.Name == "backupExpiry" {
			j.Spec = "* * * * * *" // instead of every 15 minutes
			jobs = append(jobs, j)
		}
	}
	log, l := slog.New(slog.DiscardHandler), lock.New(db)
	sched, maintenance := scheduler.New(l), scheduler.New(l)
	registerMaintenance(maintenance, jobs, log)
	startTimers(&config.Config{}, sched, maintenance, log)
	time.Sleep(3500 * time.Millisecond)
	drainTimers(t.Context(), log, sched, maintenance)
	if sweeps.Load() == 0 || rules.Load() == 0 || keys.Load() == 0 {
		t.Errorf("%d sweeps, %d buckets and %d looks at the backup keys with the scheduler off", sweeps.Load(), rules.Load(), keys.Load())
	}
}

// restrictedCluster is a management cluster with one cluster of each provider, both with Allowed API CIDRs.
type restrictedCluster struct {
	kamaji.K8sAPI
	patches chan string
}

func (restrictedCluster) ListApplications(_ context.Context, _, selector string) ([]map[string]any, error) {
	id := "pc-c-public"
	if strings.Contains(selector, "=disabled,") {
		id = "pc-c-disabled"
	}
	return []map[string]any{{"metadata": map[string]any{"name": id, "labels": map[string]any{kamaji.LabelProject: "p1"}}}}, nil
}

func (restrictedCluster) ListCRsAllNamespaces(_ context.Context, _, _, plural, _ string) ([]map[string]any, error) {
	if plural != "tenantcontrolplanes" {
		return nil, nil
	}
	var out []map[string]any
	for _, id := range []string{"pc-c-public", "pc-c-disabled"} {
		name := kamaji.ControlPlaneName(id)
		out = append(out, map[string]any{
			"metadata": map[string]any{"namespace": "pc-p1", "name": name, "ownerReferences": []any{map[string]any{"kind": "KamajiControlPlane", "name": name, "uid": "u"}}},
			"spec":     map[string]any{"networkProfile": map[string]any{"loadBalancerSourceRanges": []any{"192.0.2.10/32"}}},
			"status":   map[string]any{"controlPlaneEndpoint": "203.0.113.9:6443"},
		})
	}
	return out, nil
}

func (c restrictedCluster) MergePatchCR(_ context.Context, _, _, _, _, name string, patch map[string]any) (map[string]any, error) {
	c.patches <- name
	return patch, nil
}

// A site with the scheduler off lets Cluster API into restricted clusters too, those of a disabled provider included.
func TestClusterAPIAccessRunsWithBillingOff(t *testing.T) {
	db := timerDB(t)
	for id, status := range map[string]string{"public": externalservice.StatusPublic, "disabled": externalservice.StatusDisabled} {
		if _, err := db.C("externalService").InsertOne(t.Context(), pgdoc.M{"_id": id, "type": externalservice.TypeCloud, "status": status, "config": pgdoc.M{"provider": "kamaji"}}); err != nil {
			t.Fatal(err)
		}
	}
	patches := make(chan string, 4)
	services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	job := syncjob.New(project.NewRepo(db), services, cloud.NewRepo(db), nil).WithKamajiFactory(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
		return kamaji.NewWithAPI(restrictedCluster{patches: patches}, es.KamajiConfig(), es.ID), nil
	})
	for _, j := range maintenanceJobs(nil, nil, nil, nil, job, nil, nil, nil) {
		if j.Name == "clusterAPIAccess" {
			j.Fn(t.Context())
		}
	}
	close(patches)
	var got []string
	for name := range patches {
		got = append(got, name)
	}
	slices.Sort(got)
	if want := []string{"pc-c-disabled-kamaji-cp", "pc-c-public-kamaji-cp"}; !slices.Equal(got, want) {
		t.Errorf("patched %v, want %v", got, want)
	}
}
