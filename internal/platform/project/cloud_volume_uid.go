package project

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func volumeUIDQuery(r *http.Request, proj *Project) (string, string, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	service, raw := r.Header.Get("x-service-id"), q.Get("uid")
	id, parseErr := uuid.Parse(raw)
	if err != nil || parseErr != nil || id.String() != raw || id.Version() != 4 || len(q["uid"]) != 1 ||
		len(q["type"]) != 1 || q.Get("type") != cloud.TypeVolume || q.Has("location") ||
		len(r.Header.Values("x-service-id")) != 1 || !proj.HasService(service) ||
		q.Has("serviceId") && (len(q["serviceId"]) != 1 || q.Get("serviceId") != service) {
		return "", "", httpx.BadRequest("Volume UID lookup requires type=VOLUME, one UUID and x-service-id for an attached compute service, without location")
	}
	return service, raw, nil
}

func (h *Handler) listVolumeUID(w http.ResponseWriter, r *http.Request, proj *Project) {
	service, uid, err := volumeUIDQuery(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	pg, ok := paging.FromRequest(w, r)
	if !ok {
		return
	}
	es, err := h.esSvc.Get(r.Context(), service)
	if err != nil || es == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The volume service cannot be verified")
		return
	}
	if !es.IsProxmox() {
		h.fail(w, httpx.BadRequest("Volume UID lookup requires a Proxmox service"))
		return
	}
	rows, next, prev, err := h.cloud.ListVolumeUID(r.Context(), proj.ID, service, uid, pg)
	if errors.Is(err, cloud.ErrVolumeIdentity) {
		h.fail(w, volumeIdentityHold())
		return
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	if len(rows) == 1 {
		ps, err := h.pveFor(es)
		if err != nil || h.verifyVolumeUID(r.Context(), ps, es, proj, &rows[0]) != nil {
			h.fail(w, volumeIdentityHold())
			return
		}
	}
	if pg.Active {
		httpx.CursorList(w, rows, pg.Limit, next, prev)
		return
	}
	httpx.List(w, r, rows)
}

// A specific read may issue metadata, never reconcile or mutate provider state.
// Keep the operation read-only at PVE and re-check the selected row under lock.
func (h *Handler) verifyVolumeUID(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, cr *cloud.CloudResource) error {
	if ps == nil || ps.HolderOperations == nil || cr.Type != cloud.TypeVolume || cr.ServiceID != es.ID ||
		cr.ProjectID != proj.ID || cr.MovingSince != nil || cr.PendingMigration != "" || pve.CSIClusterOf(cr.Data) != "" ||
		(!ps.VolumeIdentity && cr.UID == "") {
		return cloud.ErrVolumeIdentity
	}
	prov := ps.VolumeSyncProvider(h.pveRegion(proj, es), proj.ID, es.PVEVolumeProfileFunc())
	rows, err := prov.List(ctx)
	if err != nil {
		return err
	}
	if err := prov.VerifyInventory(ctx, []cloud.CloudResource{*cr}, rows); err != nil {
		return err
	}
	for i := range rows {
		fresh := &rows[i]
		if fresh.ExternalID != cr.ExternalID || prov.Superseded(cr, fresh) {
			continue
		}
		fresh.ServiceID = es.ID
		// Existing UIDs remain readable after disabling new issuance.
		fresh.VerifiedVolume = ps.VolumeIdentity || cr.UID != ""
		got, err := h.cloud.TouchVolumeUID(ctx, cr, fresh)
		if err != nil {
			return err
		}
		*cr = *got
		return nil
	}
	return cloud.ErrVolumeIdentity
}

func omitVolumeUID(cr *cloud.CloudResource) {
	cr.UID, cr.VolumeBillingID = "", ""
}

// Bind the existing disks before a server keep, without writing any PVE
// state or taking the holder lease across an inventory read.
func (h *Handler) verifyServerVolumes(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, server *cloud.CloudResource) error {
	if ps.HolderOperations == nil {
		return cloud.ErrVolumeIdentity
	}
	cached, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeVolume)
	if err != nil {
		return err
	}
	prov := ps.VolumeSyncProvider(h.pveRegion(proj, es), proj.ID, es.PVEVolumeProfileFunc())
	listed, err := prov.List(ctx)
	if err != nil {
		return err
	}
	if err := prov.VerifyInventory(ctx, cached, listed); err != nil {
		return err
	}
	byID := map[string]*cloud.CloudResource{}
	for i := range listed {
		v, _ := listed[i].Data["volume"].(map[string]any)
		if fmt.Sprint(v["vmid"]) != server.ExternalID {
			continue
		}
		listed[i].ServiceID = es.ID
		byID[listed[i].ExternalID] = &listed[i]
	}
	for i := range cached {
		row := &cached[i]
		v, _ := row.Data["volume"].(map[string]any)
		if fmt.Sprint(v["vmid"]) != server.ExternalID || pve.CSIClusterOf(row.Data) != "" {
			continue
		}
		fresh := byID[row.ExternalID]
		if fresh == nil || prov.Superseded(row, fresh) {
			return cloud.ErrVolumeIdentity
		}
		if _, err := h.cloud.TouchVolumeUID(ctx, row, fresh); err != nil {
			return err
		}
		delete(byID, row.ExternalID)
	}
	for _, fresh := range byID {
		v, _ := fresh.Data["volume"].(map[string]any)
		if v["bootable"] != true {
			return cloud.ErrVolumeIdentity
		}
	}
	return nil
}
