package pve

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// volume_place.go keeps each VOLUME row on its own data when a VM changes its node. Proxmox copies local disks and names
// the copies in the order of their slots, so after a move a name can be another volume's data. What a move keeps is the
// slot, and a disk never gets smaller. A row says on which node, in which slot and how large its disk was: while its node
// is not the VM's, its name proves nothing, and only this file may write the row (cloud.volumeRefreshAllowed).

// errVolumesUnplaced is what a customer reads while the disks of a server are not matched. The log has the details.
func errVolumesUnplaced(vm *ClusterResource) error {
	return conflictf("Server %s was moved to another host, and the portal does not know yet which disk holds which volume. "+
		"Its volumes cannot be changed until it does. Try again in a few minutes, or ask your operator", vm.Name)
}

var errVolumeRenamed = &ConflictError{Msg: "The disks of this volume's server were moved meanwhile. Refresh the volumes and try again"}

func volumePlace(cr *cloud.CloudResource) (node, slot string, size int) {
	v, _ := cr.Data["volume"].(map[string]any)
	node, _ = v["availability_zone"].(string)
	slot, _ = v["slot"].(string)
	return node, slot, intOf(v["size"])
}

// volumeRowsOf picks the rows of one VM's own disks. A tenant cluster's disk and an import have their own owners, and the
// row of an earlier VM with this number is the reconcile's to retire.
func volumeRowsOf(rows []cloud.CloudResource, vmid int, cfg VMConfig) []*cloud.CloudResource {
	var out []*cloud.CloudResource
	for i := range rows {
		cr := &rows[i]
		if id, err := vmRowID(cr); err != nil || id != vmid || CSIClusterOf(cr.Data) != "" || cr.PendingMigration != "" {
			continue
		}
		if u := vmRowUUID(cr); u == "" || u == vmConfigUUID(cfg) {
			out = append(out, cr)
		}
	}
	return out
}

// matchVolumes answers the disk of each row, by row id. A row it leaves out has no disk any more, as far as this VM's
// config says. An error means that it cannot be told; its text is for the operator.
//
// On the node a row names, its disk name counts. The exception is a VM that went away and came back since the row was
// written (wentAway): then two names can have changed places on the same node. Which of the two it is, only the sizes say.
func matchVolumes(rows []*cloud.CloudResource, node string, disks []VMDisk, shared func(storage string) (bool, error), wentAway func() (bool, error)) (map[string]VMDisk, error) {
	byName, bySlot := map[string]VMDisk{}, map[string]VMDisk{}
	for _, d := range disks {
		if !isCSIDisk(d.VolID) {
			byName[d.VolID], bySlot[d.Slot] = d, d
		}
	}
	slotOf := map[string]string{} // recorded slot to row id
	for _, cr := range rows {
		_, slot, _ := volumePlace(cr)
		slotOf[slot] = cr.ID
	}
	out := map[string]VMDisk{}
	var here, missing []*cloud.CloudResource
	crossed, renamed, grown := false, false, false
	for _, cr := range rows {
		at, slot, size := volumePlace(cr)
		named, hasName := byName[cr.ExternalID]
		d, ok := bySlot[slot]
		if at == "" || slot == "" || at == node {
			here = append(here, cr)
			if hasName {
				out[cr.ID] = named
				owner := slotOf[named.Slot]
				crossed = crossed || slot != "" && named.Slot != slot && owner != "" && owner != cr.ID
			} else {
				renamed = renamed || ok
			}
			continue
		}
		if hasName && named.Slot != slot {
			// A shared disk keeps its name in a move: it was put in another slot.
			keeps, err := shared(named.Storage)
			if err != nil {
				return nil, fmt.Errorf("read the storages: %w", err)
			}
			if keeps {
				d, ok = named, true
			}
		}
		if !ok {
			missing = append(missing, cr)
			continue
		}
		if d.SizeGiB < size {
			return nil, fmt.Errorf("the disk in slot %s is smaller than its volume", d.Slot)
		}
		grown = grown || d.SizeGiB > size
		out[cr.ID] = d
	}
	if crossed || renamed {
		away, err := wentAway()
		if err != nil && crossed {
			return nil, fmt.Errorf("read the moves of the server: %w", err)
		}
		if err == nil && away {
			names, slots := true, true
			for _, cr := range here {
				_, slot, size := volumePlace(cr)
				named, ok := byName[cr.ExternalID]
				names = names && ok && named.SizeGiB >= size
				d, ok := bySlot[slot]
				slots = slots && ok && d.SizeGiB >= size
			}
			switch {
			case slots && !names:
				for _, cr := range here {
					_, slot, _ := volumePlace(cr)
					out[cr.ID] = bySlot[slot]
				}
			case crossed && names == slots:
				return nil, errors.New("the server was moved away and back, and the disk names and the slots disagree")
			}
		}
	}
	used := map[string]bool{}
	for _, d := range out {
		if used[d.VolID] {
			return nil, fmt.Errorf("two volumes claim the disk in slot %s", d.Slot)
		}
		used[d.VolID] = true
	}
	// The disk of a missing row was removed only if no other disk can be it.
	if len(missing) > 0 && (grown || len(used) < len(byName)) {
		_, slot, _ := volumePlace(missing[0])
		return nil, fmt.Errorf("slot %s has no disk", slot)
	}
	return out, nil
}

