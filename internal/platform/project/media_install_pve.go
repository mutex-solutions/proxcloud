package project

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func parseMediaInstall(data map[string]any) (*pve.MediaInstall, *httpx.HTTPError) {
	if _, requested := data["source"]; !requested {
		return nil, nil
	}
	for _, key := range []string{"imageId", "import", "adminPass", "adminUser", "keyName", "userData", "metadata", "password", "sshKeys"} {
		if _, set := data[key]; set {
			return nil, httpx.BadRequest("An ISO installation cannot include an image, import or cloud-init settings")
		}
	}
	src, _ := data["source"].(map[string]any)
	hw, _ := data["hardware"].(map[string]any)
	bad := httpx.BadRequest("Choose ISO media by ID, a supported hardware profile and a positive rootVolume.sizeGiB")
	profile := strAny(hw["profile"])
	if src["type"] != "media" || strAny(src["mediaId"]) == "" || !slices.Contains([]string{pve.MediaBIOS, pve.MediaUEFI, pve.MediaWindows}, profile) {
		return nil, bad
	}
	m := &pve.MediaInstall{Profile: profile, Compatible: profile == pve.MediaWindows, Discs: []pve.InstallDisc{{ID: strAny(src["mediaId"])}}}
	if v, ok := src["driversMediaId"]; ok {
		if strAny(v) == "" || v == src["mediaId"] {
			return nil, bad
		}
		m.Discs = append(m.Discs, pve.InstallDisc{ID: strAny(v)})
	}
	if len(src) != len(m.Discs)+1 {
		return nil, bad
	}
	if v, set := hw["compatible"]; set {
		var ok bool
		if m.Compatible, ok = v.(bool); !ok || len(hw) != 2 {
			return nil, bad
		}
	} else if len(hw) != 1 {
		return nil, bad
	}
	rv, _ := data["rootVolume"].(map[string]any)
	size := intAny(rv["sizeGiB"])
	if size <= 0 || int64(size) > math.MaxInt64>>30 {
		return nil, bad
	}
	if f, ok := rv["sizeGiB"].(float64); ok && float64(size) != f {
		return nil, bad
	}
	if _, err := m.DiskDemand(size); err != nil {
		return nil, bad
	}
	if profile == pve.MediaWindows {
		if size < 64 {
			return nil, httpx.BadRequest("The Windows 11 profile needs a boot disk of at least 64 GiB")
		}
		if !m.Compatible && len(m.Discs) != 2 {
			return nil, httpx.BadRequest("Choose a separate drivers ISO for Windows on VirtIO SCSI")
		}
	}
	return m, nil
}

func installHoldOK(r PVEReservation, plan pveServerPlan, service, project string, now time.Time) bool {
	req := plan.Req
	disk, err := req.Install.DiskDemand(req.Spec.DiskGb)
	return err == nil && r.ID != "" && r.ID == plan.ReservationID && r.ServiceID == service && r.ProjectID == project && r.Node == req.TargetNode && r.VMID == 0 && r.Servers == 1 && r.DiskGb == disk && r.VCPUs == req.Spec.VCPUs && r.RAMMb == req.Spec.RAMMb && r.ExpiresAt.After(now)
}

func installPlacement(profile externalservice.PVEStorageProfile, caps map[string]pve.StorageCapability, nodes map[string]bool) (pvePlan, *httpx.HTTPError) {
	pl := pvePlan{allowed: map[string]bool{}, storage: profile.Placement(caps)}
	if profile.BootDisk() {
		for node := range pl.storage {
			if nodes[node] && profile.StorageFor(node) != "" {
				pl.allowed[node] = true
			}
		}
	}
	if len(pl.allowed) == 0 {
		return pl, mediaConflict("Choose a boot disk storage profile available on a qualified ISO node")
	}
	return pl, nil
}

