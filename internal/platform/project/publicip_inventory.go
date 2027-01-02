package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// releaseLostBuildIP is for a build whose destroy we did not see finish. A different VM can already
// hold the number, so release only the private allocation read before the absence check, never by VMID alone.
func (r *PublicIPRepo) releaseLostBuildIP(ctx context.Context, ps *pve.Service, a PublicIP, vmid int, uuid string) error {
	if a.NIC != privateNIC || a.RowID == "" || a.CreatedAt == nil || vmid <= 0 || a.ServerID != strconv.Itoa(vmid) {
		return nil
	}
	vms, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	if err := ps.VMGone(ctx, vms, vmid, uuid); err != nil {
		return err
	}
	return r.release(ctx, pgdoc.M{"_id": a.ID, "projectId": a.ProjectID, "serviceId": a.ServiceID, "rowId": a.RowID,
		"serverId": a.ServerID, "nic": privateNIC, "createdAt": a.CreatedAt.Format(time.RFC3339Nano)})
}

// ReleaseLostBuildIPs catches destroys that finished after the last job attempt. A failed create keeps
// its build identity even when the project has deleted the error row. Missing evidence leaves the address held.
func (r *PublicIPRepo) ReleaseLostBuildIPs(ctx context.Context, ps *pve.Service, repo *cloud.Repo, serviceID, projectID string) error {
	allocs, err := r.find(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID, "nic": privateNIC,
		"rowId": pgdoc.M{"$ne": nil}, "createdAt": pgdoc.M{"$lt": time.Now().UTC().Add(-pve.BuildingGrace())}})
	if err != nil || len(allocs) == 0 {
		return err
	}
	servers, err := repo.FindByServiceProjectAndType(ctx, serviceID, projectID, cloud.TypeServer)
	if err != nil {
		return err
	}
	byID := make(map[string]*cloud.CloudResource, len(servers))
	for i := range servers {
		byID[servers[i].ID] = &servers[i]
	}
	var problems []error
	for _, a := range allocs {
		row := byID[a.RowID]
		if row == nil {
			row, err = repo.FindArchived(ctx, a.RowID, projectID, serviceID, cloud.TypeServer)
			if err != nil {
				return err
			}
		}
		if row == nil || !row.PendingCreate() || !serverCreateFailedRow(row) {
			continue
		}
		b, err := createBuildOf(row)
		if err != nil {
			return err
		}
		if pve.IsBuildName(b.Name) {
			problems = append(problems, r.releaseLostBuildIP(ctx, ps, a, b.VMID, b.UUID))
		}
	}
	return errors.Join(problems...)
}

// ReleaseIfUnchanged is ONLY the orphan reconciler's exact-generation release.
// The caller has just proved VM absence with the configured provider credential
// and archived expectedServer. Neither a timestamp nor the VMID alone is proof.
// The external-id lock also used by cloud.Upsert/InsertIfAbsent keeps a new cache
// generation from appearing between the absence check and allocation deletion.
// A public address that becomes a hold (IsHold) is released too.
func (r *PublicIPRepo) ReleaseIfUnchanged(ctx context.Context, expected PublicIP, expectedServer *cloud.CloudResource) (bool, error) {
	if expectedServer == nil || expectedServer.ID == "" || expectedServer.ServiceID != expected.ServiceID || expectedServer.ProjectID != expected.ProjectID || expectedServer.ExternalID != expected.ServerID || expected.BeforeRow || expected.NIC == ReservedNIC || expected.IsHold() || expected.OwnedByLB() || expected.OwnedByMetal() {
		return false, nil
	}
	if held, err := r.appHolds(ctx, expected.ProjectID); err != nil || expected.in(held) {
		return false, err
	}
	db := r.col.DB()
	for _, name := range []string{"cloudResource", "cloudResourceHistory", "pvePublicIp"} {
		if err := db.C(name).Ensure(ctx); err != nil {
			return false, err
		}
	}
	removed := false
	release := func() error {
		return db.WithTx(ctx, func(tc context.Context) error {
			if err := db.LockXact(tc, allocationLock(expected.ServiceID, expected.ServerID, expected.NIC)); err != nil {
				return err
			}
			if err := db.LockXact(tc, "cloudResource:"+expected.ServiceID+":"+expected.ServerID); err != nil {
				return err
			}
			var server cloud.CloudResource
			_, present, err := db.C("cloudResource").FindOneForUpdate(tc, pgdoc.M{"serviceId": expected.ServiceID, "externalId": expected.ServerID}, &server)
			if err != nil || present {
				return err
			}
			var history cloud.History
			ok, err := db.C("cloudResourceHistory").FindOne(tc, pgdoc.M{"cloudResourceId": expectedServer.ID}, &history)
			if err != nil || !ok {
				return err
			}
			if history.ServiceID != expectedServer.ServiceID || history.ProjectID != expectedServer.ProjectID || history.ExternalID != expectedServer.ExternalID || history.Type != cloud.TypeServer || history.SourceSnapshotHash == "" || history.SourceSnapshotHash != cloud.InventorySnapshotHash(expectedServer) || history.Region != expectedServer.Region || !sameIPProofJSON(history.CreatedAt, expectedServer.CreatedAt) || !sameIPProofJSON(history.Data, expectedServer.Data) {
				return nil
			}
			var current PublicIP
			ok, err = r.col.GetForUpdate(tc, expected.ID, &current)
			if err != nil || !ok {
				return err
			}
			if !sameIPProofJSON(current, expected) {
				return nil
			}
			if r.hold != nil && current.IsPublic() {
				if removed, err = r.hold(tc, current); err != nil || removed {
					return err
				}
			}
			removed, err = r.col.DeleteByID(tc, expected.ID)
			return err
		})
	}
	// The caller proved the server gone and the address unused. It leaves the member sets before the row is looked
	// at again: when the row then stays, a member that is still there is back in its set at the next sync.
	if err := r.leaveSets(ctx, []PublicIP{expected}); err != nil {
		return false, err
	}
	if r.guard != nil && expected.IsPublic() {
		if err := r.guard(ctx, expected.ProjectID, []PublicIP{expected}, release); err != nil {
			return false, err
		}
	} else if err := release(); err != nil {
		return false, err
	}
	return removed, nil
}
func sameIPProofJSON(a, b any) bool {
	x, e := json.Marshal(a)
	if e != nil {
		return false
	}
	y, e := json.Marshal(b)
	return e == nil && bytes.Equal(x, y)
}

// allocationLock is shared by allocation and inventory release. Exact-ID JSON
// CAS prevents a freed/reallocated IP from being deleted by an older sample;
// locking the VMID/NIC prevents bulk NIC release semantics from creeping back in.
func allocationLock(service, server, nic string) string {
	return fmt.Sprintf("pve-ip:%s:%s:%s", service, server, nic)
}
