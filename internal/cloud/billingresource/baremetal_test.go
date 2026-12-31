package billingresource

import (
	"context"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func TestBaremetalIsChargedInEveryState(t *testing.T) {
	for _, status := range []string{"ACTIVE", "SHUTOFF", "ERROR", "UNKNOWN", ""} {
		cr := &cloud.CloudResource{ID: "r", ProjectID: "p", Type: cloud.TypeBaremetalServer, Data: map[string]any{"flavorName": "standard",
			"server": map[string]any{"name": "db", "status": status, "image": map[string]any{"id": "debian"},
				"flavor": map[string]any{"vcpus": 64, "ram": 262144, "disk": 960, "extra_specs": map[string]any{"pci_passthrough:alias": "nvidia-a6000:2"}}}}}
		got, err := BaremetalProvider{}.GetBillingInformation(context.Background(), billingapi.BillingContext{}, cr)
		if err != nil || len(got) != 1 || got[0].NotEligibleForBilling || got[0].SkipInterval || !IsMetalRental(got[0]) {
			t.Fatalf("%q: %+v, %v", status, got, err)
		}
		for name, want := range map[string]any{"instance_type": "standard", "vcpus": 64, "ram_mb": 262144, "root_disk_gb": 960, "gpu_model": "nvidia-a6000", "gpu_count": 2} {
			if got[0].Values[name] != want {
				t.Errorf("%s = %v, want %v", name, got[0].Values[name], want)
			}
		}
	}
}
