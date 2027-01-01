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

// SettleDeadMoves ends the move marks (cloud.CloudResource.MovingSince) that a dead API process left on the project's
// volume rows, and has each row follow its disk where the journal proves that it moved. Age only makes a mark worth
// looking at (MoveKeepFor). It ends when nothing can move the disk any more: this holds the project's holder lease, no
// operation is open, every node answers and none runs a task on the volume's VM or on a holder. In any other case the
// mark stays, and the error says why. Nothing is archived here: the reconcile decides that from its own proof.
//
// Rows with a UID are not looked at: their mark ends in the transaction that settles their operation.
func (s *Service) SettleDeadMoves(ctx context.Context, repo *cloud.Repo, prov *VolumeSyncProvider, now time.Time) error {
	journal, ok := s.HolderOperations.(*HolderOperationRepo)
	if !ok {
		return nil // no journal: nothing says that no move is open
	}
	project := prov.projectID
	rows, err := repo.FindByServiceProjectAndType(ctx, s.ServiceID, project, cloud.TypeVolume)
	if err != nil {
		return err
	}
	rows = slices.DeleteFunc(rows, func(r cloud.CloudResource) bool {
		return r.UID != "" || r.MovingSince == nil || r.PendingMigration != "" || r.Moving(now)
	})
	if len(rows) == 0 {
		return nil
	}
	ctx, release, err := s.withoutLeaseWait().beginHolders(ctx, project)
	if err != nil {
		return err
	}
	defer release()
	if err := s.noMoveRuns(ctx, project, rows); err != nil {
		return err
	}
	disks, err := prov.List(ctx) // after the tasks: no move can end behind this list
	if err != nil {
		return err
	}
	var failed []error
	for i := range rows {
		row := &rows[i]
		// The mark is set before the operation, by another clock.
		moves, err := journal.movesSince(ctx, s.holderScope(project), row.MovingSince.Add(-time.Minute))
		if err != nil {
			return err
		}
		to := movedTo(row, moves, disks)
		if to != nil {
			// A row that is there already (a request's refresh saw the disk) stays, and the reconcile retires this one.
			taken, err := repo.FindByServiceIDAndExternalID(ctx, s.ServiceID, to.ExternalID)
			if err != nil {
				return err
			}
			if taken != nil {
				to = nil
			}
		}
		was, since := row.ExternalID, *row.MovingSince
		err = s.GuardedVolumeWrite(ctx, project, func(tc context.Context) error {
			if to != nil {
				return repo.FollowGuardedVolume(tc, row, to, CarryVolumeLabel)
			}
			_, err := repo.MarkMovingIfUnchanged(tc, row, nil) // false: another move marked it since
			return err
		})
		if err != nil {
			failed = append(failed, fmt.Errorf("volume %s: %w", was, err))
			continue
		}
		at := was
		if to != nil {
			at = to.ExternalID
		}
		slog.Info("pve: ended the move mark of a volume that nothing moves any more", "project", project, "volume", was, "markedAt", since, "rowNow", at)
	}
	return errors.Join(failed...)
}

// noMoveRuns: every node answers, and none runs a task on a VM of rows or on a holder of the project. Those are the VMs
// a disk is moved from: Proxmox names a move by its source.
func (s *Service) noMoveRuns(ctx context.Context, project string, rows []cloud.CloudResource) error {
	var vmids []int
	for i := range rows {
		id, err := vmRowID(&rows[i])
		if err != nil {
			return err
		}
		vmids = append(vmids, id)
	}
	page, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	for _, r := range page {
		if r.Pool == s.PoolFor(project) && isHolder(r.Tags) {
			vmids = append(vmids, r.VMID)
		}
	}
	slices.Sort(vmids)
	vmids = slices.Compact(vmids)
	nodes, err := s.C.AllNodes(ctx)
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		return errors.New("pve: no node listed")
	}
	for _, n := range nodes {
		if n.Status != "online" {
			return fmt.Errorf("node %s is not online: a move on it cannot be ruled out", n.Node)
		}
		for _, id := range vmids {
			if busy, err := s.rebuildTaskActive(ctx, n.Node, id); err != nil {
				return err
			} else if busy {
				return fmt.Errorf("a task runs on VM %d", id)
			}
		}
	}
	return nil
}

// movedTo is the listed disk that row's disk became, by the moves the journal proved (oldest first), or nil: it is where
// the row says, it is gone, or nothing proves where it went. An attach across nodes is more than one move.
func movedTo(row *cloud.CloudResource, moves []holderProof, disks []cloud.CloudResource) *cloud.CloudResource {
	if slices.ContainsFunc(disks, func(d cloud.CloudResource) bool { return d.ExternalID == row.ExternalID }) {
		return nil
	}
	vmid, _ := vmRowID(row)
	var at holderVMIdentity
	slot, storage := "", ""
	for _, p := range moves {
		if slot == "" {
			uuid := vmConfigUUID(VMConfig{"smbios1": p.Source.UUID})
			if p.Disk != row.ExternalID || p.Source.VMID != vmid || vmRowUUID(row) != "" && vmRowUUID(row) != uuid {
				continue
			}
		} else if p.Source.VMID != at.VMID || p.Source.UUID != at.UUID || p.Slot != slot {
			continue
		}
		switch {
		case p.Kind == "retype":
			at, slot, storage = p.Source, p.Slot, p.Params["storage"]
		case p.Target != nil:
			at, slot, storage = *p.Target, p.TargetSlot, slotStorage(p.Disk)
		}
	}
	if slot == "" {
		return nil
	}
	for i := range disks {
		v, _ := disks[i].Data["volume"].(map[string]any)
		if intOf(v["vmid"]) == at.VMID && v["slot"] == slot && v["storage"] == storage &&
			vmRowUUID(&disks[i]) == vmConfigUUID(VMConfig{"smbios1": at.UUID}) {
			return &disks[i]
		}
	}
	return nil
}
