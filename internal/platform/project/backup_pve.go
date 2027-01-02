package project

// backup_pve.go — the server backup actions (pve/backup.go).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Check the whole site, not just the project's current bindings. Two providers can use different names for
// the same store. Only a known single-provider site can trust a project stamp alone.
func (h *Handler) pveBackupScope(ctx context.Context, ps *pve.Service) *pve.Service {
	scoped := *ps
	other, err := h.esSvc.HasOtherProxmox(ctx, ps.ServiceID)
	if err != nil {
		slog.Warn("backup: cannot check for other providers, checking machine UUIDs", "err", err)
	}
	scoped.CheckBackupUUID = other || err != nil
	return &scoped
}

// pveBackupAction handles LIST_BACKUPS / CREATE_BACKUP / RESTORE_BACKUP / DELETE_BACKUP on a SERVER. Returns handled.
func (h *Handler) pveBackupAction(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, action string, data map[string]any) bool {
	if cr.Type != cloud.TypeServer {
		return false
	}
	switch action {
	case "LIST_BACKUPS", "CREATE_BACKUP", "RESTORE_BACKUP", "DELETE_BACKUP":
	default:
		return false
	}
	store := es.PVEBackupStorage()
	if store == "" {
		// Without a store no archive was ever taken: the list is empty, where taking, restoring or deleting one is refused.
		if action == "LIST_BACKUPS" {
			httpx.OK(w, map[string]any{"result": []any{}})
			return true
		}
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "This provider has no backup storage configured"))
		return true
	}
	ctx := r.Context()
	ps, ok := h.pveService(w, es)
	if !ok {
		return true
	}
	ps = h.pveBackupScope(ctx, ps)
	if action == "RESTORE_BACKUP" || ps.CheckBackupUUID && action != "CREATE_BACKUP" {
		proof, err := h.cloud.BackupRestoreProof(ctx, cr)
		if err != nil {
			h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The backup restore record could not be read. Try again").WithCause(err))
			return true
		}
		ps.BackupRestoreProof = proof
	}
	if h.seeds != nil {
		ps.SeedArtifacts = h.seeds.artifacts
	}
	if action == "LIST_BACKUPS" {
		backups, err := ps.ListServerBackups(ctx, proj.ID, cr.ExternalID, store)
		if err != nil {
			h.fail(w, pveVolumeErr(err))
			return true
		}
		httpx.OK(w, map[string]any{"result": backups})
		return true
	}
	id := strAny(data["id"])
	var err error
	var archived map[string]string // slot to volid in the restored archive
	var archivedAt time.Time
	release := func() {} // what a restore holds of the quota
	defer func() { release() }()
	switch action {
	case "CREATE_BACKUP":
		caps, cerr := ps.C.DetectStorage(ctx)
		if cerr != nil {
			h.fail(w, upstreamErr(computeBackend, cerr))
			return true
		}
		if err = ps.CreateServerBackup(ctx, proj.ID, cr.ExternalID, store, caps[store], es.PVEStorageHeadroomPct()); err == nil {
			// The answer names the new archive: vzdump reports no volid, and the newest of this server's is the one.
			if backups, lerr := ps.ListServerBackups(ctx, proj.ID, cr.ExternalID, store); lerr != nil {
				slog.Error("backup: read the new archive's id", "project", proj.ID, "server", cr.ExternalID, "err", lerr)
			} else if len(backups) > 0 {
				id = backups[0].ID
			}
		}
	case "RESTORE_BACKUP":
		ps.StartAgain, ps.MayStart = h.keepStartAgain(cr), h.stillWanted(proj.ID)
		previous := ps.BackupRestoreProof
		ps.SaveBackupRestoreProof = func(ctx context.Context, proof string) error {
			if err := h.cloud.SetBackupRestoreProof(ctx, cr, previous, proof); err != nil {
				return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The backup restore could not be recorded. Try again").WithCause(err)
			}
			previous = proof
			return nil
		}
		request := pgdoc.NewID()
		defer h.settleGPUHold(ctx, ps, proj, es, cr, request) // once the row says what the server has: the quota goes by one of the two
		var replacing []cloud.VolumeMove
		ps.FenceRestoreVolumes = func(tc context.Context, rec cloud.VolumeRestore, slotOf map[string]string) error {
			return h.cloud.DB().WithTx(tc, func(tc context.Context) error {
				var err error
				if replacing, err = h.cloud.FenceRestoreVolumes(tc, cr); err != nil {
					return err
				}
				return h.cloud.BeginVolumeRestore(tc, cr, rec, slotOf)
			})
		}
		ps.FinishRestoreVolumes = func(tc context.Context, end cloud.RestoreEnd, cfg pve.VMConfig, repair bool) error {
			if (end == cloud.RestoreDone || end == cloud.RestoreLostDisks) && len(replacing) != 0 { // either way the old disks are gone
				if err := h.cloud.EndRestoredVolumes(tc, replacing, time.Now().UTC()); err != nil {
					return err
				}
				replacing = nil
			}
			var disks map[string]cloud.RestoredDisk
			if cfg != nil {
				disks = pve.RestoredDisks(cfg)
			}
			return h.cloud.DB().WithTx(tc, func(tc context.Context) error {
				if end == cloud.RestoreNotBegun {
					if err := h.cloud.ReleaseRestoreVolumes(tc, replacing); err != nil {
						return err
					}
				}
				return h.cloud.FinishVolumeRestore(tc, cr, end, disks, repair)
			})
		}
		ps.RestoreEgress = RestoreServerEgress(h.cloud.DB(), ps)
		ps.RestoreAddress = func(ctx context.Context, vm *pve.ClusterResource) error { return h.restoreServerAddress(ctx, ps, vm) }
		guard := h.pveRestoreGuard(ps, proj, es, cr, request, &release)
		archivedAt, err = ps.RestoreServerBackup(ctx, proj.ID, cr.ExternalID, store, id, func(ctx context.Context, cur, archive pve.VMConfig) (map[string]pve.RestoreVolume, error) {
			archived = map[string]string{}
			for slot, d := range pve.RestoredDisks(archive) {
				archived[slot] = d.VolID
			}
			return guard(ctx, cur, archive)
		})
	case "DELETE_BACKUP":
		err = ps.DeleteServerBackup(ctx, proj.ID, cr.ExternalID, store, id)
	}
	if action == "RESTORE_BACKUP" {
		// The rows went with their disks (FinishRestoreVolumes). This adds a row for a disk that only the archive had, and
		// brings what the rows say of the disks up to date.
		h.ReconcileVolumeRows(ctx, ps, es, proj)
		if !archivedAt.IsZero() { // the disks are back, also when a later step failed
			h.pveDateRestoredVolumes(ctx, es, proj, cr.ExternalID, archivedAt, archived)
		}
		if !h.pveCounted(ctx, ps, es, proj, cr.ExternalID, cr) && !archivedAt.IsZero() {
			release = func() {} // it runs out by itself
		}
	}
	if err != nil {
		var quota *httpx.HTTPError
		if errors.As(err, &quota) {
			h.fail(w, quota)
			return true
		}
		h.fail(w, pveVolumeErr(err))
		return true
	}
	if action != "RESTORE_BACKUP" {
		h.pveRefreshServerRow(ctx, ps, proj, cr)
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", action, cr)
	httpx.OK(w, map[string]any{"result": map[string]any{"id": id}})
	return true
}

