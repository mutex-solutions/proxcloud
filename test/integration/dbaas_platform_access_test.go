//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A changed or removed platform address reaches the databases of every engine, whether or not the sync reads the
// project. Where it does not, nothing else happens to them.
func TestScheduledDatabasePlatformAccess(t *testing.T) {
	const customer, before, after = "192.0.2.10/32", "192.0.2.20/32", "192.0.2.21/32"
	engines := []string{dbaas.EnginePostgreSQL, dbaas.EngineMySQL, dbaas.EngineMariaDB, dbaas.EngineValkey, dbaas.EngineFerretDB, dbaas.EngineOpenSearch, dbaas.EngineKafka}
	for _, tt := range []struct {
		name, projectStatus, serviceStatus string
		offered, synced                    bool
	}{
		{"enabled", project.StatusEnabled, externalservice.StatusPublic, true, true},
		{"project disabled", project.StatusDisabled, externalservice.StatusPublic, true, false},
		{"provider disabled", project.StatusEnabled, externalservice.StatusDisabled, true, true},
		{"offering disabled", project.StatusEnabled, externalservice.StatusPublic, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, db := t.Context(), freshPG(t)
			mustInsert(t, db, "externalService", pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusDisabled,
				"config": pgdoc.M{"provider": "proxmox", "platformAccess": pgdoc.M{"enabled": true, "cidrs": []string{after}},
					"network": pgdoc.M{"blockedCidrs": []string{"9.9.9.0/24"}}}})
			mustInsert(t, db, "externalService", pgdoc.M{"_id": "db", "type": externalservice.TypeCloud, "status": tt.serviceStatus,
				"config": pgdoc.M{"provider": "dbaas", "region": "r1", "proxmoxServiceId": "pve", "database": pgdoc.M{"egressFence": "public"},
					"services": pgdoc.M{"database": pgdoc.M{"r1": tt.offered}}}})
			mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "status": tt.projectStatus, "services": []pgdoc.M{{"serviceId": "db"}}})
			services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
			es, err := services.Get(ctx, "db")
			if err != nil || es == nil {
				t.Fatalf("get database provider: %v", err)
			}
			cfg := es.DbaasConfig()
			kube := scheduledAccessDB{dbKube: &dbKube{apps: map[string]map[string]any{}}}
			add := func(engine string, allowed ...string) {
				spec := dbaas.DatabaseSpec{ID: "pc-d-" + engine, ProjectID: "p1", Engine: engine, Replicas: 1, AllowedCIDRs: allowed, PlatformCIDRs: []string{before}}
				if len(allowed) == 0 {
					spec.ID += "-open"
				}
				app := dbaas.BuildApplication(cfg, spec, es.ID, "0.7.0", dbaas.BuildValues(cfg, spec))
				meta := app["metadata"].(map[string]any)
				meta["uid"], meta["resourceVersion"] = "uid", "1"
				kube.apps[spec.ID] = app
			}
			for _, engine := range engines {
				add(engine, customer)
			}
			add(dbaas.EnginePostgreSQL)
			applied := func() {
				for _, app := range kube.apps {
					app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": plainCopy(t, app["spec"])}, "health": map[string]any{"status": "Healthy"}}
				}
			}
			rows := cloud.NewRepo(db)
			job := syncjob.New(project.NewRepo(db), services, rows, nil).WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
				ds := dbaas.NewWithAPI(&kube, es.DbaasConfig(), es.ID)
				ds.SetBlockedRanges(services.BlockedRanges)
				return ds, nil
			})
			run := func(want ...any) {
				t.Helper()
				applied()
				expected := plainCopy(t, kube.apps).(map[string]any)
				for _, engine := range engines {
					databaseNetwork(expected["pc-d-"+engine].(map[string]any))["allowedCidrs"] = want
				}
				if _, err := job.Run(ctx); err != nil {
					t.Fatal(err)
				}
				for _, engine := range engines {
					if got := databaseNetwork(kube.apps["pc-d-"+engine]); !reflect.DeepEqual(plainCopy(t, got["allowedCidrs"]), want) {
						t.Errorf("%s: allowed %v, want %v", engine, got["allowedCidrs"], want)
					}
				}
				// The other values, the open database and the cluster's objects are as they were.
				if got := plainCopy(t, kube.apps); !t.Failed() && !reflect.DeepEqual(got, any(expected)) || kube.createWrites != 0 {
					t.Errorf("more than the lists changed (%d writes):\n%v\nwant\n%v", kube.createWrites, got, expected)
				}
			}
			run(customer, after)
			// The databases that are there are fenced by the same pass, with the operator's blocked ranges.
			if fence, _ := json.Marshal(kube.fence); !strings.Contains(string(fence), `"namespace":"pc-db-p1"`) || !strings.Contains(string(fence), `"9.9.9.0/24"`) {
				t.Errorf("egress fence after the sync = %s", fence)
			}
			if _, err := db.C("externalService").SetByID(ctx, "pve", pgdoc.M{"config.platformAccess.enabled": false}, nil); err != nil {
				t.Fatal(err)
			}
			run(customer)
			databases, err := rows.FindByProjectAndType(ctx, "p1", cloud.TypeDatabaseCluster)
			if err != nil || (len(databases) > 0) != tt.synced {
				t.Fatalf("inventory sync: got %d rows, want some %v: %v", len(databases), tt.synced, err)
			}
		})
	}
}

