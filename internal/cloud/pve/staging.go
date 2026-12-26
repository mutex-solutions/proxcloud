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
)

var (
	ErrStagingUnresolved  = errors.New("the staging task is unresolved")
	ErrStagingStartFailed = errors.New("the server did not start")
	stagingStore          = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]*$`)
)

// StagedVM is the migration job's durable record, not an inventory snapshot. Only a
// successful task may add its own disks. Once ProjectPool is set, only the pool
// move and removal of the staging tag are allowed, even after a lost reply.
type StagedVM struct {
	Node, UUID, Name, Tag string
	PoolUUID              string // shared by every registration of the same cluster
	VMID                  int
	Disks                 map[string]string // slot -> full config value, including volume and exact size
	Task                  StagingTask
	ProjectPool           string
	HandedOver            bool
}

type StagingCopy struct {
	Source, Storage, Slot string
	Bytes                 int64
}

type StagingTask struct {
	Action       string
	Copy         StagingCopy
	TargetBytes  int64 // maximum allocation reserved for this copy
	ISO, Drivers string
	UPID         UPID
	Result       string // empty = intent, then ok, off (start uncertain), not-sent, refused or failed
}

// Staging has one writer. Save must commit the new record against the job's
// revision before returning, keeping each copy's UPID and result with that
// disk. On error reload the record, never retry from an old revision.
type Staging struct {
	Service *Service
	VM      StagedVM
	Save    func(context.Context, StagedVM) error
	// Under the pool/store lock, sum TargetBytes across all registrations,
	// including recent completions but excluding this intent. Other sent or
	// unresolved copies keep the store busy even after a worker dies.
	Pending func(ctx context.Context, poolUUID, storage string) (bytes int64, busy bool, err error)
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

func (m *Staging) memberNode(ctx context.Context, pool string) (string, error) {
	info, err := m.Service.holderPool(ctx, pool)
	if err != nil {
		return "", err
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
	cur["digest"] = cfg["digest"]
	tags := cfg.Str("tags")
	if !reflect.DeepEqual(cur, cfg) || cfg.Str("digest") == "" || cfg.Int("template") != 0 ||
		vmConfigUUID(cfg) != v.UUID || cfg.Str("name") != v.Name || !HasTag(tags, v.Tag) ||
		hasStagingTag(removeTag(tags, v.Tag)) ||
		(cfg.Str("onboot") != "" && cfg.Str("onboot") != "0") {
		return nil, conflictf("The staged VM changed or is locked")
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
		return "", conflictf("The staged VM's power state is unknown")
	}
	return st.Status, nil
}

func (m *Staging) stopped(ctx context.Context) (VMConfig, error) {
	cfg, err := m.Check(ctx)
	if err != nil {
		return nil, err
	}
	state, err := m.power(ctx)
	if err != nil {
		return nil, err
	}
	if state != "stopped" {
		return nil, conflictf("The staged VM is not stopped")
	}
	return cfg, nil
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
			return conflictf("The staged VM number is already in use")
		}
		return err
	}
	fresh, err := m.config(ctx)
	if err == nil && !reflect.DeepEqual(fresh, checked) {
		err = conflictf("The staged VM changed before dispatch")
	}
	if err != nil && v.Task.Action == "copy" {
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
	case "start", "tool-start":
		kind = "qmstart"
	}
	parts := strings.Split(string(up), ":")
	return parts[5] == kind && parts[6] == strconv.Itoa(v.VMID)
}

func (m *Staging) wait(ctx context.Context) error {
	t := m.VM.Task
	if t.Result != "" {
		return conflictf("The previous staging task did not succeed")
	}
	if !m.VM.validTask(t.UPID) {
		return ErrStagingUnresolved
	}
	r := m.Service.C.WaitTaskBounded(ctx, t.UPID, ImportTimeout)
	if r.Outcome == TaskFailed {
		return errors.Join(r.Err, m.finish(ctx, "failed", nil))
	}
	return r.Err
}

// Create makes an empty, stopped VM with its identity in the first request.
func (m *Staging) Create(ctx context.Context, node, id string) error {
	s := m.Service
	name, tag := "mig-"+id, stagingTagPrefix+id
	if !ValidVMName(node) || id == "" || !ValidVMName(name) || strings.HasPrefix(stagingPool, s.PoolPrefix) {
		return conflictf("Invalid staging identity or project pool prefix")
	}
	if m.VM.VMID == 0 {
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
		_, _, err = s.takeVMID(ctx, func(n int) (UPID, error) {
			v := StagedVM{Node: node, VMID: n, Name: name, UUID: uuid.NewString(), Tag: tag, PoolUUID: poolID, Task: StagingTask{Action: "create"}}
			if err := m.begin(ctx, v, nil); err != nil {
				return "", err
			}
			up, err := s.C.CreateVM(ctx, node, map[string]string{"vmid": itoa(n), "pool": stagingPool, "name": name, "tags": tag, "smbios1": "uuid=" + v.UUID})
			return up, m.submitted(ctx, up, err)
		})
		if err != nil {
			return err
		}
	}
	v := m.VM
	if v.Task.Action != "create" || v.Name != name || v.Tag != tag || v.Node != node {
		return conflictf("This migration already has a VM")
	}
	if v.Task.Result == "ok" {
		_, err := m.Check(ctx)
		return err
	}
	if err := m.wait(ctx); err != nil {
		return err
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
		ready := v.Task.Result == "ok" && (v.Task.Action == "create" || v.Task.Action == "copy")
		if (!ready && !retry) || v.Disks[d.Slot] != "" {
			return conflictf("The staged VM is not ready for this disk")
		}
		s := m.Service
		if s.FirewallLock == nil || m.Pending == nil {
			return errors.New("staging needs a store lock and pending copies")
		}
		// Serialize through completion. If the worker dies or the reply is
		// lost, the saved intent still keeps other copies out via Pending.
		release, acquired, err := s.FirewallLock(ctx, "pve-migration-"+v.PoolUUID+"-"+d.Storage, time.Minute, 0)
		if err != nil {
			return err
		}
		if !acquired {
			return conflictf("Storage %s is busy", d.Storage)
		}
		defer release()
		if err := m.sendCopy(ctx, d, headroomPct); err != nil {
			return err
		}
	}
	if err := m.wait(ctx); err != nil {
		return err
	}
	cfg, err := m.config(ctx, d.Slot)
	if err != nil {
		return err
	}
	raw := cfg.Str(d.Slot)
	size, ok := diskSizeBytes(raw)
	vol := diskVol(raw)
	if !ok || size < d.Bytes || size > m.VM.Task.TargetBytes || slotStorage(vol) != d.Storage || strings.Contains(raw, "media=cdrom") {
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
	if !slices.ContainsFunc(rows, func(r StorageContent) bool {
		return r.VMID == v.VMID && r.VolID == vol && r.Size == size
	}) {
		return conflictf("The staged VM does not own the copied disk")
	}
	return m.finish(ctx, "ok", cfg, d.Slot)
}

func (m *Staging) sendCopy(ctx context.Context, d StagingCopy, headroomPct float64) error {
	v, s := m.VM, m.Service
	cfg, err := m.stopped(ctx)
	if err != nil {
		return err
	}
	// Reserve up to 128 MiB for rounding, regardless of the storage type.
	target := d.Bytes + 128<<20
	if target < d.Bytes {
		return conflictf("The disk is too large to import")
	}
	v.Task = StagingTask{Action: "copy", Copy: d, TargetBytes: target}
	if err := m.begin(ctx, v, cfg); err != nil {
		return err
	}
	// Normal creates do not take this lock. Read free space last, and settle
	// only a known pre-dispatch failure as safe to retry.
	if err := m.copyRoom(ctx, headroomPct); err != nil {
		return errors.Join(err, m.finish(ctx, "not-sent", nil))
	}
	up, err := s.C.SetVMConfig(ctx, v.Node, v.VMID, map[string]string{"digest": cfg.Str("digest"), d.Slot: d.Storage + ":0,import-from=" + d.Source})
	return m.submitted(ctx, up, err)
}

func (m *Staging) copyRoom(ctx context.Context, headroomPct float64) error {
	v, d := m.VM, m.VM.Task.Copy
	held, busy, err := m.Pending(ctx, v.PoolUUID, d.Storage)
	if err != nil {
		return err
	}
	if busy || held < 0 {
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

func isolatedTools(cfg VMConfig) bool {
	for k := range cfg {
		if numberedConfigKey(k, "net") || numberedConfigKey(k, "hostpci") || k == "args" {
			return false
		}
	}
	return true
}

// BootTools boots only the repair CD, never falling back to a guest disk.
func (m *Staging) BootTools(ctx context.Context, iso, drivers string) error {
	v := m.VM
	cds := map[string]string{"ide2": iso}
	slots := []string{"ide2"}
	if drivers != "" {
		cds["ide3"] = drivers
		slots = append(slots, "ide3")
	}
	for _, vol := range cds {
		if !validStagingVolume(vol) || !strings.HasPrefix(strings.SplitN(vol, ":", 2)[1], "iso/") || !strings.HasSuffix(vol, ".iso") {
			return conflictf("Invalid tool ISO")
		}
	}
	if v.Task.Action == "copy" && v.Task.Result == "ok" {
		cfg, err := m.stopped(ctx)
		if err != nil {
			return err
		}
		if !isolatedTools(cfg) || cfg.Str("ide2") != "" || cfg.Str("ide3") != "" {
			return conflictf("The staged VM is not isolated or its CD slots are occupied")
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
		if err := m.wait(ctx); err != nil {
			return err
		}
		cfg, err := m.config(ctx, slots...)
		if err != nil {
			return err
		}
		for slot, vol := range cds {
			if diskVol(cfg.Str(slot)) != vol || !slices.Contains(strings.Split(cfg.Str(slot), ","), "media=cdrom") {
				return conflictf("The staged VM has the wrong CD in %s", slot)
			}
		}
		if err := m.finish(ctx, "ok", cfg, slots...); err != nil {
			return err
		}
	}
	return m.start(ctx, "tool-start")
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
	if v.Task.Action != action {
		if v.Task.Result != "ok" || v.Task.Action == "start" {
			return ErrStagingUnresolved
		}
		cfg, err := m.stopped(ctx)
		if err != nil {
			return err
		}
		if action == "tool-start" {
			if !isolatedTools(cfg) || cfg.Str("boot") != "order=ide2" || cfg.Int("cores") < 2 || cfg.Int("memory") < 4096 {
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
	if action == "tool-start" {
		return ErrStagingUnresolved
	}
	return m.finish(ctx, "off", nil)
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
	for sent := false; ; sent = true {
		stagedNode, err := m.memberNode(ctx, stagingPool)
		if err != nil {
			return err
		}
		projectNode, err := m.memberNode(ctx, target)
		if err != nil {
			return err
		}
		if (stagedNode == "") == (projectNode == "") {
			return conflictf("Cannot confirm which pool owns the staged VM")
		}
		if projectNode != "" {
			// The customer may already have renamed, stopped or moved it.
			cfg, err := s.C.GetVMConfigCurrent(ctx, projectNode, v.VMID)
			if err != nil {
				return err
			}
			if v.UUID == "" || vmConfigUUID(cfg) != v.UUID {
				return conflictf("The project VM has a different UUID")
			}
			// Remove only our tag. A synchronous, digest-checked PUT preserves
			// project edits and a lost reply is settled by the next read.
			if tags := cfg.Str("tags"); HasTag(tags, v.Tag) {
				if cfg.Str("digest") == "" {
					return conflictf("Cannot verify the project VM's configuration")
				}
				form := formVals{"digest": cfg.Str("digest"), "tags": removeTag(tags, v.Tag)}
				if form["tags"] == "" {
					form["delete"] = "tags"
				}
				if err := s.C.put(ctx, qemuPath(projectNode, v.VMID)+"/config", form.values(), nil); err != nil {
					return err
				}
			}
			v.HandedOver = true
			return m.save(ctx, v)
		}
		if sent {
			return conflictf("The pool move is not visible yet")
		}
		cfg, err := m.config(ctx)
		if err != nil {
			return err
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
		if err := s.C.moveStagedVM(ctx, target, v.VMID); err != nil {
			return err
		}
	}
}