// pveRestoreGuard refuses a restore that would take the project over its quota, as a resize would, and hands the
// provider the server's VOLUME rows. It runs on what the restore would produce, before anything is destroyed: the archive
// can hold more vCPUs and RAM than a server resized down since, a GPU it has left, and a disk now on another server.
// release, never nil, gives back what it held of the quota, once the rows are written.
func (h *Handler) pveRestoreGuard(ps *pve.Service, proj *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, request string, release *func()) pve.RestoreGuard {
	return func(ctx context.Context, cur, archive pve.VMConfig) (map[string]pve.RestoreVolume, error) {
		rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeVolume)
		if err != nil {
			return nil, err
		}
		vcpus, ramMb, diskGb := pve.RestoreDemand(cur, archive)
		if pve.RestoreCutDown(cur) {
			// A failed restore left a config that says nothing. Usage reads the rows, so that is what this server counts as.
			srv, err := h.cloud.FindByID(ctx, cr.ID)
			if err != nil || srv == nil {
				return nil, errQuotaUsageUnavailable()
			}
			vcpus, ramMb, diskGb = pveRowsDemand(srv, rows, archive)
		}
		(*release)() // a restore of a running server asks again once it is stopped: its growth counts once
		held, herr := h.holdPVEGrowth(ctx, proj, es, pveQuotaDemand{VCPUs: vcpus, RAMMb: ramMb, DiskGb: diskGb})
		if herr != nil {
			return nil, herr
		}
		*release = held
		if err := h.holdGPUsBack(ctx, ps, proj, es, cr, cur, archive, request); err != nil {
			return nil, err
		}
		return pveRestoreVolumes(rows, cr.ExternalID), nil
	}
}

