package project

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// cloud_app_settle.go: what is left of an app's server, and its end. A number proves nothing here: Proxmox gives the number
// of a VM that is gone to the next one, of any project. The VM is the one with the uuid on record. An allocation is the one
// on record, its address and the time it was made, or the one made for the server's row.

// createBuild is data.createBuild of a SERVER row whose create failed without saying whether a VM is left (failServerJob).
// UUID is empty while the clone was not seen to end, and such a VM never got its server's name.
type createBuild struct {
	Name    string    `json:"name"`
	VMID    int       `json:"vmid"`
	UUID    string    `json:"uuid"`
	Started time.Time `json:"started"`
}

// createBuildOf is data.createBuild of a SERVER row, empty when it has none.
func createBuildOf(server *cloud.CloudResource) (b createBuild, err error) {
	raw, err := json.Marshal(server.Data["createBuild"])
	if err == nil {
		err = json.Unmarshal(raw, &b)
	}
	return b, err
}

// appLeftVMs are the VMs that failed creates of the apps among rows may have left, as SERVER rows for pveRowsGone: such a
// VM has a row of its own only once the sync saw it in the project's pool. A build without a uuid on record never got as
// far as an address.
func (h *Handler) appLeftVMs(ctx context.Context, proj *Project, serviceID string, rows []cloud.CloudResource) (vms []cloud.CloudResource, err error) {
	for i := range rows {
		if rows[i].Type != cloud.TypeApp || rows[i].ServiceID != serviceID {
			continue
		}
		a, err := appOfRow(&rows[i])
		if err != nil {
			return nil, err
		}
		for _, role := range a.Roles {
			server, _, err := h.appServerRow(ctx, proj, serviceID, role.ServerRowID)
			if err != nil {
				return nil, err
			}
			if server == nil {
				continue
			}
			b, err := createBuildOf(server)
			if err != nil {
				return nil, err
			}
			if b.UUID != "" {
				vms = append(vms, cloud.CloudResource{ExternalID: strconv.Itoa(b.VMID), ProjectID: proj.ID, ServiceID: serviceID,
					Type: cloud.TypeServer, Data: map[string]any{"pveUUID": b.UUID}})
			}
		}
	}
	return vms, nil
}

// hasRow is PublicIP.hasRow for an allocation on record.
func (a appAddress) hasRow(serviceID string, cr *cloud.CloudResource) bool {
	network, ip, _ := strings.Cut(strings.TrimPrefix(a.ID, serviceID+"/"), "/")
	return PublicIP{NetworkID: network, IP: ip, CreatedAt: &a.CreatedAt}.hasRow(cr)
}

// appRelease gives the allocations in held back and ends the row that bills each public one. An address that no sample saw
// gets that row first, whoever has the number of its VM by now. It may run again after an error.
func (h *Handler) appRelease(ctx context.Context, es *externalservice.ExternalService, proj *Project, held []appAddress) error {
	allocs, err := h.publicIPs.ForProject(ctx, es.ID, proj.ID)
	if err != nil {
		return err
	}
	allocs = slices.DeleteFunc(allocs, func(a PublicIP) bool { return !a.in(held) })
	if err := h.addressRows(ctx, es, proj, allocs); err != nil {
		return err
	}
	if err := h.publicIPs.ReleaseExact(ctx, proj.ID, "", held); err != nil {
		return err
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeFloatingIP)
	if err != nil {
		return err
	}
	for i := range rows {
		if slices.ContainsFunc(held, func(a appAddress) bool { return a.hasRow(es.ID, &rows[i]) }) {
			if err := h.cloud.DeleteAndArchive(ctx, &rows[i], time.Now().UTC()); err != nil {
				return err
			}
		}
	}
	return nil
}

// appServerRow is the row of an app's server, as it was archived when it is gone: the sync lets the row of a create that did
// not make it go after a day, and the VM that the create left may have a row of its own by then. nil: neither is there.
func (h *Handler) appServerRow(ctx context.Context, proj *Project, serviceID, rowID string) (server *cloud.CloudResource, archived bool, err error) {
	server, err = h.cloud.FindByID(ctx, rowID)
	if err != nil || server != nil && server.ProjectID == proj.ID && server.ServiceID == serviceID && server.Type == cloud.TypeServer {
		return server, false, err
	}
	server, err = h.cloud.FindArchived(ctx, rowID, proj.ID, serviceID, cloud.TypeServer)
	return server, true, err
}

// appMadeFor adds to held the allocations that were made for the server with this row.
func (h *Handler) appMadeFor(ctx context.Context, projectID, rowID string, held []appAddress) ([]appAddress, error) {
	allocs, err := h.publicIPs.ForRow(ctx, projectID, rowID)
	for _, a := range allocs {
		if a.CreatedAt != nil && !a.in(held) {
			held = append(held, appAddress{ID: a.ID, CreatedAt: *a.CreatedAt})
		}
	}
	return held, err
}

var errBuildTooEarly = errors.New("the previous server build may still appear")

