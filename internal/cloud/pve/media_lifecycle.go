package pve

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

const mediaAgentTag = "pc-guest-agent"
const rescuePrefix = "pc-rescue-"

var customerVolume = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*:iso/pc-([0-9a-f]{24})-1\.iso$`)

func mediaHolder(tags string) string {
	if id := MediaServerID(tags); id != "" {
		return id
	}
	return TagValue(tags, rescuePrefix)
}

func mediaServerData(server map[string]any, r ClusterResource) {
	attached := HasTag(r.Tags, mediaAttachedTag)
	installed := MediaServerID(r.Tags) != ""
	if !installed && !attached {
		return
	}
	if installed {
		server["source"] = map[string]any{"type": "media", "profile": mediaHardwareOf(r.Tags).Profile, "compatible": MediaNIC(r.Tags) == "e1000", "attached": attached}
		if !hasGuestAddresses(server["addresses"].(map[string]any)) {
			server["addressMode"] = "reserved"
		}
	}
	server["mediaAttached"] = attached
	capability := func(available bool, reason string) map[string]any {
		if available {
			return map[string]any{"available": true}
		}
		return map[string]any{"available": false, "reason": reason}
	}
	eject := capability(!attached, "Eject the installation media first")
	image := eject
	if installed && MediaStateGiB(mediaHardwareOf(r.Tags).Profile) > 0 {
		image = capability(false, "An ISO server with firmware state cannot be made into a template")
	}
	rebuild := capability(!attached, "Eject the installation media first")
	if installed {
		rebuild = capability(false, "Use installation media to reinstall this server")
	}
	capabilities := map[string]any{
		"resetPassword": capability(!installed || HasTag(r.Tags, mediaAgentTag), "Install and enable the guest agent or use the console"),
		"rebuild":       rebuild,
		"protect":       eject, "migrate": eject, "createImage": image, // StampMedia: also with an ISO on shared storage
	}
	if attached {
		capabilities["ejectMedia"] = MediaEjectCapability(r)
	}
	server["capabilities"] = capabilities
}

// MediaEjectCapability reports whether the VM can eject an attached or reserved disc.
func MediaEjectCapability(r ClusterResource) map[string]any {
	if r.Status == "stopped" && r.Lock == "" {
		return map[string]any{"available": true}
	}
	return map[string]any{"available": false, "reason": "Stop the server and wait for its tasks before ejecting installation media"}
}

func hasGuestAddresses(addresses map[string]any) bool {
	for _, group := range addresses {
		rows, _ := group.([]any)
		for _, entry := range rows {
			row, _ := entry.(map[string]any)
			if row["source"] == "guest" {
				return true
			}
		}
	}
	return false
}

// A slot is never identified by its number alone. An ambiguous reference or
// a customer volume in a different slot blocks boot, but is never rewritten.
func customerSlots(cfg VMConfig) (map[string]string, error) {
	refs := map[string]string{}
	for slot := range cfg {
		if _, ok := diskSlotPrefix(slot); !ok {
			continue
		}
		raw := cfg.Str(slot)
		for field := range strings.SplitSeq(raw, ",") {
			vol := strings.TrimPrefix(field, "file=")
			match := customerVolume.FindStringSubmatch(vol)
			if match == nil {
				continue
			}
			if slot != "sata4" && slot != "sata5" || seedCDVolume(raw) != vol {
				return nil, conflictf("The customer ISO configuration is ambiguous; ask the operator to check it")
			}
			refs[slot] = match[1]
		}
	}
	return refs, nil
}

func refuseAttachedMedia(cfg VMConfig) error {
	refs, err := customerSlots(cfg)
	if err != nil {
		return err
	}
	if len(refs) != 0 || HasTag(cfg.Str("tags"), mediaAttachedTag) {
		return conflictf("Eject the installation media first")
	}
	return nil
}

func (s *Service) mediaProtected(ctx context.Context, vm *ClusterResource, cfg VMConfig) (bool, error) {
	if HasTag(vm.Tags, tagProtected) || HasTag(cfg.Str("tags"), tagProtected) {
		return true, nil
	}
	ha, err := s.C.ListHAResources(ctx)
	if err != nil || ha == nil {
		return false, conflictf("Could not verify server protection")
	}
	for _, r := range ha {
		if r.SID == "" {
			return false, conflictf("Could not verify server protection")
		}
		if r.SID == "vm:"+strconv.Itoa(vm.VMID) {
			return true, nil
		}
	}
	jobs, err := s.C.ListReplicationJobs(ctx)
	if err != nil || knownReplicationJobs(jobs) != nil {
		return false, conflictf("Could not verify server replication")
	}
	return slices.ContainsFunc(jobs, func(j ReplicationJob) bool { return j.Guest == vm.VMID }), nil
}

// Compare current and pending before and after every write. Include the
// configuration digest in the write itself; a stale VMID is never authority.
func (s *Service) mediaConfig(ctx context.Context, vm *ClusterResource) (VMConfig, error) {
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil || cfg.Str("digest") == "" || vmConfigUUID(cfg) == "" || cfg.Str("lock") != "" || !HasTag(cfg.Str("tags"), TagManaged) || cfg.Int("template") != 0 {
		return nil, conflictf("Could not verify the current server configuration")
	}
	if err := sameVM(ctx, vm, cfg); err != nil {
		return nil, err
	}
	next, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if !sameInstallFirmware(cfg, next) {
		return nil, conflictf("The server has pending firmware changes")
	}
	if err != nil || next.Str("digest") != cfg.Str("digest") || vmConfigUUID(next) != vmConfigUUID(cfg) || next.Str("lock") != "" || next.Str("tags") != cfg.Str("tags") || next.Str("boot") != cfg.Str("boot") || next.Str("sata4") != cfg.Str("sata4") || next.Str("sata5") != cfg.Str("sata5") || refuseAppliance(vm) != nil || IsWorkerVM(cfg.Str("tags")) || LBOfTags(cfg.Str("tags")) != "" || IsBuildName(cfg.Str("name")) {
		return nil, conflictf("The server is busy or has pending configuration changes")
	}
	return cfg, nil
}

type MediaChange struct {
	Action, ServerID, MediaID, Slot string
	ExpectedUUID                    string
	Installed                       bool
}

// ChangeMedia uses the same per-VM admission lock as rollback, restore,
// protection and delete. No hot eject or automatic disk-first boot until S8/S3.
func (s *Service) ChangeMedia(ctx context.Context, project, external string, change MediaChange) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	vm, err := s.resolveOwned(ctx, project, external)
	if err != nil {
		return err
	}
	if vm.Status != "stopped" || vm.NodeDown || vm.StatusErr != nil || vm.Lock != "" {
		return conflictf("Stop the server before changing installation media or the guest agent")
	}
	if busy, err := s.rebuildTaskActive(ctx, vm.Node, vm.VMID); err != nil || busy {
		return conflictf("The server has an active or unverified task")
	}
	cfg, err := s.mediaConfig(ctx, vm)
	if err != nil {
		return err
	}
	holder := mediaHolder(cfg.Str("tags"))
	if holder != "" && holder != change.ServerID ||
		change.ExpectedUUID != "" && vmConfigUUID(cfg) != change.ExpectedUUID ||
		holder == "" && change.ExpectedUUID == "" {
		return conflictf("The server identity changed; reload the page")
	}
	return s.reconcileMedia(ctx, project, vm, cfg, change)
}

// beforeMediaStart is also called after a successful rollback or restore of
// a stopped VM. A later ordinary START retries an interrupted reconciliation.
func (s *Service) beforeMediaStart(ctx context.Context, project string, vm *ClusterResource, recovery bool) error {
	checkMedia := mediaHolder(vm.Tags) != "" || s.Media != nil && (s.MediaStore != "" || recovery)
	if !checkMedia && !HasTag(vm.Tags, TagGateway) {
		return nil
	}
	current, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil || len(current) == 0 {
		if HasTag(vm.Tags, TagGateway) {
			return gatewayStartError(ctx, err)
		}
		return conflictf("Could not verify the server configuration before boot")
	}
	if err := s.beforeGatewayStart(ctx, vm, current, recovery); err != nil || !checkMedia {
		return err
	}
	refs, err := customerSlots(current)
	if err != nil {
		return err
	}
	tags := current.Str("tags")
	if mediaStateOf(current) > 0 || MediaStateGiB(mediaHardwareOf(vm.Tags).Profile) > 0 {
		if !(recovery && vm.Tags == "") && (mediaHardwareOf(tags) != mediaHardwareOf(vm.Tags) || mediaHolder(tags) != mediaHolder(vm.Tags)) {
			return conflictf("The server firmware profile changed")
		}
		cfg, err := s.mediaConfig(ctx, vm)
		if err != nil {
			return err
		}
		if err := s.verifyInstalledState(ctx, vm.Node, vm.VMID, cfg); err != nil {
			return err
		}
	}
	if len(refs) == 0 && !HasTag(tags, mediaAttachedTag) && !HasTag(vm.Tags, mediaAttachedTag) && (!recovery || mediaHolder(vm.Tags) == "") {
		return nil
	}
	if !recovery && len(refs) == 0 && HasTag(tags, mediaAttachedTag) {
		return conflictf("The installation slots are inconsistent; verify the media before boot")
	}
	cfg, err := s.mediaConfig(ctx, vm)
	if err != nil {
		return err
	}
	holder := mediaHolder(cfg.Str("tags"))
	if old := mediaHolder(vm.Tags); old != "" {
		if holder != "" && old != holder {
			return conflictf("The restored server identity does not match")
		}
		holder = old
	}
	change := MediaChange{ServerID: holder}
	if recovery {
		change.Action = "recover"
	}
	return s.reconcileMedia(ctx, project, vm, cfg, change)
}

func (s *Service) reconcileMedia(ctx context.Context, project string, vm *ClusterResource, cfg VMConfig, change MediaChange) error {
	if s.Media == nil || !mediaID.MatchString(change.ServerID) {
		return conflictf("Cannot verify the ISO claim owner")
	}
	refs, err := customerSlots(cfg)
	if err != nil {
		return err
	}
	tags := cfg.Str("tags")
	params := map[string]string{}
	disk := bootSlot(cfg)
	if disk == "" {
		return conflictf("This server has no verified boot disk")
	}
	if change.Action == "SET_GUEST_AGENT" {
		if MediaServerID(tags) == "" {
			return conflictf("Guest agent configuration is only available on ISO-installed servers")
		}
		params["agent"] = "0"
		tags = removeTag(tags, mediaAgentTag)
		if change.Installed {
			params["agent"] = "1"
			tags = addTag(tags, mediaAgentTag)
		}
	}
	if change.Action == "ATTACH_MEDIA" {
		if change.Slot != "sata4" && change.Slot != "sata5" || cfg.Str(change.Slot) != "" && cfg.Str(change.Slot) != "none,media=cdrom" || !mediaID.MatchString(change.MediaID) || refs["sata4"] == change.MediaID || refs["sata5"] == change.MediaID {
			return conflictf("Choose an empty installation slot and a different medium")
		}
		refs[change.Slot] = change.MediaID
		if mediaHolder(tags) == "" {
			tags = addTag(tags, rescuePrefix+change.ServerID)
		}
	}
	if change.Action == "BOOT_FROM_MEDIA" && refs["sata4"] == "" {
		return conflictf("Attach an installer first")
	}
	if change.Action == "EJECT_MEDIA" && mediaHolder(tags) == "" {
		if len(refs) != 0 || HasTag(tags, mediaAttachedTag) {
			return conflictf("The installation media of this server could not be verified; ask the operator to check it")
		}
		// An attach writes the holder tag with the disc. Without both it never landed, and only its claim is left.
		return s.Media.Ejected(ctx, s.ServiceID, project, change.ServerID)
	}
	eject := change.Action == "EJECT_MEDIA"
	if !eject && len(refs) > 0 {
		protected, err := s.mediaProtected(ctx, vm, cfg)
		if err != nil {
			return err
		}
		if protected {
			nodes, err := s.haNodes(ctx, vm)
			if err == nil {
				err = s.mediaOpensOn(ctx, project, cfg, refs, nodes)
			}
			if err != nil && change.Action != "recover" {
				return conflictf("Remove server protection before using installation media, or use an ISO on shared storage that every host this server can run on is online and qualified to open")
			}
			eject = err != nil
		}
	}
	if !eject && len(refs) > 0 {
		if s.MediaOpen == nil || !s.MediaOpen(ctx) || s.MediaStore == "" || s.C.MediaStoreProblem(ctx, s.MediaStore) != "" {
			return conflictf("ISO boot is unavailable; stop the server and eject the media")
		}
		nodes, err := s.C.MediaNodes(ctx, s.MediaStore)
		if err != nil || !slices.ContainsFunc(nodes, func(n MediaNodeCheck) bool {
			if n.Node != vm.Node || n.Problem != "" {
				return false
			}
			return s.supportsMedia(n, mediaBootHardware(cfg))
		}) {
			if change.Action != "recover" {
				return conflictf("This node is not qualified for ISO boot; eject the media first")
			}
			// A known local disc on another node cannot be recovered. Unknown
			// qualification or an unreachable site must never authorize a boot.
			if err != nil || !slices.ContainsFunc(nodes, func(n MediaNodeCheck) bool {
				return n.Node == vm.Node && n.StoreInactive
			}) {
				return conflictf("Cannot qualify the recovery node for ISO media")
			}
			eject = true
		}
	}
	var keep, drop []string
	var attachOwner string
	for _, slot := range []string{"sata4", "sata5"} {
		id := refs[slot]
		if id == "" {
			continue
		}
		adding := change.Action == "ATTACH_MEDIA" && slot == change.Slot
		if !adding && (s.MediaStore == "" || !strings.HasPrefix(seedCDVolume(cfg.Str(slot)), s.MediaStore+":iso/")) {
			return conflictf("The configured ISO store changed; ask the operator to verify the disc")
		}
		if eject && change.Action != "EJECT_MEDIA" {
			// An automatic recovery decision must not remove a legacy
			// catalog disc just because the release matrix no longer admits it.
			if _, err := s.mediaRow(ctx, project, id); errors.Is(err, media.ErrCatalogUnverified) {
				return conflictf("Catalog media needs manual review; no installation disc was detached")
			} else if err != nil && !errors.Is(err, media.ErrNotFound) && !errors.Is(err, media.ErrState) {
				return err
			}
		}
		if !eject {
			r, err := s.mediaRow(ctx, project, id)
			if errors.Is(err, media.ErrCatalogUnverified) {
				// An ordinary boot/recovery can keep an exact, already claimed
				// disc without granting a new claim or writing its slot. A stale
				// or unclaimed reference needs a manual decision, not auto-eject.
				if !adding && (change.Action == "" || change.Action == "recover") && s.mediaRowBinding(r) == nil &&
					r.Volume == seedCDVolume(cfg.Str(slot)) && slices.Contains(r.UsedBy, change.ServerID) {
					if present, err := s.mediaPresent(ctx, vm.Node, r); err == nil && present {
						keep = append(keep, id)
						continue
					}
				}
				return conflictf("The selected catalog ISO is unavailable; existing media requires manual review")
			}
			if err != nil && !errors.Is(err, media.ErrNotFound) && !errors.Is(err, media.ErrState) {
				return err
			}
			present := false
			if err == nil && (adding || r.Volume == seedCDVolume(cfg.Str(slot))) {
				present, err = s.mediaPresent(ctx, vm.Node, r)
				if err != nil {
					return conflictf("Could not verify the installation media")
				}
			}
			if present {
				if adding {
					attachOwner = r.ProjectID
					params[slot] = r.Volume + ",media=cdrom"
				} else if err := s.Media.Claim(ctx, s.ServiceID, r.ProjectID, id, change.ServerID, true); err != nil {
					return conflictf("The ISO is no longer ready")
				}
				keep = append(keep, id)
				continue
			}
			if change.Action != "recover" && change.Action != "" {
				return conflictf("The selected ISO is unavailable")
			}
		}
		drop = append(drop, slot)
	}
	if len(drop) > 0 || eject {
		params["boot"] = "order=" + disk
	}
	if !eject && HasTag(tags, mediaWindowsTag) && !HasTag(tags, mediaCompatibleTag) && (change.Action == "BOOT_FROM_MEDIA" || strings.HasPrefix(cfg.Str("boot"), "order=sata4;") && len(drop) == 0) && refs["sata5"] == "" {
		return conflictf("Attach a drivers ISO before booting the Windows installer with VirtIO SCSI")
	}
	if change.Action == "BOOT_FROM_MEDIA" {
		params["boot"] = "order=sata4;" + disk
	}
	if len(keep) > 0 {
		tags = addTag(tags, mediaAttachedTag)
	} else {
		tags = removeTag(tags, mediaAttachedTag)
	}
	if tags != cfg.Str("tags") {
		params["tags"] = tags
	}
	var nonce string
	if len(params) > 0 || len(drop) > 0 {
		st, err := s.C.GetVMStatus(ctx, vm.Node, vm.VMID)
		if err != nil || st.Status != "stopped" || st.Lock != "" {
			return conflictf("Stop the server before repairing installation media")
		}
		params["digest"] = cfg.Str("digest")
		if change.Action == "ATTACH_MEDIA" {
			nonce = uuid.NewString()
			if err := s.Media.AttachIntent(ctx, s.ServiceID, attachOwner, change.MediaID, change.ServerID, nonce, true); err != nil {
				return conflictf("An ISO attachment could not be recorded or is still unresolved; eject the installation media, then try again")
			}
		}
		up, err := s.C.SetVMConfig(ctx, vm.Node, vm.VMID, params, drop...)
		if nonce != "" && holderRefused(err) && s.Media.AttachIntent(ctx, s.ServiceID, attachOwner, change.MediaID, change.ServerID, nonce, false) == nil &&
			s.Media.Claim(ctx, s.ServiceID, attachOwner, change.MediaID, change.ServerID, false) == nil {
			return conflictf("Proxmox refused to attach the ISO; nothing was changed")
		}
		if err != nil || up == "" || s.C.WaitTask(ctx, up) != nil {
			return conflictf("The ISO change is unconfirmed; the media remains reserved until you eject it")
		}
	}
	after, err := s.mediaConfig(ctx, vm)
	if err != nil || !sameInstallFirmware(cfg, after) || vmConfigUUID(after) != vmConfigUUID(cfg) || bootSlot(after) != disk || HasTag(after.Str("tags"), mediaAttachedTag) != (len(keep) > 0) {
		return conflictf("Could not verify the server after the ISO change")
	}
	for _, slot := range []string{"sata4", "sata5"} {
		if slices.Contains(drop, slot) {
			if after.Str(slot) != "" {
				return media.ErrState
			}
			continue
		}
		if value, ok := params[slot]; ok {
			if seedCDVolume(after.Str(slot)) != seedCDVolume(value) {
				return media.ErrState
			}
		} else if after.Str(slot) != cfg.Str(slot) {
			return media.ErrState
		}
	}
	if boot := params["boot"]; boot != "" && after.Str("boot") != boot {
		return media.ErrState
	}
	if agent, ok := params["agent"]; ok && (after.Str("agent") != agent || HasTag(after.Str("tags"), mediaAgentTag) != change.Installed) {
		return media.ErrState
	}
	if nonce != "" {
		if mediaHolder(after.Str("tags")) != change.ServerID {
			return media.ErrState
		}
		return s.Media.AttachIntent(ctx, s.ServiceID, attachOwner, change.MediaID, change.ServerID, nonce, false)
	}
	if change.Action == "EJECT_MEDIA" {
		return s.Media.Ejected(ctx, s.ServiceID, project, change.ServerID)
	}
	if change.Action == "recover" || eject || len(drop) != 0 {
		if err := s.Media.ReleaseExcept(ctx, s.ServiceID, project, change.ServerID, keep); err != nil {
			return conflictf("An ISO is still reserved for this server; eject the installation media, then try again")
		}
	}
	return nil
}

// HoldServer takes the admission lock that customer actions on a server and its migration run under, across replicas.
// The work ends with the release or with the lock. It is not re-entrant: nothing inside such an action may call it.
// A queued rebuild works outside it and has a row of its own.
func (s *Service) HoldServer(ctx context.Context, vmid int, wait time.Duration) (work context.Context, release func(), held bool, err error) {
	if s.FirewallLock == nil {
		return nil, nil, false, conflictf("Server admission is unavailable")
	}
	return s.FirewallLock(ctx, "pve-rebuild-admission/"+s.ServiceID+"/"+strconv.Itoa(vmid), time.Minute, wait)
}

// Migration is an admin operation, outside the project HTTP action handler.
// Join its renewable admission lock rather than using a second lock namespace.
func (s *Service) migrationAdmission(ctx context.Context, vmid int) (context.Context, func(), error) {
	if s.Media == nil {
		return ctx, func() {}, nil
	}
	work, release, held, err := s.HoldServer(ctx, vmid, time.Minute)
	if s.FirewallLock == nil {
		return nil, nil, err
	}
	if err != nil || !held {
		return nil, nil, conflictf("Another server operation is in progress")
	}
	return work, release, nil
}
