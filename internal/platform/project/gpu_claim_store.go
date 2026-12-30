package project

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Invoked inside the enqueue or job lease checkpoint transaction. Legacy
// in-flight jobs do not silently acquire a new claim during a rollout.
func (h *Handler) gpuCheckpoint(ctx context.Context, b *pveServerBuild, operation string) error {
	if !b.ClaimedGPU {
		return nil
	}
	if h.pveReservations == nil || b.Plan.ReservationID == "" || pgdoc.RejectInheritedTransaction(ctx) == nil {
		return errGPUClaim
	}
	var r PVEReservation
	found, err := h.pveReservations.col.GetForUpdate(ctx, b.Plan.ReservationID, &r)
	if err != nil {
		return err
	}
	if !found {
		return errGPUClaim
	}
	c, err := bindVMGPUClaim(r, b)
	if err != nil {
		return err
	}
	if operation != "bind" && r.GPUClaim == nil {
		return errGPUClaim
	}
	switch operation {
	case "bind":
		if r.GPUClaim == nil && !r.ExpiresAt.After(time.Now().UTC()) {
			return errGPUClaim
		}
	case "attempt":
		if b.BuildName == "" {
			return errGPUClaim
		}
		c.Attempt = b.BuildName
		c.VMID, c.UUID = 0, ""
	case "identity":
		if b.BuildName == "" || c.Attempt != b.BuildName || b.VMID <= 0 || c.UUID != "" && (c.VMID != b.VMID || !strings.EqualFold(c.UUID, b.vmUUID())) {
			return errGPUClaim
		}
		c.VMID, c.UUID = b.VMID, b.vmUUID()
	case "publish":
		if c.Attempt != b.BuildName || c.UUID == "" || !strings.EqualFold(c.UUID, b.vmUUID()) || c.VMID != b.VMID {
			return errGPUClaim
		}
		return nil
	case "verify":
		return nil
	default:
		return errGPUClaim
	}
	ok, err := h.pveReservations.col.SetByID(ctx, r.ID, pgdoc.M{"gpuClaim": c}, nil)
	if err == nil && !ok {
		return errGPUClaim
	}
	return err
}

func confirmedGPU(b *pveServerBuild, r *cloud.CloudResource) bool {
	if r == nil || b.vmUUID() == "" || r.ProjectID != b.ProjectID || r.ServiceID != b.ServiceID || r.Type != cloud.TypeServer || r.ExternalID != strconv.Itoa(b.VMID) {
		return false
	}
	u, _ := r.Data["pveUUID"].(string)
	counts, ok := cloud.GPUUsageFromResources([]cloud.CloudResource{*r})
	return ok && strings.EqualFold(u, b.vmUUID()) && len(counts) == 1 && counts[cloud.NormalizeGPUAlias(b.Plan.Req.Spec.GPUModel)] == b.Plan.Req.Spec.GPUCount
}
