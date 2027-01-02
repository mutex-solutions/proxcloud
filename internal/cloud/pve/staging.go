package pve

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	stagingPool      = "proxcloud-migration"
	stagingMarker    = "ProxCloud migration pool "
	stagingTagPrefix = "pc-mig-"

	// Far longer than a request to Proxmox may take. After it, a request
	// whose task ID was lost has started its task or never will.
	lostReplyGrace = 5 * time.Minute
)

var (
	ErrStagingRunning     = errors.New("the staging task is running")
	ErrStagingBusy        = errors.New("another copy holds the storage")
	ErrStagingUnresolved  = errors.New("the staging task is unresolved")
	ErrStagingStartFailed = errors.New("the server did not start")
	ErrStagingMoveRefused = errors.New("the pool move was refused")
	stagingStore          = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]*$`)
)

// StagedVM is the migration job's durable record, not an inventory snapshot. Only a
// successful task may add its own disks. Once ProjectPool is set, only the pool
// move and removal of the staging tag are allowed, even after a lost reply.
type StagedVM struct {
	Node        string            `json:"node"`
	UUID        string            `json:"uuid"`
	Name        string            `json:"name"`
	Tag         string            `json:"tag"`
	Untagged    bool              `json:"untagged,omitempty"` // only the empty VM before pool permissions apply
	PoolUUID    string            `json:"poolUuid"`           // shared by every registration of the same cluster
	VMID        int               `json:"vmid"`
	Disks       map[string]string `json:"disks"` // slot -> full config, including volume and exact size
	Task        StagingTask       `json:"task"`
	Hardware    map[string]string `json:"hardware,omitempty"` // final config, pinned until the pool move
	ProjectPool string            `json:"projectPool,omitempty"`
	HandedOver  bool              `json:"handedOver,omitempty"`
}

type StagingCopy struct {
	Source  string `json:"source"`
	Storage string `json:"storage"`
	Slot    string `json:"slot"`
	Bytes   int64  `json:"bytes"`
	EFI     bool   `json:"efi,omitempty"` // allocate the variables disk with virtio0
}

const efiTargetBytes = (4 + 128) << 20

// TargetBytes includes up to 128 MiB of rounding per volume.
func (d StagingCopy) TargetBytes() int64 {
	n := d.Bytes + 128<<20
	if d.EFI {
		n += efiTargetBytes
	}
	return n
}

type StagingTask struct {
	Action      string      `json:"action"`
	Copy        StagingCopy `json:"copy,omitzero"`
	TargetBytes int64       `json:"targetBytes,omitempty"`
	ISO         string      `json:"iso,omitempty"`
	Drivers     string      `json:"drivers,omitempty"`
	UPID        UPID        `json:"upid,omitempty"`
	Result      string      `json:"result,omitempty"` // empty = intent, then ok, off (start completed), not-sent, refused or failed
	Stopping    bool        `json:"stopping,omitempty"`
}

// Lost is a request whose task ID never reached the record. wait can settle it
// from what Proxmox shows. The other actions need the ID.
func (t StagingTask) Lost() bool {
	return t.Result == "" && t.UPID == "" && slices.Contains([]string{"create", "tag", "copy", "remove"}, t.Action)
}

// Staging has one writer. Save must commit the new record against the job's
// revision before returning, keeping each copy's UPID and result with that
// disk. On error reload the record, never retry from an old revision.
type Staging struct {
	Service *Service
	Poll    bool // return ErrStagingRunning instead of waiting inside one lease
	VM      StagedVM
	Saved   time.Time // when VM was last saved; zero never settles a lost request
	Save    func(context.Context, StagedVM) error
	// GuardMove serializes just the pool PUT with disabling the destination.
	GuardMove func(context.Context, func(context.Context) error) error
	// Under the pool/store lock, sum TargetBytes across all registrations,
	// including recent completions but excluding this intent. Other sent or
	// unresolved copies keep the store busy even after a worker dies.
	// An empty node means the store is shared across the cluster.
	Pending func(ctx context.Context, poolUUID, storage, node string) (bytes int64, busy bool, err error)
}

func (m *Staging) save(ctx context.Context, next StagedVM) error {
	if m.Save == nil {
		return errors.New("staging needs a durable record")
	}
	if err := m.Save(ctx, next); err != nil {
		return err
	}
	m.VM = next
	return nil
}

// A name alone neither claims an existing pool nor identifies a cluster. The
// first creator writes a UUID; concurrent creators read back the winner's ID.
func (p *PoolInfo) stagingID() string {
	raw, ok := strings.CutPrefix(p.Comment, stagingMarker)
	id, err := uuid.Parse(raw)
	if !ok || err != nil || id.Version() != 4 || id.String() != raw {
		return ""
	}
	return raw
}

func hasStagingTag(tags string) bool {
	return strings.Contains(";"+tags, ";"+stagingTagPrefix)
}

func stagingPoolError(pool string, err error) error {
	if poolMissing(pool, err) {
		return conflictf("Pool %s no longer exists", pool)
	}
	return err
}

func (m *Staging) memberNode(ctx context.Context, pool string) (string, error) {
	info, err := m.Service.holderPool(ctx, pool)
	if err != nil {
		return "", stagingPoolError(pool, err)
	}
	if pool == stagingPool && (m.VM.PoolUUID == "" || info.stagingID() != m.VM.PoolUUID) {
		return "", conflictf("The migration pool changed")
	}
	for _, r := range info.Members {
		if r.VMID == m.VM.VMID {
			if r.Type != "qemu" || r.Template != 0 {
				return "", conflictf("The staged VM changed type")
			}
			return r.Node, nil
		}
	}
	return "", nil
}

// Check is also the guard for guest repair. No cached inventory reads here.
func (m *Staging) Check(ctx context.Context) (VMConfig, error) {
	if m.VM.ProjectPool != "" || m.VM.HandedOver {
		return nil, conflictf("The handover has begun")
	}
	if t := m.VM.Task; t.Action != "" && t.Result == "" {
		return nil, ErrStagingUnresolved
	}
	return m.config(ctx)
}

// added names only the slots just created by a known, successful task. The
// caller checks their values before recording them. Never adopt a whole config.
func (m *Staging) config(ctx context.Context, added ...string) (VMConfig, error) {
	v, c := m.VM, m.Service.C
	node, err := m.memberNode(ctx, stagingPool)
	if err != nil {
		return nil, err
	}
	if node == "" || node != v.Node || v.VMID <= 0 || v.UUID == "" || v.Name == "" || !strings.HasPrefix(v.Tag, stagingTagPrefix) || v.Tag == stagingTagPrefix {
		return nil, conflictf("The staged VM is not in its pool or lacks an identity")
	}
	// Read current, merged and /pending. Inventory strips the digest and
	// permits a pending non-disk removal. Require an exact merged match here
	// and keep the digest for PVE to check again under the config lock.
	cur, err := m.Service.inventoryCurrentConfig(freshReads(ctx), v.Node, v.VMID, "")
	if err != nil {
		return nil, err
	}
	cfg, err := c.GetVMConfig(ctx, v.Node, v.VMID)
	if err != nil {
		return nil, err
	}
	if cfg.Str("digest") == "" || cfg.Str("lock") != "" {
		return nil, errors.New("cannot verify the staged VM's configuration")
	}
	cur["digest"] = cfg["digest"]
	tags := cfg.Str("tags")
	tagOK := HasTag(tags, v.Tag) && !hasStagingTag(removeTag(tags, v.Tag))
	if v.Untagged {
		tagOK = tags == "" && len(v.Disks) == 0
	}
	if !reflect.DeepEqual(cur, cfg) || cfg.Int("template") != 0 ||
		vmConfigUUID(cfg) != v.UUID || cfg.Str("name") != v.Name || !tagOK ||
		(cfg.Str("onboot") != "" && cfg.Str("onboot") != "0") {
		return nil, conflictf("The staged VM changed")
	}
	for key, value := range v.Hardware {
		if cfg.Str(key) != value {
			return nil, conflictf("The staged server configuration changed")
		}
	}
	if v.Hardware != nil && len(nicKeys(cfg)) != 1 {
		return nil, conflictf("The staged network card changed")
	}
	live := map[string]string{}
	for slot := range cfg {
		prefix, disk := diskSlotPrefix(slot)
		if !disk && !numberedConfigKey(slot, "efidisk") && !numberedConfigKey(slot, "tpmstate") {
			continue
		}
		if slices.Contains(added, slot) {
			continue
		}
		raw := cfg.Str(slot)
		// PVE normally omits size on unused disks. Check the recorded volume
		// before asking its store and compare the exact size in bytes too.
		if prefix == "unused" && !strings.Contains(raw, ",") && raw == diskVol(v.Disks[slot]) {
			size, err := c.VolumeSizeBytes(ctx, node, slotStorage(raw), raw)
			if err != nil {
				return nil, err
			}
			want, ok := diskSizeBytes(v.Disks[slot])
			if !ok || want != size {
				return nil, conflictf("The staged VM's unused disk changed size")
			}
			raw = v.Disks[slot]
		}
		live[slot] = raw
	}
	if !maps.Equal(live, v.Disks) {
		return nil, conflictf("The staged VM's disks changed")
	}
	return cfg, nil
}

func (m *Staging) power(ctx context.Context) (string, error) {
	v := m.VM
	st, err := m.Service.C.GetVMStatus(ctx, v.Node, v.VMID)
	if err != nil {
		return "", err
	}
	if st.Lock != "" || (st.Status != "running" && st.Status != "stopped") {
		return "", errors.New("the staged VM's power state is unknown")
	}
	return st.Status, nil
}

func (m *Staging) CheckStopped(ctx context.Context) (VMConfig, error) {
	cfg, err := m.Check(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.stopped(ctx); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (m *Staging) stopped(ctx context.Context) error {
	state, err := m.power(ctx)
	if err == nil && state != "stopped" {
		return conflictf("The staged VM is not stopped")
	}
	return err
}

func (m *Staging) finish(ctx context.Context, result string, cfg VMConfig, slots ...string) error {
	v := m.VM
	v.Task.Result = result
	if result == "not-sent" {
		// A canceled preflight read must not leave an unsent copy holding the store.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
	}
	if len(slots) > 0 {
		v.Disks = maps.Clone(v.Disks)
		if v.Disks == nil {
			v.Disks = map[string]string{}
		}
		for _, slot := range slots {
			v.Disks[slot] = cfg.Str(slot)
		}
	}
	return m.save(ctx, v)
}

// A checkpoint can take time. Pool membership isn't covered by the config
// digest, and a power request has no digest at all.
func (m *Staging) begin(ctx context.Context, v StagedVM, checked VMConfig) error {
	if err := m.save(ctx, v); err != nil {
		return err
	}
	if v.Task.Action == "create" {
		node, err := m.memberNode(ctx, stagingPool)
		if node != "" {
			err = conflictf("The staged VM number is already in use")
		}
		if err != nil {
			return errors.Join(err, m.finish(ctx, "not-sent", nil))
		}
		return nil
	}
	fresh, err := m.config(ctx)
	if err == nil && !reflect.DeepEqual(fresh, checked) {
		err = conflictf("The staged VM changed before dispatch")
	}
	action := v.Task.Action
	tool := action == "tools" || strings.HasPrefix(action, "tool-")
	needStopped := action == "remove" || action == "tag" || action == "configure" || tool && action != "tool-stop"
	if err == nil && needStopped {
		err = m.stopped(ctx)
	}
	if err != nil && (needStopped || action == "tool-stop" || action == "copy") {
		return errors.Join(err, m.finish(ctx, "not-sent", nil))
	}
	return err
}

// An intent without its own returned UPID is never matched to a task from a list.
func (m *Staging) submitted(ctx context.Context, up UPID, err error) error {
	v := m.VM
	if holderRefused(err) {
		if e := m.finish(ctx, "refused", nil); e != nil {
			return e
		}
		if v.Task.Action == "start" {
			return errors.Join(ErrStagingStartFailed, err)
		}
		return err
	}
	// Start settles its own intent by observing the VM.
	if v.Task.Action != "start" && NeverSent(err) {
		return errors.Join(err, m.finish(ctx, "not-sent", nil))
	}
	if err != nil || !v.validTask(up) {
		return errors.Join(ErrStagingUnresolved, err)
	}
	v.Task.UPID = up
	if err := m.save(ctx, v); err != nil {
		return errors.Join(ErrStagingUnresolved, err)
	}
	return nil
}

func (v StagedVM) validTask(up UPID) bool {
	if !validHolderUPID(up, holderVMIdentity{Node: v.Node, VMID: v.VMID}) {
		return false
	}
	kind := "qmconfig"
	switch v.Task.Action {
	case "create":
		kind = "qmcreate"
	case "remove":
		kind = "qmdestroy"
	case "start", "tool-start":
		kind = "qmstart"
	case "tool-stop":
		kind = "qmshutdown"
	}
	parts := strings.Split(string(up), ":")
	return parts[5] == kind && parts[6] == strconv.Itoa(v.VMID)
}

func (m *Staging) wait(ctx context.Context) error {
	t := m.VM.Task
	if t.Result != "" {
		return conflictf("The previous staging task did not succeed")
	}
	if t.Lost() {
		return m.settleLost(ctx)
	}
	if !m.VM.validTask(t.UPID) {
		return ErrStagingUnresolved
	}
	if m.Poll {
		st, err := m.Service.C.TaskStatus(ctx, t.UPID)
		if err != nil {
			return err
		}
		if st.Status == "running" {
			return ErrStagingRunning
		}
		if st.Status != "stopped" || st.ExitStatus == "" {
			return ErrStagingUnresolved
		}
		if !TaskOK(st.ExitStatus) {
			return errors.Join(errors.New("staging task failed"), m.finish(ctx, "failed", nil))
		}
		return nil
	}
	r := m.Service.C.WaitTaskBounded(ctx, t.UPID, ImportTimeout)
	if r.Outcome == TaskFailed {
		return errors.Join(r.Err, m.finish(ctx, "failed", nil))
	}
	return r.Err
}

// settleLost ends an intent without a task ID once no task can still act on it.
// Nil means the work is done and the caller checks it like a finished task's.
// Anything that is not proven stays unresolved, and nothing is removed here.
func (m *Staging) settleLost(ctx context.Context) error {
	v, c := m.VM, m.Service.C
	if m.Saved.IsZero() || time.Since(m.Saved) < lostReplyGrace {
		return ErrStagingUnresolved
	}
	active, err := c.TaskRunning(ctx, v.Node, v.VMID, "")
	if err != nil {
		return err
	}
	if active {
		return ErrStagingRunning
	}
	switch v.Task.Action {
	case "create", "remove":
		free, err := c.VMIDFree(ctx, v.VMID)
		if err != nil {
			return err
		}
		if !free {
			if _, err := m.config(ctx); err != nil {
				if err := m.numberReused(ctx, err); err != nil {
					return err
				}
				free = true
			}
		}
		if free == (v.Task.Action == "remove") {
			return nil
		}
	case "tag":
		if _, err := m.config(ctx); Unanswered(err) {
			return err
		} else if err != nil {
			return nil // no longer the untagged VM
		}
	case "copy":
		d := v.Task.Copy
		cfg, err := m.config(ctx, d.slots()...)
		if err != nil {
			return err
		}
		if cfg.Str(d.Slot) != "" {
			// Without the task's own result the disk is only good for removal.
			if err := m.checkCopied(ctx, cfg); err != nil {
				return err
			}
			return errors.Join(errors.New("the copy's task ID was lost"), m.finish(ctx, "failed", cfg, d.slots()...))
		}
		if d.EFI && cfg.Str("efidisk0") != "" {
			return conflictf("VM %d on node %s has a variables disk but no copied disk", v.VMID, v.Node)
		}
		rows, err := c.StorageContents(ctx, v.Node, d.Storage, "images", v.VMID)
		if err != nil {
			return err
		}
		for _, r := range rows {
			known := func(raw string) bool { return diskVol(raw) == r.VolID }
			if r.VMID == v.VMID && !slices.ContainsFunc(slices.Collect(maps.Values(v.Disks)), known) {
				return conflictf("No task runs, but volume %s is left and VM %d does not use it. If it is not needed, remove it on node %s with: pvesm free %s", r.VolID, v.VMID, v.Node, r.VolID)
			}
		}
	}
	if err := m.finish(ctx, "not-sent", nil); err != nil {
		return err
	}
	return ErrStagingRunning // the next turn goes on from the settled record
}

// numberReused is nil when another guest provably has the VM's number by now, so that the VM is not there. Else it
// says why config refused the VM. A create that a crash cut off is not in the pool yet, and the token cannot see it.
func (m *Staging) numberReused(ctx context.Context, held error) error {
	v := m.VM
	var conflict *ConflictError
	if !errors.As(held, &conflict) {
		return held
	}
	other, hidden, err := m.Service.C.numberTaken(ctx, RunnerVMIdentity{Name: v.Name, UUID: v.UUID, VMID: v.VMID})
	switch {
	case err != nil:
		return errors.Join(held, err)
	case other:
		return nil
	case hidden && v.Task.Action == "create":
		return conflictf("The VM number %d is in use, but the portal cannot see that VM. A create that was cut off leaves one. Compare the output of qm config %d on its node (the create ran on %s) with the name %s and the UUID %s. Only if both match, remove it with: qm unlock %d, then qm destroy %d", v.VMID, v.VMID, v.Node, v.Name, v.UUID, v.VMID, v.VMID)
	}
	return held
}

// Create sets the name and UUID first. PVE 9 checks tag permissions before
// the new VM belongs to its pool, so tag it in a separate, recorded task.
func (m *Staging) Create(ctx context.Context, node, id string) error {
	s := m.Service
	name, tag := "mig-"+id, stagingTagPrefix+id
	if !ValidVMName(node) || id == "" || !ValidVMName(name) || strings.HasPrefix(stagingPool, s.PoolPrefix) {
		return conflictf("Invalid staging identity or project pool prefix")
	}
	if t := m.VM.Task; m.VM.VMID == 0 || t.Action == "create" && t.Result == "not-sent" {
		pool, err := s.holderPool(ctx, stagingPool)
		if IsNotFound(err) {
			if err := s.C.CreatePool(ctx, stagingPool, stagingMarker+uuid.NewString()); err != nil {
				return err
			}
			pool, err = s.holderPool(ctx, stagingPool)
		}
		if err != nil {
			return err
		}
		poolID := pool.stagingID()
		if poolID == "" {
			return conflictf("Pool %s already exists and is not a migration pool", stagingPool)
		}
		_, _, err = s.takeVMID(ctx, func(ctx context.Context, n int) (UPID, error) {
			v := StagedVM{Node: node, VMID: n, Name: name, UUID: uuid.NewString(), Tag: tag, Untagged: true, PoolUUID: poolID, Task: StagingTask{Action: "create"}}
			if err := m.begin(ctx, v, nil); err != nil {
				return "", err
			}
			up, err := s.C.CreateVM(ctx, node, map[string]string{"vmid": itoa(n), "pool": stagingPool, "name": name, "smbios1": "uuid=" + v.UUID})
			return up, m.submitted(ctx, up, err)
		})
		if err != nil {
			return err
		}
	}
	v := m.VM
	if (v.Task.Action != "create" && v.Task.Action != "tag") || v.Name != name || v.Tag != tag || v.Node != node {
		return conflictf("This migration already has a VM")
	}
	if v.Task.Result == "ok" {
		_, err := m.Check(ctx)
		return err
	}
	tagUnsent := v.Task.Action == "tag" && v.Task.Result == "not-sent"
	if v.Task.Action == "create" && v.Untagged || tagUnsent {
		if !tagUnsent {
			if err := m.wait(ctx); err != nil {
				return err
			}
		}
		cfg, err := m.config(ctx)
		if err != nil {
			return err
		}
		v.Task = StagingTask{Action: "tag"}
		if err := m.begin(ctx, v, cfg); err != nil {
			return err
		}
		up, err := s.C.SetVMConfig(ctx, node, v.VMID, map[string]string{"digest": cfg.Str("digest"), "tags": tag})
		if err := m.submitted(ctx, up, err); err != nil {
			return err
		}
	}
	return m.finishCreate(ctx)
}

func (m *Staging) finishCreate(ctx context.Context) error {
	if err := m.wait(ctx); err != nil {
		return err
	}
	if m.VM.Task.Action == "tag" {
		m.VM.Untagged = false
	}
	if _, err := m.config(ctx); err != nil {
		return err
	}
	return m.finish(ctx, "ok", nil)
}

func validStagingVolume(vol string) bool {
	store, path, ok := strings.Cut(vol, ":")
	return ok && stagingStore.MatchString(store) && path != "" && !strings.ContainsAny(path, ",\x00\r\n")
}

func (d StagingCopy) slots() []string {
	if d.EFI {
		return []string{d.Slot, "efidisk0"}
	}
	return []string{d.Slot}
}

// CopyDisk copies one import volume, whether from a file store or an import
// plugin. A replay observes only its recorded task, never another config write.
func (m *Staging) CopyDisk(ctx context.Context, d StagingCopy, headroomPct float64) error {
	v := m.VM
	if !numberedConfigKey(d.Slot, "virtio") || !validStagingVolume(d.Source) || !stagingStore.MatchString(d.Storage) || d.Bytes <= 0 || headroomPct < 0 {
		return conflictf("Invalid disk import")
	}
	same := v.Task.Action == "copy" && v.Task.Copy == d
	if same && v.Task.Result == "ok" {
		_, err := m.Check(ctx)
		return err
	}
	retry := same && v.Task.Result == "not-sent" && v.Task.UPID == ""
	if !same || retry {
		ready := v.Task.Result == "ok" && (v.Task.Action == "create" || v.Task.Action == "tag" || v.Task.Action == "copy")
		if v.Untagged || (!ready && !retry) || v.Disks[d.Slot] != "" || d.EFI && (d.Slot != "virtio0" || len(v.Disks) != 0) {
			return conflictf("The staged VM is not ready for this disk")
		}
		s := m.Service
		if s.FirewallLock == nil || m.Pending == nil {
			return errors.New("staging needs a store lock and pending copies")
		}
		stores, err := s.C.NodeStorages(ctx, v.Node)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(stores, func(r NodeStorage) bool { return r.Storage == d.Storage })
		if i < 0 {
			return conflictf("The target store is no longer on this node")
		}
		key, node := "pve-migration-"+v.PoolUUID+"-"+d.Storage, ""
		if stores[i].Shared == 0 {
			key, node = key+":"+v.Node, v.Node
		}
		// If the worker dies or the reply is lost, the saved intent still
		// keeps other copies out via Pending, with the same node scope.
		work, release, acquired, err := s.FirewallLock(ctx, key, time.Minute, 0)
		if err != nil {
			return err
		}
		if !acquired {
			return ErrStagingBusy
		}
		defer release()
		ctx = work
		if err := m.sendCopy(ctx, d, node, headroomPct); err != nil {
			return err
		}
	}
	if err := m.wait(ctx); err != nil {
		return err
	}
	cfg, err := m.config(ctx, d.slots()...)
	if err != nil {
		return err
	}
	if err := m.checkCopied(ctx, cfg); err != nil {
		return err
	}
	return m.finish(ctx, "ok", cfg, d.slots()...)
}

// checkCopied checks the new disks of the recorded copy against its store and size.
func (m *Staging) checkCopied(ctx context.Context, cfg VMConfig) error {
	v, d, limit := m.VM, m.VM.Task.Copy, m.VM.Task.TargetBytes
	if d.EFI {
		limit -= efiTargetBytes
	}
	raw := cfg.Str(d.Slot)
	size, ok := diskSizeBytes(raw)
	vol := diskVol(raw)
	if !ok || size < d.Bytes || size > limit || slotStorage(vol) != d.Storage || strings.Contains(raw, "media=cdrom") {
		return conflictf("The copied disk does not match its recorded store and size")
	}
	for _, other := range v.Disks {
		if diskVol(other) == vol {
			return conflictf("The copied disk is not a new volume")
		}
	}
	rows, err := m.Service.C.StorageContents(ctx, v.Node, d.Storage, "images", v.VMID)
	if err != nil {
		return err
	}
	owned := func(vol string, size int64) bool {
		return slices.ContainsFunc(rows, func(r StorageContent) bool {
			return r.VMID == v.VMID && r.VolID == vol && r.Size == size
		})
	}
	if !owned(vol, size) {
		return conflictf("The staged VM does not own the copied disk")
	}
	if d.EFI {
		raw := cfg.Str("efidisk0")
		efi, opts := diskVol(raw), strings.Split(raw, ",")
		n, ok := diskSizeBytes(raw)
		if cfg.Str("bios") != "ovmf" || !slices.Contains(opts, "efitype=4m") || slices.Contains(opts, "pre-enrolled-keys=1") ||
			!ok || n > efiTargetBytes || efi == vol || slotStorage(efi) != d.Storage || !owned(efi, n) {
			return conflictf("The staged VM has the wrong EFI variables disk")
		}
	}
	return nil
}

func (m *Staging) sendCopy(ctx context.Context, d StagingCopy, storeNode string, headroomPct float64) error {
	v, s := m.VM, m.Service
	cfg, err := m.CheckStopped(ctx)
	if err != nil {
		return err
	}
	target := d.TargetBytes()
	if target < d.Bytes {
		return conflictf("The disk is too large to import")
	}
	v.Task = StagingTask{Action: "copy", Copy: d, TargetBytes: target}
	if err := m.begin(ctx, v, cfg); err != nil {
		return err
	}
	// Normal creates do not take this lock. Recheck space and then power,
	// which is not part of the configuration digest.
	if err = m.copyRoom(ctx, storeNode, headroomPct); err == nil {
		err = m.stopped(ctx)
	}
	if err != nil {
		return errors.Join(err, m.finish(ctx, "not-sent", nil))
	}
	params := map[string]string{"digest": cfg.Str("digest"), d.Slot: d.Storage + ":0,import-from=" + d.Source}
	if d.EFI {
		params["bios"], params["efidisk0"] = "ovmf", d.Storage+":0,efitype=4m,pre-enrolled-keys=0"
	}
	up, err := s.C.SetVMConfig(ctx, v.Node, v.VMID, params)
	return m.submitted(ctx, up, err)
}

func (m *Staging) copyRoom(ctx context.Context, storeNode string, headroomPct float64) error {
	v, d := m.VM, m.VM.Task.Copy
	held, busy, err := m.Pending(ctx, v.PoolUUID, d.Storage, storeNode)
	if err != nil {
		return err
	}
	if busy {
		return ErrStagingBusy
	}
	if held < 0 {
		return conflictf("Another copy is pending on storage %s", d.Storage)
	}
	var row NodeStorage
	if err := m.Service.C.get(ctx, "/nodes/"+v.Node+"/storage/"+d.Storage+"/status", nil, &row); err != nil {
		return err
	}
	if row.Total <= 0 || row.Avail > row.Total || held > row.Avail || !StorageHasRoom(StorageNodeState{
		Active: row.Active == 1 && row.Enabled == 1, Total: row.Total, Avail: row.Avail - held,
	}, v.Task.TargetBytes, headroomPct) {
		return fmt.Errorf("%w: %s", ErrStorageFull, d.Storage)
	}
	return nil
}

// StopCopy only signals the recorded worker, once. If the copy holds the VM
// lock or has already changed the config, drain it instead. Either way the
// caller still settles the UPID and checks the resulting disks before removal.
func (m *Staging) StopCopy(ctx context.Context) error {
	v := m.VM
	t := v.Task
	if t.Action != "copy" || t.Result != "" || t.Stopping || !v.validTask(t.UPID) || v.HandedOver || v.ProjectPool != "" {
		return nil
	}
	st, err := m.Service.C.TaskStatus(ctx, t.UPID)
	if err != nil || st.Status != "running" {
		return err
	}
	if _, err := m.config(ctx); err != nil {
		return nil
	}
	v.Task.Stopping = true
	if err := m.save(ctx, v); err != nil {
		return err
	}
	if _, err := m.config(ctx); err != nil {
		return nil
	}
	return m.Service.C.StopTask(ctx, t.UPID)
}

// Remove never adopts an unknown disk or sweeps unreferenced volumes. A
// restart after dispatch can only observe the recorded destroy task.
func (m *Staging) Remove(ctx context.Context) error {
	v, c := m.VM, m.Service.C
	if v.HandedOver || v.ProjectPool != "" {
		return conflictf("The handover has begun")
	}
	if (v.Task.Action == "create" && v.Task.Result == "not-sent") || (v.Task.Action == "remove" && v.Task.Result == "ok") {
		return nil
	}
	// On cancellation, settle the recorded task without starting a tag write.
	if v.Task.Result == "" && (v.Task.Action == "create" || v.Task.Action == "tag") {
		if err := m.finishCreate(ctx); err != nil && m.VM.Task.Result != "failed" {
			return err
		}
		v = m.VM
	}
	if v.Task.Action != "remove" || v.Task.Result != "" {
		if v.Task.Result == "" {
			return ErrStagingUnresolved
		}
		active, err := c.TaskRunning(ctx, v.Node, v.VMID, "")
		if err != nil {
			return err
		}
		if active {
			return ErrStagingRunning
		}
		if v.Task.Action == "create" && v.Task.Result != "ok" {
			free, err := c.VMIDFree(ctx, v.VMID)
			if err != nil || free {
				return err
			}
		}
		cfg, err := m.CheckStopped(ctx)
		if err != nil {
			return err
		}
		v.Task = StagingTask{Action: "remove"}
		if err := m.begin(ctx, v, cfg); err != nil {
			return err
		}
		up, err := c.DeleteVMConfigDisks(ctx, v.Node, v.VMID)
		if err := m.submitted(ctx, up, err); err != nil {
			return err
		}
	}
	if err := m.wait(ctx); err != nil {
		return err
	}
	return m.finish(ctx, "ok", nil)
}

func toolHardware(cfg VMConfig) bool {
	for k := range cfg {
		if numberedConfigKey(k, "net") || numberedConfigKey(k, "hostpci") || numberedConfigKey(k, "usb") || k == "args" {
			return false
		}
	}
	// The CD probes for a loader using its own firmware. The variables disk
	// is already part of the checked guest disk set, not a temporary tool.
	if cfg.Str("efidisk0") != "" {
		return cfg.Str("bios") == "ovmf"
	}
	return cfg.Str("bios") == "" || cfg.Str("bios") == "seabios"
}

// BootTools boots only the repair CD, never falling back to a guest disk.
func (m *Staging) BootTools(ctx context.Context, iso, drivers string) error {
	v := m.VM
	cds := map[string]string{"ide2": iso}
	if drivers != "" {
		cds["ide3"] = drivers
	}
	for _, vol := range cds {
		if !validStagingVolume(vol) || !strings.HasPrefix(strings.SplitN(vol, ":", 2)[1], "iso/") || !strings.HasSuffix(vol, ".iso") {
			return conflictf("Invalid tool ISO")
		}
	}
	if v.Task.Action == "copy" && v.Task.Result == "ok" || v.Task.Action == "tools" && v.Task.Result == "not-sent" {
		cfg, err := m.CheckStopped(ctx)
		if err != nil {
			return err
		}
		if !toolHardware(cfg) || cfg.Str("ide2") != "" || cfg.Str("ide3") != "" {
			return conflictf("Check the staged VM's isolation, firmware and CD slots")
		}
		params := map[string]string{"digest": cfg.Str("digest"), "boot": "order=ide2", "cores": "2", "memory": "4096", "agent": "1", "vga": "std"}
		for slot, vol := range cds {
			params[slot] = vol + ",media=cdrom"
		}
		v.Task = StagingTask{Action: "tools", ISO: iso, Drivers: drivers}
		if err := m.begin(ctx, v, cfg); err != nil {
			return err
		}
		up, err := m.Service.C.SetVMConfig(ctx, v.Node, v.VMID, params)
		if err := m.submitted(ctx, up, err); err != nil {
			return err
		}
	}
	t := m.VM.Task
	if t.ISO != iso || t.Drivers != drivers || (t.Action != "tools" && t.Action != "tool-start") {
		return conflictf("The staged VM is not ready for this tool ISO")
	}
	if t.Action == "tools" && t.Result == "" {
		if err := m.finishToolCD(ctx); err != nil {
			return err
		}
	}
	if err := m.start(ctx, "tool-start"); err != nil {
		return err
	}
	return m.CheckTools(ctx, iso)
}

func (m *Staging) finishToolCD(ctx context.Context) error {
	if err := m.wait(ctx); err != nil {
		return err
	}
	t := m.VM.Task
	slots := []string{"ide2"}
	if t.Drivers != "" {
		slots = append(slots, "ide3")
	}
	cfg, err := m.config(ctx, slots...)
	if err != nil {
		return err
	}
	cds := []string{t.ISO, t.Drivers}
	for i, slot := range slots {
		if diskVol(cfg.Str(slot)) != cds[i] || !slices.Contains(strings.Split(cfg.Str(slot), ","), "media=cdrom") {
			return conflictf("The staged VM has the wrong CD in %s", slot)
		}
	}
	return m.finish(ctx, "ok", cfg, slots...)
}

func guestBoot(cfg VMConfig) bool {
	first, _, _ := strings.Cut(cfg.Str("boot"), ";")
	return bootSlot(cfg) != "" && first == "order="+bootSlot(cfg)
}

// Start is the guest start, before handover. A nil error with Task.Result ==
// "off" means hand over stopped and ask the owner to press Start. Only a
// proven refusal or a failed task with the VM off permits a new user decision.
func (m *Staging) Start(ctx context.Context) error { return m.start(ctx, "start") }

func (m *Staging) start(ctx context.Context, action string) error {
	v, c := m.VM, m.Service.C
	if v.ProjectPool != "" || v.HandedOver {
		return conflictf("The handover has begun")
	}
	unsent := action == "tool-start" && v.Task.Action == action && v.Task.Result == "not-sent"
	if v.Task.Action != action || unsent {
		if !unsent && (v.Task.Result != "ok" || v.Task.Action == "start") {
			return ErrStagingUnresolved
		}
		cfg, err := m.CheckStopped(ctx)
		if err != nil {
			return err
		}
		if action == "tool-start" {
			if !toolBoot(cfg) {
				return conflictf("The repair boot configuration changed")
			}
		} else if !guestBoot(cfg) {
			return conflictf("The guest boot disk is not configured")
		}
		v.Task = StagingTask{Action: action, ISO: v.Task.ISO, Drivers: v.Task.Drivers}
		if err := m.begin(ctx, v, cfg); err != nil {
			return err
		}
		// StartVM may also change the display. This VM has no implicit config writes.
		up, err := c.vmPower(ctx, v.Node, v.VMID, "start", nil)
		if err := m.submitted(ctx, up, err); err != nil {
			return err
		}
	}
	t := m.VM.Task
	switch t.Result {
	case "ok", "off":
		return nil
	case "failed", "refused":
		return ErrStagingStartFailed
	}
	if action == "tool-start" {
		if err := m.wait(ctx); err != nil {
			return err
		}
		return m.finish(ctx, "ok", nil)
	}
	result := BoundedTaskResult{Outcome: TaskUncertain}
	if t.UPID != "" {
		if !m.VM.validTask(t.UPID) {
			return ErrStagingUnresolved
		}
		result = c.WaitTaskBounded(ctx, t.UPID, opTimeout)
	}
	if result.Outcome == TaskUncertain {
		active, err := c.TaskRunning(ctx, v.Node, v.VMID, "")
		if err != nil || active {
			return errors.Join(ErrStagingUnresolved, result.Err, err)
		}
	}
	if _, err := m.config(ctx); err != nil {
		return err
	}
	state, err := m.power(ctx)
	if err != nil {
		return err
	}
	if state == "running" {
		return m.finish(ctx, "ok", nil)
	}
	if result.Outcome == TaskFailed {
		if err := m.finish(ctx, "failed", nil); err != nil {
			return err
		}
		return errors.Join(ErrStagingStartFailed, result.Err)
	}
	// A delayed request may not have registered a task yet. Only a completed
	// start proves it cannot turn this stopped VM on after the pool move.
	if result.Outcome != TaskSucceeded {
		return conflictf("The start request may still take effect")
	}
	return m.finish(ctx, "off", nil)
}

// ConfirmHandover verifies an already requested move and removes our tag.
// A tenant operation can finish this receipt, never initiate the move.
func (m *Staging) ConfirmHandover(ctx context.Context, projectID string) (bool, error) {
	v, s := m.VM, m.Service
	if v.ProjectPool == "" || v.ProjectPool != s.PoolFor(projectID) {
		return false, conflictf("The handover has not begun for this project")
	}
	stagedNode, err := m.memberNode(ctx, stagingPool)
	if err != nil {
		return false, err
	}
	projectNode, err := m.memberNode(ctx, v.ProjectPool)
	if err != nil {
		return false, err
	}
	if (stagedNode == "") == (projectNode == "") {
		return false, conflictf("Cannot confirm which pool owns the staged VM")
	}
	if projectNode == "" {
		return false, nil
	}
	// The customer may already have renamed, stopped or moved it.
	cfg, err := s.C.GetVMConfigCurrent(ctx, projectNode, v.VMID)
	if err != nil {
		return false, err
	}
	if len(cfg) == 0 {
		return false, errors.New("missing project VM configuration")
	}
	if v.UUID == "" || vmConfigUUID(cfg) != v.UUID {
		return false, conflictf("The project VM has a different UUID")
	}
	// Remove only our tag. A synchronous, digest-checked PUT preserves
	// project edits and a lost reply is settled by the next read.
	if tags := cfg.Str("tags"); HasTag(tags, v.Tag) {
		if cfg.Str("digest") == "" {
			return false, errors.New("cannot verify the project VM's configuration")
		}
		form := formVals{"digest": cfg.Str("digest"), "tags": removeTag(tags, v.Tag)}
		if form["tags"] == "" {
			form["delete"] = "tags"
		}
		if err := s.C.put(ctx, qemuPath(projectNode, v.VMID)+"/config", form.values(), nil); err != nil {
			return false, err
		}
	}
	return true, nil
}

// MoveToProject also handles a file import whose owner opted out of Start.
// PVE has no UPID for a pool change and an already-member PUT fails. Read both
// pools on every recovery, and only ever repeat a move from staging.
func (m *Staging) MoveToProject(ctx context.Context, projectID string) error {
	v, s := m.VM, m.Service
	target := s.PoolFor(projectID)
	if projectID == "" || strings.ContainsAny(projectID, "/\\") || target == stagingPool || (v.ProjectPool != "" && v.ProjectPool != target) {
		return conflictf("Invalid project pool for handover")
	}
	if v.HandedOver {
		return nil
	}
	if v.ProjectPool == "" {
		if v.Task.Result != "ok" && !(v.Task.Action == "start" && v.Task.Result == "off") {
			return ErrStagingUnresolved
		}
		cfg, err := m.Check(ctx)
		if err != nil {
			return err
		}
		if !guestBoot(cfg) {
			return conflictf("The guest boot disk is not configured")
		}
		v.ProjectPool = target
		if err := m.save(ctx, v); err != nil {
			return err
		}
	}
	refused := false
	for sent := false; ; sent = true {
		confirmed, err := m.ConfirmHandover(ctx, projectID)
		if err != nil {
			return err
		}
		if confirmed {
			v.HandedOver = true
			return m.save(ctx, v)
		}
		if sent && !refused {
			return ErrStagingUnresolved // accepted, but the move is not visible yet
		}
		cfg, err := m.config(ctx)
		if err != nil {
			return err
		}
		if refused { // both pools and the exact staged VM have been checked again
			return ErrStagingMoveRefused
		}
		if !guestBoot(cfg) {
			return conflictf("The guest boot disk is not configured")
		}
		if v.Task.Action != "start" {
			state, err := m.power(ctx)
			if err != nil {
				return err
			}
			if state != "stopped" {
				return conflictf("The server must be stopped for handover without a start")
			}
		}
		move := func(ctx context.Context) error { return s.C.moveStagedVM(ctx, target, v.VMID) }
		if m.GuardMove != nil {
			err = m.GuardMove(ctx, move)
		} else {
			err = move(ctx)
		}
		if err != nil {
			err = stagingPoolError(target, err)
			var ae *APIError
			// A VM lock is temporary. A lost reply is not a refusal either.
			if !errors.Is(err, ErrStagingMoveRefused) && !(errors.As(err, &ae) && ae.Status < 500 && holderRefused(err)) {
				return err
			}
			refused = true
		}
	}
}