// scheduledAccessDB lists the Applications of all projects too, and takes the patch of the lists.
type scheduledAccessDB struct {
	*dbKube
	fence map[string]any
}

func (k *scheduledAccessDB) ApplyCR(_ context.Context, _, _, _ string, obj map[string]any) error {
	k.fence = obj
	return nil
}

func (k *scheduledAccessDB) ListApplications(ctx context.Context, ns, selector string) ([]map[string]any, error) {
	if !strings.Contains(selector, dbaas.LabelProject+"=") {
		selector = dbaas.LabelProject + "=p1," + selector
	}
	return k.dbKube.ListApplications(ctx, ns, selector)
}

func (k *scheduledAccessDB) MergePatchCR(_ context.Context, _, _, _, _, id string, patch map[string]any) (map[string]any, error) {
	applyMergePatch(k.apps[id], patch)
	return k.apps[id], nil
}

// applyMergePatch keeps every field of the patch, so a caller that compares the whole object sees one too many.
func applyMergePatch(obj, patch map[string]any) {
	for key, v := range patch {
		cur, isMap := obj[key].(map[string]any)
		next, merges := v.(map[string]any)
		switch {
		case v == nil:
			delete(obj, key)
		case isMap && merges:
			applyMergePatch(cur, next)
		default:
			obj[key] = v
		}
	}
}

