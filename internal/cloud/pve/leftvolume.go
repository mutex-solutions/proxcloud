package pve

// leftvolume.go: a volume that stands under a number no VM has.
//
// A clone that fails frees the disks it made, but each free takes the storage's lock again and can fail as the clone did:
// Proxmox logs a warning and the volume stays. GET /cluster/nextid reads the guests, not the storages, so it goes on
// handing out that number, and every clone under it ends on the volume: for the whole cluster, until somebody frees it. A
// VM destroyed while a storage was away, or another cluster on the same storage, leaves the same picture. So the volume
// can be a disk somebody still wants: the portal does not free it here. It takes another number and tells the operator. But
// once the number is given to a server after all (leftNumberFor; its own disks can be on another storage), the delete of that
// server takes every volume of the number along (DeleteVM). VMs the portal makes for itself go without them.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
)

// leftVolumeText is how Proxmox ends a task that was to make a volume of VM %[1]d and found it there: the storage plugin's
// words, alone in a config write and behind "clone failed: " in a clone (read in qemu-server 9.2.26 and pve-storage 9.1.26).
// In practice the volume is the cloud-init drive: its name is fixed (vm-<id>-cloudinit), while every other disk gets the
// first vm-<id>-disk-<n> its storage does not list. In this order:
//   - a storage of files (directory, NFS, CIFS, BTRFS);
//   - LVM and LVM-thin;
//   - ZFS;
//   - RBD: librbd's line, or rbd's own when that is all it printed.
//
// ZFS over iSCSI says only that its command failed, which can be anything: such a clone stays failed.
const leftVolumeText = `^(?:clone failed: )?(?:` +
	`disk image '/[^']*/(vm-%[1]d-[^'/]+)' already exists` +
	`|lvcreate '[^'/]+/(vm-%[1]d-[^'/]+)' error:\s+Logical Volume "vm-%[1]d-[^"]+" already exists in volume group "[^"]+"` +
	`|zfs error: cannot create '[^']+/(vm-%[1]d-[^'/]+)': dataset already exists` +
	`|rbd create '(vm-%[1]d-[^']+)' error: (?:[^']* librbd: )?(?:rbd image vm-%[1]d-\S+ already exists|rbd: create error: \(17\) File exists)` +
	`)$`

// LeftVolume is the name of the volume that ended the task of err: one that was there already under vmid's name ("" when err
// is anything else, a wait that failed included: that task may still run).
func LeftVolume(err error, vmid int) string {
	var failed *TaskFailedError
	if !errors.As(err, &failed) {
		return ""
	}
	m := regexp.MustCompile(fmt.Sprintf(leftVolumeText, vmid)).FindStringSubmatch(strings.TrimSpace(failed.ExitStatus))
	if m == nil {
		return ""
	}
	return cmp.Or(m[1:]...)
}

const (
	// MaxLeftVolumes bounds how many such numbers one create passes over. The next create goes on after them.
	MaxLeftVolumes = 10
	// leftNumberFor is how long a number is passed over. After that one create tries it again, and the log says so again.
	leftNumberFor = time.Hour
)

// leftNumbers holds until when a number is passed over, by cluster (as lastGood knows it) and number.
var leftNumbers sync.Map

// LeftVolumeWait is how long PassOver asks whether the number is free again. Another create can have it by now, whose own
// clone waits for its storage before it ends on the same volume. A variable for the tests alone.
var LeftVolumeWait = 30 * time.Second

func (c *Client) leftKey(vmid int) string {
	return fmt.Sprintf("%s|%d", strings.Join(c.bases, "|"), vmid)
}

func (c *Client) passedOver(vmid int) bool {
	until, ok := leftNumbers.Load(c.leftKey(vmid))
	if ok && time.Now().After(until.(time.Time)) {
		leftNumbers.CompareAndDelete(c.leftKey(vmid), until)
		return false
	}
	return ok
}

// PassOver is asked when err ended the clone o of VM src on node, or a write to the config of the VM it made. nil: go on
// under another number. The task ended on a volume that was already there under o.NewID (LeftVolume), and it is proven
// that no VM of the name o.Name has that number any more; the log tells the operator what to look at. Otherwise the
// answer is err, with what stands in the way of that proof, and the caller stops: a VM of its own may be under the number.
// Either way NextID and FreeVMID of this process pass the number over from now on.
func (c *Client) PassOver(ctx context.Context, node string, src int, o CloneOpts, err error) error {
	volume := LeftVolume(err, o.NewID)
	if volume == "" {
		return err
	}
	leftNumbers.Store(c.leftKey(o.NewID), time.Now().Add(leftNumberFor))
	if verr := c.vacated(ctx, o.NewID, o.Name); verr != nil {
		slog.Error("pve: a clone ended on a volume that was there before it, and its VM is not proven gone, so it is not tried again. "+
			"Look at the VM, and destroy it only when it has this name", "vmid", o.NewID, "name", o.Name, "node", node, "volume", volume, "err", verr)
		return fmt.Errorf("pve: volume %s was there before VM %d, and that this VM is gone is not proven (%w): %w", volume, o.NewID, verr, err)
	}
	storage := o.Storage
	if storage == "" { // the drive goes where the source has its own, or beside the boot disk (cleanImage)
		if cfg, err := c.GetVMConfig(ctx, node, src); err == nil {
			drive := cfg.Str(cloudInitSlot(cfg))
			if !strings.Contains(drive, "cloudinit") {
				drive = cfg.Str(bootSlot(cfg))
			}
			storage = slotStorage(drive)
		}
	}
	slog.Warn(`pve: a volume without a VM is in the way of every new VM under its number; the number is passed over for an hour. `+
		`Look whose the volume is and free it, or keep it under a VM of your own: when a server gets the number later, the delete of that server takes the volume along `+
		`(docs/cloud-integration.md, "A volume left under a free VM ID")`,
		"vmid", o.NewID, "volume", volume, "storage", storage, "node", node, "err", err)
	return nil
}

