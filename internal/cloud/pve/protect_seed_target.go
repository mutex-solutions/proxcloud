package pve

import (
	"context"
	"slices"
	"strings"
)

// protectionDriveVolume normalizes a known seed CD, rejects an ambiguous seed
// file field, and leaves the first field of every other drive unchanged.
func protectionDriveVolume(raw string) (string, bool) {
	first, options, _ := strings.Cut(raw, ",")
	if cd := seedCDVolume(raw); cd != "" {
		if platformSeedCDVolume(cd) {
			return cd, true
		}
		return first, true
	}
	if platformSeedCDVolume(strings.TrimPrefix(first, "file=")) {
		return "", false
	}
	for option := range strings.SplitSeq(options, ",") {
		if vol, file := strings.CutPrefix(option, "file="); file && platformSeedCDVolume(vol) {
			return "", false
		}
	}
	return first, true
}

func protectionSeedStores(cfg VMConfig) map[string]bool {
	stores := map[string]bool{}
	for slot := range cfg {
		if _, ok := diskSlotPrefix(slot); !ok {
			continue
		}
		vol, _ := protectionDriveVolume(cfg.Str(slot)) // ProtectableDisks rejects ambiguous slots first.
		store, path, ok := strings.Cut(vol, ":")
		if ok && strings.HasPrefix(path, "iso/"+SeedISOPrefix) {
			stores[store] = true
		}
	}
	return stores
}

// A replicated VM may start on either member of its affinity pair. Both need access
// to each existing seed's store; no new space is required there for the replica.
func (s *Service) filterReplicaSeedNodes(ctx context.Context, source string, required, allowed map[string]bool) error {
	defs, err := s.C.ListStorage(ctx)
	if err != nil {
		return err
	}
	stores := map[string]StorageDef{}
	for _, d := range defs {
		if !required[d.Storage] {
			continue
		}
		_, duplicate := stores[d.Storage]
		if duplicate || d.Type == "" || d.Disable != 0 || !classify(d).Shared || !slices.Contains(splitList(d.Content), "iso") {
			return conflictf("Cannot verify the server's shared seed storage %s", d.Storage)
		}
		stores[d.Storage] = d
	}
	if len(stores) != len(required) {
		return conflictf("Cannot verify all of the server's seed storages")
	}
	accessible := func(node string) bool {
		for _, d := range stores {
			if d.Nodes != "" && !slices.Contains(splitList(d.Nodes), node) {
				return false
			}
		}
		rows, err := s.C.NodeStorages(ctx, node)
		if err != nil {
			return false
		}
		seen := map[string]bool{}
		for _, r := range rows {
			d, needed := stores[r.Storage]
			if !needed {
				continue
			}
			if seen[r.Storage] || r.Active != 1 || r.Enabled != 1 || r.Shared != 1 || r.Type != d.Type || !slices.Contains(splitList(r.Content), "iso") {
				return false
			}
			seen[r.Storage] = true
		}
		return len(seen) == len(stores)
	}
	if !accessible(source) {
		return conflictf("Cannot verify access to the server's seed storage on %s", source)
	}
	for node := range allowed {
		if !accessible(node) {
			delete(allowed, node)
		}
	}
	if len(allowed) == 0 {
		return conflictf("No replica target has verified access to all of the server's seed storages")
	}
	return nil
}
