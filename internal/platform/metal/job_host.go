package metal

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/ironic"
)

const (
	stepHostEnroll  = "host_enroll"
	stepHostManage  = "host_manage"
	stepHostInspect = "host_inspect"
	stepHostChecked = "host_checked"
	stepHostStop    = "host_check_stop"

	stepHostInstallEnroll  = "host_install_enroll"
	stepHostInstallManage  = "host_install_manage"
	stepHostInstallInspect = "host_install_inspect"
	stepHostInstallClear   = "host_install_clear"
	stepHostInstallInsert  = "host_install_insert"
	stepHostInstallBoot    = "host_install_boot"
	stepHostInstallRun     = "host_install_run"
	stepHostInstallEject   = "host_install_eject"
	stepHostInstallStart   = "host_install_start"
	stepHostInstallForget  = "host_install_forget"
	stepHostInstalled      = "host_installed"

	minInstallTime = 3 * time.Minute
)

// powerHolds covers a slow login check: the engine reads the power first and then the BIOS and firmware.
const powerHolds = 2 * time.Minute

// enrollHost gives the machine a new record at the engine, also when it has one. The engine reads the power from the BMC on
// request only in the login check of a new record. A verified record has what the engine's periodic look found, which can be
// minutes old. The inspection itself refuses a machine that is on (ironic.OffOnly); this lets the job wait for it instead.
func (r *machineRun) enrollHost(ctx context.Context) error {
	if err := r.checkHostMembers(ctx, *r.host, nil); err != nil {
		return refusal(err.Error())
	}
	if err := r.deleteRecord(ctx, r.mc); err != nil {
		return err
	}
	err := r.enroll(ctx)
	if errors.Is(err, ironic.ErrRefused) {
		return refusal("the engine refused its record of the server. Its package must know the inspect interface " + ironic.OffOnly + ": chart 0.1.2 or later, or the Compose files of that time")
	}
	return err
}

// deleteRecord takes the machine out of the engine. None there is fine.
func (r *Maintainer) deleteRecord(ctx context.Context, mc Machine) error {
	n, err := r.Engine.Record(ctx, mc.NodeUUID)
	switch {
	case errors.Is(err, ironic.ErrNoRecord):
		return nil
	case err != nil:
		return err
	case n.Name != "metal-"+mc.ID || n.Instance != "":
		return refusal("the engine's record of this machine was changed")
	}
	if err := r.Engine.DeleteNode(ctx, n.UUID); errors.Is(err, ironic.ErrRefused) {
		return waiting("the engine is ending earlier work on this machine")
	} else if err != nil {
		return err
	}
	return nil
}

// powerJustRead lets an inspection start only right after the login check. After any wait the check is made again.
func (r *machineRun) powerJustRead() error {
	w := &r.m.work
	if r.m.Waiting == "" && time.Since(w.PowerAsked) < powerHolds {
		return nil
	}
	if w.PowerReads >= 5 {
		return refusal("the engine does not start an inspection right after it has read the power state from the BMC. The BMC may be too slow")
	}
	w.PowerReads++
	if r.m.Step == stepHostInstallInspect {
		return goTo(stepHostInstallEnroll)
	}
	return goTo(stepHostEnroll)
}

// compareHost matches the claimed chassis and management card. It cannot see what is on a disk.
func (r *machineRun) compareHost(inv ironic.Inventory) error {
	if inv.Serial != r.host.Serial {
		return refusal("the chassis serial does not match")
	}
	if !slices.Contains(inv.MACs, r.host.DataMAC) {
		return refusal("the data MAC is missing")
	}
	if len(inv.Disks) == 0 {
		return refusal("the inspection found no disks")
	}
	seen := make(map[string]bool, len(inv.Disks))
	for _, d := range inv.Disks {
		key := diskSerialKey(d.Serial)
		if key == "" || key == "UNKNOWN" {
			return refusal("a disk shows no serial")
		}
		if seen[key] {
			return refusal("a disk serial shows twice")
		}
		seen[key] = true
	}
	return nil
}

