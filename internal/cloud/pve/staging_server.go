package pve

import (
	"context"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const TagMoved = "pc-moved"

// DiskBytes is the copied size, including storage rounding, or zero before the copy.
func (v StagedVM) DiskBytes(slot string) int64 {
	n, _ := diskSizeBytes(v.Disks[slot])
	return n
}

// CheckTarget checks the live project pool and vnet, not just the network row.
func (m *Staging) CheckTarget(ctx context.Context, projectID, bridge string) error {
	s := m.Service
	if err := s.ownedVnet(ctx, projectID, bridge); err != nil {
		return err
	}
	node, err := m.memberNode(ctx, s.PoolFor(projectID))
	if err != nil {
		return err
	}
	if node != "" {
		return conflictf("The project already has this VM number")
	}
	return nil
}

// ConfigureServer records the one task that gives a stopped copy its final name,
// hardware and NIC. Only an unrepaired guest gets a new MAC from Proxmox.
func (m *Staging) ConfigureServer(ctx context.Context, req CreateServerReq, ipconfig, mac string, stamp int64) error {
	v := m.VM
	req.createdUnix = stamp
	if (v.Task.Action == "copy" || v.Task.Action == "tool-remove") && v.Task.Result == "ok" || v.Task.Action == "configure" && v.Task.Result == "not-sent" {
		cfg, err := m.CheckStopped(ctx)
		if err != nil {
			return err
		}
		if !toolHardware(cfg) || v.Disks["virtio0"] == "" || !ValidVMName(req.Name) || ReservedName(req.Name) {
			return conflictf("The staged VM is not ready for its network card")
		}
		nic := "virtio"
		if mac != "" {
			nic += "=" + mac
		}
		net0, err := m.Service.newServerNIC(ctx, req, nic)
		if err != nil {
			return err
		}
		v.Task = StagingTask{Action: "configure"}
		if err := m.begin(ctx, v, cfg); err != nil {
			return err
		}
		up, err := m.Service.C.SetVMConfig(ctx, v.Node, v.VMID, map[string]string{
			"digest": cfg.Str("digest"), "name": req.Name, "boot": "order=virtio0", "agent": "1",
			"cores": strconv.Itoa(req.Spec.VCPUs), "memory": strconv.Itoa(req.Spec.RAMMb),
			"tags": JoinTags(req.vmTags(), TagMoved, v.Tag), "ipconfig0": ipconfig,
			"net0": net0,
		})
		if err := m.submitted(ctx, up, err); err != nil {
			return err
		}
	}
	if m.VM.Task.Action != "configure" {
		return ErrStagingUnresolved
	}
	if m.VM.Task.Result == "" {
		if err := m.wait(ctx); err != nil {
			return err
		}
		m.VM.Name = req.Name
		cfg, err := m.config(ctx)
		if err != nil {
			return err
		}
		if len(nicKeys(cfg)) != 1 || nicBridge(cfg.Str("net0")) != req.Bridge || len(nicFirewallParams(cfg)) != 0 || cfg.Str("ipconfig0") != ipconfig ||
			(mac != "" && !strings.EqualFold(nicMAC(cfg.Str("net0")), mac)) ||
			cfg.Int("cores") != req.Spec.VCPUs || cfg.Int("memory") != req.Spec.RAMMb || !guestBoot(cfg) {
			return conflictf("The server configuration changed")
		}
		for _, tag := range strings.Split(JoinTags(req.vmTags(), TagMoved), ";") {
			if !HasTag(cfg.Str("tags"), tag) {
				return conflictf("The server tags changed")
			}
		}
		m.VM.Hardware = map[string]string{}
		for _, key := range []string{"net0", "ipconfig0", "boot", "cores", "sockets", "memory", "tags"} {
			m.VM.Hardware[key] = cfg.Str(key)
		}
		if err := m.finish(ctx, "ok", nil); err != nil {
			return err
		}
	}
	if m.VM.Task.Result != "ok" || len(req.SecurityGroups) == 0 || m.VM.Hardware["ipconfig0"] != ipconfig {
		return ErrStagingUnresolved
	}
	if _, err := m.CheckStopped(ctx); err != nil {
		return err
	}
	return m.Service.newServerFirewall(ctx, req, v.Node, v.VMID, ipconfigAddr(ipconfig), v.UUID)
}

// SettleConfigure ends an interrupted ConfigureServer before the VM is removed. The task also gives the VM its name.
func (m *Staging) SettleConfigure(ctx context.Context, name string) error {
	if t := m.VM.Task; t.Action != "configure" || t.Result != "" {
		return nil
	}
	if err := m.wait(ctx); err != nil {
		if m.VM.Task.Result == "failed" {
			return nil
		}
		return err
	}
	m.VM.Name = name
	if _, err := m.config(ctx); err != nil {
		return err
	}
	return m.finish(ctx, "ok", nil)
}

// Replaces checks the cache under the external-id lock. The request may
// predate allocation of this number, so row age cannot identify a generation.
func (v StagedVM) Replaces(old, next *cloud.CloudResource) (bool, error) {
	id, err := vmRowID(old)
	previous, parseErr := uuid.Parse(vmRowUUID(old))
	if err != nil || id != v.VMID || parseErr != nil || previous == uuid.Nil ||
		(old.Type != next.Type && !(old.Type == cloud.TypeImage && next.Type == cloud.TypeServer)) {
		return false, conflictf("Cannot verify the previous VM generation")
	}
	return old.Type != next.Type || previous.String() != v.UUID, nil
}

// ServerRows uses the same read-back and disk mapping as a new project server.
// All disks have already been checked against their copy receipts.
func (m *Staging) ServerRows(ctx context.Context, req CreateServerReq, profile VolumeProfileFunc) ([]cloud.CloudResource, error) {
	cfg, err := m.Check(ctx)
	if err != nil {
		return nil, err
	}
	v, s := m.VM, m.Service
	if v.Task.Action != "start" {
		if err := m.stopped(ctx); err != nil {
			return nil, err
		}
	}
	req.createdUnix, err = strconv.ParseInt(TagValue(cfg.Str("tags"), tagCreatedPref), 10, 64)
	if err != nil {
		return nil, err
	}
	server, err := s.readBackServer(ctx, v.Node, v.VMID, v.UUID, req, nil)
	if err != nil {
		return nil, err
	}
	r := ClusterResource{VMID: v.VMID, Node: v.Node, Name: v.Name, Tags: cfg.Str("tags")}
	vols := s.VolumeSyncProvider(req.Region, req.ProjectID, profile).volumeRows(r, cfg, ParseDisks(cfg), *server.CreatedAt)
	for i := range vols {
		vols[i].CreatedAt, vols[i].UpdatedAt = server.CreatedAt, server.UpdatedAt
	}
	return append([]cloud.CloudResource{*server}, vols...), nil
}
