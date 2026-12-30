package pve

// holder.go — volumes that outlive a server. A Proxmox disk must belong to a VM, so a detached volume with no
// server sits as unusedN on a holder VM: one per (project, node), never started, tagged pc-holder, kept in the
// project pool. Holders are not servers: no SERVER row, so no compute bill, no quota and no attach target. Their
// disks are ordinary VOLUME rows, billed like any other. A holder is removed with its last disk.
//
// A carrier is a holder made for one cross-node attach (carryToNode). It is hidden the same way and goes the same way,
// but no other operation may put a disk on it: it is about to change node, and its creator is about to remove it.
//
// What empties a holder and what fills one must not overlap, or the delete takes a disk moved in after its check. So
// every operation below that picks, fills or drops a holder runs under the project's holder lock.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	tagHolder  = "pc-holder"
	tagCarrier = "pc-carrier"

	// holderLockMaxFor bounds a crashed lock holder. A live one renames disks and migrates an empty VM: seconds.
	holderLockMaxFor = 10 * time.Minute
	// holderLockWait covers a queue of those before a caller gets a 409.
	holderLockWait = time.Minute
)

// lostTaskWait is how long a failure waits to learn what a task it lost track of did, before assuming the worst.
var lostTaskWait = time.Minute

func isHolder(tags string) bool { return hasTag(tags, tagHolder) }

// taskRefused: PVE answered no before starting the task. Any other failure could be a lost answer to a started task.
// PVE checks a VM's lock before it forks, and reports that as a 500.
func taskRefused(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status < 500 || strings.Contains(ae.Error(), "is locked"))
}

// lockHolders takes the project's holder lock and returns its release. Busy = ConflictError.
func (s *Service) lockHolders(ctx context.Context, projectID string) (func(), error) {
	if s.HolderLock == nil {
		return func() {}, nil
	}
	release, acquired, err := s.HolderLock(ctx, "pve-holders-"+projectID, holderLockMaxFor, holderLockWait)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, conflictf("Another volume change is running in this project. Try again in a moment")
	}
	return release, nil
}

// holderOn returns the project's holder VM on node, creating it when there is none. The caller holds the holder lock.
func (s *Service) holderOn(ctx context.Context, projectID, node string) (*ClusterResource, error) {
	pool := s.PoolFor(projectID)
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].Type == "qemu" && rows[i].Pool == pool && rows[i].Node == node && isHolder(rows[i].Tags) && !hasTag(rows[i].Tags, tagCarrier) {
			return &rows[i], nil
		}
	}
	return s.newHolder(ctx, projectID, node, JoinTags(tagHolder, TagManaged))
}

