//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestKubernetesPlatformCIDRs(t *testing.T) {
	r := newQuotaRig(t, pgdoc.M{"servers": 3})
	services := r.db.C("externalService")
	if _, err := services.SetByID(t.Context(), "pve", pgdoc.M{"config.platformAccess": pgdoc.M{"cidrs": []string{"192.0.2.20/32"}}}, nil); err != nil {
		t.Fatal(err)
	}
	// The Kubernetes provider names no Proxmox: the project's clusters go to pve, and pve's addresses reach them. Another
	// Proxmox provider in the same region adds none.
	mustInsert(t, r.db, "externalService", pgdoc.M{"_id": "other", "name": "other", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "regions": pgdoc.M{"r1": pgdoc.M{}}, "platformAccess": pgdoc.M{"cidrs": []string{"192.0.2.30/32"}}}})
	if code, body := r.call(http.MethodGet, "/project/p1/service", ""); code != 200 || !strings.Contains(body, `"platform_access":{"cidrs":["192.0.2.20/32"]`) ||
		strings.Contains(body, "192.0.2.30/32") {
		t.Fatalf("unbound provider: %d %s", code, body)
	}
	if _, err := services.SetByID(t.Context(), "k8s", pgdoc.M{"config.cluster.proxmoxServiceId": "pve", "config.argocd.chartVersion": "0.1.10"}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := r.call(http.MethodGet, "/project/p1/service", ""); code != 200 || !strings.Contains(body, `"platform_access":{"cidrs":["192.0.2.20/32"]`) {
		t.Fatalf("bound provider: %d %s", code, body)
	}
	const create = `{"type":"KUBERNETES_CLUSTER","data":{"name":"one","version":"1.35.10","networkId":"v1","allowedCidrs":["192.0.2.10/32"],
		"nodeGroups":[{"name":"workers","flavorId":"s2-medium","count":1,"rootVolumeGiB":30}]}}`
	for _, bad := range []string{strings.Replace(create, `"type"`, `"platform_access":{},"type"`, 1),
		strings.Replace(create, `"name"`, `"clientAllowedCidrs":[],"name"`, 1)} {
		if code, body := r.call(http.MethodPost, "/project/p1/cloud", bad); code != 400 || len(r.kube.apps) != 0 {
			t.Fatalf("reserved create field: %d %s", code, body)
		}
	}
	code, body := r.call(http.MethodPost, "/project/p1/cloud", create)
	var made struct{ Data cloud.CloudResource }
	if err := json.Unmarshal([]byte(body), &made); err != nil || code != 200 || !strings.Contains(body, `"allowed_cidrs":["192.0.2.10/32"]`) ||
		!strings.Contains(body, `"platform_access":{"cidrs":["192.0.2.20/32"]`) {
		t.Fatalf("create: %d %s (%v)", code, body, err)
	}
	for _, action := range []string{`{"action":"SET_OIDC","platformCidrs":[]}`, `{"action":"SET_OIDC","data":{"network":{"platformAccess":{}}}}`} {
		if code, body := r.call(http.MethodPost, "/project/p1/cloud/"+made.Data.ID+"/action", action); code != 400 {
			t.Fatalf("reserved action field: %d %s", code, body)
		}
	}
	if code, body := r.setGroups(t, made.Data.ID, 2); code != 200 {
		t.Fatalf("edit: %d %s", code, body)
	}
	app, _ := r.kube.GetApplication(t.Context(), "", made.Data.ExternalID)
	raw, _ := json.Marshal(app)
	if !strings.Contains(string(raw), `"clientAllowedCidrs":["192.0.2.10/32"]`) ||
		!strings.Contains(string(raw), `"loadBalancerSourceRanges":["192.0.2.10/32","192.0.2.20/32"]`) {
		t.Fatalf("edit lost the customer's list or maintenance access: %s", raw)
	}
	// The customer's own edit: the maintenance address goes beside a list, and a cleared one opens the API explicitly.
	for cidrs, effective := range map[string][]any{`["198.51.100.0/24"]`: {"198.51.100.0/24", "192.0.2.20/32"}, `[]`: {"0.0.0.0/0"}} {
		code, body := r.call(http.MethodPost, "/project/p1/cloud/"+made.Data.ID+"/action", `{"action":"SET_ALLOWED_CIDRS","data":{"allowedCidrs":`+cidrs+`}}`)
		app, _ := r.kube.GetApplication(t.Context(), "", made.Data.ExternalID)
		network := accessNetwork(app)
		client, _ := json.Marshal(network["clientAllowedCidrs"])
		if code != 200 || string(client) != cidrs || !reflect.DeepEqual(network["loadBalancerSourceRanges"], effective) {
			t.Fatalf("set %s: %d %s, %v", cidrs, code, body, network)
		}
	}
}

