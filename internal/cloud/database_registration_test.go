package cloud

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestDatabaseReleaseGuard(t *testing.T) {
	target := DatabaseTarget{Target: "cluster", Epoch: "epoch", ArgoNamespaceUID: "ns"}
	c := DatabaseCleanup{RowID: "row", ProjectID: "p", ServiceID: "s", ExternalID: "db", ApplicationUID: "app", MarkerUID: "marker", ArgoNamespace: "argo", Namespace: "pc-db-p", Engine: "mysql", OperationID: "delete"}
	a := DatabaseRegistration{Target: target, RowID: "row", ServiceID: "s", ProjectID: "p", ExternalID: "db", ApplicationUID: "app", MarkerUID: "marker", ArgoNamespace: "argo", Engine: "mysql", OperationID: "create"}
	db := map[string]any{"id": "db", "engine": "mysql", "status": "READY", "endpoint": "10.0.0.1"}
	r := databaseRow{CloudResource: CloudResource{ID: "row", ServiceID: "s", ProjectID: "p", ExternalID: "db", Type: TypeDatabaseCluster, Data: map[string]any{"database": db}}, Registration: &a, Binding: &c}
	meter, err := r.beginDatabaseDelete(c)
	if err != nil || meter.PriorStatus != "READY" {
		t.Fatalf("intent: %v %v", meter, err)
	}
	r.DatabaseMeter = meter
	db["status"] = "DELETING"
	if r.accepts(&CloudResource{ServiceID: "s", ProjectID: "p", ExternalID: "db", Type: TypeDatabaseCluster, ObservedDatabaseUID: "app", ObservedDatabaseTarget: target}) {
		t.Fatal("stale snapshot applied over intent")
	}
	now := time.Now().UTC()
	proof := DatabaseRelease{DatabaseCleanup: c, Target: target, MarkerRevision: "71", VerifiedAt: now}
	if r.canRelease(proof) {
		t.Fatal("release without acceptance")
	}
	meter.AcceptedAt = &now
	if r.canRelease(proof) {
		t.Fatal("release without Service evidence")
	}
	r.Check = &DatabaseServiceCheck{DatabaseCleanup: c, MarkerRevision: "71", ObservedAt: now}
	r.Release = &proof
	raw, id, err := pgdoc.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	var stored databaseRow
	if err := pgdoc.Unmarshal(raw, id, &stored); err != nil || !stored.canRelease(proof) || stored.Release == nil || *stored.Release != proof {
		t.Fatalf("stored evidence: %v %+v", err, stored)
	}
	other := proof
	other.OperationID = "replaced"
	if stored.canRelease(other) {
		t.Fatal("other operation accepted")
	}
	h := historyOf(&stored.CloudResource, now.Add(time.Hour))
	if h.DatabaseMeter == nil || !h.DatabaseMeter.AcceptedAt.Equal(now) || h.DeletedAt.Equal(now) {
		t.Fatal("archive lost separate billing cutoff")
	}
}

func TestDatabaseGeneration(t *testing.T) {
	target := DatabaseTarget{Target: "cluster", Epoch: "epoch", ArgoNamespaceUID: "ns"}
	c := DatabaseCleanup{RowID: "row", ServiceID: "s", ProjectID: "p", ExternalID: "db", ApplicationUID: "app", MarkerUID: "marker", ArgoNamespace: "argo", Engine: "mysql"}
	a := DatabaseRegistration{Target: target, RowID: "row", ServiceID: "s", ProjectID: "p", ExternalID: "db", ApplicationUID: "app", MarkerUID: "marker", ArgoNamespace: "argo", Engine: "mysql", OperationID: "create"}
	row := CloudResource{ID: "row", ServiceID: "s", ProjectID: "p", ExternalID: "db", Type: TypeDatabaseCluster}
	stored := databaseRow{CloudResource: row, Registration: &a}
	row.ObservedDatabaseUID, row.ObservedDatabaseTarget = "app", target
	if !a.allows(c, target) || !stored.accepts(&row) {
		t.Fatal("matching generation refused")
	}
	changed := target
	changed.Epoch = "other"
	if a.allows(c, changed) || a.allows(c, DatabaseTarget{}) {
		t.Fatal("retarget or downgrade accepted")
	}
	row.ObservedDatabaseUID = "new"
	c.ApplicationUID = "new"
	if a.allows(c, target) || stored.accepts(&row) {
		t.Fatal("replacement accepted")
	}
	a.ApplicationUID = ""
	row.ObservedDatabaseUID = ""
	if stored.accepts(&row) {
		t.Fatal("incomplete create promoted by list")
	}
}