// pveRowsDemand is what a restore adds to a server as its rows count it (pveUsageOf, which counts a server's disk from
// its own row while no disk of it has one): usage + demand must come to the others + the archive.
func pveRowsDemand(srv *cloud.CloudResource, volumes []cloud.CloudResource, archive pve.VMConfig) (vcpus, ramMb, diskGb int) {
	rows := []cloud.CloudResource{*srv}
	for i := range volumes {
		vol, _ := volumes[i].Data["volume"].(map[string]any)
		if fmt.Sprint(intAny(vol["vmid"])) == srv.ExternalID {
			rows = append(rows, volumes[i])
		}
	}
	has := pveUsageOf(rows, srv.ServiceID)
	return pve.RestoreDemandOver(has.VCPUs, has.RAMMb, has.DiskGb, archive)
}

// pveRestoreVolumes maps one server's VOLUME rows by volid.
func pveRestoreVolumes(rows []cloud.CloudResource, serverExtID string) map[string]pve.RestoreVolume {
	out := map[string]pve.RestoreVolume{}
	for i := range rows {
		vol, _ := rows[i].Data["volume"].(map[string]any)
		if fmt.Sprint(intAny(vol["vmid"])) != serverExtID || rows[i].CreatedAt == nil {
			continue
		}
		since := *rows[i].CreatedAt
		if d := rows[i].DataSince; d != nil && d.Before(since) {
			since = *d
		}
		// A retype or a restore keeps the row and its age, but the name is new: an archive older than that means another
		// disk by it. The names from before a restore are known.
		out[rows[i].ExternalID] = pve.RestoreVolume{Name: strAny(vol["name"]), Since: since, Created: *rows[i].CreatedAt, NamedSince: rows[i].ExternalIDSince, Former: rows[i].FormerIDs}
	}
	return out
}

