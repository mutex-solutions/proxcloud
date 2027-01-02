package project

// cloud_lock_pve.go: what the customer reads when a task of Proxmox died and left its lock on the server
// (syncjob.checkLeftLocks). "Try again in a moment" is true of a lock that a task holds, and of no other.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// lockStops: Proxmox, or a check of ours before it, refuses this action on a locked VM. The firewall, the console and the
// guest agent do not ask for the lock.
func lockStops(action string) bool {
	switch action {
	case "DELETE", "START", "STOP", "SHUTOFF", "SHUTDOWN", "REBOOT", "SOFTREBOOT", "REBOOT_SOFT", "HARDREBOOT", "REBOOT_HARD",
		"RESIZE", "REBUILD", "RENAME", "CREATE_SNAPSHOT", "ROLLBACK_SNAPSHOT", "DELETE_SNAPSHOT", "CREATE_BACKUP", "RESTORE_BACKUP", "DELETE_BACKUP",
		"ATTACH_PUBLIC_NETWORK", "DETACH_PUBLIC_NETWORK", "ATTACH_MEDIA", "EJECT_MEDIA", "BOOT_FROM_MEDIA", "SET_GUEST_AGENT",
		"ENABLE_PROTECTION", "DISABLE_PROTECTION", "ATTACH", "DETACH", "EXTEND", "RETYPE":
		return true
	}
	return false
}

// refuseLeftLock refuses an action on a VM of vms that the sampler found locked by nobody, and that still has that lock: the
// operator may have taken it away since. Whatever cannot be read here refuses nothing; the action then gets its own answer.
func (h *Handler) refuseLeftLock(ctx context.Context, es *externalservice.ExternalService, projectID, action string, vms ...string) error {
	if !lockStops(action) || h.cloud == nil || h.pveFor == nil {
		return nil
	}
	state, err := h.cloud.MeterState(ctx, es.ID)
	if err != nil {
		slog.Warn("pve: read the locks that were left", "serviceId", es.ID, "err", err)
		return nil
	}
	for _, id := range vms {
		l, ok := state.LeftLock(id)
		if !ok {
			continue
		}
		ps, err := h.pveFor(es)
		if err != nil {
			return nil
		}
		vm, err := ps.ResolveVM(ctx, projectID, id)
		if err != nil || vm == nil || vm.NodeDown {
			continue
		}
		if stop := action == "STOP" || action == "SHUTOFF" || action == "SHUTDOWN"; stop && !vm.PoweredOn() {
			continue // it is off already, and that is the answer
		}
		if cfg, err := ps.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID); err != nil || cfg.Str("lock") != l.Lock {
			continue
		}
		return httpx.NewError(http.StatusConflict, http.StatusConflict, leftLockText(vm.Name, l))
	}
	return nil
}

func leftLockText(name string, l cloud.LeftLock) string {
	what := map[string]string{"backup": "A backup", "snapshot": "A snapshot", "snapshot-delete": "The removal of a snapshot", "rollback": "A rollback"}[l.Lock]
	if what == "" {
		what = "An operation"
	}
	return fmt.Sprintf("%s of server %s was cut off and left the server locked. Trying again does not help: contact support, who can release it", what, name)
}
