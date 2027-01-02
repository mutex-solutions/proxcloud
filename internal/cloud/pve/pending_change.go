package pve

// pending_change.go: a running VM does not take every config change. A guest that still boots does not release a disk or
// a network card, and without hotplug nothing changes before the next stop. Proxmox then keeps the change as a pending
// one. While it is there no read back of the VM proves anything, so the portal takes its own change back.

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
)

// takeBackPending reverts the pending changes of a VM that ours accepts (a row of /pending). Only for a write whose task
// has ended. waits says that there were such changes, err that they may still be there. uuid "" = not checked.
func (s *Service) takeBackPending(ctx context.Context, node string, vmid int, uuid string, ours func(row VMConfig) bool) (waits bool, err error) {
	cur, err := s.C.GetVMConfigCurrent(ctx, node, vmid) // before the list: with its digest Proxmox refuses to revert anything newer
	if err != nil {
		return false, err
	}
	if uuid != "" && cur.Str("smbios1") != uuid {
		return false, errors.New("another VM has the number")
	}
	var rows []VMConfig
	if err := s.C.get(ctx, qemuPath(node, vmid)+"/pending", nil, &rows); err != nil {
		return false, err
	}
	var keys []string
	for _, row := range rows {
		if (row.Str("pending") != "" || pendingDelete(row)) && ours(row) {
			keys = append(keys, row.Str("key"))
		}
	}
	if len(keys) == 0 {
		return false, nil
	}
	up, err := s.C.SetVMConfig(ctx, node, vmid, map[string]string{"revert": strings.Join(keys, ","), "digest": cur.Str("digest")})
	if err == nil {
		err = s.C.WaitTask(ctx, up)
	}
	return true, err
}

func pendingDelete(row VMConfig) bool { return row.Str("delete") != "" && row.Str("delete") != "0" }

// ErrTakenBack answers a change that the running VM did not take and that was taken back: nothing of it waits.
var ErrTakenBack error = &ConflictError{Msg: "The server did not take the change. Wait until it has booted and try again, or stop it first"}

// SetLiveConfig writes a change of a VM's network cards and waits for it. A change that the running VM did not take is
// taken back and answered as a conflict (ErrTakenBack): left pending, it would hold the project's inventory until the VM's next stop.
func (s *Service) SetLiveConfig(ctx context.Context, node string, vmid int, params map[string]string, del ...string) error {
	return s.setLiveConfig(ctx, node, vmid, "", func(row VMConfig) bool {
		_, set := params[row.Str("key")]
		return set || slices.Contains(del, row.Str("key"))
	}, params, del...)
}

// setLiveConfig is SetLiveConfig for a caller that says which VM it means and which waiting changes are its own (takeBackPending).
func (s *Service) setLiveConfig(ctx context.Context, node string, vmid int, uuid string, ours func(row VMConfig) bool, params map[string]string, del ...string) error {
	up, err := s.C.SetVMConfig(ctx, node, vmid, params, del...)
	if err != nil {
		return err
	}
	taskErr := s.C.WaitTask(ctx, up)
	if taskErr != nil {
		st, err := s.C.TaskStatus(ctx, up)
		if err != nil || st.Status != "stopped" {
			return taskErr // it may still run
		}
		if uuid != "" {
			taskErr = taskEnd(up, st.ExitStatus) // the wait may have failed without the task's own result
		}
	}
	if uuid != "" && configUnwritten(taskErr, vmid) {
		return taskErr // a change that waits now is somebody else's, also one with the same value
	}
	waits, err := s.takeBackPending(ctx, node, vmid, uuid, ours)
	if !waits {
		if taskErr == nil {
			return err // a task that ended well says nothing about a change that still waits
		}
		return taskErr
	}
	slog.Warn("pve: a running server did not take a config change", "node", node, "vmid", vmid, "task", taskErr, "revert", err)
	if err != nil {
		return conflictf("The server did not take the change, and it now waits for the server's next stop. Stop the server, then try again")
	}
	return ErrTakenBack
}

// configUnwritten: the task of a config change ended before it wrote anything. The configuration had changed, its lock was
// not free in time (vmidTaken knows that text), or another task has the VM.
func configUnwritten(err error, vmid int) bool {
	var task *TaskFailedError
	return digestRefused(err) || vmidTaken(err, vmid) ||
		errors.As(err, &task) && strings.HasPrefix(strings.TrimSpace(task.ExitStatus), "VM is locked (")
}

// allocationStore is the storage of a disk value that asks for a new disk ("<storage>:<GiB>").
func allocationStore(v string) (string, bool) {
	store, size, _ := strings.Cut(v, ":")
	_, err := strconv.Atoi(size)
	return store, err == nil
}

