package pve

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type volumeMovesKey struct{}

// VolumeMoves contains only rows selected by the caller. Never look up a
// missing source by slot. Each successful hop advances this request's binding.
type VolumeMoves map[string]*cloud.CloudResource

func WithVolumeMoves(ctx context.Context, moves VolumeMoves) context.Context {
	for _, row := range moves {
		if row.UID != "" {
			return context.WithValue(ctx, volumeMovesKey{}, moves)
		}
	}
	return ctx
}

// Guarded retirement selects the exact rows inside the holder session, after
// preflight. The map is populated only once its acquisition transaction commits.
func WithGuardedVolumeMoves(ctx context.Context, moves VolumeMoves) context.Context {
	return context.WithValue(ctx, volumeMovesKey{}, moves)
}

func bindVolumeMove(ctx context.Context, p *holderProof) error {
	moves, _ := ctx.Value(volumeMovesKey{}).(VolumeMoves)
	if len(moves) == 0 || (p.Kind != "move" && p.Kind != "retype") {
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
	p.Volume = &cloud.VolumeMove{Project: row.ProjectID, Service: row.ServiceID, RowID: row.ID, UID: row.UID, Source: p.Disk, VMID: p.Source.VMID, UUID: uuid, Stamp: row.MovingSince}
	return nil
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
	if p.Kind == "move" && !strings.Contains(vol, fmt.Sprintf("vm-%d-", p.Target.VMID)) {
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
