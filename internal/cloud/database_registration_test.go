package cloud

import "testing"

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
