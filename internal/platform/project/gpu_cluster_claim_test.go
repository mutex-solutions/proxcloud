package project

import (
	"context"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func TestGPUClusterClaimHandoff(t *testing.T) {
	_, b := newGPUCreateClaims(context.Background(), "project", "compute", "kube", "cluster")
	r := PVEReservation{ID: "new", ProjectID: "project", ServiceID: "compute", ClusterClaim: &b.owner, GPUCount: 3, GPUModel: "nvidia-test", Dispatched: true}
	if !b.matches(r) {
		t.Fatal("wrong scope")
	}
	foreign := r
	foreign.ProjectID = "other"
	if b.matches(foreign) {
		t.Fatal("mixed owner")
	}
	status := func(s string) map[string]any { return map[string]any{"cluster": map[string]any{"status": s}} }
	for name, tc := range map[string]struct {
		data map[string]any
		want int
	}{
		"published":             {map[string]any{"gpuClaimGeneration": b.owner.Generation}, 0},
		"another generation":    {map[string]any{"gpuClaimGeneration": "other"}, 3},
		"adopted by the sync":   {status("PROGRESSING"), 0}, // counts by its live values
		"registered, no answer": {status("CREATE_UNCONFIRMED"), 3},
		"no row":                {nil, 3},
	} {
		var rows []cloud.CloudResource
		if tc.data != nil {
			rows = []cloud.CloudResource{{Type: cloud.TypeKubernetesCluster, ServiceID: "kube", ProjectID: "project", ExternalID: "cluster", Data: tc.data}}
		}
		if got, err := missingVMGPUs([]PVEReservation{r}, rows); err != nil || got[r.GPUModel] != tc.want {
			t.Errorf("%s: %v %v, want %d", name, got, err, tc.want)
		}
	}
}

func TestGPUVerifiedPublication(t *testing.T) {
	h, b := claimFixture()
	b.VMID = 201
	b.BuildName = "attempt"
	b.UUIDBuild = b.BuildName
	b.UUID = "00000000-0000-4000-8000-000000000001"
	r := cloud.CloudResource{Type: cloud.TypeServer, ProjectID: h.ProjectID, ServiceID: h.ServiceID, ExternalID: "201", Data: map[string]any{"pveUUID": b.UUID, "server": map[string]any{"flavor": map[string]any{"extra_specs": map[string]any{"pci_passthrough:alias": "nvidia-p40:2"}}}}}
	if !confirmedGPU(b, &r) {
		t.Fatal("expected confirmed")
	}
	for _, change := range []func(*cloud.CloudResource){func(r *cloud.CloudResource) { r.ExternalID = "1" }, func(r *cloud.CloudResource) { r.ServiceID = "other" }, func(r *cloud.CloudResource) { r.ProjectID = "foreign" }, func(r *cloud.CloudResource) { r.Type = cloud.TypeBaremetalServer }, func(r *cloud.CloudResource) { r.Data = map[string]any{} }} {
		bad := r
		change(&bad)
		if confirmedGPU(b, &bad) {
			t.Fatal("wrong owner")
		}
	}
	b.UUIDBuild = "old"
	if confirmedGPU(b, &r) {
		t.Fatal("stale generation")
	}
}