func TestScheduledKubernetesPlatformAccessRemoval(t *testing.T) {
	for _, tt := range []struct {
		name, projectStatus   string
		offered               bool
		slowReply, slowUnlock bool
	}{
		{name: "enabled", projectStatus: project.StatusEnabled, offered: true},
		{name: "patch times out", projectStatus: project.StatusEnabled, offered: true, slowReply: true},
		{name: "blocked unlock", projectStatus: project.StatusEnabled, offered: true, slowUnlock: true},
		{name: "project disabled", projectStatus: project.StatusDisabled, offered: true},
		{name: "offering disabled", projectStatus: project.StatusEnabled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, db := t.Context(), freshPG(t)
			mustInsert(t, db, "externalService", pgdoc.M{"_id": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusDisabled,
				"config": pgdoc.M{"provider": "proxmox", "platformAccess": pgdoc.M{"enabled": true, "cidrs": []string{}},
					"network": pgdoc.M{"blockedCidrs": []string{"9.9.9.0/24"}}}})
			mustInsert(t, db, "externalService", pgdoc.M{"_id": "k8s", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
				"config": pgdoc.M{"provider": "kamaji", "region": "r1", "cluster": pgdoc.M{"proxmoxServiceId": "pve"},
					"services": pgdoc.M{"kubernetes": pgdoc.M{"r1": tt.offered}}}})
			mustInsert(t, db, "project", pgdoc.M{"_id": "p1", "status": tt.projectStatus, "services": []pgdoc.M{{"serviceId": "k8s"}}})
			services := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
			es, err := services.Get(ctx, "k8s")
			if err != nil || es == nil {
				t.Fatalf("get Kubernetes provider: %v", err)
			}
			cfg := es.KamajiConfig()
			const id, customer, removed = "pc-c-one", "192.0.2.10/32", "192.0.2.20/32"
			spec := kamaji.ClusterSpec{ID: id, ProjectID: "p1", AllowedCIDRs: []string{customer}, PlatformCIDRs: []string{removed}}
			app := kamaji.BuildApplication(cfg, spec, es.ID, "0.1.10", kamaji.BuildValues(cfg, spec))
			meta := app["metadata"].(map[string]any)
			meta["uid"], meta["resourceVersion"] = "uid", "1"
			app["status"] = pgdoc.M{"sync": pgdoc.M{"status": "Synced", "comparedTo": app["spec"]}, "health": pgdoc.M{"status": "Healthy"}}
			kube := scheduledAccessKube{quotaKube: newQuotaKube(), slowReply: tt.slowReply}
			if err := kube.ApplyApplication(ctx, app); err != nil {
				t.Fatal(err)
			}
			locks := lock.New(db)
			if tt.slowUnlock {
				// The first acquisition inserts. Delay only the UPDATE after the patch, past the whole job's deadline.
				if err := db.C("shedLock").Ensure(ctx); err != nil {
					t.Fatal(err)
				}
				if _, err := db.Pool.Exec(ctx, `CREATE FUNCTION slow_release() RETURNS trigger LANGUAGE plpgsql AS $$
					BEGIN PERFORM pg_sleep(2.5); RETURN NEW; END $$;
					CREATE TRIGGER slow_release BEFORE UPDATE ON "shedLock" FOR EACH ROW EXECUTE FUNCTION slow_release()`); err != nil {
					t.Fatal(err)
				}
			}
			rows := cloud.NewRepo(db)
			job := syncjob.New(project.NewRepo(db), services, rows, nil).WithProjectTimeout(time.Second).
				WithKamajiFactory(func(es *externalservice.ExternalService) (*kamaji.Service, error) {
					svc := kamaji.NewWithAPI(&kube, es.KamajiConfig(), es.ID)
					svc.AppLock, svc.EgressSite = locks.HoldWork, services.ControlPlaneEgress
					return svc, nil
				})
			run, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if _, err := job.Run(run); err != nil {
				t.Fatal(err)
			}
			// A timed-out patch still releases its lock. Only a blocked UPDATE leaves the lease to expire.
			var held bool
			err = db.Pool.QueryRow(ctx, `SELECT (doc->>'lockUntil')::timestamptz > $1 FROM "shedLock" WHERE id = $2`,
				locks.Now(ctx), "k8s-app-k8s-"+id).Scan(&held)
			if err != nil || held != tt.slowUnlock {
				t.Errorf("application lock held = %v, want %v: %v", held, tt.slowUnlock, err)
			}
			// The control planes of a cluster that exists are fenced by the same pass, with the operator's blocked ranges.
			if fence, _ := json.Marshal(kube.policy); !strings.Contains(string(fence), kamaji.ControlPlaneFenceName) ||
				!strings.Contains(string(fence), `"namespace":"pc-p1"`) || !strings.Contains(string(fence), `"9.9.9.0/24"`) {
				t.Errorf("control plane fence after the sync = %s", fence)
			}
			got := accessNetwork(kube.apps[id])
			if want := []any{customer}; !reflect.DeepEqual(got["loadBalancerSourceRanges"], want) || !reflect.DeepEqual(got["clientAllowedCidrs"], want) {
				t.Fatalf("expected only the customer CIDR after sync, got %v", got)
			}
			clusters, err := rows.FindByProjectAndType(ctx, "p1", cloud.TypeKubernetesCluster)
			wantRows := 0
			if tt.projectStatus == project.StatusEnabled { // an offering that is off stops new clusters, those there stay in the inventory
				wantRows = 1
			}
			if err != nil || len(clusters) != wantRows {
				t.Fatalf("inventory sync: got %d rows, want %d: %v", len(clusters), wantRows, err)
			}
		})
	}
}

type scheduledAccessKube struct {
	*quotaKube
	slowReply bool
	policy    map[string]any
}

func (*scheduledAccessKube) ListPodsAllNamespaces(context.Context, string) ([]map[string]any, error) {
	return []map[string]any{{"metadata": map[string]any{"namespace": "kamaji-system"}}}, nil
}

func (k *scheduledAccessKube) ApplyNetworkPolicy(_ context.Context, np map[string]any) error {
	k.policy = np
	return nil
}

func (*scheduledAccessKube) ListSecretsAllNamespaces(context.Context, string) ([]map[string]any, error) {
	return nil, nil
}

func (k *scheduledAccessKube) MergePatchCR(ctx context.Context, _, _, _, _, id string, patch map[string]any) (map[string]any, error) {
	maps.Copy(accessNetwork(k.apps[id]), accessNetwork(patch))
	if k.slowReply {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return k.apps[id], nil
}

func accessNetwork(app map[string]any) map[string]any {
	for _, key := range []string{"spec", "source", "helm", "valuesObject", "kamajiControlPlane", "network"} {
		app = app[key].(map[string]any)
	}
	return app
}
