package cloud

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestClusterArchiveKeepsAcceptanceAcrossMonth(t *testing.T) {
	cutoff := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	cleanup := cutoff.Add(time.Hour)
	row := CloudResource{ID: "row", ProjectID: "p", Type: TypeKubernetesCluster, ServiceID: "k8s", ExternalID: "pc-c-11111111",
		ClusterMeter: &DatabaseDeleteMeter{PriorStatus: "READY", AcceptedAt: &cutoff}}
	data, id, err := pgdoc.Marshal(historyOf(&row, cleanup))
	if err != nil {
		t.Fatal(err)
	}
	var h History
	if err := pgdoc.Unmarshal(data, id, &h); err != nil {
		t.Fatal(err)
	}
	if h.CloudResourceID != row.ID || h.ClusterMeter == nil || h.ClusterMeter.PriorStatus != "READY" || h.ClusterMeter.AcceptedAt == nil || !h.ClusterMeter.AcceptedAt.Equal(cutoff) || h.DeletedAt == nil || !h.DeletedAt.Equal(cleanup) || h.DatabaseMeter != nil {
		t.Fatal("archiving a Kubernetes cluster replaced its acceptance with the cleanup time")
	}
}
