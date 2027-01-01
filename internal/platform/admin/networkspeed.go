package admin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func (h *Handler) networkSpeedResource(w http.ResponseWriter, r *http.Request) *cloud.CloudResource {
	row, err := h.cloud.FindByID(r.Context(), chi.URLParam(r, "id"))
	if httpx.WriteError(w, err) {
		return nil
	}
	notFound := httpx.NotFound("Proxmox server not found")
	if row == nil || row.Type != cloud.TypeServer || row.ServiceID == "" {
		httpx.WriteError(w, notFound)
		return nil
	}
	// The GET only needs the provider type, not its credentials or a live connection.
	es, err := externalservice.NewRepo(h.cloud.DB()).FindByID(r.Context(), row.ServiceID)
	if httpx.WriteError(w, err) {
		return nil
	}
	if es == nil || !es.IsProxmox() {
		httpx.WriteError(w, notFound)
		return nil
	}
	return row
}

func (h *Handler) getNetworkSpeed(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:cloud_resource:read") || !h.pveFlavorsReady(w) {
		return
	}
	row := h.networkSpeedResource(w, r)
	if row == nil {
		return
	}
	server, _ := row.Data["server"].(map[string]any)
	flavor, _ := server["flavor"].(map[string]any)
	slug, _ := flavor["id"].(string)
	status, err := project.ReadServerSpeed(r.Context(), h.cloud.DB(), h.pveFlavors, row, slug)
	if !httpx.WriteError(w, err) {
		httpx.OK(w, status)
	}
}

func (h *Handler) putNetworkSpeed(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, "admin:cloud_resource:manage") || !h.pveFlavorsReady(w) {
		return
	}
	row := h.networkSpeedResource(w, r)
	if row == nil {
		return
	}
	var body map[string]json.RawMessage
	var mbps *int
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || json.Unmarshal(raw, &body) != nil || json.Unmarshal(body["mbps"], &mbps) != nil ||
		mbps != nil && (*mbps < 0 || *mbps > 100000) {
		httpx.WriteError(w, httpx.BadRequest("mbps must be a whole number from 0 to 100000, or null"))
		return
	}
	vmid, err := strconv.Atoi(row.ExternalID)
	uuid, _ := row.Data["pveUUID"].(string)
	if err != nil || vmid <= 0 || row.PendingCreate() || uuid == "" {
		httpx.WriteError(w, speedConflict("The server is being created or has no known VM identity"))
		return
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Minute)
	defer cancel()
	status, err := h.changeNetworkSpeed(ctx, row, vmid, uuid, mbps)
	if !httpx.WriteError(w, err) {
		httpx.OK(w, status)
	}
}

func speedConflict(msg string) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, msg)
}

func (h *Handler) changeNetworkSpeed(ctx context.Context, initial *cloud.CloudResource, vmid int, uuid string, mbps *int) (project.ServerNetworkSpeed, error) {
	var status project.ServerNetworkSpeed
	if h.pveFor == nil || h.esSvc == nil {
		return status, speedConflict("The Proxmox service is unavailable. Try again")
	}
	serviceID := initial.ServiceID
	es, err := h.esSvc.Get(ctx, serviceID)
	if errors.Is(err, externalservice.ErrNotFound) || err == nil && !es.IsProxmox() {
		return status, httpx.NotFound("Proxmox server not found")
	}
	if err != nil {
		return status, err
	}
	ps, err := h.pveFor(es)
	if err != nil {
		return status, speedConflict("The Proxmox service is unavailable. Try again").WithCause(err)
	}
	work, release, held, err := ps.HoldServer(ctx, vmid, time.Minute)
	if err != nil || !held {
		return status, speedConflict("Another server operation is in progress or admission is unavailable. Try again").WithCause(err)
	}
	defer release()
	if h.serverRebuilding != nil {
		busy, err := h.serverRebuilding(work, serviceID, initial.ExternalID)
		if err != nil {
			return status, err
		}
		if busy {
			return status, speedConflict("The server is being rebuilt. Try again after the rebuild finishes")
		}
	}
	row, err := h.cloud.FindByID(work, initial.ID)
	if err != nil {
		return status, err
	}
	if row == nil || row.Type != cloud.TypeServer || row.ServiceID != serviceID || row.ProjectID != initial.ProjectID ||
		row.ExternalID != initial.ExternalID || row.Data["pveUUID"] != uuid {
		return status, speedConflict("The server changed. Try again")
	}
	tags, current, err := ps.ReadNetworkSpeed(work, row.ProjectID, vmid, uuid)
	if err != nil {
		return status, speedConflict("The server's VM could not be identified or read. Try again").WithCause(err)
	}
	if pve.IsWorkerVM(tags) || pve.LBOfTags(tags) != "" {
		return status, speedConflict("Set the speed on the flavor: this machine is replaced by the platform")
	}
	before, err := project.ReadServerSpeed(work, h.cloud.DB(), h.pveFlavors, row, pve.FlavorOfTags(tags))
	if err != nil {
		return status, err
	}
	var observed string
	var changed bool
	if mbps == nil {
		status, observed, changed, err = project.InheritServerSpeed(work, h.cloud.DB(), ps, row, vmid, uuid, before)
	} else {
		rc := httpx.RC(work)
		status, observed, changed, err = project.SetServerSpeed(work, h.cloud.DB(), ps, row, vmid, *mbps, uuid, cmp.Or(rc.Sub, rc.SigV4KeyID), before)
	}
	if err != nil {
		return status, err
	}
	auditNetworkSpeed(work, row.ID, before, status, changed || (status.Mbps != nil && observed != "" && observed != current))
	if observed != "" {
		if status.Mbps == nil {
			observed = ""
			server, _ := row.Data["server"].(map[string]any)
			_, hadObservation := row.Data["pveNetworkSpeed"]
			_, hadLimit := server["networkMbps"]
			if !hadObservation && !hadLimit {
				return status, nil
			}
		}
		// The policy has already changed and is audited even if this cache update fails.
		if _, err := h.cloud.SetNetworkSpeed(work, row.ID, uuid, observed); err != nil {
			slog.Warn("network speed: could not update the server's observation", "server", row.ID, "err", err)
		}
	}
	return status, nil
}

func auditNetworkSpeed(ctx context.Context, rowID string, before, after project.ServerNetworkSpeed, changed bool) {
	if !changed {
		audit.NoEvent(ctx)
		return
	}
	snapshot := func(s project.ServerNetworkSpeed) map[string]any {
		out := map[string]any{"mode": s.Mode}
		if s.Mbps != nil {
			out["mbps"] = *s.Mbps
		}
		return out
	}
	audit.RecordAction(ctx, "UPDATE_NETWORK_SPEED")
	audit.RecordResource(ctx, "CLOUD_RESOURCE", rowID)
	audit.RecordSnapshots(ctx, snapshot(before), snapshot(after))
}
