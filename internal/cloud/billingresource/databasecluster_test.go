package billingresource

import (
	"context"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestDatabaseDeleteMeter(t *testing.T) {
	now := time.Now().UTC()
	row := &cloud.CloudResource{ID: "row", Type: cloud.TypeDatabaseCluster, Data: map[string]any{"deleteAcceptedAt": "2000-01-01T00:00:00Z", "database": map[string]any{
		"status": "DELETING", "endpoint": "db", "cpu": 2, "replicas": 3, "storage_gib": 42, "read_endpoint_lb": true,
	}}}
	read := func(cycle time.Time) *billingapi.BillingResource {
		brs, err := NewDatabaseClusterProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{CycleStart: cycle}, row)
		if err != nil || len(brs) != 1 {
			t.Fatalf("read: %v %v", brs, err)
		}
		return brs[0]
	}
	if read(time.Time{}).DeletedAt != nil {
		t.Fatal("free-form cutoff trusted")
	}
	row.DatabaseMeter = &cloud.DatabaseDeleteMeter{PriorStatus: "READY"}
	if b := read(time.Time{}); !b.NotEligibleForBilling || b.SkipInterval || b.DeletedAt != nil {
		t.Fatal("intent should freeze the watermark")
	}
	row.DatabaseMeter.AcceptedAt = &now
	b := read(now.Add(-time.Hour))
	if b.NotEligibleForBilling || !b.DeletedAt.Equal(now) || b.Values["status"] != "READY" || b.Values["vcpus_total"] != 6.0 || b.Values["storage_gb_total"] != 126.0 || b.Values["read_endpoint_lb"] != 1.0 {
		t.Fatalf("lost final interval: %+v", b)
	}
	if !read(now).NotEligibleForBilling {
		t.Fatal("charged in next cycle")
	}
	row.Data["database"].(map[string]any)["endpoint"] = ""
	if !read(time.Time{}).NotEligibleForBilling {
		t.Fatal("charged without readiness")
	}
}

func TestDatabaseClusterBilling(t *testing.T) {
	p := NewDatabaseClusterProvider()
	if p.Type() != cloud.TypeDatabaseCluster {
		t.Fatal("type")
	}
	cr := &cloud.CloudResource{
		ID: "r1", ProjectID: "p1", Type: cloud.TypeDatabaseCluster,
		Data: map[string]any{"database": map[string]any{
			"name": "orders", "engine": "postgresql", "version": "17", "status": "READY",
			"replicas": float64(3), "cpu": float64(2), "memory_gib": float64(8), "storage_gib": float64(100),
			"endpoint": "10.1.0.5",
		}},
	}
	brs, err := p.GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if err != nil || len(brs) != 1 {
		t.Fatalf("brs=%v err=%v", brs, err)
	}
	br := brs[0]
	if br.ResourceType != "database_cluster" || br.NotEligibleForBilling {
		t.Fatalf("br = %+v", br)
	}
	// Totals are pre-multiplied by replicas — the pricing engine rates attributes independently.
	if br.Values["vcpus_total"] != 6.0 || br.Values["ram_gb_total"] != 24.0 || br.Values["storage_gb_total"] != 300.0 {
		t.Fatalf("totals = %v", br.Values)
	}
	if br.Values["engine"] != "postgresql" {
		t.Fatal("engine attribute (per-engine premium filter key)")
	}
	// Every declared attribute must be present in Values (the stamp/schema completeness rule).
	for _, attr := range databaseClusterType().Attributes {
		if _, has := br.Values[attr.Name]; !has {
			t.Errorf("attribute %q declared but not stamped", attr.Name)
		}
	}
	// The read-only endpoint bills only when it provisioned a second LoadBalancer.
	if br.Values["read_endpoint_lb"] != 0.0 {
		t.Fatalf("read_endpoint_lb = %v, want 0 without a read LB", br.Values["read_endpoint_lb"])
	}
	cr.Data["database"].(map[string]any)["read_endpoint_lb"] = true
	brs, _ = p.GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if brs[0].Values["read_endpoint_lb"] != 1.0 {
		t.Fatalf("read_endpoint_lb = %v, want 1", brs[0].Values["read_endpoint_lb"])
	}
	// Provisioning (no endpoint) is free.
	cr.Data["database"].(map[string]any)["endpoint"] = ""
	brs, _ = p.GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
	if !brs[0].NotEligibleForBilling {
		t.Fatal("no endpoint must be not-eligible")
	}
	// A row with no data payload stays not-eligible instead of erroring.
	brs, err = p.GetBillingInformation(context.Background(), billingapi.BillingContext{}, &cloud.CloudResource{ID: "r2", Type: cloud.TypeDatabaseCluster, Data: map[string]any{}})
	if err != nil || !brs[0].NotEligibleForBilling {
		t.Fatalf("empty data: brs=%v err=%v", brs, err)
	}
}

// #1319: the bill counts the stored size of every instance while the volumes are smaller, and the row carries the
// shortfall for the correction of the charges. A database that reads DEGRADED after it came up keeps billing (it still
// holds capacity); nothing here discounts a shortfall or re-rates, and the provider leaves the row as it read it.
func TestDatabaseBillingCountsTheStoredSizeWhileTheVolumesAreSmaller(t *testing.T) {
	cr := &cloud.CloudResource{
		ID: "r-mysql", ProjectID: "p1", Type: cloud.TypeDatabaseCluster,
		Data: map[string]any{"database": map[string]any{
			"name": "stock", "engine": "mysql", "version": "8.4", "status": "DEGRADED",
			"replicas": float64(3), "cpu": float64(2), "memory_gib": float64(4), "storage_gib": float64(40),
			"endpoint": "10.1.0.6",
			// Three 20 GiB volumes against a requested 40 GiB per instance.
			"storage_shortfall": map[string]any{"actual_gib": 20.0, "missing_gib": 60.0,
				"since": "2026-12-30T09:00:00Z", "message": "Storage expansion is incomplete."},
		}},
	}
	brs, err := NewDatabaseClusterProvider().GetBillingInformation(t.Context(), billingapi.BillingContext{}, cr)
	if err != nil || len(brs) != 1 {
		t.Fatalf("brs=%v err=%v", brs, err)
	}
	br := brs[0]
	if br.NotEligibleForBilling || br.Values["engine"] != "mysql" {
		t.Fatalf("br = %+v", br)
	}
	// The stored size of every instance, also while the volumes are smaller: the shortfall is named on the row for the
	// operator's list and the correction, and never discounts the bill by itself.
	if br.Values["storage_gb_total"] != 120.0 {
		t.Fatalf("storage_gb_total = %v, want the stored 3 x 40 GiB", br.Values["storage_gb_total"])
	}
	short, _ := cr.Data["database"].(map[string]any)["storage_shortfall"].(map[string]any)
	if short == nil || short["missing_gib"] != 60.0 || short["actual_gib"] != 20.0 {
		t.Fatalf("the row lost the shortfall: %v", cr.Data)
	}
}
