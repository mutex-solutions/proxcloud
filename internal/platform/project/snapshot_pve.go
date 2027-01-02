package project

// snapshot_pve.go — the server snapshot actions (pve/snapshot.go).

import (
	"context"
	"errors"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// pveSnapshotAction handles LIST_SNAPSHOTS / CREATE_SNAPSHOT / ROLLBACK_SNAPSHOT / DELETE_SNAPSHOT on
// a SERVER. Returns handled.
func (h *Handler) pveSnapshotAction(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, action string, data map[string]any) bool {
	if cr.Type != cloud.TypeServer {
		return false
	}
	switch action {
	case "LIST_SNAPSHOTS", "CREATE_SNAPSHOT", "ROLLBACK_SNAPSHOT", "DELETE_SNAPSHOT":
	default:
		return false
	}
	name := strAny(data["name"])
	// Without a name, "Server web has no snapshot named " would come back as a 404.
	if name == "" && (action == "ROLLBACK_SNAPSHOT" || action == "DELETE_SNAPSHOT") {
		h.fail(w, httpx.BadRequest("name is required"))
		return true
	}
	ctx := r.Context()
	ps, ok := h.pveService(w, es)
	if !ok {
		return true
	}
	if action == "LIST_SNAPSHOTS" {
		snaps, err := ps.ListServerSnapshots(ctx, proj.ID, cr.ExternalID)
		if err != nil {
			h.fail(w, pveVolumeErr(err))
			return true
		}
		httpx.OK(w, map[string]any{"result": snaps})
		return true
	}
	var err error
	release := func() {} // what the action holds of the quota
	defer func() { release() }()
	ctx, written := pve.NoteWrites(ctx)
	switch action {
	case "CREATE_SNAPSHOT":
		if !pve.ValidSnapshotName(name) {
			h.fail(w, httpx.BadRequest("A snapshot name starts with a letter and uses 2 to 40 letters, digits, dashes and underscores. The names current and pending are reserved"))
			return true
		}
		// Proxmox keeps the description in the server's configuration file.
		description := strAny(data["description"])
		if herr := sgText("description", description, sgDescriptionMax); herr != nil {
			h.fail(w, herr)
			return true
		}
		caps, cerr := ps.C.DetectStorage(ctx)
		if cerr != nil {
			h.fail(w, upstreamErr(computeBackend, cerr))
			return true
		}
		for storage := range caps {
			if es.PVEEffectiveStorageClass(storage) == pve.ClassCapacity {
				delete(caps, storage)
			}
		}
		err = ps.CreateServerSnapshot(ctx, proj.ID, cr.ExternalID, name, description, caps, es.PVEStorageHeadroomPct(), func(size int) error {
			held, herr := h.holdPVEGrowth(ctx, proj, es, pveQuotaDemand{DiskGb: size})
			if herr != nil {
				return herr
			}
			release = held
			return nil
		})
	case "ROLLBACK_SNAPSHOT":
		caps, cerr := ps.C.DetectStorage(ctx)
		if cerr != nil {
			h.fail(w, upstreamErr(computeBackend, cerr))
			return true
		}
		request := pgdoc.NewID()
		defer h.settleGPUHold(ctx, ps, proj, es, cr, request) // as after a restore
		ps.StartAgain, ps.MayStart = h.keepStartAgain(cr), h.stillWanted(proj.ID)
		err = ps.RollbackServerSnapshot(ctx, proj.ID, cr.ExternalID, name, func(storage string) bool {
			return caps[storage].Type == "zfspool" || caps[storage].Type == "zfs"
		}, func(ctx context.Context, cur, target pve.VMConfig) error {
			held, herr := h.pveRollbackQuota(ctx, proj, es, cr.ExternalID, cur, target)
			if herr != nil {
				return herr
			}
			release = held
			return h.holdGPUsBack(ctx, ps, proj, es, cr, cur, target, request)
		})
	case "DELETE_SNAPSHOT":
		err = ps.DeleteServerSnapshot(ctx, proj.ID, cr.ExternalID, name)
	}
	if err != nil {
		if written() { // a rollback has brought the disks back before the steps that failed
			if action == "ROLLBACK_SNAPSHOT" {
				h.ReconcileVolumeRows(ctx, ps, es, proj)
			}
			if !h.pveCountedAfter(ctx, ps, es, proj, cr.ExternalID, cr) {
				release = func() {} // it runs out by itself
			}
		}
		var quota *httpx.HTTPError
		if errors.As(err, &quota) {
			h.fail(w, quota)
			return true
		}
		h.fail(w, pveVolumeErr(err))
		return true
	}
	if action == "ROLLBACK_SNAPSHOT" {
		// The snapshot's config is back, devices too (RollbackServerSnapshot): the disks and sizes the rows hold may no
		// longer be the server's.
		h.ReconcileVolumeRows(ctx, ps, es, proj)
	}
	if !h.pveCounted(ctx, ps, es, proj, cr.ExternalID, cr) {
		release = func() {} // it runs out by itself
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", action, cr)
	httpx.OK(w, map[string]any{"result": map[string]any{"name": name}})
	return true
}

// pveRollbackQuota refuses a rollback that would take the project over its quota, like a restore: resize down, spend what
// that freed, roll back. It adds no disk: a snapshot's disks are the server's own, and only one extended since gets smaller.
// But it attaches the ones detached since again, and each snapshot then counts with them (pveSnapshotCharge). What it adds is
// held until release. Its GPUs are checked where they are held (holdGPUsBack).
func (h *Handler) pveRollbackQuota(ctx context.Context, proj *Project, es *externalservice.ExternalService, vmid string, cur, target pve.VMConfig) (release func(), herr *httpx.HTTPError) {
	snapshots, herr := h.pveSnapshotsNow(ctx, proj, es, vmid)
	if herr != nil {
		return nil, herr
	}
	vcpus, ramMb, _ := pve.RestoreDemand(cur, target)
	return h.holdPVEGrowth(ctx, proj, es, pveQuotaDemand{VCPUs: vcpus, RAMMb: ramMb, DiskGb: pve.RollbackDiskGb(cur, target) * snapshots})
}
