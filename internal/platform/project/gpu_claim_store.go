package project

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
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

// sweepVMGPUClaims settles the holds of server creates that failed while a VM could be left (failServerJob). It asks no
// project, so it also ends the holds of a deleted one.
func (h *Handler) sweepVMGPUClaims(ctx context.Context) {
	if h.serverBuilds == nil || h.pveFor == nil {
		return
	}
	var held []PVEReservation
	if err := h.pveReservations.col.Find(ctx, pgdoc.M{"gpuClaim": pgdoc.M{"$exists": true}}, &held); err != nil {
		slog.Warn("gpu quota: list the holds of server creates", "err", err)
		return
	}
	lists := map[string][]pve.ClusterResource{} // per provider, nil for one that did not answer: each is asked once
	for i := range held {
		r := &held[i]
		released, err := h.sweepVMGPUClaim(ctx, r, lists)
		c := r.GPUClaim
		switch {
		case errors.Is(err, pve.ErrBuildBusy): // it has not been long enough
		case err != nil:
			slog.Warn("gpu quota: a failed server create still holds GPUs, the next run looks again. If this goes on, see docs/gpu-quota-claims.md",
				"project", r.ProjectID, "serviceId", r.ServiceID, "node", r.Node, "build", c.Attempt, "vmid", c.VMID, "uuid", c.UUID,
				"model", r.GPUModel, "count", r.GPUCount, "err", err)
		case released:
			slog.Info("gpu quota: released what a failed server create still held", "project", r.ProjectID, "serviceId", r.ServiceID,
				"node", r.Node, "build", c.Attempt, "vmid", c.VMID, "model", r.GPUModel, "count", r.GPUCount)
		}
	}
}

// sweepVMGPUClaim drops the hold r once its create is over and its VM is gone, or is a server with a row, which counts by
// itself. The create's record ends in one step with the create: without one, no job writes to the claim any more. r can be older
// than that end and lack the last attempt and its VM, so it is read again once the record is seen to be gone.
func (h *Handler) sweepVMGPUClaim(ctx context.Context, r *PVEReservation, lists map[string][]pve.ClusterResource) (bool, error) {
	if building, err := h.serverBuilds.Exists(ctx, pgdoc.M{"_id": r.GPUClaim.Generation}); err != nil || building {
		return false, err
	}
	var fresh PVEReservation
	if found, err := h.pveReservations.col.Get(ctx, r.ID, &fresh); err != nil || !found || fresh.GPUClaim == nil {
		return false, err
	}
	*r = fresh
	c := r.GPUClaim
	counted := false
	if c.UUID != "" {
		row, err := h.cloud.FindByServiceIDAndExternalID(ctx, r.ServiceID, strconv.Itoa(c.VMID))
		if err != nil {
			return false, err
		}
		counted = row != nil && row.Type == cloud.TypeServer && row.ProjectID == r.ProjectID && strings.EqualFold(strAny(row.Data["pveUUID"]), c.UUID)
	}
	if !counted && c.Attempt != "" { // without an attempt nothing was ever cloned
		es, err := h.esSvc.Get(ctx, r.ServiceID)
		if err != nil {
			return false, err
		}
		ps, err := h.pveFor(es)
		if err != nil {
			return false, err
		}
		vms, asked := lists[es.ID]
		if !asked {
			vms, err = ps.C.ClusterResources(ctx, "vm")
			lists[es.ID] = vms
			if err != nil {
				return false, err
			}
		}
		if err := ps.BuildGone(ctx, vms, c.Attempt, c.VMID, c.UUID); err != nil {
			return false, err
		}
	}
	return h.pveReservations.col.DeleteByID(ctx, r.ID)
}