// This only advertises a provider capability. Planning and each job run
// independently re-check the selected files, node and project membership.
func (h *Handler) mediaInstallHardware(ctx context.Context, es *externalservice.ExternalService) []pve.MediaHardware {
	if es == nil || es.IsDisabled() || !es.Offered("compute") || !es.Offered(externalservice.OfferServerMedia) || h.pveFor == nil || h.mediaRepo == nil || h.serverJobs == nil || h.pveReservations == nil || h.pveFlavors == nil || h.sdnLock == nil {
		return nil
	}
	store, err := es.PVEMediaStore()
	if err != nil {
		return nil
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil || ps.Media == nil || ps.MediaOpen == nil || !ps.MediaOpen(ctx) || ps.MediaStore != store || ps.C.MediaStoreProblem(ctx, store) != "" {
		return nil
	}
	checks, err := ps.C.MediaNodes(ctx, store)
	if err != nil {
		return nil
	}
	nodes := map[string]bool{}
	for _, n := range checks {
		if n.Node != "" && n.Problem == "" {
			nodes[n.Node] = true
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	caps, err := ps.C.DetectStorage(ctx)
	if err != nil {
		return nil
	}
	return ps.InstallHardware(checks, installBootNodes(es, caps, nodes))
}

// installBootNodes are those of nodes where a storage profile can hold a boot disk.
func installBootNodes(es *externalservice.ExternalService, caps map[string]pve.StorageCapability, nodes map[string]bool) map[string]bool {
	boot := map[string]bool{}
	for _, profile := range es.PVEStorageProfiles() {
		if pl, err := installPlacement(profile, caps, nodes); err == nil {
			for node := range pl.allowed {
				boot[node] = true
			}
		}
	}
	return boot
}

// Take both disc locks in the same order at admission and at job checkpoints.
func installDiscs(m *pve.MediaInstall) []pve.InstallDisc {
	discs := slices.Clone(m.Discs)
	if len(discs) == 2 && discs[0].ID > discs[1].ID {
		discs[0], discs[1] = discs[1], discs[0]
	}
	return discs
}

func (h *Handler) claimInstall(ctx context.Context, service string, m *pve.MediaInstall, add bool) error {
	for _, d := range installDiscs(m) {
		if err := h.mediaRepo.Claim(ctx, service, d.Owner, d.ID, m.ServerID, add); err != nil && (add || !errors.Is(err, media.ErrNotFound)) {
			return err
		}
	}
	return nil
}

// stampReservedMediaEject adds the detach action for an unconfirmed attach, even with the offer closed.
// It is a detail-only projection; do not persist claims with the cached VM data.
func (h *Handler) stampReservedMediaEject(ctx context.Context, cr *cloud.CloudResource, vm *pve.ClusterResource) {
	srv, _ := cr.Data["server"].(map[string]any)
	if srv == nil || srv["mediaAttached"] == true {
		return
	}
	caps, _ := srv["capabilities"].(map[string]any)
	delete(caps, "ejectMedia") // an older cached row can report it without media
	if h.mediaRepo == nil || vm == nil {
		return
	}
	held, err := h.mediaRepo.ServerHasClaim(ctx, cr.ServiceID, cr.ProjectID, cr.ID)
	if err != nil || !held {
		return
	}
	if caps == nil {
		caps = map[string]any{}
		srv["capabilities"] = caps
	}
	caps["ejectMedia"] = pve.MediaEjectCapability(*vm)
}

func needsMediaAdmission(es *externalservice.ExternalService, cr *cloud.CloudResource, action string) bool {
	srv, _ := cr.Data["server"].(map[string]any)
	switch action {
	case "START", "REBOOT", "SOFTREBOOT", "REBOOT_SOFT", "HARDREBOOT", "REBOOT_HARD":
		return es.PVEMediaSettings().Storage != "" || srv["mediaAttached"] == true
	}
	return false
}

func parseMediaChange(action, server string, data map[string]any) (pve.MediaChange, *httpx.HTTPError) {
	change := pve.MediaChange{Action: action, ServerID: server}
	switch action {
	case "ATTACH_MEDIA":
		change.Slot, change.MediaID = strAny(data["slot"]), strAny(data["mediaId"])
		if len(data) != 2 || change.MediaID == "" || change.Slot != "sata4" && change.Slot != "sata5" {
			return change, httpx.BadRequest("Provide mediaId and slot sata4 or sata5")
		}
	case "SET_GUEST_AGENT":
		var ok bool
		if change.Installed, ok = data["installed"].(bool); !ok || len(data) != 1 {
			return change, httpx.BadRequest("Provide installed as true or false")
		}
	default:
		if len(data) != 0 {
			return change, httpx.BadRequest("This action takes no parameters")
		}
	}
	return change, nil
}

// After the pool is gone, refuse to drop a claim belonging to a still-live
// create. Admission takes the project row lock, so teardown closes it first.
func (h *Handler) releaseProjectDiscs(ctx context.Context, service, project string) error {
	if h.mediaRepo == nil {
		return nil
	}
	if h.serverBuilds != nil {
		var builds []pveServerBuild
		if err := h.serverBuilds.Find(ctx, pgdoc.M{"serviceId": service, "projectId": project}, &builds); err != nil {
			return err
		}
		for _, b := range builds {
			if b.Plan.Req.Install != nil {
				return mediaConflict("An ISO installation is still being reconciled")
			}
		}
	}
	servers, err := h.cloud.FindByServiceProjectAndType(ctx, service, project, cloud.TypeServer)
	if err != nil {
		return err
	}
	for _, server := range servers {
		if err := h.mediaRepo.ServerGone(ctx, service, project, server.ID); err != nil {
			return err
		}
	}
	return nil
}