// newHolder creates a holder VM with these tags on node, whether or not the project has one there.
func (s *Service) newHolder(ctx context.Context, projectID, node, tags string) (*ClusterResource, error) {
	if s.HolderOperations != nil {
		return s.newFencedHolder(ctx, projectID, node, tags)
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	pool := s.PoolFor(projectID)
	identity := uuid.NewString()
	// The token holds VM.Config.* only on VMs in the pool; set just the identity at create time.
	vmid, up, err := s.takeVMIDRetry(ctx, CloneOpts{Pool: pool}, func(id int) (UPID, error) {
		return s.C.CreateVM(ctx, node, map[string]string{"vmid": strconv.Itoa(id), "pool": pool, "smbios1": "uuid=" + identity})
	})
	if err != nil {
		if vmid != 0 && up == "" && !taskRefused(err) && !vmidCreateRefused(err, vmid) {
			s.dropLostCreate(ctx, projectID, vmid, identity)
		}
		return nil, err
	}
	ready := false
	defer func() {
		if !ready {
			_ = s.undoBuild(ctx, node, vmid, "", identity, nil)
		}
	}()
	up, err = s.C.SetVMConfig(ctx, node, vmid, map[string]string{
		"name": "pc-holder-" + node, "memory": "16", "cores": "1", "onboot": "0", "tags": tags,
	})
	if err != nil {
		return nil, err
	}
	if err := s.C.WaitTask(ctx, up); err != nil {
		return nil, err
	}
	// cluster/resources lags a finished task; callers resolve the VM through it.
	for range 15 {
		vm, err := s.ResolveVM(ctx, projectID, strconv.Itoa(vmid))
		if err == nil && vm != nil {
			ready = true
			return vm, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil, fmt.Errorf("pve: holder VM %d not listed yet", vmid)
}

// dropLostCreate removes the VM a create POST with no answer may have made. NextID is racy, so the vmid alone proves nothing:
// only the blank VM in this pool with the preselected identity can go.
func (s *Service) dropLostCreate(ctx context.Context, projectID string, vmid int, identity string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lostTaskWait)
	defer cancel()
	for {
		// cluster/resources lags, and the task may still be running.
		if vm, err := s.ResolveVM(ctx, projectID, strconv.Itoa(vmid)); err == nil && vm != nil {
			if cfg, err := s.C.GetVMConfig(ctx, vm.Node, vmid); err == nil {
				if vmConfigUUID(cfg) == identity && blankConfig(cfg) {
					_ = s.undoBuild(ctx, vm.Node, vmid, "", identity, nil)
				}
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// PlaceVolume picks where a standalone volume goes: the node with most free space on the profile's storage, or
// wantNode. storageFor maps a node to the profile's storage there ("" = not available on it).
func (s *Service) PlaceVolume(ctx context.Context, storageFor func(node string) string, wantNode string, bytes int64, headroomPct float64) (node, storage string, err error) {
	nodes, err := s.C.Nodes(ctx)
	if err != nil {
		return "", "", err
	}
	rows, err := s.C.ClusterResources(ctx, "storage")
	if err != nil {
		return "", "", err
	}
	var best int64 = -1
	for _, n := range nodes {
		if n.Status != "online" || (wantNode != "" && n.Node != wantNode) {
			continue
		}
		st := storageFor(n.Node)
		if st == "" {
			continue
		}
		for _, r := range rows {
			if r.Type != "storage" || r.Storage != st || r.Node != n.Node {
				continue
			}
			state := rowState(r)
			if free := state.Avail; StorageHasRoom(state, bytes, headroomPct) && free > best {
				node, storage, best = n.Node, st, free
			}
		}
	}
	if node == "" {
		return "", "", conflictf("No node has room for a %d GB volume on this storage type", bytes>>30)
	}
	return node, storage, nil
}

// CreateDetachedVolume allocates a volume with no server: a new disk on the node's holder, detached at once so it
// is the same unusedN shape as any other detached volume. Returns its volid.
func (s *Service) CreateDetachedVolume(ctx context.Context, projectID, node, storage string, sizeGiB int, headroomPct float64) (string, error) {
	ctx, release, err := s.beginHolders(ctx, projectID)
	if err != nil {
		return "", err
	}
	defer release()
	holder, err := s.holderOn(ctx, projectID, node)
	if err != nil {
		return "", err
	}
	slot, err := s.AddVolume(ctx, projectID, strconv.Itoa(holder.VMID), sizeGiB, storage, headroomPct)
	if err != nil {
		return "", err
	}
	cfg, err := s.C.GetVMConfig(ctx, node, holder.VMID)
	if err != nil {
		return "", err
	}
	volID := ""
	for _, d := range ParseDisks(cfg) {
		if d.Slot == slot {
			volID = d.VolID
		}
	}
	return volID, s.holderConfig(ctx, projectID, holder, nil, slot)
}

// KeptVolume is a data disk KeepServerVolumes moved to the holder: its volid on the server, and the holder and slot it
// has now. The reassign gives the disk a new volid, so the slot is how the caller finds it again.
type KeptVolume struct {
	VolID  string
	Holder int
	Slot   string
}

// KeepServerVolumes moves every data volume of a server to its node's holder, attached and detached alike, so the
// server can be deleted without them. Only the boot disk stays behind. Any failure aborts: the caller must not
// delete the server then. PVE reassigns a disk only within a node, which is why the holder is per node.
// It answers the disks it moved, and that list counts with an error too: those disks are on the holder whatever
// stopped the rest, so a caller that follows them must not drop it on a failure.
//
// A move that may still be running keeps the holder lock until it expires (holderLockMaxFor, far past any rename): the next
// operation in this project could see the holder empty and destroy it as the disk lands. That blocks the project's volume
// changes for those minutes, and only a lost answer from PVE gets there.
func (s *Service) KeepServerVolumes(ctx context.Context, projectID, externalID string) ([]KeptVolume, error) {
	if s.HolderOperations != nil {
		var release func()
		var err error
		ctx, release, err = s.beginHolders(ctx, projectID)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil || vm == nil {
		return nil, err
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return nil, err
	}
	if s.HolderOperations != nil && HasTag(cfg.Str("tags"), tagProtected) {
		return nil, conflictf("Disable protection before keeping this server's volumes")
	}
	disks, err := keepServerDisks(cfg)
	if err != nil {
		return nil, err
	}
	var data []VMDisk
	for _, d := range disks {
		if !d.Boot {
			data = append(data, d)
		}
	}
	if len(data) == 0 {
		return nil, nil
	}
	ctx, release, err := s.beginHolders(ctx, projectID)
	if err != nil {
		return nil, err
	}
	moveInDoubt := false
	defer func() {
		if s.HolderOperations != nil || !moveInDoubt {
			release()
		}
	}()
	if vm.PoweredOn() {
		if err := s.holderStop(ctx, projectID, vm); err != nil {
			return nil, err
		}
		if holderFrom(ctx) == nil {
			if err := s.waitStopped(ctx, vm); err != nil {
				return nil, err
			}
		} // fenced holderStop already proved node-scoped stopped, with no restart compensation
	}
	holder, err := s.holderOn(ctx, projectID, vm.Node)
	if err != nil {
		return nil, err
	}
	var kept []KeptVolume
	for _, d := range data {
		slot := d.Slot
		if !strings.HasPrefix(slot, "unused") {
			if err := s.holderConfig(ctx, projectID, vm, nil, slot); err != nil {
				return kept, err
			}
			if cfg, err = s.C.GetVMConfig(ctx, vm.Node, vm.VMID); err != nil {
				return kept, err
			}
			slot = ""
			for _, x := range ParseDisks(cfg) {
				if x.VolID == d.VolID {
					slot = x.Slot
				}
			}
			if slot == "" {
				return kept, fmt.Errorf("pve: disk %s vanished while detaching", d.VolID)
			}
		}
		hcfg, err := s.C.GetVMConfig(ctx, vm.Node, holder.VMID)
		if err != nil {
			return kept, err
		}
		free := ""
		for i := 0; i < 256 && free == ""; i++ {
			if k := "unused" + strconv.Itoa(i); hcfg.Str(k) == "" {
				free = k
			}
		}
		if s.HolderOperations != nil {
			if err := s.holderMove(ctx, projectID, vm, holder, slot, free); err != nil {
				return kept, err
			}
			kept = append(kept, KeptVolume{VolID: d.VolID, Holder: holder.VMID, Slot: free})
			continue
		}
		up, err := s.C.MoveDisk(ctx, vm.Node, vm.VMID, MoveDiskOpts{Disk: slot, TargetVMID: holder.VMID, TargetDisk: free})
		if err != nil {
			moveInDoubt = !taskRefused(err)
			return kept, err
		}
		if err := s.C.WaitTask(ctx, up); err != nil {
			moveInDoubt = !s.C.TaskStopped(ctx, up, lostTaskWait)
			return kept, err
		}
		kept = append(kept, KeptVolume{VolID: d.VolID, Holder: holder.VMID, Slot: free})
	}
	return kept, nil
}

// keepServerDisks rejects ambiguous media before ParseDisks can discard a
// drive (for example, two contradictory media options). Real cloud-init
// and seed CDs carry media=cdrom; neither a storage nor a filename is media.
func keepServerDisks(cfg VMConfig) ([]VMDisk, error) {
	for slot := range cfg {
		if _, disk := diskSlotPrefix(slot); !disk {
			continue
		}
		parts := strings.Split(cfg.Str(slot), ",")
		media := ""
		for _, opt := range parts[1:] {
			key, value, _ := strings.Cut(opt, "=")
			if strings.TrimSpace(key) != "media" {
				continue
			}
			if key != "media" || media != "" || (value != "disk" && value != "cdrom") {
				return nil, fmt.Errorf("pve: ambiguous media on %s; cannot keep server volumes", slot)
			}
			media = value
		}
		if media != "cdrom" {
			store, volume, _ := strings.Cut(parts[0], ":")
			if store == "" || volume == "" {
				return nil, fmt.Errorf("pve: unknown disk on %s; cannot keep server volumes", slot)
			}
		}
	}
	return ParseDisks(cfg), nil
}

// dropEmptyHolder removes a holder with no disk left. Best effort: an empty holder costs nothing but a vmid, and
// the next delete or the project teardown gets it. The destroy takes every disk the VM's config names at that moment, so
// the caller holds the holder lock and knows no task is moving a disk onto this holder. It takes no other volume of the
// VM's number (holderDelete).
func (s *Service) dropEmptyHolder(ctx context.Context, vm *ClusterResource) {
	if s.HolderOperations != nil {
		h := holderFrom(ctx)
		if h == nil || s.holderCheck(ctx) != nil {
			return
		}
		project, err := s.holderProjectForPool(strings.TrimPrefix(h.scope, "pve-holders/"+s.ServiceID+"/"))
		if err != nil {
			return
		}
		cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
		if err != nil || !isHolder(cfg.Str("tags")) || len(ParseDisks(cfg)) > 0 {
			return
		}
		_ = s.holderDelete(ctx, project, vm, s.C.DeleteVMConfigDisks)
		return
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil || !isHolder(cfg.Str("tags")) || len(ParseDisks(cfg)) > 0 {
		return
	}
	if up, err := s.C.DeleteVMConfigDisks(ctx, vm.Node, vm.VMID); err == nil {
		_ = s.C.WaitTask(ctx, up)
	}
}
