package pve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

var (
	ErrRebuildUnsettled = errors.New("rebuild: waiting for a conclusive Proxmox state")
	ErrRebuildHAHold    = fmt.Errorf("%w: verify HA read and stop permissions and the VM's requested stopped state", ErrRebuildUnsettled)
	// ErrRebuildSeedFailed is Reseed giving up: no write of it to the VM is outstanding.
	ErrRebuildSeedFailed = errors.New("rebuild: seed failed before settling")
)

const rebuildBoot = "configure"

// maxRebuildStarts bounds the starts that Proxmox takes or refuses without the server running. The worker looks every
// 5 seconds and sends one on every second look, so HA has about five minutes to bring a protected server up.
const maxRebuildStarts = 30

// RebuildState is the job's on-disk journal. Pending means the call may have
// reached Proxmox, not that it did. Only a live read can advance a disk step.
type RebuildState struct {
	VMID, DonorID, OldGiB                    int
	Node, UUID, Stamp                        string
	Slot, OldDisk, OldBoot, OldImage         string
	DonorName, DonorSlot, DonorDisk, NewDisk string
	CutOff                                   bool              // the donor's clone was cut off: DonorID can still be there (CutClone)
	DonorSerial                              string            // the image's serial, restored before the first boot
	MoveDisks                                map[string]string // target slots immediately before reassign, including parked disks
	KeepStopped                              bool              // rollback could not restore the original seed
	RequireHA                                bool              // tagged or seen in HA; a missing row is not a stop
	PowerOnly                                bool              // rolling back before detach: respect the operator's disk edits
	SeedDisk, SeedVolume                     string            // verified pair; URL seeds have no CD
	// DonorNode is where the donor stayed when the server moved to another node meanwhile ("" = on Node).
	DonorNode string
	// LeftVolumes counts the donor clones that ended on a left volume (PassOver).
	LeftVolumes int
	// Starts counts the starts sent again, of the new disk and then, from 0, of the old one.
	Starts int
	// StartRefused: the last start got no task from a busy node (errNoStartTask). It is sent again when the server is off.
	StartRefused                           bool
	WasOn, Pending, OldRemoved, NewRemoved bool
	Step, Fault                            string
	Task                                   UPID
}

func (st *RebuildState) donorNode() string { return cmp.Or(st.DonorNode, st.Node) }

func rebuildJobDonor(nonce string) string { return imageBuildPrefix + "rjob-" + nonce }

// PVE reassign renames the volume but carries the drive options to the
// destination. Use 20 bytes (the serial limit) from the job nonce, not a
// guessed disk number or a task reply that may never reach us.
func (st *RebuildState) moveSerial() string {
	return st.DonorName[max(0, len(st.DonorName)-20):]
}

func driveSerial(drive string) string {
	_, rest, _ := strings.Cut(drive, ",serial=")
	serial, _, _ := strings.Cut(rest, ",")
	return serial
}

func withDriveSerial(drive, serial string) string {
	parts := strings.Split(drive, ",")
	parts = slices.DeleteFunc(parts, func(p string) bool { return strings.HasPrefix(p, "serial=") })
	if serial != "" {
		parts = append(parts, "serial="+serial)
	}
	return strings.Join(parts, ",")
}

func (st *RebuildState) movedDisk(cfg VMConfig) bool {
	disks := diskIdentity(cfg)
	drive := disks[st.Slot]
	vol := diskVol(drive)
	storage, _, _ := strings.Cut(st.DonorDisk, ":")
	name, ok := strings.CutPrefix(vol, storage+":")
	id := itoa(st.VMID)
	if st.MoveDisks == nil || !ok || !strings.HasPrefix(strings.TrimPrefix(name, id+"/"), "vm-"+id+"-") || driveSerial(drive) != st.moveSerial() {
		return false
	}
	// A serial is a drive option: reject even a marked slot if its backing
	// volume was already on the VM, or another disk changed during the move.
	for _, before := range st.MoveDisks {
		if diskVol(before) == vol || driveSerial(before) == st.moveSerial() {
			return false
		}
	}
	delete(disks, st.Slot)
	return maps.Equal(disks, st.MoveDisks)
}

