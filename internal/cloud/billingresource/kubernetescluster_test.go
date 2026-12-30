package billingresource

import (
	"context"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestKubernetesClusterBilling(t *testing.T) {
	p := NewKubernetesClusterProvider()
	cr := &cloud.CloudResource{
		ID: "r1", ProjectID: "p1", Type: cloud.TypeKubernetesCluster,
		Data: map[string]any{"cluster": map[string]any{
			"name": "prod", "version": "1.35.4", "status": "READY",
			"endpoint": "10.0.0.5:6443", "cp_replicas": float64(3),
			"node_groups": []any{map[string]any{"name": "w"}},
		}},
	}
	brs, err := p.GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if err != nil || len(brs) != 1 {
		t.Fatalf("brs = %v, %v", brs, err)
	}
	br := brs[0]
	if br.ResourceType != "kubernetes_cluster" || br.NotEligibleForBilling {
		t.Errorf("type/eligible = %s/%v", br.ResourceType, br.NotEligibleForBilling)
	}
	if br.Values["display_name"] != "prod" || br.Values["node_groups"] != 1 || br.Values["cp_replicas"] != float64(3) {
		t.Errorf("values = %v", br.Values)
	}

	// Deletion intent alone is not a billing cutoff.
	cr.ClusterMeter = &cloud.DatabaseDeleteMeter{PriorStatus: "READY"}
	cr.Data["cluster"].(map[string]any)["status"] = "DELETING"
	brs, _ = p.GetBillingInformation(t.Context(), billingapi.BillingContext{}, cr)
	if !brs[0].NotEligibleForBilling || brs[0].SkipInterval {
		t.Fatal("intent must hold watermark")
	}
	at := time.Now().UTC()
	cr.ClusterMeter.AcceptedAt = &at
	brs, _ = p.GetBillingInformation(t.Context(), billingapi.BillingContext{}, cr)
	if brs[0].NotEligibleForBilling || !brs[0].DeletedAt.Equal(at) || brs[0].Values["status"] != "READY" || brs[0].Values["cp_replicas"] != float64(3) {
		t.Fatal("lost final control-plane interval")
	}
	for _, start := range []time.Time{at.Add(-time.Nanosecond), at, at.Add(time.Hour)} {
		brs, err := p.GetBillingInformation(t.Context(), billingapi.BillingContext{CycleStart: start}, cr)
		if err != nil || len(brs) != 1 || brs[0].NotEligibleForBilling != !start.Before(at) || brs[0].DeletedAt == nil || !brs[0].DeletedAt.Equal(at) {
			t.Fatalf("unexpected control-plane cutoff for cycle starting %v: %+v, %v", start, brs, err)
		}
	}
	// Still provisioning (no endpoint yet) → not billed.
	cr.ClusterMeter = nil
	cr.Data = map[string]any{"cluster": map[string]any{"name": "new", "status": "PENDING"}}
	brs, _ = p.GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if !brs[0].NotEligibleForBilling {
		t.Error("provisioning cluster must not bill")
	}

	// Catalog carries the type (admin price-plan form).
	found := false
	for _, bt := range Catalog() {
		if bt.ResourceType == "kubernetes_cluster" {
			found = true
		}
	}
	if !found {
		t.Error("kubernetes_cluster missing from Catalog()")
	}
}