// appSettleBuild removes what a failed create of an app's server left, and says whether it is certain that nothing is left.
// errBuildTooEarly or pve.ErrBuildBusy: ask again later. Not gone without an error: the row lacks build details.
func (h *Handler) appSettleBuild(ctx context.Context, ps *pve.Service, proj *Project, server *cloud.CloudResource) (gone bool, err error) {
	if strAny(server.Data["createFailure"]) == "" {
		return false, nil
	}
	held, err := h.appMadeFor(ctx, proj.ID, server.ID, nil)
	if err != nil {
		return false, err
	}
	if uncertain, _ := server.Data["createUncertain"].(bool); !uncertain {
		err := h.publicIPs.ReleaseExact(ctx, proj.ID, "", held)
		return err == nil, err
	}
	b, err := createBuildOf(server)
	if err != nil || b.Name == "" {
		return false, err
	}
	es, err := h.esSvc.Get(ctx, server.ServiceID)
	if err != nil {
		return false, err
	}
	began, clone := time.Now().UTC(), ctx
	if b.UUID != "" {
		clone = pve.WithServerIdentity(ctx, b.UUID)
	}
	removed, err := ps.RemoveBuild(clone, proj.ID, b.Name, b.VMID)
	if err != nil {
		return false, err
	}
	g := pve.AppGuest{ProjectID: proj.ID, ServerID: strconv.Itoa(b.VMID), UUID: b.UUID}
	// A clone whose request had no answer can still appear, and a list can miss one: until no create runs that long.
	certain := removed != 0 || time.Since(b.Started) > pve.BuildingGrace()
	if !certain && b.VMID != 0 {
		certain, err = ps.C.VMIDFree(ctx, b.VMID)
		if err == nil && !certain && b.UUID != "" {
			certain, err = ps.AppVMThere(ctx, g)
		}
	}
	if err != nil {
		return false, err
	}
	if !certain {
		return false, errBuildTooEarly
	}
	if b.UUID != "" { // the VM may have got its name, and rows of its own from the sync, which outlast it
		err := h.appDestroy(ctx, ps, es, proj, g, held, nil)
		return err == nil, err
	}
	if removed != 0 {
		h.pveReleaseSeed(ctx, ps, es.ID, strconv.Itoa(removed), began)
		h.forgetStaleEgress(ctx, es.ID, strconv.Itoa(removed), began)
	}
	err = h.publicIPs.ReleaseExact(ctx, proj.ID, "", held)
	return err == nil, err
}

// appDestroy ends the VM of g and all that is kept for it: its SERVER row, its disks' rows, its addresses and their rows.
// held are the allocations known to be its own. note, unless nil, stores them before the VM goes, with those that only its
// number tells: nothing else tells them afterwards from those of the next VM of that number. It may run again after an error
// or a stop, and finds a VM that is gone already no error. Another VM under the number keeps everything.
func (h *Handler) appDestroy(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, proj *Project, g pve.AppGuest, held []appAddress, note func([]appAddress) error) error {
	ctx = pve.WithServerIdentity(ctx, g.UUID)
	// Read before the look at the VM: what its number has while it is still there, or still free, is not the next VM's.
	allocs, err := h.publicIPs.ForServer(ctx, es.ID, g.ServerID)
	if err != nil {
		return err
	}
	ours, err := ps.AppVMThere(ctx, g)
	if err != nil {
		return err
	}
	if !ours { // with the number free, what stands under it is still ours to take away
		vmid, _ := strconv.Atoi(g.ServerID)
		if ours, err = ps.C.VMIDFree(ctx, vmid); err != nil {
			return err
		}
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeServer)
	if err != nil {
		return err
	}
	rows = slices.DeleteFunc(rows, func(r cloud.CloudResource) bool {
		return r.ExternalID != g.ServerID || strAny(r.Data["pveUUID"]) != g.UUID
	})
	if ours {
		others, err := h.publicIPs.appHolds(ctx, proj.ID)
		if err != nil {
			return err
		}
		for _, a := range allocs {
			if a.ProjectID == proj.ID && a.RowID == "" && a.CreatedAt != nil && !a.in(others) && !a.in(held) {
				held = append(held, appAddress{ID: a.ID, CreatedAt: *a.CreatedAt})
			}
		}
		if note != nil {
			if err := note(held); err != nil {
				return err
			}
		}
		if err := h.lbAddressRows(ctx, es, proj, g.ServerID); err != nil { // an address that no sample saw is billed too
			return err
		}
		vm := &cloud.CloudResource{ExternalID: g.ServerID, ProjectID: proj.ID, ServiceID: es.ID, Type: cloud.TypeServer, Data: map[string]any{"pveUUID": g.UUID}}
		if len(rows) > 0 {
			vm = &rows[0]
		}
		if err := h.pveDeleteResource(ctx, es, proj, vm, true); err != nil {
			return err
		}
	}
	// The delete above only logs what it could not archive or release.
	disks, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeVolume)
	if err != nil {
		return err
	}
	for _, disk := range disks {
		vol, _ := disk.Data["volume"].(map[string]any)
		if strconv.Itoa(intAny(vol["vmid"])) == g.ServerID && strAny(vol["pveUUID"]) == g.UUID {
			rows = append(rows, disk)
		}
	}
	now := time.Now().UTC()
	for i := range rows {
		if err := h.cloud.DeleteAndArchive(ctx, &rows[i], now); err != nil {
			return err
		}
	}
	return errors.Join(h.appRelease(ctx, es, proj, held), h.lbDropAddressRows(ctx, es, proj, g.ServerID))
}
