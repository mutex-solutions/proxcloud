package cloud

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Force restore creates new disks even if every volid and the VM UUID return.
// A lost result leaves the exact old rows marked and billed, never silently
// handed to the new generation. No transaction spans backend I/O.
// A row without a UID is BeginVolumeRestore's, also on a service that issues UIDs. Call both in one transaction: the row
// locks keep a first UID from being issued between them.
func (r *Repo) FenceRestoreVolumes(ctx context.Context, server *CloudResource) ([]VolumeMove, error) {
	var moves []VolumeMove
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, volumeScope(server.ServiceID, server.ProjectID)); err != nil {
			return err
		}
		rows, err := r.FindByServiceProjectAndType(tc, server.ServiceID, server.ProjectID, TypeVolume)
		if err != nil {
			return err
		}
		for i := range rows {
			v := volumeData(&rows[i])
			if fmt.Sprint(v["vmid"]) != server.ExternalID || v["k8sCluster"] != nil {
				continue
			}
			var cur CloudResource // the locked row alone counts: the listed one can have got its UID since
			found, err := r.resources.GetForUpdate(tc, rows[i].ID, &cur)
			if err != nil {
				return err
			}
			if !found && rows[i].UID == "" || found && cur.UID == "" {
				continue
			}
			v = volumeData(&cur)
			vmid, err := strconv.Atoi(server.ExternalID)
			if err != nil || vmid <= 0 || !eligibleVolume(&cur) || fmt.Sprint(v["vmid"]) != server.ExternalID || v["pveUUID"] != server.Data["pveUUID"] {
				return ErrVolumeIdentity
			}
			now := time.Now().UTC()
			cur.MovingSince = &now
			if _, err := r.resources.SetByID(tc, cur.ID, pgdoc.M{"movingSince": now}, nil); err != nil {
				return err
			}
			moves = append(moves, VolumeMove{Project: cur.ProjectID, Service: cur.ServiceID, RowID: cur.ID, Source: cur.ExternalID, UID: cur.UID, Stamp: &now, Revision: InventorySnapshotHash(&cur)})
		}
		return nil
	})
	return moves, err
}

