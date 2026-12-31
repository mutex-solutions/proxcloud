package cloud

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestManagedLifecycle(t *testing.T) {
	for _, kind := range []string{TypeDatabaseCluster, TypeKubernetesCluster} {
		t.Run(kind, func(t *testing.T) {
			v := ManagedLifecycle{ProjectID: "project", ID: "row", ServiceID: "service", Type: kind}
			when := time.Now().UTC()
			row := databaseRow{CloudResource: CloudResource{ID: v.ID, ProjectID: v.ProjectID, ServiceID: v.ServiceID, Type: kind, ExternalID: "object", Data: map[string]any{"releaseVerifiedAt": when}}}
			assertLive := func(state, compute string) {
				t.Helper()
				got, err := v.live(row)
				want := v
				want.State, want.ComputeServiceID = state, compute
				if err != nil || got == nil || *got != want {
					t.Fatalf("live: got %+v, %v; want %+v", got, err, want)
				}
			}
			assertLive("LEGACY", "")
			archive := managedLifecycleArchive{databaseArchive: databaseArchive{History: historyOf(&row.CloudResource, when)}}
			if v.released(archive) != nil {
				t.Fatal("legacy archive is not release evidence")
			}
			target := DatabaseTarget{Target: "management", Epoch: "epoch", ArgoNamespaceUID: "nsuid"}
			var goneAt **time.Time
			compute := ""
			switch kind {
			case TypeDatabaseCluster:
				a := &DatabaseRegistration{Target: target, RowID: v.ID, ProjectID: v.ProjectID, ServiceID: v.ServiceID, ExternalID: row.ExternalID,
					OperationID: "create", ArgoNamespace: "argo", Engine: "mysql"}
				row.Registration, archive.Registration = a, a
				assertLive("CREATE_UNCONFIRMED", "")
				a.ApplicationUID, a.MarkerUID = "app", "marker"
				assertLive("REGISTERED", "")
				row.Data["database"] = map[string]any{"id": row.ExternalID, "engine": a.Engine, "status": "DELETING"}
				binding := DatabaseCleanup{RowID: v.ID, ProjectID: v.ProjectID, ServiceID: v.ServiceID, ExternalID: row.ExternalID,
					OperationID: "delete", ArgoNamespace: a.ArgoNamespace, Namespace: "database", ApplicationUID: a.ApplicationUID, MarkerUID: a.MarkerUID, Engine: a.Engine}
				row.Binding, row.DatabaseMeter = &binding, &DatabaseDeleteMeter{AcceptedAt: &when}
				row.Release = &DatabaseRelease{DatabaseCleanup: binding, Target: target, VerifiedAt: when, MarkerRevision: "1"}
				archive.Release = row.Release
				goneAt = &archive.Release.MarkerGoneAt
			case TypeKubernetesCluster:
				compute = "recorded-worker-service"
				a := &ClusterLifecycle{RowID: v.ID, ProjectID: v.ProjectID, ServiceID: v.ServiceID, ClusterID: row.ExternalID, ComputeID: compute,
					Target: target, ArgoNamespace: "argo", Pool: "pool", Bridge: "bridge", CreateID: "create"}
				row.Cluster, archive.Cluster = a, a
				assertLive("CREATE_UNCONFIRMED", "")
				a.ApplicationUID, a.MarkerUID, a.SecretUIDs = "app", "marker", map[string]string{"secret": "uid"}
				assertLive("REGISTERED", compute)
				a.DeleteID, a.AcceptedAt, a.ReleasedAt, a.MarkerRevision = "delete", &when, &when, "1"
				goneAt = &archive.Cluster.MarkerGoneAt
			}
			assertLive("DELETING", compute)
			if v.released(archive) != nil {
				t.Fatal("release check without marker absence was treated as final")
			}
			*goneAt = &when
			raw, id, err := pgdoc.Marshal(archive)
			if err != nil {
				t.Fatal(err)
			}
			var stored managedLifecycleArchive
			if err := pgdoc.Unmarshal(raw, id, &stored); err != nil {
				t.Fatal(err)
			}
			want := v
			want.State = "RELEASED"
			if got := v.released(stored); got == nil || *got != want {
				t.Fatalf("final archive after a missed poll: got %+v; want %+v", got, want)
			}
			for _, wrong := range []ManagedLifecycle{
				{ProjectID: "other", ID: v.ID, ServiceID: v.ServiceID, Type: kind},
				{ProjectID: v.ProjectID, ID: "other", ServiceID: v.ServiceID, Type: kind},
				{ProjectID: v.ProjectID, ID: v.ID, ServiceID: "other", Type: kind},
				{ProjectID: v.ProjectID, ID: v.ID, ServiceID: v.ServiceID, Type: TypeServer},
			} {
				if got, _ := wrong.live(row); got != nil || wrong.released(stored) != nil {
					t.Fatalf("lifecycle exposed outside scope: %+v", wrong)
				}
			}
		})
	}
}
