package pve

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

const imageJobPrefix = imageBuildPrefix + "job-"

// ErrImageCloneFailed means the clone was refused or no clone of ours remains to reconcile.
var ErrImageCloneFailed = errors.New("pve: the image clone failed")

// ImageCreateState is the private journal of a full clone. Step is an intent,
// not evidence that the call ran. Never save the config: it can carry a seed URL.
type ImageCreateState struct {
	SourceID, VMID                  int
	Node, SourceUUID, SourceStamp   string
	Size                            int64
	BuildName, Name, UUID, SeedSlot string
	Step                            string
	Task, LeftTask                  UPID
	Lost                            map[int]bool
	LeftVolumes                     int
	CutOff                          bool // the job ended, and its clone was cut off: VMID can still be there (CutClone)
}

func checkImageSource(vm *ClusterResource, cfg VMConfig) error {
	if err := refuseAppliance(vm); err != nil {
		return err
	}
	if err := refuseAttachedMedia(cfg); err != nil {
		return err
	}
	if mediaStateOf(cfg) > 0 {
		return conflictf("An ISO server with firmware state cannot be made into a template")
	}
	if vm.Template == 1 || cfg.Int("template") == 1 || strings.HasPrefix(cfg.Str("name"), imageBuildPrefix) {
		return conflictf("Choose a server to create the image from")
	}
	// A clone has the same occupied slots. Refuse before making one that
	// cannot be given its own cloud-init drive.
	if cloudInitSlot(cfg) == "" && strings.Contains(cfg.Str(bootSlot(cfg)), ":") && freeSeedSlot(cfg) == "" {
		return errNoSeedSlot
	}
	if vmConfigUUID(cfg) == "" && CreatedStamp(cfg.Str("tags")) == "" {
		return conflictf("The identity of server %s could not be verified", vm.Name)
	}
	return nil
}

// PlanImage uses the same live reads the request uses to check disk placement.
func PlanImage(vm *ClusterResource, cfg VMConfig, name string) (ImageCreateState, error) {
	if err := checkImageSource(vm, cfg); err != nil {
		return ImageCreateState{}, err
	}
	return ImageCreateState{SourceID: vm.VMID, Node: vm.Node, SourceUUID: vmConfigUUID(cfg),
		SourceStamp: CreatedStamp(cfg.Str("tags")), Size: vm.MaxDisk, Name: name,
		BuildName: imageJobPrefix + uuid.NewString(), Lost: map[int]bool{}}, nil
}

// CreateImage is the synchronous entry point for callers without a job store.
func (s *Service) CreateImage(ctx context.Context, projectID, serverExtID, name string) (int, error) {
	vm, err := s.ResolveVM(ctx, projectID, serverExtID)
	if err != nil {
		return 0, err
	}
	if vm == nil {
		return 0, fmt.Errorf("pve: server %s not found", serverExtID)
	}
	if err := refuseAppliance(vm); err != nil {
		return 0, err
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return 0, err
	}
	st, err := PlanImage(vm, cfg, name)
	if err == nil {
		err = s.ResumeImage(ctx, projectID, &st, nil, func(context.Context) error { return nil })
	}
	if err != nil {
		return 0, err
	}
	return st.VMID, nil
}

func (s *Service) imageSource(ctx context.Context, project string, st *ImageCreateState, allowed func(VMConfig) bool) error {
	vm, err := s.ResolveVM(ctx, project, strconv.Itoa(st.SourceID))
	if err != nil {
		return err
	}
	if vm != nil && vm.Node == st.Node && vm.MaxDisk == st.Size {
		cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
		if err != nil {
			return err
		}
		if vmConfigUUID(cfg) == st.SourceUUID && CreatedStamp(cfg.Str("tags")) == st.SourceStamp && (allowed == nil || allowed(cfg)) {
			return checkImageSource(vm, cfg)
		}
	}
	return conflictf("The source server changed while its image was made. Create the image again")
}

