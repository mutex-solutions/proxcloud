package pve

import (
	"math"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// Use is what the running servers of the last List used, once they are proved (VerifyInventory). It asks Proxmox nothing.
// The caller names the provider and the time of the sample.
func (p *ServerSyncProvider) Use() []cloud.ServerUse {
	if p.inventory == nil || !p.inventory.verified {
		return nil
	}
	var out []cloud.ServerUse
	for _, r := range p.listed {
		uuid := vmConfigUUID(p.inventory.configs[r.VMID])
		if r.Status != "running" || uuid == "" || p.pausedRow(r.VMID) || !r.HasUse ||
			!positive(r.MaxCPU) || r.MaxMem <= 0 || r.CPU != 0 && !positive(r.CPU) || r.Mem < 0 || r.Uptime < 0 {
			continue
		}
		out = append(out, cloud.ServerUse{
			ExternalID: itoa0(r.VMID), UUID: uuid, ProjectID: p.projectID,
			// Proxmox counts the threads of the VM's process too, which can take it a little over its vCPUs.
			CPU: min(r.CPU, 1), VCPUs: r.MaxCPU, Mem: r.Mem, MaxMem: r.MaxMem, Uptime: r.Uptime,
		})
	}
	return out
}

// pausedRow: /cluster/resources calls a paused VM running, only its row knows (sampledData).
func (p *ServerSyncProvider) pausedRow(vmid int) bool {
	if c := p.cached[itoa0(vmid)]; c != nil {
		srv, _ := c.Data["server"].(map[string]any)
		return srv["status"] == "PAUSED"
	}
	return false
}

func positive(f float64) bool { return f > 0 && !math.IsInf(f, 1) } // false for NaN
