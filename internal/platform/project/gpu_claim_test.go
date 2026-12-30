package project

import (
	"errors"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"testing"
)

func claimFixture() (PVEReservation, *pveServerBuild) {
	h := PVEReservation{ID: "hold", ProjectID: "project", ServiceID: "compute", Node: "node", Servers: 1, GPUCount: 2, GPUModel: "nvidia-p40", GPUMappings: []string{"pci-a", "pci-b"}}
	b := &pveServerBuild{ID: "generation", JobID: "job", RowID: "row", ProjectID: h.ProjectID, ServiceID: h.ServiceID, Plan: pveServerPlan{ReservationID: h.ID, Req: pve.CreateServerReq{ProjectID: h.ProjectID, TargetNode: h.Node, Spec: pve.ServerSpec{GPUModel: h.GPUModel, GPUCount: 2}, GPUMappingIDs: h.GPUMappings}}}
	return h, b
}

func TestGPUClaimBindAndReplay(t *testing.T) {
	h, b := claimFixture()
	c, err := bindVMGPUClaim(h, b)
	if err != nil {
		t.Fatal(err)
	}
	c.Attempt = "retry"
	h.GPUClaim = &c
	if got, err := bindVMGPUClaim(h, b); err != nil || got != c {
		t.Fatal("reset checkpoint", got, err)
	}
	b.JobID = "another"
	if _, err := bindVMGPUClaim(h, b); err == nil {
		t.Fatal("rebound job")
	}
	for _, alter := range []func(*PVEReservation){func(h *PVEReservation) { h.ProjectID = "other" }, func(h *PVEReservation) { h.GPUMappings = []string{"pci-b", "pci-b"} }, func(h *PVEReservation) { h.ServiceID = "foreign" }, func(h *PVEReservation) { h.Node = "changed" }, func(h *PVEReservation) { h.GPUCount-- }} {
		h, b := claimFixture()
		alter(&h)
		if _, err := bindVMGPUClaim(h, b); !errors.Is(err, errGPUClaim) {
			t.Fatal(h, err)
		}
	}
}

func TestGPUClaimInventoryAccounting(t *testing.T) {
	h, b := claimFixture()
	c, _ := bindVMGPUClaim(h, b)
	c.VMID, c.UUID, c.Attempt = 201, "00000000-0000-4000-8000-000000000001", "attempt"
	h.GPUClaim = &c
	r := cloud.CloudResource{ProjectID: h.ProjectID, ServiceID: h.ServiceID, ExternalID: "201", Type: cloud.TypeServer, Data: map[string]any{"pveUUID": c.UUID, "server": map[string]any{"flavor": map[string]any{"extra_specs": map[string]any{"pci_passthrough:alias": "nvidia-p40:2"}}}}}
	for _, tc := range []struct {
		held []PVEReservation
		rows []cloud.CloudResource
		want int
		ok   bool
	}{{[]PVEReservation{h}, nil, 2, true}, {[]PVEReservation{h}, []cloud.CloudResource{r}, 0, true}, {[]PVEReservation{h, h}, []cloud.CloudResource{r}, 0, false}, {[]PVEReservation{h}, []cloud.CloudResource{r, r}, 0, false}} {
		got, err := missingVMGPUs(tc.held, tc.rows)
		if (err == nil) != tc.ok || err == nil && got[h.GPUModel] != tc.want {
			t.Fatalf("%+v %v", got, err)
		}
	}
	r.Data["pveUUID"] = "another"
	if _, err := missingVMGPUs([]PVEReservation{h}, []cloud.CloudResource{r}); err == nil {
		t.Fatal("accepted reused VMID")
	}
}