// vacated is nil once no VM of that name has vmid: no guest has the number, or the one that has it is a container or has
// another name. A list without the number proves nothing: a token sees the VMs of its pools, and PVE puts a clone into its
// pool only when the clone ends.
func (c *Client) vacated(ctx context.Context, vmid int, name string) error {
	for end := time.Now().Add(LeftVolumeWait); ; {
		free, other, err := c.cloneVacancy(ctx, vmid, name, "")
		if free || other {
			return nil
		}
		if err == nil {
			err = errors.New("a VM has the number and is not known to be another's")
		}
		if time.Now().After(end) || !sleepCtx(ctx, 500*time.Millisecond) {
			return err
		}
	}
}

// cloneVacancy distinguishes a free ID from one proved to belong to another
// guest. The cluster list can hide a VM or lag its name; read the current name
// from the node, not a pending rename. A known uuid must differ as well: a VM
// that was only renamed is still ours. Neither proof means the clone may exist.
func (c *Client) cloneVacancy(ctx context.Context, vmid int, name, uuid string) (free, other bool, err error) {
	if free, err = c.VMIDFree(ctx, vmid); err != nil || free {
		return free, false, err
	}
	rows, err := c.ClusterResources(ctx, "vm")
	if err != nil {
		return false, false, err
	}
	for _, r := range rows {
		if r.VMID != vmid || r.NodeDown {
			continue
		}
		switch r.Type {
		case "lxc":
			return false, true, nil
		case "qemu":
			cfg, err := c.GetVMConfigCurrent(ctx, r.Node, vmid)
			live, _ := cfg["name"].(string)
			id := vmConfigUUID(cfg)
			return false, err == nil && live != "" && live != name && (uuid == "" || id != "" && id != uuid), err
		}
	}
	return false, false, nil
}

// interruptedClone: vmid is, as far as can be seen, what a clone of source on node to name left when it was cut off, by a
// crash of the node for example. Proxmox runs no clone of source any more, and the VM has the lock of a clone or is
// hidden from the token: a clone gets into its pool only at its end. Until then it is on the source's node. The caller knows that the
// clone did not end well. The VM stays: Proxmox destroys a locked VM for root alone.
func (c *Client) interruptedClone(ctx context.Context, node string, source, vmid int, name string) (bool, error) {
	cfg, err := c.GetVMConfigCurrent(ctx, node, vmid)
	switch {
	case IsForbidden(err):
	case err != nil:
		return false, err
	case cfg.Str("lock") != "clone" || cfg.Str("name") != "" && cfg.Str("name") != name: // no name: cut off before its first disk
		return false, nil
	}
	busy, err := c.TaskRunning(ctx, node, source, "qmclone")
	return err == nil && !busy, err
}

// reportLeftClone names the VM of an interruptedClone to the operator, who alone can remove it.
func reportLeftClone(node string, vmid int, name string) {
	slog.Error("pve: a clone was cut off and its unfinished VM may still be there. Look at it on the node (qm config), and when it has the lock \"clone\" "+
		`and this name or none, remove it: qm unlock, then qm destroy (docs/cloud-integration.md, "A clone that was cut off")`,
		"alert", "pve_clone_left", "vmid", vmid, "name", name, "node", node)
}

// PastLeftVolumes runs try, which makes a VM under a number of its own choice (NextID, FreeVMID) and answers what it
// cloned, again as long as it ends on a left volume (PassOver), past MaxLeftVolumes of them. A try that made the VM and
// then ended on the volume removes that VM itself, without the volume (DeleteVMConfigDisks).
func PastLeftVolumes(ctx context.Context, c interface {
	PassOver(ctx context.Context, node string, src int, o CloneOpts, err error) error
}, node string, src int, try func() (CloneOpts, error)) error {
	for left := 0; ; left++ {
		o, err := try()
		if err == nil {
			return nil
		}
		if perr := c.PassOver(ctx, node, src, o, err); perr != nil {
			return perr
		}
		if left == MaxLeftVolumes {
			return err
		}
	}
}
