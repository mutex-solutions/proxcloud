package pve

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// These adapters are the entire holder mutation surface. Non-holder bulk copies
// keep their existing WaitTask; the durable intent still fences future writers.
func (s *Service) holderConfig(ctx context.Context, project string, vm *ClusterResource, params map[string]string, del ...string) error {
	p, err := s.holderProofFor(ctx, project, "config", vm)
	if err != nil {
		return err
	}
	p.Params = maps.Clone(params)
	p.Delete = del
	return s.holderTask(ctx, p, s.HolderBudgets.defaults().Config, func(q context.Context) (UPID, error) { return s.C.SetVMConfig(q, vm.Node, vm.VMID, params, del...) })
}
func (s *Service) holderMove(ctx context.Context, project string, vm, target *ClusterResource, slot, free string) error {
	p, err := s.holderProofFor(ctx, project, "move", vm)
	if err != nil {
		return err
	}
	p.Slot, p.TargetSlot = slot, free
	p.Disk = diskVol(p.Source.Disks[slot])
	t, err := s.holderProofFor(ctx, project, "move", target)
	if err != nil {
		return err
	}
	p.Target = &t.Source
	return s.holderTask(ctx, p, s.HolderBudgets.defaults().Config, func(q context.Context) (UPID, error) {
		return s.C.MoveDisk(q, vm.Node, vm.VMID, MoveDiskOpts{Disk: slot, TargetVMID: target.VMID, TargetDisk: free, Digest: p.Source.Digest, TargetDigest: p.Target.Digest})
	})
}

// checkKeptDiskSlot binds a mutation to the selected disk rather than merely
// to the slot that held it earlier. Only an unused slot is eligible to move.
func checkKeptDiskSlot(cfg VMConfig, slot, expected string, detached bool) error {
	disks, err := keepServerDisks(cfg)
	if err != nil {
		return err
	}
	if prefix, ok := diskSlotPrefix(slot); ok && (prefix == "unused") == detached {
		for _, d := range disks {
			if d.Slot == slot && d.VolID == expected && !d.Boot {
				return nil
			}
		}
	}
	return conflictf("The server's disk at %s changed while keeping its volumes. Reload the page and try again", slot)
}

func (s *Service) holderKeepProof(ctx context.Context, project, kind string, vm *ClusterResource, slot, expected string, detached bool) (holderProof, error) {
	roles, guarded := ctx.Value(guardedRolesKey{}).(guardedRoles)
	if boot, exists := roles[expected]; guarded && (!exists || boot || boundTo(ctx, vm.VMID) == nil) {
		return holderProof{}, errGuardedRolesChanged
	}
	p, err := s.holderProofForChecked(ctx, project, kind, vm, func(cfg VMConfig) error {
		return checkKeptDiskSlot(cfg, slot, expected, detached)
	})
	if guarded && err != nil {
		// A clean read after a mismatch must not release this request's mark.
		return p, errGuardedRolesChanged
	}
	return p, err
}

func (s *Service) holderKeepDetach(ctx context.Context, project string, vm *ClusterResource, slot, expected string) error {
	p, err := s.holderKeepProof(ctx, project, "config", vm, slot, expected, false)
	if err != nil {
		return err
	}
	p.Delete = []string{slot}
	return s.holderTask(ctx, p, s.HolderBudgets.defaults().Config, func(q context.Context) (UPID, error) {
		return s.C.SetVMConfig(q, vm.Node, vm.VMID, nil, slot)
	})
}

func (s *Service) holderKeepMove(ctx context.Context, project string, vm, target *ClusterResource, slot, free string, observed *KeptVolume) error {
	// Prove the target before the final source reads. Pin the observed target
	// for this request; never derive the expected source ID by slot.
	t, err := s.holderProofFor(ctx, project, "move", target)
	if err != nil {
		return err
	}
	_, guarded := ctx.Value(guardedRolesKey{}).(guardedRoles)
	if guarded && (free == "" || t.Source.Disks[free] != "") {
		return errGuardedRolesChanged
	}
	p, err := s.holderKeepProof(ctx, project, "move", vm, slot, observed.VolID, true)
	if err != nil {
		return err
	}
	p.Slot, p.TargetSlot, p.Disk = slot, free, observed.VolID
	p.Target = &t.Source
	moves, _ := ctx.Value(volumeMovesKey{}).(VolumeMoves)
	if guarded || moves[p.Disk] != nil && moves[p.Disk].UID != "" {
		p.observed = observed
	}
	return s.holderTask(ctx, p, s.HolderBudgets.defaults().Config, func(q context.Context) (UPID, error) {
		return s.C.MoveDisk(q, vm.Node, vm.VMID, MoveDiskOpts{Disk: slot, TargetVMID: target.VMID, TargetDisk: free, Digest: p.Source.Digest, TargetDigest: p.Target.Digest})
	})
}

func (s *Service) holderStop(ctx context.Context, project string, vm *ClusterResource) error {
	p, err := s.holderProofFor(ctx, project, "stop", vm)
	if err != nil {
		return err
	}
	return s.holderTask(ctx, p, s.HolderBudgets.defaults().Config, func(q context.Context) (UPID, error) { return s.C.StopVM(q, vm.Node, vm.VMID) })
}

