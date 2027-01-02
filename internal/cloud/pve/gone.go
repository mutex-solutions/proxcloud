package pve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// VMUnseenError: the token's list lacks the VM, and a guest of the cluster still holds its number. The VM can be there
// and hidden from the token, by an ACL or by a move to another pool, so nothing it holds may be given back.
type VMUnseenError struct{ VMID int }

func (e *VMUnseenError) Error() string {
	return fmt.Sprintf("a guest that the portal's Proxmox token cannot see holds VM number %d, so the VM is not known to be gone; look at that guest and at the token's VM.Audit on /vms/%d and on the pool (docs/vm-inventory-safety.md)", e.VMID, e.VMID)
}

// Unwrap is what the customer reads (409).
func (e *VMUnseenError) Unwrap() error {
	return conflictf("The platform cannot see the VM with number %d, and the number is still in use, so nothing was changed. The operator has to check the permissions of the platform's Proxmox token", e.VMID)
}

// errVMListed: the token lists a guest under the number that is not proved to be another one.
var errVMListed = conflictf("A VM is outside its project's pool, or another guest that cannot be told from it has its number. The operator has to look at it")

// VMGone is nil once the VM of a row is proved gone, and only then may its row, its addresses and its bill go: no guest
// of the cluster holds its number, or listed, a list of the cluster's VMs, shows the guest that does, and it is a
// container or has another SMBIOS UUID (Proxmox hands out the lowest free number). A list without the VM proves nothing:
// it holds what the token may see, while /cluster/nextid answers from every guest. A guest the token cannot see is not
// told from the VM (VMUnseenError). The config is read at each call: a row is archived on it.
func (s *Service) VMGone(ctx context.Context, listed []ClusterResource, vmid int, uuid string) error {
	for _, r := range listed {
		if r.VMID != vmid {
			continue
		}
		if r.Type != "qemu" {
			return nil
		}
		cfg, err := s.inventoryCurrentConfig(freshReads(ctx), r.Node, vmid, "")
		if now := vmConfigUUID(cfg); err != nil || uuid == "" || now == "" || now == uuid {
			return errors.Join(fmt.Errorf("%w (VM %d, pool %s)", errVMListed, vmid, cmp.Or(r.Pool, "none")), err)
		}
		return nil
	}
	free, err := s.C.VMIDFree(ctx, vmid)
	if err != nil {
		return err
	}
	if !free {
		return &VMUnseenError{VMID: vmid}
	}
	return nil
}

// RowsGone is nil once every VM the SERVER, IMAGE and VOLUME rows name is listed in pool or proved gone (VMGone).
func (s *Service) RowsGone(ctx context.Context, pool string, rows []cloud.CloudResource) error {
	rows = slices.DeleteFunc(slices.Clone(rows), func(r cloud.CloudResource) bool {
		return r.Type != cloud.TypeServer && r.Type != cloud.TypeImage && r.Type != cloud.TypeVolume
	})
	if len(rows) == 0 {
		return nil
	}
	vms, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	if vms == nil {
		return errors.New("pve: the VM list came back without data")
	}
	type vm struct {
		id   int
		uuid string
	}
	done := map[vm]bool{}
	for _, r := range vms {
		if r.Pool == pool {
			done[vm{id: r.VMID}] = true
		}
	}
	var errs []error
	for i := range rows {
		id, err := vmRowID(&rows[i])
		v := vm{id, vmRowUUID(&rows[i])}
		if err != nil || done[vm{id: id}] || done[v] { // no number: no VM was made for the row
			continue
		}
		done[v] = true
		errs = append(errs, s.VMGone(ctx, vms, id, v.uuid))
	}
	return errors.Join(errs...)
}

// BuildGone is nil once nothing can be left of the create that ended under buildName: it is older than any create
// (ErrBuildBusy until then), listed, a list of the cluster's VMs, has none of that name, and the number that its clone got
// (vmid, 0: none is known) is free or another guest's (VMGone). uuid is recorded when the clone is done and before the VM gets
// its server's name, so without one a VM of another name is not the clone. One without a name can be: a clone cut off.
func (s *Service) BuildGone(ctx context.Context, listed []ClusterResource, buildName string, vmid int, uuid string) error {
	if since, ok := buildingSince(buildName); !ok || time.Since(since) < buildingGrace {
		return ErrBuildBusy
	}
	if listed == nil {
		return errors.New("pve: the VM list came back without data")
	}
	for _, r := range listed {
		if r.Type == "qemu" && r.Name == buildName {
			return fmt.Errorf("pve: the unfinished server is still there as VM %d on node %s (lock %q)", r.VMID, r.Node, r.Lock)
		}
	}
	if vmid == 0 {
		return nil
	}
	for _, r := range listed {
		if uuid != "" || r.Type != "qemu" || r.VMID != vmid {
			continue
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, r.Node, vmid)
		if err != nil {
			return err
		}
		if name := cfg.Str("name"); name == "" || name == buildName {
			return fmt.Errorf("pve: VM %d on node %s can be a clone that was cut off. If no task works on it, remove it there (qm unlock %[1]d, then qm destroy %[1]d)", vmid, r.Node)
		}
		return nil
	}
	return s.VMGone(ctx, listed, vmid, uuid)
}