// placeRows brings the rows of vm's volumes in line with cfg, its config, which was read after rows and after at. It
// writes when the VM changed its node or names moved, all rows of the VM or none, and with slots also when a disk only
// changed its slot. renamed says that a row got another disk name. An error leaves the rows as they are.
func (s *Service) placeRows(ctx context.Context, project string, vm *ClusterResource, cfg VMConfig, all []cloud.CloudResource, at time.Time, slots bool) (renamed bool, err error) {
	rows := volumeRowsOf(all, vm.VMID, cfg)
	if slices.ContainsFunc(rows, func(cr *cloud.CloudResource) bool { return cr.RestoringSince != nil }) {
		return false, nil // the restore settles them, by slot too
	}
	moving, left := false, false
	since := rowsSince(rows)
	rows = slices.DeleteFunc(rows, func(cr *cloud.CloudResource) bool {
		node, _, _ := volumePlace(cr)
		left = left || node != "" && node != vm.Node
		moving = moving || cr.MovingSince != nil
		return cr.MovingSince != nil
	})
	disks := ParseDisks(cfg)
	hold := func(cause error) (bool, error) {
		var want, has []string
		for _, cr := range rows {
			node, slot, size := volumePlace(cr)
			want = append(want, fmt.Sprintf("%s: %s, %d GiB, on %s", cr.ID, slot, size, node))
		}
		for _, d := range disks {
			has = append(has, fmt.Sprintf("%s: %s, %d GiB", d.Slot, d.VolID, d.SizeGiB))
		}
		slices.Sort(has)
		slog.Warn("pve: the volumes of a moved server are held: put each disk in the slot of its volume, then sync (docs/vm-inventory-safety.md, Volumes held after a move)",
			"project", project, "vmid", vm.VMID, "node", vm.Node, "volumes", want, "disks", has, "err", cause)
		return false, errVolumesUnplaced(vm)
	}
	if left && moving {
		return hold(errors.New("a volume of the server is still moving"))
	}
	sized := false
	match := func() (map[string]VMDisk, error) {
		return matchVolumes(rows, vm.Node, disks, func(storage string) (bool, error) {
			caps, err := s.C.DetectStorage(ctx)
			return caps[storage].Shared, err
		}, func() (bool, error) {
			if !sized {
				return false, errDiskSizes
			}
			first, err := s.firstMoveOff(ctx, vm.Node, vm.VMID, since)
			return !first.IsZero(), err
		})
	}
	off := left
	if !left { // most calls end here, on what was read already
		found, err := match()
		if off = errors.Is(err, errDiskSizes); err != nil && !off {
			return hold(err)
		}
		for _, cr := range rows {
			_, slot, _ := volumePlace(cr)
			d, ok := found[cr.ID]
			off = off || !ok || slots && d.Slot != slot
		}
	}
	if !off {
		return false, nil
	}
	if lock := cfg.Str("lock"); lock != "" && !lockKeepsConfig(lock) {
		return false, conflictf("Server %s is busy with another operation (%s). Try again when it has finished", vm.Name, lock)
	}
	// The size of a detached disk is not in the config.
	inv := &vmInventory{svc: s, configs: map[int]VMConfig{vm.VMID: cfg}}
	if disks, err = inv.disks(ctx, *vm); err != nil {
		if !left {
			return false, err
		}
		disks = ParseDisks(cfg)
		return hold(err)
	}
	sized = true
	found, err := match()
	if err != nil {
		return hold(err)
	}
	var write []*cloud.CloudResource
	to := map[string]cloud.RestoredDisk{}
	for _, cr := range rows {
		node, slot, _ := volumePlace(cr)
		d, ok := found[cr.ID]
		if !ok && (node == "" || node == vm.Node) {
			continue // the reconcile retires it, from its own proof
		}
		if ok && node == vm.Node && d.VolID == cr.ExternalID && (d.Slot == slot || !slots) {
			continue
		}
		if ok && node == "" {
			continue // a row from before the node was kept: the next refresh writes it
		}
		renamed = renamed || !ok || d.VolID != cr.ExternalID
		write = append(write, cr)
		if ok {
			to[cr.ID] = cloud.RestoredDisk{VolID: d.VolID, Storage: d.Storage, SizeGiB: d.SizeGiB, Slot: d.Slot, Node: vm.Node}
		}
	}
	if len(write) == 0 {
		return false, nil
	}
	known := since
	if renamed {
		known = s.namesKnownUntil(ctx, vm.VMID, write, since)
	}
	if err := s.VolumeRows.PlaceVolumes(ctx, write, to, known, at); err != nil {
		return hold(err)
	}
	if left || renamed {
		slog.Info("pve: the volumes of a moved server follow their disks", "project", project, "vmid", vm.VMID, "node", vm.Node, "rows", len(write), "renamed", renamed)
	}
	return renamed, nil
}