// PlanRebuild does the synchronous checks without writing to Proxmox.
func (s *Service) PlanRebuild(ctx context.Context, req RebuildReq, vm *ClusterResource, nonce string) (RebuildState, error) {
	var st RebuildState
	snaps, err := s.C.ListSnapshots(ctx, vm.Node, vm.VMID)
	if err != nil {
		return st, err
	}
	for _, sn := range snaps {
		if sn.Name != "current" {
			return st, conflictf("Delete the snapshots of server %s before rebuilding it", vm.Name)
		}
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err == nil {
		err = sameVM(ctx, vm, cfg)
	}
	if err == nil && req.CardsOK != nil {
		err = req.CardsOK(ctx, vm.Node, cfg)
	}
	if err != nil {
		return st, err
	}
	if MediaServerID(cfg.Str("tags")) != "" {
		return st, conflictf("Use installation media to reinstall this server")
	}
	if err := refuseAttachedMedia(cfg); err != nil {
		return st, err
	}
	slot := bootSlot(cfg)
	if slot == "" {
		return st, noBootDisk(vm)
	}
	uuid, stamp := vmConfigUUID(cfg), CreatedStamp(cfg.Str("tags"))
	if uuid == "" && stamp == "" {
		return st, conflictf("The identity of server %s could not be verified", vm.Name)
	}
	// The server keeps its firmware. Many images with a BIOS template start with UEFI
	// too, so only the other way round is refused.
	image, err := s.C.GetVMConfig(ctx, req.TemplateNode, req.TemplateVMID)
	if err != nil {
		return st, err
	}
	if req.TemplateNode != vm.Node {
		if err := s.C.CheckCrossNodeClone(ctx, image, slotStorage(cfg.Str(slot))); err != nil {
			var refused *ConflictError
			if errors.As(err, &refused) {
				return st, conflictf("%s. Create a new server from the image instead", refused.Msg)
			}
			return st, err
		}
	}
	if image.Str("bios") == "ovmf" && cfg.Str("bios") != "ovmf" {
		return st, conflictf("This image starts with UEFI, and server %s starts with BIOS. Create a new server from the image instead", vm.Name)
	}
	st = RebuildState{
		VMID: vm.VMID, Node: vm.Node, UUID: uuid, Stamp: stamp, Step: "clone",
		Slot: slot, OldDisk: cfg.Str(slot), OldBoot: cfg.Str("boot"), OldImage: imageTagOf(cfg),
		OldGiB: BootDiskGiB(cfg), DonorName: rebuildJobDonor(nonce), WasOn: vm.PoweredOn(), RequireHA: HasTag(cfg.Str("tags"), tagProtected),
	}
	if err := s.rebuildPreflight(ctx, &st); err != nil {
		return RebuildState{}, err
	}
	return st, nil
}

// Read-only admission, repeated before the first clone in case the site changed after queuing.
func (s *Service) rebuildPreflight(ctx context.Context, st *RebuildState) error {
	managed, _, err := s.rebuildHARequest(ctx, st)
	if err != nil {
		return err
	}
	if managed {
		live, err := s.C.GetVMStatus(ctx, st.Node, st.VMID)
		if err != nil {
			return err
		}
		if live.HA.State == "error" {
			return conflictf("Cannot rebuild: Proxmox HA reports a resource error. Ask the operator to resolve it first")
		}
	}
	privs, err := s.C.Permissions(ctx, "/vms/"+itoa(st.VMID))
	if IsForbidden(err) || err == nil && !privs["VM.PowerMgmt"] {
		return conflictf("Cannot rebuild: the Proxmox provider needs VM.PowerMgmt on this server. Contact the operator")
	}
	return err
}

func imageTagOf(cfg VMConfig) string {
	for _, tag := range strings.Split(cfg.Str("tags"), ";") {
		if strings.HasPrefix(tag, tagImagePref) {
			return tag
		}
	}
	return ""
}

func rebuildTags(cfg VMConfig, image string) string {
	var tags []string
	for _, tag := range strings.Split(cfg.Str("tags"), ";") {
		if tag != "" && !strings.HasPrefix(tag, tagImagePref) {
			tags = append(tags, tag)
		}
	}
	if image != "" {
		tags = append(tags, image)
	}
	return JoinTags(tags...)
}

// ResumeRebuild returns nil only after the swap or restoration AND donor
// cleanup. An error leaves the journal for the next lease holder.
func (s *Service) ResumeRebuild(ctx context.Context, req RebuildReq, st *RebuildState, save func(context.Context) error) error {
	if s.HolderOperations != nil {
		work, end, err := s.beginHolders(ctx, req.ProjectID)
		if err != nil {
			return err
		}
		defer end()
		ctx = work
	}
	for ctx.Err() == nil && st.Step != "done" {
		if err := s.rebuildStep(ctx, req, st, save); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// Matches checks the persisted identity, not a reusable VMID.
func (st *RebuildState) Matches(cfg VMConfig) bool {
	return len(cfg) > 0 && vmConfigUUID(cfg) == st.UUID && CreatedStamp(cfg.Str("tags")) == st.Stamp
}

// RebuiltBootVolume reads the one volume whose identity was journaled. An
// unrelated VM must not keep the replacement out of quota inventory.
func (p *VolumeSyncProvider) RebuiltBootVolume(vm *ClusterResource, cfg VMConfig, st *RebuildState) *cloud.CloudResource {
	if vm == nil || !st.Matches(cfg) || vm.VMID != st.VMID || bootSlot(cfg) != st.Slot || diskVol(cfg.Str(st.Slot)) != st.NewDisk {
		return nil
	}
	rows := p.volumeRows(*vm, cfg, ParseDisks(cfg), time.Now().UTC())
	for _, row := range rows {
		if row.ExternalID == st.NewDisk {
			return &row
		}
	}
	return nil
}

func (s *Service) rebuildStep(ctx context.Context, req RebuildReq, st *RebuildState, save func(context.Context) error) error {
	next := func(step string) error {
		st.Step, st.Pending, st.Task = step, false, ""
		return save(ctx)
	}
	// Observe a submitted task before trusting changes in config: the worker
	// can still be inside a multi-config disk reassign. A lost reply is not
	// matched to anyone else's completed task from the node log.
	var taskErr *TaskFailedError
	if st.Pending {
		var status *TaskStatus
		if st.Task != "" {
			var err error
			if status, err = s.C.TaskStatus(ctx, st.Task); err != nil && !noSuchTask(err) {
				return err
			}
		}
		if status != nil {
			if status.Status != "stopped" || status.ExitStatus == "" {
				return ErrRebuildUnsettled
			}
			if !TaskOK(status.ExitStatus) {
				taskErr = &TaskFailedError{UPID: st.Task, ExitStatus: status.ExitStatus}
			}
		} else { // no task is known, or its node lost the log of it
			st.Task = ""
			node, id := st.Node, st.VMID
			switch st.Step {
			case "clone":
				node, id = req.TemplateNode, req.TemplateVMID
			case "mark-donor", "move", "donor-cleanup":
				node, id = st.donorNode(), st.DonorID
			}
			busy, err := s.rebuildTaskActive(ctx, node, id)
			if err != nil {
				return err
			}
			if busy {
				return ErrRebuildUnsettled
			}
		}
	}
	// refused: the step did not get its VM or the image, or a resize its storage, and did nothing. It is sent again, after
	// another look at the VM: a resize names the whole size.
	refused := func(err error) bool {
		return err != nil && (vmLocked(err) || st.Step == "resize" && StorageBusy(err))
	}
	if taskErr != nil && refused(taskErr) {
		if st.Step == "clone" {
			st.DonorID = 0 // that number is not this job's
		}
		return errors.Join(ErrRebuildUnsettled, next(st.Step))
	}
	taskFailed := taskErr != nil
	// A stop observed before the intent checkpoint can already be stale when
	// it commits. Fence each disk/seed write (including replays) after it. If
	// nothing was sent, clear the intent so a retry cannot infer a failed move.
	intent := func() error {
		st.Pending = true
		if err := save(ctx); err != nil {
			return err
		}
		switch st.Step {
		case "remove-old":
			// The config digest guards the disk and boot order, not a shutdown
			// during the checkpoint. A paused VM can still report status=running.
			live, err := s.C.GetVMStatus(ctx, st.Node, st.VMID)
			if err != nil || live.Lock != "" || live.Status != "running" || live.QMPStatus != "running" {
				return errors.Join(ErrRebuildUnsettled, err, next(st.Step))
			}
			return s.holderCheck(ctx)
		case "detach", "move", rebuildBoot, "resize", "seed", "restore-detach", "restore-disk", "restore-boot", "restore-seed":
		case "restore-cleanup", "donor-cleanup":
			if !st.KeepStopped {
				return s.holderCheck(ctx)
			}
		default:
			return s.holderCheck(ctx)
		}
		hadHA := st.RequireHA
		need, err := s.rebuildNeedsStop(ctx, st)
		if err != nil || need || hadHA != st.RequireHA {
			resume := st.Step
			if need {
				resume = "stop-" + st.Step
				if st.Step == "detach" {
					resume = "stop"
				}
			}
			return errors.Join(ErrRebuildUnsettled, err, next(resume))
		}
		return s.holderCheck(ctx)
	}
	dispatch := func(send func() (UPID, error)) (UPID, error) {
		if err := intent(); err != nil {
			return "", err
		}
		up, err := send()
		if st.Step != "clone" && (refused(err) || notSent(err)) { // it never began: no task, no wait, is behind this error
			return "", errors.Join(ErrRebuildUnsettled, err, next(st.Step))
		}
		if err != nil {
			return "", err
		} // ambiguous until the next live observation
		if up != "" {
			st.Task = up
			if err := save(ctx); err != nil {
				return up, err
			}
		}
		return up, nil
	}
	submit := func(send func() (UPID, error)) error {
		up, err := dispatch(send)
		if err == nil && up != "" {
			return ErrRebuildUnsettled
		}
		return err // synchronous mutation: loop and read its effect
	}
	// Re-acquire the exact donor named by us. The ID alone is never proof.
	donor := func() (VMConfig, error) {
		if st.DonorID == 0 {
			return nil, nil
		}
		// cutOff: the clone never became a donor and never will. The rebuild goes on without it. A clone whose task
		// ended well is whole, and one whose boot disk was seen was.
		cutOff := func() (bool, error) {
			if st.DonorSlot != "" || st.Step == "clone" && st.Task != "" {
				return false, nil
			}
			left, err := s.C.interruptedClone(ctx, req.TemplateNode, req.TemplateVMID, st.DonorID, st.DonorName)
			if left && st.Step == "donor-cleanup" {
				st.CutOff = true
				reportLeftClone(req.TemplateNode, st.DonorID, st.DonorName)
			}
			if err != nil {
				return false, errors.Join(ErrRebuildUnsettled, err)
			}
			return left, nil
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, st.donorNode(), st.DonorID)
		if err != nil || len(cfg) == 0 {
			free, e := s.C.VMIDFree(ctx, st.DonorID)
			if e != nil {
				return nil, e
			}
			if free {
				return nil, nil
			}
			if left, err := cutOff(); err != nil || left {
				return nil, err
			}
			return nil, ErrRebuildUnsettled
		}
		if cfg.Str("lock") == "clone" {
			if left, err := cutOff(); err != nil || left {
				return nil, err
			}
		}
		if cfg.Str("name") != st.DonorName {
			return nil, nil
		} // another VM, leave it alone
		if cfg.Str("lock") != "" {
			return nil, ErrRebuildUnsettled
		}
		return cfg, nil
	}
	if st.Step == "donor-cleanup" {
		cfg, err := donor()
		if err != nil {
			return err
		}
		if cfg == nil {
			if st.KeepStopped {
				return next("stop-done") // HA may have restarted it during either cleanup
			}
			return next("done")
		}
		if st.Pending { // a failed destroy can be retried, still against our named donor only
			if err := next(st.Step); err != nil {
				return err
			}
			return ErrRebuildUnsettled
		}
		return submit(func() (UPID, error) { return s.C.DeleteVMConfigDisks(ctx, st.donorNode(), st.DonorID) })
	}

	vm, err := s.ResolveVM(ctx, req.ProjectID, req.ServerID)
	gone := func() error {
		st.Fault = "The server was removed or replaced during rebuild"
		st.KeepStopped = false // never stop the next owner of this VMID
		return next("donor-cleanup")
	}
	var unseen *VMUnseenError
	if errors.As(err, &unseen) {
		return ErrRebuildUnsettled // a census that omitted the VM is not a deletion receipt
	}
	if err != nil && !errors.Is(err, ErrNotInProject) {
		if free, e := s.C.VMIDFree(ctx, st.VMID); e == nil && free {
			return gone()
		}
		return err
	}
	if vm == nil {
		return gone()
	}
	if vm.NodeDown || vm.StatusErr != nil || vm.Lock != "" || !vm.PoweredOn() && vm.Status != "stopped" {
		return ErrRebuildUnsettled
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, st.VMID)
	if err != nil {
		return err
	}
	if len(cfg) == 0 || cfg.Str("lock") != "" {
		return ErrRebuildUnsettled
	}
	if !st.Matches(cfg) {
		return gone()
	}
	if MediaServerID(cfg.Str("tags")) != "" || refuseAttachedMedia(cfg) != nil {
		return ErrRebuildUnsettled
	}
	// Also recheck cluster-machine ownership. A queued rebuild is not a
	// grant to mutate a VM whose purpose changed in the meantime.
	if err := sameVM(ctx, vm, cfg); err != nil {
		return err
	}
	// A journal from before move identity was recorded cannot vouch for a
	// replacement. Leave both disks alone rather than booting or deleting one.
	if st.NewDisk != "" && st.MoveDisks == nil {
		return ErrRebuildUnsettled
	}
	beforeStop := st.Step == "clone" || st.Step == "mark-donor"
	if vm.Node != st.Node { // a migration, by HA or in Proxmox: the same VM, and its disks went with it
		if beforeStop || st.Step == "stop" && !st.Pending {
			st.Fault = "The server moved before rebuild"
			return next("donor-cleanup")
		}
		st.DonorNode, st.Node = st.donorNode(), vm.Node
		return save(ctx) // and look at everything again, there
	}
	oldVol, current := diskVol(st.OldDisk), diskVol(cfg.Str(st.Slot))
	storage, _, _ := strings.Cut(oldVol, ":")
	unused := func(vol string) string {
		for _, d := range ParseDisks(cfg) {
			if d.VolID == vol && strings.HasPrefix(d.Slot, "unused") {
				return d.Slot
			}
		}
		return ""
	}
	// rollback puts back what this job changed, and only that. Until it has parked the old disk that is the power
	// state: the disk and the boot order are as somebody else set them since.
	rollback := func(reason string) error {
		st.Fault, st.Starts = reason, 0
		switch {
		case beforeStop:
			return next("donor-cleanup")
		case st.Step == "stop", st.Step == "detach" && (!st.Pending || current != "" && unused(oldVol) == ""):
			st.PowerOnly = true
			return next("restore-start")
		}
		return next("restore-detach")
	}
	faultReason := func(err error, fallback string) string {
		var refused *ConflictError
		if errors.As(err, &refused) {
			return refused.Msg
		}
		return fallback
	}
	failed := func(reason string) error {
		if taskErr != nil {
			// Leave the provider's exit text in its task log, not in the server fault.
			slog.Warn("pve rebuild: see failed Proxmox task", "step", st.Step, "upid", taskErr.UPID)
		}
		return rollback(reason + "; the original boot disk was kept")
	}
	config := func(changes map[string]string, remove ...string) error {
		digest := cfg.Str("digest")
		if digest == "" {
			return ErrRebuildUnsettled
		}
		changes["digest"] = digest
		return submit(func() (UPID, error) { return s.C.SetVMConfig(ctx, st.Node, st.VMID, changes, remove...) })
	}
	if !st.Pending && (st.Step == "stop" || st.Step == "detach" || st.Step == "move") && st.donorNode() != st.Node {
		return rollback("The server moved to another node during rebuild; its original boot disk was kept")
	}
	step, stopping := strings.CutPrefix(st.Step, "stop-")
	st.RequireHA = st.RequireHA || HasTag(cfg.Str("tags"), tagProtected)
	if !st.Pending && (beforeStop || st.Step == "stop" || st.Step == "detach") {
		if current != oldVol || bootSlot(cfg) != st.Slot || cfg.Str(st.Slot) != st.OldDisk || cfg.Str("boot") != st.OldBoot {
			st.Fault = "The server's boot disk changed before rebuild"
			if st.Step != "detach" {
				return next("donor-cleanup")
			}
			return rollback(st.Fault)
		}
		if req.CardsOK != nil {
			if err := req.CardsOK(ctx, st.Node, cfg); err != nil {
				if errors.Is(err, ErrRebuildUnsettled) {
					return err
				}
				return rollback(faultReason(err, "The image is no longer compatible with the server"))
			}
		}
	}
	canStart := func() (bool, error) {
		if req.CanStart == nil {
			return true, nil
		}
		return req.CanStart(ctx)
	}
	start := func() error {
		st.StartRefused = false
		err := submit(func() (UPID, error) {
			// CanStart and the intent checkpoint can both yield to another writer.
			live, err := s.C.GetVMConfigCurrent(ctx, st.Node, st.VMID)
			if err != nil {
				return "", err
			}
			if !st.Matches(live) || live.Str("lock") != "" || live.Str("digest") != cfg.Str("digest") ||
				live.Str(st.Slot) != cfg.Str(st.Slot) || live.Str("boot") != cfg.Str("boot") || seedVolOf(live) != seedVolOf(cfg) {
				return "", errors.Join(ErrRebuildUnsettled, next(st.Step))
			}
			return s.C.StartVM(ctx, st.Node, st.VMID)
		})
		if errors.Is(err, errNoStartTask) {
			// The intent stays: a task may run all the same, and the next look at the server tells.
			st.StartRefused = true
			return errors.Join(ErrRebuildUnsettled, err, save(ctx))
		}
		return err
	}
	stop := func() error {
		err := submit(func() (UPID, error) { return s.C.StopVM(ctx, st.Node, st.VMID) })
		if st.RequireHA && err != nil && !errors.Is(err, ErrRebuildUnsettled) {
			return errors.Join(ErrRebuildHAHold, err)
		}
		return err
	}
	bootMatches := func(boot, image string) bool {
		if bootSlot(cfg) != st.Slot || imageTagOf(cfg) != image {
			return false
		}
		if cfg.Str("boot") == boot {
			return true
		}
		// Proxmox can append the seed CD on attach, even if the reply was lost.
		// bootSlot alone skips CDs and network devices ahead of the disk.
		cd := cloudInitSlot(cfg)
		return cd != "" && cfg.Str("boot") == boot+";"+cd && seedVolOf(cfg) != "" &&
			slices.Contains(strings.Split(cfg.Str(cd), ","), "media=cdrom")
	}
	// Bind the seed callback's result to the installed disk. A start retry or
	// cleanup must not accept a different CD just because it is also a seed.
	reseed := func(restore bool) error {
		live := cfg
		if req.Reseed != nil {
			if err := intent(); err != nil {
				return err
			}
			if err := req.Reseed(ctx, st.Node, st.VMID, restore); err != nil {
				return err
			}
			var err error
			live, err = s.C.GetVMConfigCurrent(ctx, st.Node, st.VMID)
			if err != nil {
				return err
			}
		}
		if !st.Matches(live) || live.Str(st.Slot) != cfg.Str(st.Slot) || live.Str("lock") != "" {
			return ErrRebuildUnsettled
		}
		st.SeedDisk, st.SeedVolume = current, seedVolOf(live)
		return nil
	}
	seedMatches := func() bool {
		return current == st.SeedDisk && seedVolOf(cfg) == st.SeedVolume &&
			(st.SeedVolume == "" || slices.Contains(strings.Split(cfg.Str(cloudInitSlot(cfg)), ","), "media=cdrom"))
	}
	// Journal stops separately: a lost stop reply is not a failed disk or seed write.
	stopBefore := func(resume string) error {
		need, err := s.rebuildNeedsStop(ctx, st)
		if err != nil {
			return err
		}
		if !need {
			return next(resume)
		}
		if st.Pending && st.RequireHA {
			return errors.Join(ErrRebuildHAHold, next(st.Step)) // task ended, but HA has not held the VM down
		}
		if st.Pending && st.Step == "stop" {
			return failed("Could not stop the server for rebuild")
		}
		return s.retryRebuildStep(st, next, stop)
	}
	switch st.Step {
	case "clone":
		const localTarget = "can't clone to non-shared storage"
		const placementFault = "The image is on another node and cannot be cloned here without shared storage"
		cloneAgain := func() error {
			st.DonorID = 0 // that number is not this job's
			if err := next("clone"); err != nil {
				return err
			}
			return ErrRebuildUnsettled
		}
		if st.Pending {
			if taskErr != nil {
				// As cloneRetry: another number when this one was taken, the storage was busy, or a volume stands under it.
				o := CloneOpts{NewID: st.DonorID, Name: st.DonorName, Storage: storage}
				if vmidTaken(taskErr, st.DonorID) || s.gaveWay(ctx, st.DonorID, o, taskErr) {
					return cloneAgain()
				}
				if s.C.PassOver(ctx, req.TemplateNode, req.TemplateVMID, o, taskErr) == nil && st.LeftVolumes < MaxLeftVolumes {
					st.LeftVolumes++
					return cloneAgain()
				}
				switch msg := strings.ToLower(taskErr.ExitStatus); {
				case strings.Contains(msg, localTarget), strings.Contains(msg, "can't clone from non-shared storage"):
					return failed(placementFault)
				case strings.Contains(msg, "storage full"), strings.Contains(msg, "no space left on device"):
					return failed("There was not enough storage space to copy the image")
				}
				return failed("Could not copy the image")
			}
			d, err := donor()
			if err != nil {
				return err
			}
			if d == nil {
				return failed("Could not copy the image")
			}
			st.DonorSlot = bootSlot(d)
			if st.DonorSlot == "" {
				return rollback("The image has no boot disk")
			}
			drive := d.Str(st.DonorSlot)
			st.DonorDisk, st.DonorSerial = diskVol(drive), driveSerial(drive)
			if !strings.HasPrefix(st.DonorDisk, storage+":") || st.DonorSerial == st.moveSerial() {
				return failed("Could not prepare the new boot disk")
			}
			return next("mark-donor")
		}

		if err := s.rebuildPreflight(ctx, st); err != nil {
			var refused *ConflictError
			if errors.As(err, &refused) {
				return rollback(refused.Msg) // no clone or guest write is in flight
			}
			return err
		}
		var srcErr error
		upID, up, err := s.takeVMID(ctx, func(ctx context.Context, id int) (UPID, error) {
			if req.SourceOK != nil {
				srcErr = req.SourceOK(ctx)
				if srcErr != nil {
					return "", srcErr
				}
			}
			st.DonorID = id
			return dispatch(func() (UPID, error) {
				return s.C.CloneVM(ctx, req.TemplateNode, req.TemplateVMID, CloneOpts{
					NewID: id, Name: st.DonorName, Pool: s.PoolFor(req.ProjectID), Target: nodeIfOther(st.Node, req.TemplateNode), Storage: storage, Full: true,
				})
			})
		})
		if srcErr != nil {
			if errors.Is(srcErr, ErrRebuildUnsettled) {
				return srcErr
			}
			return rollback(faultReason(srcErr, "The image is no longer available"))
		}
		var ae *APIError
		if up == "" && errors.As(err, &ae) {
			if cloneRefused(ae) || notSent(ae) || vmidCreateRefused(ae, upID) {
				return cloneAgain()
			}
			// This exact PVE refusal is from the check before it forks the clone task.
			if st.Pending && st.Node != req.TemplateNode && ae.Status == http.StatusInternalServerError && len(ae.Errors) == 0 && strings.EqualFold(ae.Message, localTarget) {
				slog.Warn("pve rebuild: clone refused", "server", st.VMID, "reason", localTarget)
				return failed(placementFault)
			}
		}
		if err == nil && up != "" {
			return ErrRebuildUnsettled
		}
		return err
	case "mark-donor":
		d, err := donor()
		if err != nil {
			return err
		}
		drive := d.Str(st.DonorSlot)
		if diskVol(drive) != st.DonorDisk || d.Str("digest") == "" {
			return failed("Could not prepare the new boot disk")
		}
		if driveSerial(drive) == st.moveSerial() {
			return next("stop")
		}
		if st.Pending || driveSerial(drive) != st.DonorSerial {
			return failed("Could not prepare the new boot disk")
		}
		return submit(func() (UPID, error) {
			return s.C.SetVMConfig(ctx, st.donorNode(), st.DonorID, map[string]string{
				"digest": d.Str("digest"), st.DonorSlot: withDriveSerial(drive, st.moveSerial()),
			})
		})
	case "stop":
		return stopBefore("detach")
	case "stop-move", "stop-restore-disk":
		if current != "" || unused(oldVol) == "" {
			return ErrRebuildUnsettled
		}
		return stopBefore(step)
	case "stop-restore-detach":
		if current == "" || current != st.NewDisk {
			return ErrRebuildUnsettled
		}
		return stopBefore(step)
	case "detach":
		if current == "" && unused(oldVol) != "" {
			return next("move")
		}
		if vm.PoweredOn() && !st.Pending {
			return next("stop") // started again meanwhile
		}
		if st.Pending {
			return failed("Could not detach the original boot disk")
		}
		snaps, err := s.C.ListSnapshots(ctx, st.Node, st.VMID)
		if err != nil {
			return err
		}
		for _, sn := range snaps {
			if sn.Name != "current" {
				return rollback("The server has snapshots; its original boot disk was kept")
			}
		}
		return config(map[string]string{}, st.Slot)
	case "move":
		if unused(oldVol) == "" {
			return ErrRebuildUnsettled
		}
		d, err := donor()
		if err != nil {
			return err
		}
		if st.Pending {
			if !taskFailed && d != nil && d.Str(st.DonorSlot) == "" && !configHasVolume(d, st.DonorDisk) && st.movedDisk(cfg) {
				st.NewDisk = current
				return next(rebuildBoot)
			}
			if current == "" && (taskFailed || d != nil && configHasVolume(d, st.DonorDisk)) {
				return failed("Could not prepare the new boot disk")
			}
			return ErrRebuildUnsettled // neither a landed move nor an intact source is proved
		}
		drive := d.Str(st.DonorSlot)
		if vm.PoweredOn() || current != "" || diskVol(drive) != st.DonorDisk || driveSerial(drive) != st.moveSerial() ||
			d.Str("digest") == "" || cfg.Str("digest") == "" {
			return failed("Could not prepare the new boot disk")
		}
		st.MoveDisks = diskIdentity(cfg)
		return submit(func() (UPID, error) {
			return s.C.MoveDisk(ctx, st.Node, st.DonorID, MoveDiskOpts{
				Disk: st.DonorSlot, TargetVMID: st.VMID, TargetDisk: st.Slot,
				Digest: d.Str("digest"), TargetDigest: cfg.Str("digest"),
			})
		})
	case rebuildBoot, "resize", "seed", "start", "remove-old", "stop-configure", "stop-resize", "stop-seed", "stop-start":
		if st.NewDisk == "" || current != st.NewDisk {
			return ErrRebuildUnsettled
		}
		image, boot := ImageTag(req.ImageSlug), "order="+st.Slot
		drive := cfg.Str(st.Slot)
		configured := bootMatches(boot, image) && driveSerial(drive) == st.DonorSerial
		if step != rebuildBoot && !configured || (step == "start" || step == "remove-old") && !seedMatches() {
			return ErrRebuildUnsettled
		}
		if stopping {
			return stopBefore(step)
		}
		// HA can start the guest during reseeding. Only a pending start records
		// that we saw it stopped with the new seed before asking it to boot.
		if vm.PoweredOn() && (step == "seed" || !st.Pending && step != "remove-old") {
			return next("stop-" + step)
		}
		switch st.Step {
		case rebuildBoot:
			if st.Pending {
				if configured {
					return next("resize")
				}
				return failed("Could not prepare the new boot disk")
			}
			if !st.movedDisk(cfg) {
				return ErrRebuildUnsettled
			}
			return config(map[string]string{"boot": boot, "tags": rebuildTags(cfg, image), st.Slot: withDriveSerial(drive, st.DonorSerial)})
		case "resize":
			if BootDiskGiB(cfg) >= st.OldGiB {
				return next("seed")
			}
			if st.Pending {
				return failed("Could not grow the new boot disk to its previous size")
			}
			return submit(func() (UPID, error) {
				return s.C.ResizeDisk(ctx, st.Node, st.VMID, st.Slot, fmt.Sprintf("%dG", st.OldGiB))
			})
		case "seed":
			if err := reseed(false); errors.Is(err, ErrRebuildSeedFailed) {
				return rollback("Could not update the startup data; the original boot disk was kept")
			} else if err != nil {
				return err
			}
			return next("start")
		case "start":
			if vm.Status == "running" {
				return next("remove-old")
			}
			if st.Pending {
				if !taskFailed && (st.StartRefused || HasTag(cfg.Str("tags"), tagProtected)) && st.Starts < maxRebuildStarts {
					if ok, err := canStart(); err != nil {
						return err
					} else if !ok {
						return rollback("The project no longer allows the server to start")
					}
					st.Starts++
					if st.StartRefused { // it is off, and no task of it runs
						return start()
					}
					return s.retryRebuildStep(st, next, start)
				}
				return failed("The server did not start with the new boot disk")
			}
			if ok, err := canStart(); err != nil {
				return err
			} else if !ok {
				return rollback("The project no longer allows the server to start")
			}
			return start()
		case "remove-old":
			if slot := unused(oldVol); slot != "" {
				if st.Pending {
					if err := next(st.Step); err != nil {
						return err
					}
					return ErrRebuildUnsettled
				}
				if vm.Status == "stopped" {
					return next("start") // it ran and went off again: not proven, so the old disk stays
				}
				if vm.Status != "running" {
					return ErrRebuildUnsettled // a pause is not a request to restart
				}
				return config(map[string]string{}, slot)
			}
			if configHasVolume(cfg, oldVol) || !st.Pending {
				return ErrRebuildUnsettled
			}
			st.OldRemoved = true
			return next("donor-cleanup")
		}
	case "restore-detach", "restore-disk", "restore-boot", "restore-seed", "restore-start", "restore-cleanup",
		"stop-restore-boot", "stop-restore-seed", "stop-restore-start", "stop-restore-cleanup", "stop-donor-cleanup", "stop-done":
		// Only a rollback before detach may start with an operator's edited boot order.
		if !st.PowerOnly && (step == "restore-start" || step == "restore-cleanup") {
			if current != oldVol || !bootMatches(st.OldBoot, st.OldImage) || !st.KeepStopped && !seedMatches() {
				return ErrRebuildUnsettled
			}
		}
		if stopping || step == "restore-boot" || step == "restore-seed" {
			if current != oldVol || step != "restore-boot" && !bootMatches(st.OldBoot, st.OldImage) {
				return ErrRebuildUnsettled
			}
			if stopping {
				return stopBefore(step)
			}
			if vm.PoweredOn() {
				return next("stop-" + step)
			}
		}
		switch st.Step {
		case "restore-detach":
			if current != st.NewDisk || current == "" {
				return next("restore-disk")
			}
			if vm.PoweredOn() {
				return next("stop-restore-detach")
			}
			return s.retryRebuildStep(st, next, func() error { return config(map[string]string{}, st.Slot) })
		case "restore-disk":
			if current == oldVol {
				return next("restore-boot")
			}
			if current != "" || unused(oldVol) == "" {
				return ErrRebuildUnsettled
			}
			if vm.PoweredOn() { // started without a boot disk
				return next("stop-restore-disk")
			}
			return s.retryRebuildStep(st, next, func() error { return config(map[string]string{st.Slot: st.OldDisk}) })
		case "restore-boot":
			if bootMatches(st.OldBoot, st.OldImage) {
				return next("restore-seed")
			}
			return s.retryRebuildStep(st, next, func() error {
				params := map[string]string{"boot": st.OldBoot, "tags": rebuildTags(cfg, st.OldImage)}
				var del []string
				for _, k := range []string{"boot", "tags"} {
					if params[k] == "" {
						del = append(del, k)
					}
				}
				return config(params, del...)
			})
		case "restore-seed":
			// The new disk's instance-id would make the old one run its first boot, and the tenant's user-data, again.
			if err := reseed(true); errors.Is(err, ErrRebuildSeedFailed) {
				st.WasOn, st.KeepStopped = false, true // older workers only understand WasOn
				st.Fault = "Rebuild did not complete. The original boot disk was put back, but its startup data could not be: the server was left stopped, since a start would run its first-boot setup again. Contact the operator"
			} else if err != nil {
				return err
			}
			// Even a failed reseed must leave the old disk stopped, not running with the new instance-id.
			return next("stop-restore-start")
		case "restore-start":
			if st.KeepStopped && vm.PoweredOn() {
				return next("stop-restore-start")
			}
			if st.KeepStopped || !st.WasOn || vm.Status == "running" {
				return next("restore-cleanup")
			}
			if ok, err := canStart(); err != nil {
				return err
			} else if !ok {
				return next("restore-cleanup")
			}
			if st.Pending {
				// The host can have no memory or card left. The old disk and its seed are back: the owner can start it.
				if taskFailed || st.Starts >= maxRebuildStarts {
					st.Fault += ". The server did not start again. Try to start it, or contact the operator"
					return next("restore-cleanup")
				}
				st.Starts++
			}
			return s.retryRebuildStep(st, next, start)
		case "restore-cleanup":
			if slot := unused(st.NewDisk); st.NewDisk != "" && slot != "" {
				if st.KeepStopped && vm.PoweredOn() {
					return next("stop-restore-start")
				}
				return s.retryRebuildStep(st, next, func() error { return config(map[string]string{}, slot) })
			}
			if st.NewDisk != "" && configHasVolume(cfg, st.NewDisk) {
				return ErrRebuildUnsettled
			}
			st.NewRemoved = st.NewDisk != "" && st.Pending
			return next("donor-cleanup")
		}
	}
	return fmt.Errorf("rebuild: unknown step")
}

func (s *Service) retryRebuildStep(st *RebuildState, next func(string) error, dispatch func() error) error {
	if st.Pending {
		if err := next(st.Step); err != nil {
			return err
		}
		return ErrRebuildUnsettled
	}
	return dispatch()
}

// A completed hastart can leave no active task and QEMU still stopped.
// Verify both the requested stop and that the controller has settled it;
// an untagged VM can also have an HA resource.
func (s *Service) rebuildNeedsStop(ctx context.Context, st *RebuildState) (bool, error) {
	busy, err := s.rebuildTaskActive(ctx, st.Node, st.VMID)
	if err != nil {
		return false, err
	}
	if busy {
		return false, ErrRebuildUnsettled
	}
	managed, started, err := s.rebuildHARequest(ctx, st)
	if err != nil {
		return false, errors.Join(ErrRebuildHAHold, err)
	}
	live, err := s.C.GetVMStatus(ctx, st.Node, st.VMID)
	if err != nil {
		return false, err
	}
	if live.Lock != "" || live.Status != "stopped" && live.Status != "running" && live.Status != "paused" {
		return false, ErrRebuildUnsettled
	}
	if managed && (live.HA.State == "error" || !started && live.HA.State != "stopped") {
		return false, fmt.Errorf("%w: controller has not stopped vm:%d (state %q)", ErrRebuildHAHold, st.VMID, live.HA.State)
	}
	return started || live.Status != "stopped" || live.QMPStatus == "paused", nil
}

func (s *Service) rebuildHARequest(ctx context.Context, st *RebuildState) (found, started bool, err error) {
	sid := "vm:" + itoa(st.VMID)
	rows, err := s.C.ListHAResources(ctx)
	if IsForbidden(err) {
		return false, false, conflictf("Cannot rebuild: the Proxmox provider needs HA read access (Sys.Audit on /). Contact the operator")
	}
	if err != nil {
		return false, false, fmt.Errorf("read HA for %s: %w", sid, err)
	}
	for _, r := range rows {
		if r.SID == "" {
			return false, false, conflictf("Cannot rebuild: Proxmox returned an incomplete HA resource list. Contact the operator")
		}
		if r.SID != sid {
			continue
		}
		st.RequireHA = true
		// The HA list can omit state. The CRM defaults to started; enabled is its legacy alias.
		if found || r.State != "" && r.State != "enabled" && r.State != "started" && r.State != "stopped" {
			return false, false, conflictf("Cannot rebuild: the server needs a single HA resource with requested state started or stopped. Contact the operator")
		}
		found, started = true, r.State != "stopped"
	}
	if rows == nil || st.RequireHA && !found {
		return false, false, conflictf("Cannot rebuild: the Proxmox HA state could not be verified. Contact the operator")
	}
	return found, started, nil
}

// Only running tasks matter here. qmmove's ID can be a disk pair, not a bare
// vmid; never treat such a move as absent because an exact vmid filter missed it.
func (s *Service) rebuildTaskActive(ctx context.Context, node string, vmid int) (bool, error) {
	var tasks []NodeTask
	if err := s.C.get(ctx, "/nodes/"+url.PathEscape(node)+"/tasks", formVals{"source": "active", "limit": "0"}.values(), &tasks); err != nil {
		return false, err
	}
	if tasks == nil {
		return false, ErrRebuildUnsettled
	}
	id := itoa(vmid)
	for _, t := range tasks {
		if t.EndTime != 0 {
			continue
		}
		if t.ID == id || strings.HasPrefix(t.ID, id+"-") {
			return true, nil
		}
	}
	return false, nil
}