// pveDateRestoredVolumes dates a disk the restore just brought back, one with no row before it, from the backup: the
// same archive can then restore it again. archived is what the archive's slots held. A row that was there stays as it is:
// an older backup may not hold that disk. A failure costs only that: the next restore refuses the disk by name.
func (h *Handler) pveDateRestoredVolumes(ctx context.Context, es *externalservice.ExternalService, proj *Project, serverExtID string, archivedAt time.Time, archived map[string]string) {
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, es.ID, proj.ID, cloud.TypeVolume)
	if err != nil {
		slog.Error("restore: date the volumes", "project", proj.ID, "server", serverExtID, "err", err)
		return
	}
	for i := range rows {
		vol, _ := rows[i].Data["volume"].(map[string]any)
		name := archived[strAny(vol["slot"])]
		if name == "" { // not from the archive: PVE keeps a disk on a slot that the archive does not have, detached
			continue
		}
		if fmt.Sprint(intAny(vol["vmid"])) == serverExtID && rows[i].CreatedAt != nil && rows[i].CreatedAt.After(archivedAt) && rows[i].DataSince == nil {
			if err := h.cloud.SetRestored(ctx, &rows[i], name, archivedAt); err != nil {
				slog.Error("restore: date the volume", "project", proj.ID, "volume", rows[i].ExternalID, "err", err)
			}
		}
	}
}

// settleVolumeRestore settles the volumes of an earlier restore of the server that the portal did not see end. While it
// cannot, what the server's disks hold is not known, and nothing may be done to them by name.
func (h *Handler) settleVolumeRestore(ctx context.Context, ps *pve.Service, server *cloud.CloudResource) error {
	scoped := *ps
	scoped.RestoreEgress = RestoreServerEgress(h.cloud.DB(), ps)
	scoped.RestoreAddress = func(ctx context.Context, vm *pve.ClusterResource) error { return h.restoreServerAddress(ctx, ps, vm) }
	err := scoped.SettleVolumeRestore(ctx, h.cloud, server)
	if err == nil {
		if err := ps.PlaceVolumes(ctx, server.ProjectID, server.ExternalID); err != nil {
			return pveVolumeErr(err)
		}
		return nil
	}
	slog.Error("volume rows: a restore is not settled, see docs/vm-inventory-safety.md", "project", server.ProjectID, "server", server.ExternalID, "err", err)
	return volumeRestoreHold(err)
}

// RestoreServerAddress is pve.Service.RestoreAddress for the sync, which has to take the server's admission.
func (h *Handler) RestoreServerAddress(ctx context.Context, ps *pve.Service, vm *pve.ClusterResource) error {
	row, err := h.restoredServer(ctx, ps, vm)
	if err != nil {
		return err
	}
	work, release, err := h.admitRebuildWait(ctx, 0, row.ProjectID, ps.ServiceID, row.ExternalID)
	if err != nil {
		return err
	}
	defer release()
	return h.restoreServerAddress(work, ps, vm)
}

func (h *Handler) restoredServer(ctx context.Context, ps *pve.Service, vm *pve.ClusterResource) (*cloud.CloudResource, error) {
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, ps.ServiceID, strconv.Itoa(vm.VMID))
	if err == nil && (row == nil || row.Type != cloud.TypeServer) {
		err = fmt.Errorf("restore: server %d has no row", vm.VMID)
	}
	return row, err
}

