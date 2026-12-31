package pve

import (
	"context"
	"slices"
)

// media_move.go decides whether a server with an attached ISO may start on another node. A disc is opened only on a
// qualified node, and Proxmox relocates an HA-managed VM by itself: so a move asks for its target, and protection for
// every node HA can use. A disc on node-local storage never passes for a second node.

// mediaBootHardware is the hardware combination the server boots an ISO with. Rescue never changes the firmware of a
// server made from a template, and it cannot bypass the S4 check either.
func mediaBootHardware(cfg VMConfig) MediaHardware {
	tags := cfg.Str("tags")
	hardware := mediaHardwareOf(tags)
	if MediaServerID(tags) == "" {
		hardware.Compatible = bootSlot(cfg) == "sata0"
		if cfg.Str("bios") == "ovmf" {
			hardware.Profile = MediaUEFI
		}
		if cfg.Str("tpmstate0") != "" {
			hardware.Profile = MediaWindows
		}
	}
	return hardware
}

// mediaOpensOn requires that every one of nodes is qualified for the server's hardware and holds exactly these discs.
// refs are rows by slot; a slot that is still empty is about to get its disc.
func (s *Service) mediaOpensOn(ctx context.Context, project string, cfg VMConfig, refs map[string]string, nodes []string) error {
	refused := conflictf("Eject the installation media first. A server moves with an attached ISO only when the ISO is on shared storage and every host the server can run on is online and qualified to open it")
	if len(nodes) == 0 || s.MediaOpen == nil || !s.MediaOpen(ctx) || s.MediaStore == "" || s.C.MediaStoreProblem(ctx, s.MediaStore) != "" {
		return refused
	}
	checks, err := s.C.MediaNodes(ctx, s.MediaStore)
	if err != nil {
		return refused
	}
	hardware := mediaBootHardware(cfg)
	for _, node := range nodes {
		if !slices.ContainsFunc(checks, func(n MediaNodeCheck) bool { return n.Node == node && s.supportsMedia(n, hardware) }) {
			return refused
		}
	}
	for slot, id := range refs {
		r, err := s.mediaRow(ctx, project, id)
		if err != nil {
			return refused
		}
		if vol := seedCDVolume(cfg.Str(slot)); customerVolume.MatchString(vol) && vol != r.Volume {
			return refused
		}
		for _, node := range nodes {
			if present, err := s.mediaPresent(ctx, node, r); err != nil || !present {
				return refused
			}
		}
	}
	return nil
}

// mediaMayRunOn is nil for a server without customer media. It reads the config again, with nothing pending.
func (s *Service) mediaMayRunOn(ctx context.Context, vm *ClusterResource, cfg VMConfig, nodes ...string) error {
	if refuseAttachedMedia(cfg) == nil {
		return nil
	}
	cfg, err := s.mediaConfig(ctx, vm)
	if err != nil {
		return err
	}
	refs, err := customerSlots(cfg)
	if err != nil {
		return err
	}
	if len(refs) == 0 {
		return refuseAttachedMedia(cfg)
	}
	project, err := s.holderProjectForPool(vm.Pool)
	if err != nil {
		return err
	}
	return s.mediaOpensOn(ctx, project, cfg, refs, nodes)
}

// haNodes are the nodes HA can start the server on: its replication pair, else the whole cluster, since a VM on shared
// storage has no affinity rule.
func (s *Service) haNodes(ctx context.Context, vm *ClusterResource) ([]string, error) {
	jobs, err := s.C.ListReplicationJobs(ctx)
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if j.Guest == vm.VMID && j.RemoveJob == "" {
			return []string{vm.Node, j.Target}, nil
		}
	}
	nodes, err := s.C.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		out = append(out, n.Node)
	}
	if len(out) < 2 {
		return nil, conflictf("Cannot verify the hosts this protected server can run on")
	}
	return out, nil
}

// mediaMayFailOver is mediaMayRunOn for every node HA can use.
func (s *Service) mediaMayFailOver(ctx context.Context, vm *ClusterResource, cfg VMConfig) error {
	if refuseAttachedMedia(cfg) == nil {
		return nil
	}
	nodes, err := s.haNodes(ctx, vm)
	if err != nil {
		return err
	}
	return s.mediaMayRunOn(ctx, vm, cfg, nodes...)
}

// StampMedia offers protection and moves on the row of a server whose ISO is on shared storage. The actions still ask
// every host. A failed read leaves them off.
func (s *Service) StampMedia(ctx context.Context, r ClusterResource, data map[string]any) {
	if !HasTag(r.Tags, mediaAttachedTag) || s.MediaStore == "" {
		return
	}
	srv, _ := data["server"].(map[string]any)
	capabilities, _ := srv["capabilities"].(map[string]any)
	defs, err := s.C.ListStorage(ctx)
	if err != nil || capabilities == nil || !slices.ContainsFunc(defs, func(d StorageDef) bool { return d.Storage == s.MediaStore && classify(d).Shared }) {
		return
	}
	capabilities["protect"], capabilities["migrate"] = map[string]any{"available": true}, map[string]any{"available": true}
}
