package project

import (
	"net/http"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// The row a server create answers with takes nothing until its server exists: not the quota (the reservation holds
// it), not a GPU, and no write but the delete of a create that failed.
func TestPendingServerRow(t *testing.T) {
	req := pve.CreateServerReq{Name: "web-1", ImageSlug: "debian", Spec: pve.ServerSpec{Slug: "g1", VCPUs: 8, RAMMb: 8192, GPUModel: "nvidia-p40", GPUCount: 1}}
	building := cloud.CloudResource{ServiceID: "svc", Type: cloud.TypeServer, ExternalID: pve.NewBuildName(), Data: pendingServerData(req, "BUILD", "")}
	failed := cloud.CloudResource{ServiceID: "svc", Type: cloud.TypeServer, ExternalID: pve.NewBuildName(), Data: pendingServerData(req, "ERROR", "No capacity")}
	server := cloud.CloudResource{ServiceID: "svc", Type: cloud.TypeServer, ExternalID: "101",
		Data: map[string]any{"server": map[string]any{"flavor": map[string]any{"vcpus": 2, "ram": 2048, "extra_specs": map[string]any{}}}}}
	if !building.PendingCreate() || !failed.PendingCreate() || server.PendingCreate() {
		t.Fatal("PendingCreate")
	}
	if u := pveUsageOf([]cloud.CloudResource{building, failed, server}, "svc"); u.Servers != 1 || u.VCPUs != 2 || u.RAMMb != 2048 {
		t.Fatalf("usage %+v: want the server alone", u)
	}
	if usage, ok := cloud.GPUUsageFromResources([]cloud.CloudResource{building, failed}); !ok || len(usage) != 0 {
		t.Fatalf("GPU usage %v, %v: want none, and known", usage, ok)
	}
	if herr := pendingServerErr(&building, true); herr == nil || herr.Status != http.StatusConflict {
		t.Fatal("a building server was deleted")
	}
	if pendingServerErr(&failed, true) != nil || pendingServerErr(&failed, false) == nil {
		t.Fatal("a failed create's row: delete only")
	}
}