func (r *Repo) EndRestoredVolumes(ctx context.Context, moves []VolumeMove, at time.Time) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		for _, m := range moves {
			var cur CloudResource
			found, err := r.resources.GetForUpdate(tc, m.RowID, &cur)
			if err != nil {
				return err
			}
			if !found || !m.restoredRow(&cur) {
				return ErrVolumeIdentity
			}
			if err := r.archive(tc, &cur, at, m.Revision); err != nil {
				return err
			}
			if _, err := r.resources.DeleteByID(tc, cur.ID); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReleaseRestoreVolumes gives back the rows that FenceRestoreVolumes marked, after a restore that is known to have changed
// nothing: each is exactly as it was marked, or none is given back.
func (r *Repo) ReleaseRestoreVolumes(ctx context.Context, moves []VolumeMove) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		for _, m := range moves {
			if err := r.db.LockXact(tc, volumeScope(m.Service, m.Project)); err != nil {
				return err
			}
			var cur CloudResource
			found, err := r.resources.GetForUpdate(tc, m.RowID, &cur)
			if err != nil {
				return err
			}
			if !found || !m.restoredRow(&cur) {
				return ErrVolumeIdentity
			}
			if _, err := r.resources.SetByID(tc, cur.ID, nil, []string{"movingSince"}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m VolumeMove) restoredRow(row *CloudResource) bool {
	return m.Revision != "" && row.Type == TypeVolume && m.RowID == row.ID && m.Project == row.ProjectID && m.Service == row.ServiceID &&
		m.UID == row.UID && m.Source == row.ExternalID && m.Stamp != nil && row.MovingSince != nil && m.Stamp.Equal(*row.MovingSince) && m.Revision == InventorySnapshotHash(row)
}

// VolumeRestore is the record of a restore over one server, kept on its SERVER row from before the restore is asked for
// until its volume rows and VM settings are recovered. Proxmox gives the restored disks new names, in the order of their slots, so a
// name that is there before and after can be another volume's data. Only the slot says which disk is which.
type VolumeRestore struct {
	Since time.Time `json:"since"`
	// End is the known outcome. With Rows, the restored disks are not read yet and the rows are still held. Without, the
	// rows are settled: VM settings still need repair, or Groups wait for the retry of a restore that lost the disks.
	End RestoreEnd `json:"end,omitempty"`
	// GenID is the server's vmgenid before the restore: a restore always writes another one.
	GenID  string `json:"vmgenid,omitempty"`
	VMUUID string `json:"vmUUID,omitempty"` // identity allowed to receive the pre-restore group rules
	// Groups are the pre-restore group rules, needed even if the server should stay stopped.
	Groups string `json:"groups,omitempty"`
	// Disks are the server's disks before the restore, slot to volid.
	Disks map[string]string `json:"disks,omitempty"`
	// Rows says for each volume row, by id, the slot its data has in the backup. "" = the backup does not hold it.
	Rows map[string]string `json:"rows,omitempty"`
}

// StartAgain is the record on a SERVER row that a restore, a rollback or a resize stopped a running server and has to start
// it again. It is there from before the stop until the start, and a power action of the customer ends it too (SetPowerTask).
// A stop leaves of it the network that an interrupted rollback has to set back.
type StartAgain struct {
	// Groups are the security group rules the server had before a restore, which brings back those of the backup: with
	// other ones it is not started. "" = the action does not touch them.
	Groups string `json:"groups,omitempty"`
	// VMUUID is the VM that a rollback stopped: another one under the number gets neither its network nor a start.
	VMUUID string `json:"vmUUID,omitempty"`
	// Cards are the config keys of the server's network that a rollback has to set back, with their values from before it
	// ("" = not there), and SnapshotCards what the snapshot has for them. A server whose config says something else by now
	// was changed since, and is left as it is. An attach or a detach takes both out.
	Cards         map[string]string `json:"cards,omitempty"`
	SnapshotCards map[string]string `json:"snapshotCards,omitempty"`
	// Off: the customer stopped the server since. Its network is still to be set back, and it is not started.
	Off bool `json:"off,omitempty"`
}

// SetStartAgain writes the record, or removes it (nil).
func (r *Repo) SetStartAgain(ctx context.Context, server *CloudResource, rec *StartAgain) error {
	set, unset := pgdoc.M{"startAgain": rec}, []string(nil)
	if rec == nil {
		set, unset = nil, []string{"startAgain"}
	}
	ok, err := r.resources.SetFieldsOne(ctx, backupRestoreRow(server), set, unset)
	if err == nil && !ok {
		return ErrRowGone
	}
	return err
}

// StartAgainOf answers the record of server, nil = there is none.
func (r *Repo) StartAgainOf(ctx context.Context, server *CloudResource) (*StartAgain, error) {
	var stored struct {
		Start *StartAgain `json:"startAgain"`
	}
	_, err := r.resources.FindOne(ctx, backupRestoreRow(server), &stored)
	return stored.Start, err
}

// ServersToStartAgain lists a project's servers that have such a record.
func (r *Repo) ServersToStartAgain(ctx context.Context, serviceID, projectID string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID, "type": TypeServer, "startAgain": pgdoc.M{"$ne": nil}})
}

// RestoreEnd is how a restore ended, as far as its volumes go.
type RestoreEnd int

const (
	RestoreUnknown   RestoreEnd = iota // nothing is settled
	RestoreDone                        // the server has the backup's disks
	RestoreNotBegun                    // the server has the disks it had
	RestoreLostDisks                   // the server has no disks
)

// RestoredDisk is what a slot holds after a restore, or where the disk of a row is after a move (PlaceVolumes, which alone
// sets Slot and Node).
type RestoredDisk struct {
	VolID, Storage string
	SizeGiB        int
	Slot, Node     string
}

