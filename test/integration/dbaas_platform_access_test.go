//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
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
				"config": pgdoc.M{"provider": "proxmox", "platformAccess": pgdoc.M{"enabled": true, "cidrs": []string{after}}}})
			mustInsert(t, db, "externalService", pgdoc.M{"_id": "db", "type": externalservice.TypeCloud, "status": tt.serviceStatus,
				"config": pgdoc.M{"provider": "dbaas", "region": "r1", "proxmoxServiceId": "pve",
					"services": pgdoc.M{"database": pgdoc.M{"r1": tt.offered}}}})
			mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "status": tt.projectStatus, "services": []pgdoc.M{{"serviceId": "db"}}})
			services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
			es, err := services.Get(ctx, "db")
			if err != nil || es == nil {
				t.Fatalf("get database provider: %v", err)
			}
			cfg := es.DbaasConfig()
			kube := scheduledAccessDB{&dbKube{apps: map[string]map[string]any{}}}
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
				return dbaas.NewWithAPI(&kube, es.DbaasConfig(), es.ID), nil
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
type scheduledAccessDB struct{ *dbKube }

func (k *scheduledAccessDB) ListApplications(ctx context.Context, ns, selector string) ([]map[string]any, error) {
	if !strings.Contains(selector, dbaas.LabelProject+"=") {
		selector = dbaas.LabelProject + "=p1," + selector
	}
	return k.dbKube.ListApplications(ctx, ns, selector)
}

func (k *scheduledAccessDB) MergePatchCR(_ context.Context, _, _, _, _, id string, patch map[string]any) (map[string]any, error) {
	maps.Copy(databaseNetwork(k.apps[id]), databaseNetwork(patch))
	return k.apps[id], nil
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