func (r *machineRun) inspectHost(ctx context.Context) error {
	inv, n, err := r.look(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	r.m.work.Identified, r.m.work.Inspected, r.m.work.InspectedAt = true, n.Inspected, now
	found := HostFound{Check: r.m.Generation, At: now, MACs: inv.MACs}
	for _, d := range inv.Disks {
		found.Disks = append(found.Disks, HostDisk{Name: d.Name, Serial: d.Serial, SizeBytes: d.Size})
	}
	if err := r.checkHostMembers(ctx, *r.host, hostDiskSerials(found.Disks)); err != nil {
		return refusal(err.Error())
	}
	if r.m.Step == stepHostInstallInspect {
		var approval hostApprovalRecord
		if err := r.Store.db.Pool.QueryRow(ctx, `SELECT approval FROM metal_hosts WHERE machine_id=$1 AND state='installing'`, r.mc.ID).Scan(&approval); err != nil {
			return err
		}
		if err := approval.validate(*r.host); err != nil {
			return refusal(err.Error())
		}
		// Device names and enumeration order can change between boots. Serials are unique (compareHost).
		const changed = refusal("the disks or their sizes changed since approval. Check the server again")
		if len(approval.Disks) != len(found.Disks) {
			return changed
		}
		sizes := make(map[string]int64, len(approval.Disks))
		for _, d := range approval.Disks {
			sizes[d.Serial] = d.SizeBytes
		}
		for _, d := range found.Disks {
			if size, ok := sizes[d.Serial]; !ok || size != d.SizeBytes {
				return changed
			}
		}
		return nil
	}
	if found.Hardware, err = r.Engine.Hardware(ctx, n.UUID); err != nil {
		return err
	}
	r.host.Found = &found
	return nil
}

func hostDiskSerials(disks []HostDisk) []string {
	serials := make([]string, len(disks))
	for i, d := range disks {
		serials[i] = d.Serial
	}
	return serials
}

// checkedHost claims the disks in the same checkpoint as the inventory and job completion.
func (r *machineRun) checkedHost(ctx context.Context) error {
	tx, err := r.Store.db.Tx(ctx)
	if err != nil {
		return err
	}
	if err := lockHostFence(ctx, tx); err != nil {
		return err
	}
	if err := r.Store.claimDisks(ctx, tx, r.mc.ID, hostDiskSerials(r.host.Found.Disks)); errors.Is(err, ErrConflict) {
		return refusal("a disk is already enrolled to another machine")
	} else if err != nil {
		return err
	}
	return r.Store.maintenanceExec(ctx, `UPDATE metal_hosts SET state='checked',found=$2,updated_at=clock_timestamp()
WHERE machine_id=$1 AND state='checking'`, r.mc.ID, r.host.Found)
}

// The unattended installer powers off on success and stays on after an error.
// A single observation of the machine off can be a transient power change.
func (r *machineRun) runHostInstaller(ctx context.Context) error {
	n, err := r.installed(ctx)
	if err != nil {
		return err
	}
	w := &r.m.work
	if n.Power != isOff {
		w.OffSince = time.Time{}
		return waiting("the Proxmox installer to switch the server off")
	}
	if time.Since(w.InstallerStarted) < minInstallTime {
		return refusal("the installer did not start or found no disk with this serial")
	}
	if w.OffSince.IsZero() {
		w.OffSince = time.Now().UTC()
	} else if time.Since(w.OffSince) >= time.Minute {
		return nil
	}
	return waiting("the server to remain off for one minute")
}

func (r *machineRun) forgetHost(ctx context.Context) error {
	n, err := r.Engine.Record(ctx, r.mc.NodeUUID)
	if errors.Is(err, ironic.ErrNoRecord) { // the delete succeeded before the last process stopped
		return nil
	}
	if err != nil {
		return err
	}
	if err := r.checkRecord(n); err != nil {
		return err
	}
	if n.Provision != "manageable" {
		return refusal("the engine's record of the installed server changed")
	}
	return r.Engine.DeleteNode(ctx, n.UUID)
}

func (r *machineRun) installedHost(ctx context.Context) error {
	tx, err := r.Store.db.Tx(ctx)
	if err != nil {
		return err
	}
	if err := lockHostFence(ctx, tx); err != nil {
		return err
	}
	if err := r.Store.maintenanceExec(ctx, `UPDATE metal_hosts SET state='installed',installed_at=clock_timestamp(),root_hash='',updated_at=clock_timestamp()
WHERE machine_id=$1 AND state='installing'`, r.mc.ID); err != nil {
		return err
	}
	return r.Store.maintenanceExec(ctx, `UPDATE metal_machines SET bmc_address='',bmc_username='',bmc_secret='' WHERE id=$1`, r.mc.ID)
}