// restoreServerAddress holds the addresses that a restore gave a server against the allocations: another server can have them
// since the backup. A private one that another server has is pve.ErrAddressTaken. A public one that is not the server's goes,
// with its card. An allocation that the server has stays, and the next attach gives it that address. The caller holds the
// server.
func (h *Handler) restoreServerAddress(ctx context.Context, ps *pve.Service, vm *pve.ClusterResource) error {
	if h.publicIPs == nil {
		return nil
	}
	cfg, err := ps.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	private, public := pve.StaticAddress(cfg, privateNIC), pve.StaticAddress(cfg, publicNIC)
	if private.IP == "" && public.IP == "" {
		return nil
	}
	row, err := h.restoredServer(ctx, ps, vm)
	if err != nil {
		return err
	}
	route := map[string]string{} // net0 with the default route
	if private.IP != "" {
		gateway, err := h.restoredPrivateAddress(ctx, ps, row, private)
		if err != nil {
			return err
		}
		if gateway != "" && !pve.HasTag(vm.Tags, pve.TagGateway) {
			route["ipconfig0"] = fmt.Sprintf("ip=%s/%d,gw=%s", private.IP, private.Prefix, gateway)
		}
	}
	if public.IP == "" {
		return nil
	}
	es, err := h.esSvc.Get(ctx, ps.ServiceID)
	if err != nil {
		return err
	}
	// ipconfig1 goes last: without its card it says that an earlier run did not get to the end.
	if cfg.Str(publicNIC) != "" {
		if keep, err := h.restoredPublicAddress(ctx, es, row, public); err != nil || keep {
			return err
		}
		slog.Warn("restore: the backup names a public address that the server does not have any more, its public card is taken off", "project", row.ProjectID, "server", row.ExternalID)
	}
	if err := ps.SetIPFilter(ctx, vm.Node, vm.VMID, publicNIC, nil); err != nil {
		return err
	}
	if err := ps.SetLiveConfig(ctx, vm.Node, vm.VMID, route, publicNIC); err != nil {
		return err
	}
	if pve.MediaServerID(cfg.Str("tags")) == "" {
		if _, err := h.pveSyncNetworkSeed(ctx, ps, es, row.ProjectID, row.ExternalID, vm.Node, ""); err != nil {
			return err
		}
	}
	return ps.SetLiveConfig(ctx, vm.Node, vm.VMID, nil, "ipconfig1")
}

// restoredPrivateAddress makes sure that the private address of a restored server is allocated to it, and answers the gateway
// of its network. "" = the platform assigns no addresses there.
func (h *Handler) restoredPrivateAddress(ctx context.Context, ps *pve.Service, row *cloud.CloudResource, a pve.GuestAddress) (string, error) {
	networks, err := h.cloud.FindByServiceProjectAndType(ctx, ps.ServiceID, row.ProjectID, cloud.TypeNetwork)
	if err != nil || !slices.ContainsFunc(networks, func(n cloud.CloudResource) bool { return n.ExternalID == a.Network }) {
		return "", err
	}
	_, gateway, _, _, static, err := ps.VnetStaticPoolFor(ctx, a.Network, a.IP)
	if err != nil || !static {
		return "", err
	}
	_, holder, err := h.publicIPs.Claim(ctx, PublicIP{ServiceID: ps.ServiceID, NetworkID: a.Network, IP: a.IP, Prefix: a.Prefix,
		ProjectID: row.ProjectID, ServerID: row.ExternalID, NIC: privateNIC}, func(context.Context) (bool, error) { return true, nil })
	if err == nil && holder != nil {
		err = pve.ErrAddressTaken
	}
	return gateway, err
}

// restoredPublicAddress reports whether a restored server may keep the public address a: it is allocated to it, or the
// platform neither gives it out nor has it on record, as one that an operator set by hand.
func (h *Handler) restoredPublicAddress(ctx context.Context, es *externalservice.ExternalService, row *cloud.CloudResource, a pve.GuestAddress) (bool, error) {
	held, err := h.publicIPs.find(ctx, pgdoc.M{"serviceId": es.ID, "ip": a.IP})
	if err != nil {
		return false, err
	}
	taken := false
	for _, p := range held {
		if p.NetworkID == a.Network && p.ServerID == row.ExternalID && p.ProjectID == row.ProjectID && p.NIC == publicNIC && (p.RowID == "" || p.RowID == row.ID) {
			return true, nil
		}
		taken = taken || p.NetworkID == a.Network || onTheInternet(a.IP)
	}
	return !taken && !slices.ContainsFunc(es.PVENetworkConfig().PublicNetworks, func(n externalservice.PVEPublicNetwork) bool {
		return n.ID == a.Network && n.Offers(a.IP)
	}), nil
}

func volumeRestoreHold(cause error) error {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, "A backup was restored on this server, and the portal does not know yet which disk holds which volume. "+
		"The volumes cannot be changed until it does. Try again in a few minutes, or ask your operator").WithCause(cause)
}