// PlaceVolumes puts the volume rows of one VM on the disks that have their data after the VM changed its node, all of
// them or none. disks is by row id; the disk of a row that is not in it is gone. The disks were read after rows, so a
// row that was written meanwhile ends it. at is when they were read, and until known each row's old name was its disk's.
func (r *Repo) PlaceVolumes(ctx context.Context, rows []*CloudResource, disks map[string]RestoredDisk, known, at time.Time) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		ours, names := &VolumeRestore{Since: known, Rows: map[string]string{}}, []string{}
		for _, row := range rows {
			ours.Rows[row.ID] = disks[row.ID].Slot
			names = append(names, disks[row.ID].VolID)
		}
		if err := r.db.LockXact(tc, volumeScope(rows[0].ServiceID, rows[0].ProjectID)); err != nil {
			return err
		}
		slices.Sort(names)
		for _, name := range names {
			if err := r.db.LockXact(tc, externalIDLock(rows[0].ServiceID, name)); err != nil {
				return err
			}
		}
		for _, row := range rows {
			var cur CloudResource
			found, err := r.resources.GetForUpdate(tc, row.ID, &cur)
			if err != nil {
				return err
			}
			if !found || !sameInventoryRow(&cur, row) {
				return ErrVolumeIdentity
			}
			disk, ok := disks[row.ID]
			if ok {
				err = r.followRestored(tc, &cur, disk.Slot, disk, ours, at)
			} else if err = r.archive(tc, &cur, at); err == nil {
				_, err = r.resources.DeleteByID(tc, cur.ID)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// BeginVolumeRestore records rec on the server's row and holds the rows of its volumes. slotOf answers the slot a
// volume has in the backup, by its volid. Rows with a UID are FenceRestoreVolumes'.
func (r *Repo) BeginVolumeRestore(ctx context.Context, server *CloudResource, rec VolumeRestore, slotOf map[string]string) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, volumeScope(server.ServiceID, server.ProjectID)); err != nil {
			return err
		}
		if pending, err := r.PendingVolumeRestore(tc, server); err != nil {
			return err
		} else if pending != nil && pending.End != RestoreLostDisks {
			return ErrVolumeIdentity
		}
		rows, err := r.FindByServiceProjectAndType(tc, server.ServiceID, server.ProjectID, TypeVolume)
		if err != nil {
			return err
		}
		rec.Since, rec.Rows = time.Now().UTC(), map[string]string{}
		for i := range rows {
			row := &rows[i]
			v := volumeData(row)
			if fmt.Sprint(v["vmid"]) != server.ExternalID || v["k8sCluster"] != nil || row.UID != "" || row.PendingMigration != "" {
				continue
			}
			if row.Moving(rec.Since) {
				return ErrVolumeIdentity
			}
			if _, err := r.resources.SetByID(tc, row.ID, pgdoc.M{"restoringSince": rec.Since}, nil); err != nil {
				return err
			}
			rec.Rows[row.ID] = slotOf[row.ExternalID]
		}
		ok, err := r.resources.SetFieldsOne(tc, backupRestoreRow(server), pgdoc.M{"volumeRestore": rec}, nil)
		if err == nil && !ok {
			return ErrRowGone
		}
		return err
	})
}

type restoreRecords struct {
	Restore *VolumeRestore `json:"volumeRestore"`
	Start   *StartAgain    `json:"startAgain"`
}

// PendingVolumeRestore reads both records together: older restores kept groups in StartAgain alone.
func (r *Repo) PendingVolumeRestore(ctx context.Context, server *CloudResource) (*VolumeRestore, error) {
	var stored restoreRecords
	_, err := r.resources.FindOne(ctx, backupRestoreRow(server), &stored)
	if stored.Restore != nil && stored.Restore.Groups == "" && stored.Start != nil {
		stored.Restore.Groups = stored.Start.Groups
	}
	return stored.Restore, err
}

// ServersWithVolumeRestore lists a project's servers that have such a record.
func (r *Repo) ServersWithVolumeRestore(ctx context.Context, serviceID, projectID string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID, "type": TypeServer, "volumeRestore": pgdoc.M{"$ne": nil}})
}

