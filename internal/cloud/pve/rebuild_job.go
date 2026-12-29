package pve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

var (
	ErrRebuildUnsettled = errors.New("rebuild: waiting for a conclusive Proxmox state")
	// ErrRebuildSeedFailed is Reseed giving up: no write of it to the VM is outstanding.
	ErrRebuildSeedFailed = errors.New("rebuild: seed failed before settling")
)

const rebuildBoot = "configure"

// RebuildState is the job's on-disk journal. Pending means the call may have
// reached Proxmox, not that it did. Only a live read can advance a disk step.
type RebuildState struct {
	VMID, DonorID, OldGiB                    int
	Node, UUID, Stamp                        string
	Slot, OldDisk, OldBoot, OldImage         string
	DonorName, DonorSlot, DonorDisk, NewDisk string
	// DonorNode is where the donor stayed when the server moved to another node meanwhile ("" = on Node).
	DonorNode string
	// LeftVolumes counts the donor clones that ended on a left volume (PassOver).
	LeftVolumes                            int
	WasOn, Pending, OldRemoved, NewRemoved bool
	Step, Fault                            string
	Task                                   UPID
}

func (st *RebuildState) donorNode() string { return cmp.Or(st.DonorNode, st.Node) }

func rebuildJobDonor(nonce string) string { return imageBuildPrefix + "rjob-" + nonce }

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
	slot := bootSlot(cfg)
	if slot == "" {
		return st, noBootDisk(vm)
	}
	uuid, stamp := vmConfigUUID(cfg), CreatedStamp(cfg.Str("tags"))
	if uuid == "" && stamp == "" {
		return st, conflictf("The identity of server %s could not be verified", vm.Name)
	}
	return RebuildState{
		VMID: vm.VMID, Node: vm.Node, UUID: uuid, Stamp: stamp, Step: "clone",
		Slot: slot, OldDisk: cfg.Str(slot), OldBoot: cfg.Str("boot"), OldImage: imageTagOf(cfg),
		OldGiB: BootDiskGiB(cfg), DonorName: rebuildJobDonor(nonce), WasOn: vm.PoweredOn(),
	}, nil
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
		if st.Task != "" {
			status, err := s.C.TaskStatus(ctx, st.Task)
			if err != nil {
				return err
			}
			if status.Status != "stopped" || status.ExitStatus == "" {
				return ErrRebuildUnsettled
			}
			if status.ExitStatus != "OK" {
				taskErr = &TaskFailedError{UPID: st.Task, ExitStatus: status.ExitStatus}
			}
		} else {
			node, id := st.Node, st.VMID
			switch st.Step {
			case "clone":
				node, id = req.TemplateNode, req.TemplateVMID
			case "move", "donor-cleanup":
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
	taskFailed := taskErr != nil
	dispatch := func(send func() (UPID, error)) (UPID, error) {
		st.Pending = true
		if err := save(ctx); err != nil {
			return "", err
		}
		if err := s.holderCheck(ctx); err != nil {
			return "", err
		}
		up, err := send()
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
		cfg, err := s.C.GetVMConfigCurrent(ctx, st.donorNode(), st.DonorID)
		if err != nil || len(cfg) == 0 {
			free, e := s.C.VMIDFree(ctx, st.DonorID)
			if e != nil {
				return nil, e
			}
			if free {
				return nil, nil
			}
			return nil, ErrRebuildUnsettled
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
		return next("donor-cleanup")
	}
	if err != nil && !errors.Is(err, ErrNotInProject) {
		if free, e := s.C.VMIDFree(ctx, st.VMID); e == nil && free {
			return gone()
		}
		return err
	}
	if errors.Is(err, ErrNotInProject) {
		return gone()
	}
	if vm == nil {
		free, err := s.C.VMIDFree(ctx, st.VMID)
		if err != nil {
			return err
		}
		if free {
			return gone()
		}
		return ErrRebuildUnsettled // a census that omitted the VM is not a deletion receipt
	}
	if vm.NodeDown || vm.StatusErr != nil || vm.Lock != "" {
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
	// Also recheck cluster-machine ownership. A queued rebuild is not a
	// grant to mutate a VM whose purpose changed in the meantime.
	if err := sameVM(ctx, vm, cfg); err != nil {
		return err
	}
	if vm.Node != st.Node { // a migration, by HA or in Proxmox: the same VM, and its disks went with it
		if st.Step == "clone" || st.Step == "stop" && !st.Pending {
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
		st.Fault = reason
		switch {
		case st.Step == "clone":
			return next("donor-cleanup")
		case st.Step == "stop", st.Step == "detach" && (!st.Pending || current != "" && unused(oldVol) == ""):
			return next("restore-start")
		}
		return next("restore-detach")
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
	if !st.Pending && (st.Step == "stop" || st.Step == "detach") {
		// An action accepted just before the rebuild may still own a task.
		busy, err := s.rebuildTaskActive(ctx, st.Node, st.VMID)
		if err != nil {
			return err
		}
		if busy {
			return ErrRebuildUnsettled
		}
	}
	if !st.Pending && (st.Step == "clone" || st.Step == "stop" || st.Step == "detach") {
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
				return rollback("The image is no longer compatible with the server")
			}
		}
	}
	failed := func() error { return rollback("Rebuild did not complete; the original boot disk was kept") }
	canStart := func() (bool, error) {
		if req.CanStart == nil {
			return true, nil
		}
		return req.CanStart(ctx)
	}
	start := func() error { return submit(func() (UPID, error) { return s.C.StartVM(ctx, st.Node, st.VMID) }) }
	stop := func() error { return submit(func() (UPID, error) { return s.C.StopVM(ctx, st.Node, st.VMID) }) }
	switch st.Step {
	case "clone":
		cloneAgain := func() error {
			st.DonorID = 0 // that number is not this job's
			if err := next("clone"); err != nil {
				return err
			}
			return ErrRebuildUnsettled
		}
		if st.Pending {
			if taskErr != nil {
				// As cloneRetry: another number when this one was taken, or a volume stands under it.
				if vmidTaken(taskErr, st.DonorID) {
					return cloneAgain()
				}
				o := CloneOpts{NewID: st.DonorID, Name: st.DonorName, Storage: storage}
				if s.C.PassOver(ctx, req.TemplateNode, req.TemplateVMID, o, taskErr) == nil && st.LeftVolumes < MaxLeftVolumes {
					st.LeftVolumes++
					return cloneAgain()
				}
				return failed()
			}
			d, err := donor()
			if err != nil {
				return err
			}
			if d == nil {
				return failed()
			}
			st.DonorSlot = bootSlot(d)
			if st.DonorSlot == "" {
				return rollback("The image has no boot disk")
			}
			st.DonorDisk = diskVol(d.Str(st.DonorSlot))
			return next("stop")
		}

		var srcErr error
		upID, up, err := s.takeVMID(ctx, func(id int) (UPID, error) {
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
			return rollback("The image is no longer available")
		}
		var ae *APIError
		if up == "" && errors.As(err, &ae) && (cloneRefused(ae) || vmidCreateRefused(ae, upID)) {
			return cloneAgain()
		}
		if err == nil && up != "" {
			return ErrRebuildUnsettled
		}
		return err
	case "stop":
		if !vm.PoweredOn() {
			return next("detach")
		}
		if st.Pending {
			if !taskFailed && HasTag(cfg.Str("tags"), tagProtected) {
				return s.retryRebuildStep(st, next, stop)
			}
			return failed()
		}
		return stop()
	case "detach":
		if current == "" && unused(oldVol) != "" {
			return next("move")
		}
		if vm.PoweredOn() {
			if !st.Pending {
				return next("stop") // started again meanwhile
			}
			return failed()
		}
		if st.Pending {
			return failed()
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
			if d != nil && !configHasVolume(d, st.DonorDisk) && current != "" &&
				strings.HasPrefix(current, storage+":") && strings.Contains(current, "vm-"+itoa(st.VMID)+"-") {
				if vm.PoweredOn() { // started meanwhile: a guest that is on now proves nothing about the new disk
					return stop() // Pending stays set: the next claim finds the landed move again
				}
				st.NewDisk = current
				return next(rebuildBoot)
			}
			if current == "" && (taskFailed || d != nil && configHasVolume(d, st.DonorDisk)) {
				return failed()
			}
			return ErrRebuildUnsettled // neither a landed move nor an intact source is proved
		}
		if vm.PoweredOn() || current != "" || d == nil || diskVol(d.Str(st.DonorSlot)) != st.DonorDisk {
			return failed()
		}
		return submit(func() (UPID, error) {
			return s.C.MoveDisk(ctx, st.Node, st.DonorID, MoveDiskOpts{Disk: st.DonorSlot, TargetVMID: st.VMID, TargetDisk: st.Slot})
		})
	case rebuildBoot, "resize", "seed", "start", "remove-old":
		if st.NewDisk == "" || current != st.NewDisk {
			return ErrRebuildUnsettled
		}
		image, boot := ImageTag(req.ImageSlug), "order="+st.Slot
		if st.Step != rebuildBoot && (cfg.Str("boot") != boot || imageTagOf(cfg) != image) {
			return ErrRebuildUnsettled
		}
		switch st.Step {
		case rebuildBoot:
			if cfg.Str("boot") == boot && imageTagOf(cfg) == image {
				return next("resize")
			}
			if st.Pending {
				return failed()
			}
			return config(map[string]string{"boot": boot, "tags": rebuildTags(cfg, image)})
		case "resize":
			if BootDiskGiB(cfg) >= st.OldGiB {
				return next("seed")
			}
			if st.Pending {
				return failed()
			}
			return submit(func() (UPID, error) {
				return s.C.ResizeDisk(ctx, st.Node, st.VMID, st.Slot, fmt.Sprintf("%dG", st.OldGiB))
			})
		case "seed":
			if req.Reseed != nil {
				st.Pending = true
				if err := save(ctx); err != nil {
					return err
				}
				if err := s.holderCheck(ctx); err != nil {
					return err
				}
				if err := req.Reseed(ctx, st.Node, st.VMID, false); err != nil {
					if errors.Is(err, ErrRebuildSeedFailed) {
						return rollback("Could not update the startup data; the original boot disk was kept")
					}
					return err
				}
			}
			return next("start")
		case "start":
			if vm.Status == "running" {
				return next("remove-old")
			}
			if st.Pending {
				if !taskFailed && HasTag(cfg.Str("tags"), tagProtected) {
					if ok, err := canStart(); err != nil {
						return err
					} else if !ok {
						return failed()
					}
					return s.retryRebuildStep(st, next, start)
				}
				return failed()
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
				if vm.Status != "running" {
					return next("start") // it ran and went off again: not proven, so the old disk stays
				}
				// The new disk was observed installed, configured and running, just now.
				return config(map[string]string{}, slot)
			}
			if configHasVolume(cfg, oldVol) || !st.Pending {
				return ErrRebuildUnsettled
			}
			st.OldRemoved = true
			return next("donor-cleanup")
		}
	case "restore-detach", "restore-disk", "restore-boot", "restore-seed", "restore-start", "restore-cleanup":
		// Recovery itself is journaled. Refuse to unlink any disk whose
		// identity cannot be traced to this rebuild.
		switch st.Step {
		case "restore-detach":
			if current != st.NewDisk || current == "" {
				return next("restore-disk")
			}
			if vm.PoweredOn() {
				return s.retryRebuildStep(st, next, stop)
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
				return s.retryRebuildStep(st, next, stop)
			}
			return s.retryRebuildStep(st, next, func() error { return config(map[string]string{st.Slot: st.OldDisk}) })
		case "restore-boot":
			if current != oldVol {
				return ErrRebuildUnsettled
			}
			if cfg.Str("boot") == st.OldBoot && imageTagOf(cfg) == st.OldImage {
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
			if req.Reseed != nil {
				st.Pending = true
				if err := save(ctx); err != nil {
					return err
				}
				if err := s.holderCheck(ctx); err != nil {
					return err
				}
				if err := req.Reseed(ctx, st.Node, st.VMID, true); errors.Is(err, ErrRebuildSeedFailed) {
					st.WasOn = false
					st.Fault = "Rebuild did not complete. The original boot disk was put back, but its startup data could not be: the server was left stopped, since a start would run its first-boot setup again. Contact the operator"
				} else if err != nil {
					return err
				}
			}
			return next("restore-start")
		case "restore-start":
			if !st.WasOn || vm.Status == "running" {
				return next("restore-cleanup")
			}
			if ok, err := canStart(); err != nil {
				return err
			} else if !ok {
				return next("restore-cleanup")
			}
			return s.retryRebuildStep(st, next, start)
		case "restore-cleanup":
			if slot := unused(st.NewDisk); st.NewDisk != "" && slot != "" {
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