// volumeHeldByRestore refuses to act on a volume whose disk is not known since a restore of its server, and on one that
// got another disk name after the request read its row: the old name can be another volume's by now. A move of the server
// to another node gives disks other names too (pve.Service.PlaceVolumes).
func (h *Handler) volumeHeldByRestore(ctx context.Context, ps *pve.Service, cr *cloud.CloudResource) error {
	cur, err := h.cloud.FindByID(ctx, cr.ID)
	if err != nil {
		return err
	}
	if cur != nil && cur.RestoringSince != nil {
		vol, _ := cur.Data["volume"].(map[string]any)
		server, err := h.cloud.FindByServiceIDAndExternalID(ctx, cur.ServiceID, strconv.Itoa(intAny(vol["vmid"])))
		if err != nil {
			return err
		}
		if server == nil || server.Type != cloud.TypeServer || server.ProjectID != cur.ProjectID {
			return volumeRestoreHold(nil)
		}
		if err := h.settleVolumeRestore(ctx, ps, server); err != nil {
			return err
		}
		if cur, err = h.cloud.FindByID(ctx, cr.ID); err != nil {
			return err
		}
		if cur != nil && cur.RestoringSince != nil {
			return volumeRestoreHold(nil)
		}
	} else if cur != nil && pve.CSIClusterOf(cur.Data) == "" {
		vol, _ := cur.Data["volume"].(map[string]any)
		if err := ps.PlaceVolumes(ctx, cur.ProjectID, strconv.Itoa(intAny(vol["vmid"]))); err != nil {
			return pveVolumeErr(err)
		}
		if cur, err = h.cloud.FindByID(ctx, cr.ID); err != nil {
			return err
		}
	}
	if cur == nil || cur.ExternalID != cr.ExternalID {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "The server of this volume was restored from a backup or moved meanwhile. Refresh the volumes and try again")
	}
	*cr = *cur
	return nil
}

// enforcePVEGPURestore gates the GPUs a restore of the server serverExtID would bring back. It counts them like the sync
// (pve.GPUCounts), since that is what the VM would hold; devices the server has now are its own and count once, and what an
// earlier restore of it holds is what this one brings back. The project's GPU quota is locked until unlock, never nil, is
// called: once the hold that the next check counts is there.
func (h *Handler) enforcePVEGPURestore(ctx context.Context, proj *Project, es *externalservice.ExternalService, serverExtID string, cur, archive pve.VMConfig) (unlock func(), err error) {
	return h.checkRestoreGPUWork(&ctx, proj, es, serverExtID, cur, archive)
}

// Propagate lease loss to the restore hold write as well as the usage read.
func (h *Handler) checkRestoreGPUWork(work *context.Context, proj *Project, es *externalservice.ExternalService, serverExtID string, cur, archive pve.VMConfig) (unlock func(), err error) {
	ctx := *work
	unlock = func() {}
	have := pve.GPUCounts(cur, es.PVEGPUAliasOf)
	var usage map[string]int
	for alias, n := range pve.GPUCounts(archive, es.PVEGPUAliasOf) {
		more := n - have[alias]
		model := cloud.NormalizeGPUAlias(alias)
		limit, limited := gpuLimitFor(pveQuotaLimits(proj, es), model)
		if more <= 0 || !limited {
			continue
		}
		if usage == nil {
			locked, free, herr := h.gpuQuotaWork(ctx, proj.ID)
			if herr != nil {
				return unlock, herr
			}
			unlock = free
			ctx = locked
			*work = locked
			if usage, _, err = h.gpusUsed(ctx, proj.ID, gpuHoldID(es.ID, serverExtID, "")); err != nil {
				return unlock, errQuotaUsageUnavailable().WithCause(err)
			}
		}
		if usage[model]+more > limit {
			return unlock, errGPUQuota(model, usage[model], more, limit)
		}
	}
	return unlock, nil
}