// FinishVolumeRestore settles the volumes of a restore that ended, all of them or none: each row goes to the disk in
// its slot, or ends with its disk, or is as before. disks is what the server's slots hold now. When repair is pending,
// keep the confirmed outcome and saved settings as a start guard, but release the volume rows. nil disks with RestoreDone
// only record that the restore succeeded: the rows stay held until the disks are read.
func (r *Repo) FinishVolumeRestore(ctx context.Context, server *CloudResource, end RestoreEnd, disks map[string]RestoredDisk, repair bool) error {
	if end == RestoreUnknown {
		return ErrVolumeIdentity
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, volumeScope(server.ServiceID, server.ProjectID)); err != nil {
			return err
		}
		rec, err := r.PendingVolumeRestore(tc, server)
		if err != nil || rec == nil {
			return err
		}
		if end == RestoreDone && disks == nil {
			_, err := r.resources.SetFieldsOne(tc, backupRestoreRow(server), pgdoc.M{"volumeRestore.end": end}, nil)
			return err
		}
		if rec.End != RestoreUnknown && len(rec.Rows) == 0 && end != RestoreLostDisks {
			if repair {
				return nil
			}
			_, err := r.resources.SetFieldsOne(tc, backupRestoreRow(server), nil, []string{"volumeRestore"})
			return err
		}
		// An upsert of a restored disk that runs now must see the row under its new name.
		names := []string{}
		for _, slot := range rec.Rows {
			if slot != "" && end == RestoreDone {
				names = append(names, disks[slot].VolID)
			}
		}
		slices.Sort(names)
		for _, name := range names {
			if err := r.db.LockXact(tc, externalIDLock(server.ServiceID, name)); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		for _, id := range slices.Sorted(maps.Keys(rec.Rows)) {
			var cur CloudResource
			found, err := r.resources.GetForUpdate(tc, id, &cur)
			if err != nil {
				return err
			}
			if !found {
				continue // its volume was deleted with the server
			}
			if cur.RestoringSince == nil || !cur.RestoringSince.Equal(rec.Since) {
				return ErrVolumeIdentity
			}
			slot := rec.Rows[id]
			switch {
			case end == RestoreNotBegun:
				_, err = r.resources.SetByID(tc, id, nil, []string{"restoringSince"})
			case end == RestoreLostDisks || slot == "":
				if err = r.archive(tc, &cur, now); err == nil {
					_, err = r.resources.DeleteByID(tc, id)
				}
			default:
				err = r.followRestored(tc, &cur, slot, disks[slot], rec, now)
			}
			if err != nil {
				return err
			}
		}
		if repair && end == RestoreLostDisks && rec.Groups != "" {
			// There is no server to start again. The groups can be from startAgain (PendingVolumeRestore).
			_, err = r.resources.SetFieldsOne(tc, backupRestoreRow(server), pgdoc.M{"volumeRestore.end": end, "volumeRestore.groups": rec.Groups}, []string{"volumeRestore.rows", "startAgain"})
		} else if repair && end != RestoreLostDisks {
			_, err = r.resources.SetFieldsOne(tc, backupRestoreRow(server), pgdoc.M{"volumeRestore.end": end}, []string{"volumeRestore.rows"})
		} else {
			_, err = r.resources.SetFieldsOne(tc, backupRestoreRow(server), nil, []string{"volumeRestore"})
		}
		return err
	})
}

// followRestored puts a row on its disk. The old name counts until rec.Since and the new one from now: a backup from
// between the two can have either, so a restore finds neither in it.
func (r *Repo) followRestored(tc context.Context, cur *CloudResource, slot string, disk RestoredDisk, rec *VolumeRestore, now time.Time) error {
	if disk.VolID == "" {
		return ErrVolumeIdentity
	}
	under := pgdoc.M{"externalId": disk.VolID, "serviceId": cur.ServiceID, "_id": pgdoc.M{"$ne": cur.ID}}
	var held []CloudResource
	if err := r.resources.Find(tc, under, &held); err != nil {
		return err
	}
	for i := range held {
		if _, ours := rec.Rows[held[i].ID]; ours {
			continue // it leaves this name in the same transaction
		}
		if held[i].ProjectID != cur.ProjectID {
			return &ExternalIDHeldError{ExternalID: disk.VolID, ProjectID: held[i].ProjectID, RowID: held[i].ID}
		}
		if held[i].Type != TypeVolume || held[i].UID != "" {
			return ErrVolumeIdentity
		}
		// A row that an inline list made for the restored disk meanwhile.
		if _, err := r.resources.DeleteByID(tc, held[i].ID); err != nil {
			return err
		}
	}
	set := pgdoc.M{"data.volume.slot": slot, "data.volume.storage": disk.Storage}
	if disk.SizeGiB > 0 {
		set["data.volume.size"] = disk.SizeGiB
	}
	if disk.Node != "" {
		set["data.volume.availability_zone"], set["updatedAt"] = disk.Node, now
	}
	if disk.VolID != cur.ExternalID {
		set["externalId"], set["externalIdSince"] = disk.VolID, now
		set["formerExternalIds"] = append(cur.FormerIDs, FormerID{ExternalID: cur.ExternalID, From: cur.ExternalIDSince, Until: rec.Since})
	}
	_, err := r.resources.SetByID(tc, cur.ID, set, []string{"restoringSince", "movingSince"})
	return err
}