// imageTarget requires the operation's random name in the right pool until
// publication. After that only a previously journaled UUID proves ownership.
func (s *Service) imageTarget(ctx context.Context, project string, st *ImageCreateState) (VMConfig, error) {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	for _, vm := range rows {
		if vm.VMID != st.VMID || vm.Type != "qemu" || vm.Node != st.Node || vm.Pool != s.PoolFor(project) || vm.NodeDown {
			continue
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, st.Node, st.VMID)
		if err != nil {
			return nil, err
		}
		if cfg.Str("lock") != "" || vm.PoweredOn() {
			return nil, ErrBuildBusy
		}
		id := vmConfigUUID(cfg)
		if id == "" || id == st.SourceUUID || st.UUID == "" && st.Step != "clone" || st.UUID != "" && id != st.UUID {
			return nil, ErrBuildUnproven
		}
		if cfg.Str("name") == st.BuildName || st.Step == "publish" && st.UUID != "" && cfg.Str("name") == st.Name && cfg.Int("template") == 1 {
			return cfg, nil
		}
	}
	return nil, ErrBuildUnproven
}

// inheritedLogin are the keys of a cloned config with which Proxmox's own cloud-init drive would give a new server the
// password and the SSH keys its source was created with.
func inheritedLogin(cfg VMConfig) []string {
	var out []string
	for _, key := range []string{"cipassword", "sshkeys"} {
		if _, set := cfg[key]; set {
			out = append(out, key)
		}
	}
	return out
}

// cleanImage returns at most one config write. A seed CD is detached first;
// remember the slot, not its contents, across a crash before drive creation.
func (st *ImageCreateState) cleanImage(cfg VMConfig) (step string, params map[string]string, del []string, err error) {
	params = map[string]string{}
	if strings.Contains(cfg.Str("tags"), tagCreatedPref) || HasTag(cfg.Str("tags"), TagGateway) {
		var tags []string
		for t := range strings.SplitSeq(cfg.Str("tags"), ";") {
			if t != "" && t != TagGateway && !strings.HasPrefix(t, tagCreatedPref) {
				tags = append(tags, t)
			}
		}
		if len(tags) == 0 {
			del = append(del, "tags")
		} else if kept := JoinTags(tags...); kept != cfg.Str("tags") {
			params["tags"] = kept
		}
	}
	if v := cfg.Str("smbios1"); strings.Contains(v, "serial=") {
		params["smbios1"] = smbiosWithoutSerial(v)
	}
	slot, vol := seedMediaOf(cfg)
	if vol != "" {
		st.SeedSlot = slot
		del = append(del, slot)
	}
	step = "clean"
	if len(params)+len(del) == 0 {
		// A step of its own: the "clean" of an earlier release is done and left the login there.
		step = "login"
	}
	// Not once it is a template: a job of an earlier release may be there, and CreateServer drops them again.
	if cfg.Int("template") != 1 {
		del = append(del, inheritedLogin(cfg)...)
		for key := range cfg {
			if strings.HasPrefix(key, "ipconfig") {
				del = append(del, key)
			}
		}
		slices.Sort(del)
	}
	if len(params)+len(del) > 0 {
		return step, params, del, nil
	}
	if storage, _, ok := strings.Cut(cfg.Str(bootSlot(cfg)), ":"); slot == "" && ok {
		slot = st.SeedSlot
		if slot == "" || !emptySeedSlot(cfg, slot) {
			slot = freeSeedSlot(cfg)
		}
		if slot == "" {
			return "", nil, nil, errNoSeedSlot
		}
		return "drive", map[string]string{slot: storage + ":cloudinit"}, nil, nil
	}
	return "", nil, nil, nil
}

