package project

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

// MetalFence compares the Metal ledger with the engine and with the port VMs that Proxmox has. It changes no port.
func (h *Handler) MetalFence(ctx context.Context) (metal.FenceReport, error) {
	if h.metalNetwork == nil {
		return metal.FenceReport{}, errors.New("Metal is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := h.metalNetwork.Fence(ctx)
	if err != nil {
		return out, err
	}
	ids, err := h.metalNetwork.PortLeases(ctx)
	if err != nil {
		return out, err
	}
	for _, id := range ids {
		row, err := h.metalNetwork.Port(ctx, id)
		if errors.Is(err, metal.ErrNotFound) || err == nil && row.VMID == 0 {
			continue
		}
		if err != nil {
			return out, err
		}
		if why := h.metalPortDifference(ctx, row); why != "" {
			out.Ports = append(out.Ports, "lease "+id+": "+why)
		}
	}
	if h.metalSite == nil {
		return out, nil
	}
	recorded, err := h.metalNetwork.PortVMs(ctx, h.metalSite.ServiceID)
	if err != nil {
		return out, err
	}
	_, ps, err := h.metalProvider(ctx)
	var pool *pve.PoolInfo
	if err == nil {
		pool, err = ps.C.GetPool(ctx, pve.MetalPortPool)
	}
	if err != nil {
		out.Ports = append(out.Ports, "the port VMs of the site could not be listed: "+metalPortReason(err))
		return out, nil
	}
	if pool != nil {
		for _, m := range pool.Members {
			if _, known := recorded[m.VMID]; m.Type == "qemu" && !known {
				out.Ports = append(out.Ports, fmt.Sprintf("port VM %d (%s) belongs to no lease or machine of the ledger", m.VMID, m.Name))
			}
			delete(recorded, m.VMID)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(recorded)) {
		out.Ports = append(out.Ports, fmt.Sprintf("%s: its port VM %d is gone", recorded[id], id))
	}
	return out, nil
}

func (h *Handler) metalPortDifference(ctx context.Context, row metal.Port) string {
	p, err := h.metalPort(ctx, row.LeaseID)
	if err != nil {
		return metalPortReason(err)
	}
	o, err := p.Observe(ctx)
	switch {
	case err != nil:
		return metalPortReason(err)
	case o.Stage != row.Seen:
		return fmt.Sprintf("the ledger has the port %s, Proxmox has it %s", row.Seen, o.Stage)
	}
	return ""
}

// OpenMetalFence lets the port passes and the machine jobs go on.
func (h *Handler) OpenMetalFence(ctx context.Context, evidence, actor string) (metal.FenceReport, bool, error) {
	if h.metalNetwork == nil {
		return metal.FenceReport{}, false, errors.New("Metal is not configured")
	}
	opened, err := h.metalNetwork.OpenFence(ctx, evidence, actor)
	if err != nil {
		return metal.FenceReport{}, false, err
	}
	out, err := h.MetalFence(ctx)
	h.wakeMetalPorts()
	return out, opened, err
}
