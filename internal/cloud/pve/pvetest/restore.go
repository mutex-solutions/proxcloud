package pvetest

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
)

var (
	driveSlot   = regexp.MustCompile(`^(ide|scsi|virtio|sata|efidisk|tpmstate)\d+$`)
	unusedSlot  = regexp.MustCompile(`^unused\d+$`)
	restoreGens atomic.Int64
)

// Restore is the config a VM has once a backup was restored over it. cur is its config before, archive the config in the
// backup, both slot or key to value. As in Proxmox (qemu-server restore_cleanup_oldconf, restore_allocate_devices and
// restore_update_config_line), the disks whose slot the backup brings are freed first, all of them. The new ones are
// then allocated in the alphabetical order of their slots, so scsi10 before scsi2, and each takes the lowest number
// that is free on its storage, whatever the backup calls it. A disk on another slot stays, detached. A VM with a
// vmgenid gets a new one.
func Restore(vmid int, cur, archive map[string]string) map[string]string {
	brought := map[string]string{}
	for slot, v := range archive {
		opts := strings.Split(v, ",")
		if driveSlot.MatchString(slot) && !slices.Contains(opts, "backup=0") && (!slices.Contains(opts, "media=cdrom") || strings.Contains(v, "cloudinit")) {
			brought[slot] = v
		}
	}
	volid := func(v string) string { id, _, _ := strings.Cut(v, ","); return id }
	kept := []string{}
	for _, slot := range slices.Sorted(maps.Keys(cur)) {
		v := cur[slot]
		if (driveSlot.MatchString(slot) || unusedSlot.MatchString(slot)) && brought[slot] == "" && !strings.Contains(v, "media=cdrom") {
			kept = append(kept, volid(v))
		}
	}
	after := map[string]string{}
	for k, v := range archive {
		if !unusedSlot.MatchString(k) && k != "lock" && k != "parent" && (!driveSlot.MatchString(k) || brought[k] != "" || strings.Contains(v, "media=cdrom")) {
			after[k] = v
		}
	}
	taken := slices.Clone(kept)
	for _, slot := range slices.Sorted(maps.Keys(brought)) {
		id, opts, _ := strings.Cut(brought[slot], ",")
		storage, _, _ := strings.Cut(id, ":")
		name := fmt.Sprintf("%s:vm-%d-cloudinit", storage, vmid)
		for n := 0; !strings.Contains(id, "cloudinit"); n++ {
			if name = fmt.Sprintf("%s:vm-%d-disk-%d", storage, vmid, n); !slices.Contains(taken, name) {
				break
			}
		}
		taken = append(taken, name)
		if after[slot] = name; opts != "" {
			after[slot] += "," + opts
		}
	}
	for n, id := range kept {
		after[fmt.Sprintf("unused%d", n)] = id
	}
	if after["vmgenid"] != "" {
		after["vmgenid"] = fmt.Sprintf("22222222-2222-4222-8222-%012d", restoreGens.Add(1))
	}
	return after
}