// ResumeImage advances only from observed state. A lost response or a reused
// number is not permission to build a second image or to destroy the first.
func (s *Service) ResumeImage(ctx context.Context, project string, st *ImageCreateState, allowed func(VMConfig) bool, save func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()
	if st.SourceID == 0 || st.SourceUUID == "" && st.SourceStamp == "" || !strings.HasPrefix(st.BuildName, imageJobPrefix) || st.Name == "" {
		return ErrBuildUnproven
	}
	resetTarget := func() error {
		st.VMID, st.UUID, st.SeedSlot, st.Step, st.Task, st.LeftTask = 0, "", "", "", "", ""
		return save(ctx)
	}
	active := func() (bool, error) {
		id := st.VMID
		if st.Step == "clone" {
			id = st.SourceID
		}
		return s.rebuildTaskActive(ctx, st.Node, id)
	}
	whole := false // the clone's task ended well
	// Once the task has stopped, an operator can end a stuck build by
	// removing its clone. Another guest can take the freed number before the
	// next look. A failed config read alone proves nothing.
	failure := func(cause error) error {
		if free, other, err := s.C.cloneVacancy(ctx, st.VMID, st.BuildName, st.UUID); err == nil && (free || other) {
			return errors.Join(ErrImageCloneFailed, cause)
		}
		if st.Step == "clone" && !whole {
			if left, err := s.C.interruptedClone(ctx, st.Node, st.SourceID, st.VMID, st.BuildName); err == nil && left {
				st.CutOff = true
				reportLeftClone(st.Node, st.VMID, st.BuildName)
				return errors.Join(ErrImageCloneFailed, cause)
			}
		}
		return cause
	}
	if st.Step != "" && st.Task == "" {
		if busy, err := active(); err != nil || busy {
			return errors.Join(ErrBuildBusy, err)
		}
		switch st.Step {
		case "clone":
			// A crash before dispatch can leave the intended ID in another
			// guest's hands. Never infer that from a missing inventory row.
			free, other, err := s.C.cloneVacancy(ctx, st.VMID, st.BuildName, st.UUID)
			if err != nil {
				return err
			}
			if other {
				st.Lost[st.VMID] = true
			}
			if free || other {
				if err := resetTarget(); err != nil {
					return err
				}
			}
		case "discard":
			if free, err := s.C.VMIDFree(ctx, st.VMID); err != nil {
				return err
			} else if !free {
				// Recheck the failed drive task and ownership before cleanup.
				st.Step, st.Task = "drive", st.LeftTask
			}
		}
	}
	intent := func(step string) error {
		st.Step, st.Task = step, ""
		return save(ctx)
	}
	receipt := func(up UPID) error {
		st.Task = up
		if up != "" {
			return save(ctx)
		}
		return nil
	}
	// ctx is the VM ID lease's: it bounds the clone. The journal is written under the job's own, also once that lease is lost.
	clone := func(ctx context.Context, id int) (UPID, error) {
		st.VMID = id
		if err := intent("clone"); err != nil {
			return "", err
		}
		if err := s.imageSource(ctx, project, st, allowed); err != nil {
			return "", errors.Join(err, resetTarget())
		}
		up, err := s.C.CloneVM(ctx, st.Node, st.SourceID, CloneOpts{Name: st.BuildName, NewID: id, Pool: s.PoolFor(project), Full: true})
		if err == nil {
			if up == "" {
				return "", ErrBuildBusy // no receipt: check active tasks on replay
			}
			return up, receipt(up)
		}
		// A PVE rejection started nothing. A transport or gateway timeout may
		// have lost an accepted task's reply: keep its intent for observation.
		var ae *APIError
		if !errors.As(err, &ae) || ae.Status < 400 || ae.Status > 500 || ae.Status == 408 || ae.Status == 499 || vmidCreateRefused(err, id) {
			return "", err
		}
		if msg := ae.Error(); strings.Contains(msg, "VM is locked") || strings.Contains(msg, "can't lock") {
			return "", errors.Join(ErrBuildBusy, err, resetTarget())
		}
		return "", errors.Join(ErrImageCloneFailed, err, resetTarget())
	}
	for {
		var err error
		if st.VMID == 0 {
			_, _, err = s.takeVMIDSkipping(ctx, st.Lost, clone)
		}
		refused := st.Step == "clone" && st.Task == "" && vmidCreateRefused(err, st.VMID)
		if err != nil && !refused {
			return err
		}
		err = s.C.WaitTask(ctx, st.Task)
		whole = st.Step == "clone" && st.Task != "" && err == nil
		var failed *TaskFailedError
		if err != nil && (!errors.As(err, &failed) || failed.ExitStatus == "") {
			// Task history can expire while the build is on hold.
			if busy, e := active(); e == nil && !busy {
				return failure(err)
			}
			return err
		}
		if st.Step == "discard" {
			// Recover the drive failure from its task, never from stored
			// provider text. The delete may itself have lost its reply.
			if err != nil {
				return failure(&VMLeftError{VMID: st.VMID, Err: err})
			}
			err = s.C.WaitTask(ctx, st.LeftTask)
			if LeftVolume(err, st.VMID) == "" {
				return failure(ErrBuildUnproven)
			}
		}
		taken := st.Step == "clone" && (refused || vmidTaken(err, st.VMID))
		left := LeftVolume(err, st.VMID) != ""
		if taken || left && (st.Step == "clone" || st.Step == "discard") {
			if !taken {
				o := CloneOpts{Name: st.BuildName, NewID: st.VMID}
				if e := s.C.PassOver(ctx, st.Node, st.SourceID, o, err); e != nil {
					return e
				}
				if st.LeftVolumes == MaxLeftVolumes {
					return errors.Join(ErrImageCloneFailed, err)
				}
				st.LeftVolumes++
			}
			attempt := len(st.Lost)
			st.Lost[st.VMID] = true
			if err := resetTarget(); err != nil {
				return err
			}
			if taken && !sleepCtx(ctx, cloneBackoff(attempt)) {
				return ctx.Err()
			}
			continue
		}
		if st.Step == "clone" && (vmLocked(err) || s.gaveWay(ctx, st.VMID, CloneOpts{Name: st.BuildName}, err)) {
			// The source or the storage was busy, and no clone is there: as when Proxmox refuses it at once.
			return errors.Join(ErrBuildBusy, err, resetTarget())
		}
		if st.Step == "clone" && err != nil {
			return failure(err)
		}
		discard := st.Step == "drive" && left
		cfg, err := s.imageTarget(ctx, project, st)
		if err != nil {
			return failure(err)
		}
		st.UUID = vmConfigUUID(cfg)
		if st.Step == "clone" {
			// The clone has the rules of its source. An image needs no group, a server made from it gets its own, and a
			// reference would be copied into every clone of the image, also into one that is cut off in no pool.
			if err := s.dropGroupRefs(ctx, st.Node, st.VMID, func(FirewallRule) bool { return true }); err != nil {
				return err
			}
		}
		if cfg.Int("template") == 0 && HasTag(cfg.Str("tags"), TagGateway) {
			// Only the stopped clone, proven by imageTarget. Close its filter before
			// removing its inherited gateway rules and role.
			if err := s.setIPFilter(ctx, st.Node, st.VMID, "net0", nil); err != nil {
				return err
			}
			if err := s.setGatewayRules(ctx, st.Node, st.VMID, nil); err != nil {
				return err
			}
		}
		step, params, del, err := st.cleanImage(cfg)
		if err != nil {
			return err
		}
		switch {
		case cfg.Int("template") == 1:
			if step != "" || st.Step != "template" && st.Step != "publish" {
				return ErrBuildUnproven
			}
			if cfg.Str("name") == st.Name {
				return nil
			}
			step, params = "publish", map[string]string{"name": st.Name}
		case st.Step == "publish":
			return ErrBuildUnproven
		case discard:
			if step != "drive" && step != "login" { // an earlier release wrote the drive with the login still there
				return ErrBuildUnproven
			}
			step, st.LeftTask = "discard", st.Task
		case step == "":
			step = "template"
		}
		if step == st.Step && st.Task != "" {
			if failed != nil {
				// Retry a stopped, unsuccessful config or conversion only
				// after another live observation under a new lease.
				return errors.Join(ErrBuildBusy, failed, intent(step))
			}
			return ErrBuildBusy // a successful task's effect is not visible yet
		}
		if err := intent(step); err != nil {
			return err
		}
		// A VMID can change hands while the checkpoint commits. Only use the
		// config we just planned against, also passing its digest to PVE.
		live, err := s.imageTarget(ctx, project, st)
		if err != nil || !reflect.DeepEqual(live, cfg) {
			return errors.Join(ErrBuildUnproven, err)
		}
		var up UPID
		switch step {
		case "discard":
			up, err = s.C.DeleteVMConfigDisks(ctx, st.Node, st.VMID)
			if err != nil {
				return &VMLeftError{VMID: st.VMID, Err: err}
			}
		case "template":
			up, err = s.C.ToTemplate(ctx, st.Node, st.VMID)
		default:
			params["digest"] = cfg.Str("digest")
			up, err = s.C.SetVMConfig(ctx, st.Node, st.VMID, params, del...)
		}
		if err != nil {
			return err
		}
		if err := receipt(up); err != nil {
			return err
		}
	}
}
