package cloud

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestDatabaseServiceCheck(t *testing.T) {
	now := time.Now().UTC()
	c := DatabaseCleanup{RowID: "row", ProjectID: "p", ServiceID: "db", ExternalID: "pc-d-00000001", OperationID: "op",
		ApplicationUID: "app", MarkerUID: "marker", Engine: "kafka", Namespace: "pc-db-p", ArgoNamespace: "argocd"}
	row := CloudResource{ID: c.RowID, ProjectID: c.ProjectID, ServiceID: c.ServiceID, ExternalID: c.ExternalID, Type: TypeDatabaseCluster}
	h := databaseArchive{History: historyOf(&row, now), Binding: &c}
	check := DatabaseServiceCheck{DatabaseCleanup: c, MarkerRevision: "rev", ObservedAt: now}
	if write, err := h.needsServiceCheck(check); !write || err != nil {
		t.Fatalf("first observation: %v %v", write, err)
	}
	for name, change := range map[string]func(*DatabaseServiceCheck){
		"project":     func(o *DatabaseServiceCheck) { o.ProjectID = "other" },
		"service":     func(o *DatabaseServiceCheck) { o.ServiceID = "other" },
		"row":         func(o *DatabaseServiceCheck) { o.RowID = "other" },
		"operation":   func(o *DatabaseServiceCheck) { o.OperationID = "other" },
		"application": func(o *DatabaseServiceCheck) { o.ApplicationUID = "other" },
		"marker":      func(o *DatabaseServiceCheck) { o.MarkerUID = "other" },
		"revision":    func(o *DatabaseServiceCheck) { o.MarkerRevision = "" },
		"time":        func(o *DatabaseServiceCheck) { o.ObservedAt = time.Time{} },
	} {
		o := check
		change(&o)
		if write, err := h.needsServiceCheck(o); write || err == nil {
			t.Errorf("accepted mismatched %s", name)
		}
	}
	h.Check = &check
	raw, _, err := pgdoc.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	var stored databaseArchive
	if err := pgdoc.Unmarshal(raw, "archive", &stored); err != nil {
		t.Fatal(err)
	}
	later := check
	later.ObservedAt = now.Add(time.Hour)
	if write, err := stored.needsServiceCheck(later); write || err != nil || !stored.Check.ObservedAt.Equal(now) {
		t.Fatalf("replay: %v %v", write, err)
	}
	var public History
	if err := pgdoc.Unmarshal(raw, "archive", &public); err != nil {
		t.Fatal(err)
	}
	if b, err := json.Marshal(public); err != nil || strings.Contains(string(b), "markerUid") || public.CloudResourceID != row.ID {
		t.Fatalf("private projection: %s %v", b, err)
	}
}