var errDiskSizes = errors.New("the sizes of the disks are not read yet")

// rowsSince is the time from which a move of the VM can be missing in one of its rows: the last write of the row that was
// written longest ago. One that an attach wrote just now says nothing about the others. Zero = not known.
func rowsSince(rows []*cloud.CloudResource) time.Time {
	var since time.Time
	for i, cr := range rows {
		var last time.Time
		for _, t := range []*time.Time{cr.UpdatedAt, cr.ExternalIDSince} {
			if t != nil && t.After(last) {
				last = *t
			}
		}
		if i == 0 || last.Before(since) {
			since = last
		}
	}
	if since.IsZero() {
		return since
	}
	return since.Add(-time.Minute) // Proxmox has its own clock
}

// firstMoveOff is when the first migration of a VM off node began, since then; zero = there was none. Proxmox keeps the
// task on the node the VM left, also for a move by its HA stack. One that was aborted left the VM where it was.
func (s *Service) firstMoveOff(ctx context.Context, node string, vmid int, since time.Time) (time.Time, error) {
	form := formVals{"source": "all", "vmid": itoa(vmid), "typefilter": "qmigrate"}
	if !since.IsZero() {
		form["since"] = fmt.Sprint(since.Unix())
	}
	tasks, err := s.C.nodeTasks(ctx, node, form)
	var first time.Time
	for _, t := range tasks {
		at := time.Unix(t.StartTime, 0)
		if t.Type == "qmigrate" && t.ID == itoa(vmid) && t.Status != "migration aborted" && (first.IsZero() || at.Before(first)) {
			first = at
		}
	}
	return first, err
}

// namesKnownUntil is how long the disk names in rows were right for certain: until the VM first left the node they name.
// When Proxmox does not say when that was, only the last write of the rows (since) proves them. A backup from after that
// and from before the rows are matched can have either names, and a restore must not go by them (RestoreVolume.volidAt).
func (s *Service) namesKnownUntil(ctx context.Context, vmid int, rows []*cloud.CloudResource, since time.Time) time.Time {
	var known time.Time
	asked := map[string]bool{}
	for _, cr := range rows {
		node, _, _ := volumePlace(cr)
		if asked[node] {
			continue
		}
		asked[node] = true
		first, err := s.firstMoveOff(ctx, node, vmid, since)
		if err != nil || first.IsZero() {
			slog.Warn("pve: no task says when a server was moved: its backups since its volumes were last written cannot be restored", "vmid", vmid, "node", node, "since", since, "err", err)
			return since
		}
		if known.IsZero() || first.Before(known) {
			known = first
		}
	}
	return known
}

