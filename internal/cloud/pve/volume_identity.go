package pve

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type volumeMovesKey struct{}

func allocatedVolumeID(before map[string]string, slot, request string, cfg VMConfig) (string, bool) {
	store, size, _ := strings.Cut(request, ":")
	gb, err := strconv.Atoi(size)
	if err != nil || gb < 1 || before[slot] != "" {
		return "", false
	}
	after := diskIdentity(cfg)
	volid := diskVol(after[slot])
	delete(after, slot)
	if !maps.Equal(before, after) || isCSIDisk(volid) {
		return "", false
	}
	for _, existing := range before {
		if diskVol(existing) == volid {
			return "", false
		}
	}
	for _, d := range ParseDisks(cfg) {
		if d.Slot == slot && d.Storage == store && d.SizeGiB >= gb {
			return d.VolID, true
		}
	}
	return "", false
}

// VolumeMoves contains only rows selected by the caller. Never look up a
// missing source by slot. Each successful hop advances this request's binding.
type VolumeMoves map[string]*cloud.CloudResource

func WithVolumeMoves(ctx context.Context, moves VolumeMoves) context.Context {
	return context.WithValue(ctx, volumeMovesKey{}, moves)
}

func (moves VolumeMoves) tracked() bool {
	for _, row := range moves {
		if row.UID != "" {
			return true
		}
	}
	return false
}

func bindVolumeMove(ctx context.Context, p *holderProof) error {
	moves, _ := ctx.Value(volumeMovesKey{}).(VolumeMoves)
	deleting := p.Kind == "config" && len(p.Delete) == 1 && strings.HasPrefix(p.Delete[0], "unused") && p.Disk != ""
	if !moves.tracked() || (!deleting && p.Kind != "move" && p.Kind != "retype") {
		return nil
	}
	row := moves[p.Disk]
	if row == nil {
		return cloud.ErrVolumeIdentity
	}
	if row.UID == "" {
		return nil
	} // a legacy disk of a mixed server
	uuid := vmConfigUUID(VMConfig{"smbios1": p.Source.UUID})
	v, _ := row.Data["volume"].(map[string]any)
	if uuid == "" || v["pveUUID"] != uuid || row.ExternalID != p.Disk || p.Disk == "" ||
		fmt.Sprint(v["vmid"]) != fmt.Sprint(p.Source.VMID) || diskVol(p.Source.Disks[p.Slot]) != p.Disk ||
		p.Kind == "move" && (p.Target == nil || p.TargetSlot == "" || p.Target.Disks[p.TargetSlot] != "" || p.Target.VMID == p.Source.VMID) {
		return cloud.ErrVolumeIdentity
	}
	p.Volume = &cloud.VolumeMove{Project: row.ProjectID, Service: row.ServiceID, RowID: row.ID, UID: row.UID, Source: p.Disk, VMID: p.Source.VMID, UUID: uuid, Stamp: row.MovingSince, Delete: deleting}
	return nil
}

func validVolumeTask(up UPID, p holderProof) bool {
	if !validHolderUPID(up, p.Source) {
		return false
	}
	parts := strings.Split(string(up), ":")
	if p.Volume.Delete {
		return p.Kind == "config" && parts[5] == "qmconfig" && parts[6] == itoa(p.Source.VMID)
	}
	if parts[5] != "qmmove" && parts[5] != "qmmove2" {
		return false
	}
	if parts[6] == itoa(p.Source.VMID) {
		return true
	}
	expected := itoa(p.Source.VMID) + "-" + p.Slot
	if p.Target != nil {
		expected += ">" + itoa(p.Target.VMID) + "-" + p.TargetSlot
	}
	return parts[6] == expected
}