// holderDelete destroys vm with destroy: DeleteVM for a server, DeleteVMConfigDisks for a holder and under
// WithServerIdentity. A holder is made without a disk, so it can get a number under which a volume stands that is not the
// portal's (PassOver); that volume stays.
func (s *Service) holderDelete(ctx context.Context, project string, vm *ClusterResource, destroy func(ctx context.Context, node string, vmid int) (UPID, error), check func(VMConfig) error) error {
	p, err := s.holderProofForChecked(ctx, project, "delete", vm, check)
	if err != nil {
		return err
	}
	return s.holderTask(ctx, p, s.HolderBudgets.defaults().Config, func(q context.Context) (UPID, error) { return destroy(q, vm.Node, vm.VMID) })
}
func (s *Service) newFencedHolder(ctx context.Context, project, node, tags string) (*ClusterResource, error) {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	ctx, release, err := s.beginHolders(ctx, project)
	if err != nil {
		return nil, err
	}
	defer release()
	identity, pool := "uuid="+uuid.NewString(), s.PoolFor(project)
	// Name/tags still follow pool admission for narrow token rights. The UUID is
	// in the FIRST create request and cannot be inferred from a blank config.
	id, _, err := s.takeVMIDRetry(ctx, CloneOpts{Pool: pool}, nil, func(ctx context.Context, id int) (UPID, error) {
		p := holderProof{Kind: "create", Pool: pool, Source: holderVMIdentity{Node: node, VMID: id, UUID: identity}}
		return "", s.holderTask(ctx, p, s.HolderBudgets.defaults().Config, func(q context.Context) (UPID, error) {
			return s.C.CreateVM(q, node, map[string]string{"vmid": strconv.Itoa(id), "pool": pool, "smbios1": identity})
		})
	})
	if err != nil {
		return nil, err
	} // no destructive compensation, even if it looks empty
	vm := &ClusterResource{Type: "qemu", Node: node, VMID: id, Pool: pool, Tags: tags, Name: "pc-holder-" + node}
	if err = s.holderConfig(ctx, project, vm, map[string]string{"name": vm.Name, "memory": "16", "cores": "1", "onboot": "0", "tags": tags}); err != nil {
		return nil, err
	}
	return vm, nil
}
func (s *Service) fencedCarry(ctx context.Context, project string, vm *ClusterResource, slot, node string) (*ClusterResource, string, error) {
	carrier, err := s.newFencedHolder(ctx, project, vm.Node, JoinTags(tagHolder, tagCarrier, TagManaged))
	if err != nil {
		return nil, "", err
	}
	const carried = "unused0"
	if err = s.holderMove(ctx, project, vm, carrier, slot, carried); err != nil {
		return nil, "", err
	}
	p, err := s.holderProofFor(ctx, project, "migrate", carrier)
	if err != nil {
		return nil, "", err
	}
	t := p.Source
	t.Node = node
	p.Target = &t
	err = s.holderTask(ctx, p, s.HolderBudgets.defaults().Migration, func(q context.Context) (UPID, error) { return s.C.MigrateVM(q, vm.Node, carrier.VMID, node, false) })
	if err != nil {
		return nil, "", err
	}
	moved := *carrier
	moved.Node = node
	return &moved, carried, nil
}

// deleteFencedServer is also used for project teardown. Holder deletion is only
// admitted here from teardown/empty-holder cleanup, never a tenant server action.
func (s *Service) deleteFencedServer(ctx context.Context, project string, vm *ClusterResource, allowHolder bool, check func(VMConfig) error) error {
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if isHolder(cfg.Str("tags")) && !allowHolder {
		return conflictf("A holder is not a server; delete its detached volumes instead")
	}
	if err = s.holderCheck(ctx); err != nil {
		return err
	}
	destroy := s.C.DeleteVM
	if ctx.Value(serverIdentityKey{}) != nil {
		destroy = s.C.DeleteVMConfigDisks
	}
	if mediaStateOf(cfg) > 0 {
		// Firmware is part of this VM, never a retained data volume. Never
		// sweep other files merely because they share the VM number.
		destroy = s.C.DeleteVMConfigDisks
		previous := check
		check = func(current VMConfig) error {
			if !sameInstallFirmware(current, cfg) || mediaStateOf(cfg) != mediaStateOf(current) || mediaHolder(cfg.Str("tags")) != mediaHolder(current.Str("tags")) {
				return conflictf("The firmware configuration changed before deletion")
			}
			if err := s.verifyInstalledState(ctx, vm.Node, vm.VMID, current); err != nil {
				return err
			}
			if previous != nil {
				return previous(current)
			}
			return nil
		}
	}
	// Holders have no HA/replication; refusing unexpected protection avoids any
	// legacy protection compensation from running in their uncertain operation.
	if isHolder(cfg.Str("tags")) {
		if HasTag(cfg.Str("tags"), tagProtected) || cfg.Str("lock") != "" {
			return conflictf("Holder is protected or busy; administrator inspection required")
		}
		destroy = s.C.DeleteVMConfigDisks
	} else {
		if err = s.disableProtectionOn(ctx, vm); err != nil {
			return err
		}
		s.waitReplicaRemoved(ctx, vm.VMID)
	}
	st, err := s.C.GetVMStatus(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if st.Status != "stopped" {
		if err = s.holderStop(ctx, project, vm); err != nil {
			return err
		}
	}
	return s.holderDelete(ctx, project, vm, destroy, check)
}
func (s *Service) holderProjectForPool(pool string) (string, error) {
	if !strings.HasPrefix(pool, s.PoolPrefix) || len(pool) == len(s.PoolPrefix) {
		return "", fmt.Errorf("pve: pool does not match this provider")
	}
	return strings.TrimPrefix(pool, s.PoolPrefix), nil
}