// PlaceVolumes is placeRows for a server or holder by its number, from fresh reads: what an action on its volumes asks first.
func (s *Service) PlaceVolumes(ctx context.Context, project, serverExtID string) error {
	if s.VolumeRows == nil {
		return nil
	}
	vm, err := s.ResolveVM(ctx, project, serverExtID)
	if err != nil || vm == nil {
		return err
	}
	_, err = s.placeVolumes(ctx, project, vm)
	return err
}

func (s *Service) placeVolumes(ctx context.Context, project string, vm *ClusterResource) (renamed bool, err error) {
	if s.VolumeRows == nil {
		return false, nil
	}
	rows, err := s.VolumeRows.FindByServiceProjectAndType(ctx, s.ServiceID, project, cloud.TypeVolume)
	if err != nil {
		return false, err
	}
	at := nowUTC()
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil {
		return false, err
	}
	return s.placeRows(ctx, project, vm, cfg, rows, at, true)
}

// checkVolumeRow is the last look before a volume's disk is changed: the rows of vm name their own disks, and the row
// the caller chose (WithVolumeMoves) still has the name it is about to act on. Proxmox is then asked on vm's node, so a
// move after this look makes the request fail.
func (s *Service) checkVolumeRow(ctx context.Context, project string, vm *ClusterResource, volID string) error {
	if s.VolumeRows == nil {
		return nil
	}
	if _, err := s.placeVolumes(ctx, project, vm); err != nil {
		return err
	}
	moves, _ := ctx.Value(volumeMovesKey{}).(VolumeMoves)
	row := moves[volID]
	if row == nil {
		return nil
	}
	cur, err := s.VolumeRows.FindByID(ctx, row.ID)
	if err != nil {
		return err
	}
	if cur == nil || cur.ExternalID != volID {
		return errVolumeRenamed
	}
	return nil
}

// noteSlots writes the slot a disk got to its row at once. The refresh after an action waits while any VM of the project
// is locked, and a move before it would find the volume by a slot it has left.
func (s *Service) noteSlots(ctx context.Context, project string, vm *ClusterResource) {
	if _, err := s.placeVolumes(context.WithoutCancel(ctx), project, vm); err != nil {
		slog.Warn("pve: the slots of a server's volumes are not written yet", "project", project, "vmid", vm.VMID, "err", err)
	}
}

// moveWithVolumes migrates vm and has its volume rows follow. The holder lease keeps every other volume action of the
// project out meanwhile. The rows have the slots from right before the move. When this process ends on the way, the next
// sync or action finds them on the old node and does what is left.
func (s *Service) moveWithVolumes(ctx context.Context, vm *ClusterResource, cfg VMConfig, target string) error {
	for _, d := range ParseDisks(cfg) {
		if !isCSIDisk(d.VolID) {
			continue
		}
		caps, err := s.C.DetectStorage(ctx)
		if err != nil {
			return err
		}
		if !caps[d.Storage].Shared {
			return conflictf("Server %s has a volume of a Kubernetes cluster on local storage, which a move would rename. Drain the machine first, so that the volume is detached", vm.Name)
		}
	}
	project, err := s.holderProjectForPool(vm.Pool)
	if err != nil || s.VolumeRows == nil {
		return s.migrateVM(ctx, vm, cfg, target) // not a project's: it has no volume rows
	}
	ctx, release, err := s.beginHolders(ctx, project)
	if err != nil {
		return err
	}
	defer release()
	if _, err := s.placeVolumes(ctx, project, vm); err != nil {
		return err
	}
	rows, err := s.VolumeRows.FindByServiceProjectAndType(ctx, s.ServiceID, project, cloud.TypeVolume)
	if err != nil {
		return err
	}
	for _, cr := range volumeRowsOf(rows, vm.VMID, cfg) {
		if moveUnresolved(cr) {
			return conflictf("A volume of server %s is still being moved or restored. Try again when it is done", vm.Name)
		}
	}
	if err := s.migrateVM(ctx, vm, cfg, target); err != nil {
		return err
	}
	moved := *vm
	moved.Node = target
	for range 5 { // Proxmox can hold the VM's lock a moment longer than the task
		if _, err = s.placeVolumes(ctx, project, &moved); err == nil || !sleepCtx(ctx, 2*time.Second) {
			break
		}
	}
	if err != nil {
		slog.Warn("pve: the server was moved, its volumes are held until the next sync", "project", project, "vmid", vm.VMID, "node", target, "err", err)
	}
	return nil
}