// A failed task may have had an effect. Only an unchanged source AND target
// proves a no-op. A success must be a one-for-one replacement, including every
// other disk entry, on VMs whose generation, pool and pending state were read.
func movedDisk(p holderProof, src, dst VMConfig, failed bool) (VMDisk, bool) {
	var zero VMDisk
	if p.Disk == "" || diskVol(p.Source.Disks[p.Slot]) != p.Disk || p.Source.UUID == "" || src.Str("smbios1") != p.Source.UUID {
		return zero, false
	}
	before, after := maps.Clone(p.Source.Disks), diskIdentity(src)
	if failed {
		if !maps.Equal(before, after) {
			return zero, false
		}
		return zero, p.Kind == "retype" || p.Target != nil && dst.Str("smbios1") == p.Target.UUID && maps.Equal(p.Target.Disks, diskIdentity(dst))
	}
	if configHasVolume(src, p.Disk) {
		return zero, false
	}
	delete(before, p.Slot)
	slot, storage, cfg := p.Slot, p.Params["storage"], src
	switch p.Kind {
	case "move":
		if p.Target == nil || dst.Str("smbios1") != p.Target.UUID || p.Target.Disks[p.TargetSlot] != "" || !maps.Equal(before, after) {
			return zero, false
		}
		before, after = p.Target.Disks, diskIdentity(dst)
		slot, storage, cfg = p.TargetSlot, slotStorage(p.Disk), dst
	case "retype":
		if storage == slotStorage(p.Disk) {
			return zero, false
		}
	default:
		return zero, false
	}
	vol := diskVol(after[slot])
	delete(after, slot)
	if vol == "" || storage == "" || !maps.Equal(before, after) || vmConfigUUID(cfg) == "" || isCSIDisk(vol) {
		return zero, false
	}
	vmid := p.Source.VMID
	if p.Kind == "move" {
		vmid = p.Target.VMID
	}
	name := strings.TrimPrefix(strings.TrimPrefix(vol, storage+":"), fmt.Sprintf("%d/", vmid))
	if !strings.HasPrefix(name, fmt.Sprintf("vm-%d-", vmid)) {
		return zero, false
	}
	for _, raw := range after {
		if diskVol(raw) == vol {
			return zero, false
		}
	}
	for _, d := range ParseDisks(cfg) {
		if d.Slot == slot && d.VolID == vol && d.Storage == storage {
			return d, true
		}
	}
	return zero, false
}

func (s *Service) observeVolumeMove(ctx context.Context, p holderProof, failed bool) (*cloud.CloudResource, bool, error) {
	m := p.Volume
	if m.Service != s.ServiceID || m.Source != p.Disk || m.Project == "" || p.Pool != s.PoolFor(m.Project) ||
		m.VMID != p.Source.VMID || m.UUID != vmConfigUUID(VMConfig{"smbios1": p.Source.UUID}) {
		return nil, false, cloud.ErrVolumeIdentity
	}
	src, err := s.holderIdentity(ctx, p.Pool, p.Source)
	if err != nil {
		return nil, false, err
	}
	if m.Delete {
		if p.Kind != "config" || len(p.Delete) != 1 || p.Delete[0] != p.Slot || !strings.HasPrefix(p.Slot, "unused") || diskVol(p.Source.Disks[p.Slot]) != m.Source {
			return nil, false, cloud.ErrVolumeIdentity
		}
		before := maps.Clone(p.Source.Disks)
		if !failed {
			if configHasVolume(src, m.Source) {
				return nil, false, nil
			}
			delete(before, p.Slot)
		}
		return nil, maps.Equal(before, diskIdentity(src)), nil
	}
	var dst VMConfig
	vm, cfg := p.Source, src
	if p.Target != nil {
		dst, err = s.holderIdentity(ctx, p.Pool, *p.Target)
		if err != nil {
			return nil, false, err
		}
		vm, cfg = *p.Target, dst
	}
	d, ok := movedDisk(p, src, dst, failed)
	if !ok || failed {
		return nil, ok, nil
	}
	if d.SizeGiB == 0 {
		// Detached entries carry no size. The exact disk was moved, not
		// resized; use its previous billed size if storage has not caught up.
		d.SizeGiB = s.withUnusedSizes(ctx, vm.Node, vm.VMID, []VMDisk{d})[0].SizeGiB
	}
	rows := s.VolumeSyncProvider("", m.Project, s.VolumeProfile).volumeRows(ClusterResource{Node: vm.Node, VMID: vm.VMID, Name: cfg.Str("name"), Tags: cfg.Str("tags")}, cfg, []VMDisk{d}, nowUTC())
	if len(rows) != 1 {
		return nil, false, nil
	}
	row := &rows[0]
	row.ID, row.UID, row.ServiceID = m.RowID, m.UID, m.Service
	if p.observed != nil {
		p.observed.TargetVolID, p.observed.TargetUUID = d.VolID, vmConfigUUID(cfg)
	}
	return row, true, nil
}