// A provider that never answers takes the pass over the platform addresses no longer than one project may take: the
// databases of the provider beside it still get theirs, and the projects are still synced in the same run.
func TestPlatformAccessPassIsBounded(t *testing.T) {
	const customer, before, after = "192.0.2.10/32", "192.0.2.20/32", "192.0.2.21/32"
	const budget = 2 * time.Second
	db := freshPG(t)
	if err := db.C("auditEvent").Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	auditSvc := audit.NewService(audit.NewRepo(db), nil)
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusDisabled,
		"config": pgdoc.M{"provider": "proxmox"}})
	mustInsert(t, db, "platformInstallation", pgdoc.M{"_id": "pi", "serviceId": "pve",
		"spec": pgdoc.M{"seed": pgdoc.M{"apiSources": []string{after}}}})
	for _, id := range []string{"a-hangs", "db", "z-hangs"} {
		mustInsert(t, db, "externalService", pgdoc.M{"_id": id, "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
			"config": pgdoc.M{"provider": "dbaas", "region": "r1", "proxmoxServiceId": "pve", "services": pgdoc.M{"database": pgdoc.M{"r1": true}}}})
	}
	mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "status": project.StatusEnabled, "services": []pgdoc.M{{"serviceId": "db"}}})
	services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	es, err := services.Get(t.Context(), "db")
	if err != nil || es == nil {
		t.Fatalf("get database provider: %v", err)
	}
	spec := dbaas.DatabaseSpec{ID: "pc-d-one", ProjectID: "p1", Engine: dbaas.EnginePostgreSQL, Replicas: 1, AllowedCIDRs: []string{customer}, PlatformCIDRs: []string{before}}
	app := dbaas.BuildApplication(es.DbaasConfig(), spec, es.ID, "0.7.0", dbaas.BuildValues(es.DbaasConfig(), spec))
	meta := app["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = "uid", "1"
	app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": plainCopy(t, app["spec"])}}
	kube := scheduledAccessDB{dbKube: &dbKube{apps: map[string]map[string]any{spec.ID: app}}}
	rows := cloud.NewRepo(db)
	hanging := map[string]*hangingDB{
		"a-hangs": {scheduledAccessDB: &kube},
		"z-hangs": {scheduledAccessDB: &kube},
	}
	job := syncjob.New(project.NewRepo(db), services, rows, nil).WithProjectTimeout(budget).WithAudit(auditSvc).
		WithDbaasFactory(func(es *externalservice.ExternalService) (*dbaas.Service, error) {
			if h := hanging[es.ID]; h != nil {
				return dbaas.NewWithAPI(h, es.DbaasConfig(), es.ID), nil
			}
			return dbaas.NewWithAPI(&kube, es.DbaasConfig(), es.ID), nil
		})

	// Production first looks for providers missing platform addresses. Its audited import and the provider calls share a deadline.
	var first sync.Once
	var discovery time.Time
	cfg := db.Pool.Config()
	cfg.PrepareConn = func(ctx context.Context, _ *pgx.Conn) (bool, error) {
		first.Do(func() {
			discovery, _ = ctx.Deadline()
			if discovery.IsZero() || time.Until(discovery) > budget {
				t.Errorf("provider discovery deadline %v exceeds the %v budget", discovery, budget)
			}
		})
		return true, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	db.Pool.Close()
	db.Pool = pool
	ctx, cancel := context.WithTimeout(t.Context(), 3*budget)
	defer cancel()
	if _, err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := auditSvc.Count(ctx, audit.Filter{ResourceID: "pve", Action: audit.ActionUpdate}); err != nil || n != 1 {
		t.Errorf("platform address import: got %d audit events, want 1: %v", n, err)
	}
	for id, h := range hanging {
		if h.deadline.IsZero() || !h.deadline.Equal(discovery) || h.err != context.DeadlineExceeded {
			t.Errorf("%s: deadline %v, error %v; want a call that times out at discovery deadline %v", id, h.deadline, h.err, discovery)
		}
	}
	if got, want := plainCopy(t, databaseNetwork(app)["allowedCidrs"]), any([]any{customer, after}); !reflect.DeepEqual(got, want) {
		t.Errorf("the provider beside the hanging ones: allowed %v, want %v", got, want)
	}
	if databases, err := rows.FindByProjectAndType(ctx, "p1", cloud.TypeDatabaseCluster); err != nil || len(databases) != 1 {
		t.Errorf("inventory sync: got %d rows, want 1: %v", len(databases), err)
	}
}

type hangingDB struct {
	*scheduledAccessDB
	deadline time.Time
	err      error
}

func (h *hangingDB) ListApplications(ctx context.Context, _, _ string) ([]map[string]any, error) {
	if ctx.Err() == nil {
		h.deadline, _ = ctx.Deadline()
	}
	<-ctx.Done()
	h.err = ctx.Err()
	return nil, h.err
}

// The clients a deployment uses read a provider with more than 8 MiB of Applications. When a write gets no answer, the
// other writes to that provider wait for the next run; when it is refused, they go on.
func TestPlatformAccessOnALargeProvider(t *testing.T) {
	const count, customer, before, after = 480, "192.0.2.10/32", "192.0.2.20/32", "192.0.2.21/32"
	type syncer interface {
		SyncPlatformAccess(ctx context.Context, cidrs []string) error
	}
	dbCfg := dbaas.Config{ArgoNamespace: "argocd", ChartRepo: "example.test/charts", ChartVersion: "0.7.0"}
	k8sCfg := kamaji.Config{ArgoNamespace: "argocd", ChartRepo: "example.test/charts", ChartName: "tenant-cluster", ChartVersion: "0.1.10"}
	for _, kind := range []struct {
		name string
		app  func(id string) map[string]any
		new  func(kubeconfig string) (syncer, error)
	}{
		{"databases", func(id string) map[string]any {
			spec := dbaas.DatabaseSpec{ID: id, ProjectID: "p1", Engine: dbaas.EnginePostgreSQL, Replicas: 1, AllowedCIDRs: []string{customer}, PlatformCIDRs: []string{before}}
			return dbaas.BuildApplication(dbCfg, spec, "svc", "0.7.0", dbaas.BuildValues(dbCfg, spec))
		}, func(kc string) (syncer, error) {
			cfg := dbCfg
			cfg.Kubeconfig = kc
			return dbaas.New(cfg, "svc")
		}},
		{"clusters", func(id string) map[string]any {
			spec := kamaji.ClusterSpec{ID: id, ProjectID: "p1", AllowedCIDRs: []string{customer}, PlatformCIDRs: []string{before}}
			return kamaji.BuildApplication(k8sCfg, spec, "svc", "0.1.10", kamaji.BuildValues(k8sCfg, spec))
		}, func(kc string) (syncer, error) {
			cfg := k8sCfg
			cfg.Kubeconfig = kc
			return kamaji.New(cfg, "svc")
		}},
	} {
		apps := make([]any, count)
		for i := range apps {
			app := plainCopy(t, kind.app(fmt.Sprintf("pc-%d", i))).(map[string]any)
			meta := app["metadata"].(map[string]any)
			meta["uid"], meta["resourceVersion"] = "uid", "1"
			app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": app["spec"]}, "history": strings.Repeat("x", 20<<10)}
			apps[i] = app
		}
		for _, tt := range []struct {
			name   string
			answer func(http.ResponseWriter)
			writes int64
			fails  bool
		}{
			{"answers", func(w http.ResponseWriter) { _, _ = w.Write([]byte("{}")) }, count, false},
			{"refuses", func(w http.ResponseWriter) { http.Error(w, "{}", http.StatusConflict) }, count, false},
			{"gives no answer", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, 1, true},
			{"truncates the answer", func(w http.ResponseWriter) {
				w.Header().Set("Content-Length", "2")
				_, _ = w.Write([]byte("{"))
			}, 1, true},
		} {
			t.Run(kind.name+" "+tt.name, func(t *testing.T) {
				var writes atomic.Int64
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPatch {
						writes.Add(1)
						tt.answer(w)
						return
					}
					from, _ := strconv.Atoi(r.URL.Query().Get("continue"))
					limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
					to, next := min(from+limit, count), ""
					if to < count {
						next = strconv.Itoa(to)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"continue": next}, "items": apps[from:to]})
				}))
				defer srv.Close()
				s, err := kind.new(fmt.Sprintf("{current-context: c, clusters: [{name: c, cluster: {server: %q}}], contexts: [{name: c, context: {cluster: c, user: c}}], users: [{name: c, user: {token: t}}]}", srv.URL))
				if err != nil {
					t.Fatal(err)
				}
				if err := s.SyncPlatformAccess(t.Context(), []string{after}); (err != nil) != tt.fails || writes.Load() != tt.writes {
					t.Errorf("%d writes, want %d, error %v", writes.Load(), tt.writes, err)
				}
			})
		}
	}
}

func databaseNetwork(app map[string]any) map[string]any {
	for _, key := range []string{"spec", "source", "helm", "valuesObject", "network"} {
		app = app[key].(map[string]any)
	}
	return app
}

func plainCopy(t *testing.T, v any) (out any) {
	t.Helper()
	raw, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	if err != nil {
		t.Fatal(err)
	}
	return out
}