// newDiskOf: volid is a disk of vm on store that vm did not have.
func newDiskOf(vm holderVMIdentity, store, volid string) bool {
	for _, raw := range vm.Disks {
		if diskVol(raw) == volid {
			return false
		}
	}
	return slotStorage(volid) == store && strings.Contains(volid, "vm-"+strconv.Itoa(vm.VMID)+"-") && !isCSIDisk(volid)
}

// takeBackHolder is takeBackPending for what the write of p left on its VM, or a move on its target. A disk is ours only
// when it is the one that p names or asked for.
func (s *Service) takeBackHolder(ctx context.Context, p holderProof) (bool, error) {
	vm, params, del := p.Source, p.Params, p.Delete
	switch {
	case p.Kind == "move" && p.Target != nil:
		// Proxmox has renamed the disk to one of the target by now.
		vm, params, del = *p.Target, map[string]string{p.TargetSlot: slotStorage(p.Disk) + ":0"}, nil
	case p.Kind != "config":
		return false, nil // no other kind writes a VM's config
	}
	if vm.UUID == "" {
		return false, nil
	}
	return s.takeBackPending(ctx, vm.Node, vm.VMID, vm.UUID, func(row VMConfig) bool {
		key, got := row.Str("key"), diskVol(row.Str("pending"))
		_, disk := diskSlotPrefix(key)
		if pendingDelete(row) {
			return slices.Contains(del, key) && (!disk || diskVol(row.Str("value")) == diskVol(vm.Disks[key]))
		}
		want, ok := params[key]
		if !ok || !disk {
			return ok
		}
		if store, asked := allocationStore(want); asked {
			return newDiskOf(vm, store, got)
		}
		return got == diskVol(want)
	})
}

// holderTakenBack: after a config change was taken back, the attached disks of p's VM are in their slots and the detached
// ones are still there. Proxmox gives a disk that an attach had taken any free unused slot again, and keeps one that was
// made for the change as a detached disk.
func holderTakenBack(p holderProof, after map[string]string) bool {
	attached, detached := map[string]string{}, map[string]bool{}
	for slot, raw := range after {
		if strings.HasPrefix(slot, "unused") {
			detached[diskVol(raw)] = true
		} else {
			attached[slot] = diskVol(raw)
		}
	}
	for slot, raw := range p.Source.Disks {
		vol := diskVol(raw)
		if strings.HasPrefix(slot, "unused") {
			if !detached[vol] {
				return false
			}
			delete(detached, vol)
		} else if attached[slot] != vol {
			return false
		} else {
			delete(attached, slot)
		}
	}
	for _, want := range p.Params {
		store, asked := allocationStore(want)
		for vol := range detached {
			if asked && newDiskOf(p.Source, store, vol) {
				delete(detached, vol)
				break
			}
		}
	}
	return len(attached) == 0 && len(detached) == 0
}

// holderLanded is p with the slot that a moved disk has on the target now: the one it was to get, or the unused slot
// that it has once the attach was taken back. The caller still proves the move for that slot. A type change of a volume
// with a stored identity keeps its slot: its node can die after the new disk is in the config and before the task ends.
func (s *Service) holderLanded(ctx context.Context, p holderProof) (holderProof, bool) {
	if p.Kind == "retype" && p.Volume != nil {
		return p, true
	}
	if p.Kind != "move" || p.Target == nil {
		return p, false
	}
	cfg, err := s.holderIdentity(ctx, p.Pool, *p.Target)
	if err != nil {
		return p, false
	}
	if cfg.Str(p.TargetSlot) != "" {
		return p, true
	}
	slot := ""
	for k, raw := range diskIdentity(cfg) {
		if strings.HasPrefix(k, "unused") && newDiskOf(*p.Target, slotStorage(p.Disk), diskVol(raw)) {
			if slot != "" {
				return p, false
			}
			slot = k
		}
	}
	p.TargetSlot = slot
	return p, slot != ""
}

// notTaken is the answer for a change that the server did not take and that was taken back.
func notTaken(p holderProof) error {
	const then = "Wait until the server has booted and try again, or stop it first"
	if len(p.Delete) > 0 {
		return conflictf("The server did not let go of the volume, which stays attached. " + then)
	}
	if p.Kind == "move" {
		return conflictf("The server did not take the volume. It may be listed as a detached volume of that server now. " + then)
	}
	for _, v := range p.Params {
		if _, asked := allocationStore(v); asked {
			return conflictf("The server did not take the new volume, which is now a detached volume of the server. Attach it when the server has booted, or stop the server first")
		}
	}
	return conflictf("The server did not take the volume, which stays detached. " + then)
}
