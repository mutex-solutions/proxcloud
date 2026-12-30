package cloud

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Force restore creates new disks even if every volid and the VM UUID return.
// A lost result leaves the exact old rows marked and billed, never silently
// handed to the new generation. No transaction spans backend I/O.
func (r *Repo) FenceRestoreVolumes(ctx context.Context, server *CloudResource, enabled bool) ([]VolumeMove, error) {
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
			row := &rows[i]
			v := volumeData(row)
			if fmt.Sprint(v["vmid"]) != server.ExternalID || v["k8sCluster"] != nil || (!enabled && row.UID == "") {
				continue
			}
			vmid, err := strconv.Atoi(server.ExternalID)
			if err != nil || vmid <= 0 || !eligibleVolume(row) || v["pveUUID"] != server.Data["pveUUID"] {
				return ErrVolumeIdentity
			}
			var cur CloudResource
			found, err := r.resources.GetForUpdate(tc, row.ID, &cur)
			if err != nil {
				return err
			}
			if !found || !sameInventoryRow(&cur, row) {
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

func (m VolumeMove) restoredRow(row *CloudResource) bool {
	return m.Revision != "" && row.Type == TypeVolume && m.RowID == row.ID && m.Project == row.ProjectID && m.Service == row.ServiceID &&
		m.UID == row.UID && m.Source == row.ExternalID && m.Stamp != nil && row.MovingSince != nil && m.Stamp.Equal(*row.MovingSince) && m.Revision == InventorySnapshotHash(row)
}
