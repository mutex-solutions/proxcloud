package pve

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const RunnerVMPool = "proxcloud-runners"

var ErrRunnerVMIdentity = errors.New("pve: runner VM identity or isolation cannot be proven")

// RunnerCheckError is ErrRunnerVMIdentity with the name of the failed check: a fixed text, safe to log.
type RunnerCheckError struct{ Check string }

func (e *RunnerCheckError) Error() string { return ErrRunnerVMIdentity.Error() + ": " + e.Check }
func (e *RunnerCheckError) Unwrap() error { return ErrRunnerVMIdentity }

// RunnerObservation represents an owned, unlocked VM or authoritative cluster
// absence. Lack of a visible row or a provider error is neither.
type RunnerObservation struct {
	UUID    string
	Stopped bool
	Absent  bool
	Status  *VMStatus // of a present VM: what Proxmox said of it, for its disk counters
}

type RunnerVMIdentity struct {
	Cluster, Node, Name, UUID, Store string
	VMID, TemplateID                 int
}

// RunnerSource checks the current private template, the single root disk and
// its actual local linked-capable store. No hardware, external seed, network,
// or disks written by a different guest can be inherited during this slice.
func (c *Client) RunnerSource(ctx context.Context, node string, id int, version, storage string, diskGiB int) error {
	rows, err := c.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	image, ok := RunnerTemplate(rows, node)
	if !ok || image.VMID != id || image.Version != version || diskGiB < image.DiskGb {
		return ErrRunnerVMIdentity
	}
	cfg, err := c.GetVMConfig(ctx, node, id)
	if err != nil {
		return err
	}
	tags := cfg.Str("tags")
	if !hasTag(tags, TagRunnerImage) || hasTag(tags, TagTemplatePub) || hasTag(tags, TagTemplateWithdrawn) || TagValue(tags, TagTemplateImage) != RunnerImageSlug || TagValue(tags, TagTemplateVersion) != version {
		return ErrRunnerVMIdentity
	}
	root, ok := RunnerTemplateRoot(cfg, storage, id)
	if !ok || diskGiB < 1 || diskGiB > 1<<20 || root > int64(diskGiB)<<30 {
		return ErrRunnerVMIdentity
	}
	caps, err := c.DetectStorage(ctx)
	if err != nil {
		return err
	}
	s := caps[storage]
	if !RunnerLinkedStore(s, node) {
		return ErrRunnerVMIdentity
	}
	return nil
}

// RunnerTemplateRoot applies the same detached hardware contract before a staged
// template's smoke test and before a production clone. A caller also proves ownership.
func RunnerTemplateRoot(cfg VMConfig, storage string, id int) (int64, bool) {
	if cfg.Str("template") != "1" || cfg.Str("lock") != "" || (cfg.Str("onboot") != "" && cfg.Str("onboot") != "0") || !runnerIsolatedConfig(cfg) {
		return 0, false
	}
	return runnerRoot(cfg, storage, id, 0, true)
}

func RunnerLinkedStore(s StorageCapability, node string) bool {
	return s.LinkedClone && !s.Shared && (s.Type == "lvmthin" || s.Type == "zfspool") && s.HasContent("images") && s.Nodes[node].Active
}

// RunnerLifeSMBIOS preserves the clone UUID. No URL, seed or credential is accepted.
func RunnerLifeSMBIOS(cfg VMConfig, minutes int) (string, error) {
	if vmConfigUUID(cfg) == "" || minutes < 1 || minutes > 7530 {
		return "", ErrRunnerVMIdentity
	}
	return smbiosWithSerial(cfg.Str("smbios1"), "pc-runner-life-"+strconv.Itoa(minutes)), nil
}

var runnerExternalDevice = regexp.MustCompile(`^(net|ipconfig|hostpci|usb|virtiofs|serial|parallel|unused|rng|tpmstate|efidisk|ivshmem)[0-9]+$`)

func runnerIsolatedConfig(cfg VMConfig) bool {
	for k := range cfg {
		v := cfg.Str(k)
		if v == "" {
			continue
		}
		if strings.HasPrefix(k, "serial") && (v == "socket" || v == "none") {
			continue
		}
		if runnerExternalDevice.MatchString(k) || slices.Contains([]string{"args", "hookscript", "cicustom", "sshkeys", "cipassword", "ciuser", "vmstate", "ivshmem", "audio0"}, k) {
			return false
		}
	}
	return true
}

func runnerDisk(name, kind string, id int) bool {
	suffix, ok := strings.CutPrefix(name, kind+"-"+strconv.Itoa(id)+"-disk-")
	return ok && suffix != "" && strings.Trim(suffix, "0123456789") == ""
}

func runnerRoot(cfg VMConfig, store string, id, templateID int, template bool) (int64, bool) {
	if store == "" || bootSlot(cfg) != "scsi0" || cfg.Str("scsihw") != "virtio-scsi-single" {
		return 0, false
	}
	// ParseDisks deliberately skips CD-ROMs and empty slots for billing. Here
	// even an extra ISO is an external attachment, so inspect every configured slot.
	for slot := range cfg {
		if _, disk := diskSlotPrefix(slot); !disk || cfg.Str(slot) == "" {
			continue
		}
		raw := cfg.Str(slot)
		vol, opts, _ := strings.Cut(raw, ",")
		if strings.Contains(","+opts+",", ",media=cdrom,") {
			if slot != "ide2" || (vol != store+":cloudinit" && vol != store+":vm-"+strconv.Itoa(id)+"-cloudinit") {
				return 0, false
			}
			continue
		}
		name, ok := strings.CutPrefix(vol, store+":")
		if slot != "scsi0" || !ok {
			return 0, false
		}
		kind := "vm"
		if template {
			kind = "base"
		} else if base, child, linked := strings.Cut(name, "/"); linked {
			// ZFS includes the parent in a linked volume ID; LVM-thin does not.
			if templateID <= 0 || !runnerDisk(base, "base", templateID) {
				return 0, false
			}
			name = child
		}
		if !runnerDisk(name, kind, id) {
			return 0, false
		}
	}
	return diskSizeBytes(cfg.Str("scsi0"))
}

// runnerReplaced: cfg is another guest's, so the slot's VM is gone. A number is unique in the cluster and a VM keeps its
// own for life. A locked config can be a clone that has no UUID of its own yet, and a guest that shares the name or the
// UUID is not told from the VM: both prove nothing. The volumes of the number are the new guest's, so no caller looks at them.
func runnerReplaced(cfg VMConfig, want RunnerVMIdentity) bool {
	name, uuid := cfg.Str("name"), vmConfigUUID(cfg)
	return want.UUID != "" && cfg.Str("lock") == "" && name != "" && name != want.Name && uuid != "" && uuid != want.UUID
}

// ErrRunnerNumberHidden: the slot's number belongs to a guest that the portal's token may not see. Only the end of the
// task that destroyed the slot's own VM proves then that this VM is gone.
var ErrRunnerNumberHidden error = &RunnerCheckError{"its number belongs to a guest that the portal's token cannot see"}

// numberTaken looks at the guest that has want's number now. other: it is proven not to be want. hidden: the token may
// not see it, which proves nothing.
func (c *Client) numberTaken(ctx context.Context, want RunnerVMIdentity) (other, hidden bool, err error) {
	rows, err := c.ClusterResources(ctx, "vm")
	if err != nil {
		return false, false, err
	}
	for _, r := range rows {
		if r.VMID != want.VMID {
			continue
		}
		if r.Type == "lxc" {
			return true, false, nil
		}
		cfg, err := c.GetVMConfig(ctx, r.Node, r.VMID)
		if IsForbidden(err) {
			return false, true, nil
		}
		return err == nil && runnerReplaced(cfg, want), false, err
	}
	return false, true, nil
}

// runnerNumberTaken is the observation of a slot whose number a guest outside its pool or node has. held is the answer
// while that guest is not proven to be another one.
func (c *Client) runnerNumberTaken(ctx context.Context, want RunnerVMIdentity, held error) (RunnerObservation, VMConfig, error) {
	if want.UUID == "" {
		return RunnerObservation{}, nil, held
	}
	other, hidden, err := c.numberTaken(ctx, want)
	switch {
	case err != nil:
		return RunnerObservation{}, nil, errors.Join(held, err)
	case other:
		return RunnerObservation{Absent: true}, nil, nil
	case hidden:
		return RunnerObservation{}, nil, ErrRunnerNumberHidden
	}
	return RunnerObservation{}, nil, held
}

func (c *Client) runnerConfigOf(ctx context.Context, want RunnerVMIdentity) (RunnerObservation, VMConfig, error) {
	if want.Cluster == "" || want.VMID < 100 || want.VMID == CSIControllerVMID || !IsBuildName(want.Name) || c.ClusterCAFingerprint(ctx, want.Node) != want.Cluster {
		return RunnerObservation{}, nil, &RunnerCheckError{"its node does not answer, or is not of the cluster it was made on"}
	}
	nodes, err := c.AllNodes(ctx)
	if err != nil {
		return RunnerObservation{}, nil, err
	}
	if !slices.ContainsFunc(nodes, func(n Node) bool { return n.Node == want.Node && n.Status == "online" }) {
		return RunnerObservation{}, nil, &RunnerCheckError{"its node is not online"}
	}
	pool, err := c.GetPool(ctx, RunnerVMPool)
	if err != nil || pool == nil || pool.PoolID != RunnerVMPool {
		return RunnerObservation{}, nil, errors.Join(ErrRunnerVMIdentity, err)
	}
	for _, member := range pool.Members {
		if member.VMID != want.VMID {
			continue
		}
		if member.Type != "qemu" || member.Node != want.Node || member.Template != 0 {
			return c.runnerNumberTaken(ctx, want, ErrRunnerVMIdentity)
		}
		cfg, err := c.GetVMConfig(ctx, want.Node, want.VMID)
		if err != nil {
			return RunnerObservation{}, nil, err
		}
		if runnerReplaced(cfg, want) {
			return RunnerObservation{Absent: true}, nil, nil
		}
		uuid := vmConfigUUID(cfg)
		if cfg.Str("name") != want.Name || cfg.Int("template") != 0 || cfg.Str("lock") != "" || uuid == "" || want.UUID != "" && uuid != want.UUID {
			return RunnerObservation{}, nil, &RunnerCheckError{"it is locked, or has another name or UUID"}
		}
		st, err := c.GetVMStatus(ctx, want.Node, want.VMID)
		if err != nil {
			return RunnerObservation{}, nil, err
		}
		if st == nil || st.Lock != "" || st.Template != 0 || (st.Status != "stopped" && st.Status != "running") {
			return RunnerObservation{}, nil, ErrRunnerVMIdentity
		}
		return RunnerObservation{UUID: uuid, Stopped: st.Status == "stopped", Status: st}, cfg, nil
	}
	free, err := c.VMIDFree(ctx, want.VMID)
	if err != nil {
		return RunnerObservation{}, nil, errors.Join(ErrRunnerVMIdentity, err)
	}
	if !free {
		return c.runnerNumberTaken(ctx, want, &RunnerCheckError{"its number belongs to a guest outside the runner pool"})
	}
	// A task can remove the config before its last disk is removed, or a
	// failed clone can leave volumes without ever appearing in the pool.
	// Never purge those by number: keep the slot pinned for operator repair.
	if want.Store == "" {
		return RunnerObservation{}, nil, ErrRunnerVMIdentity
	}
	vols, err := c.StorageContents(ctx, want.Node, want.Store, "images", want.VMID)
	if err != nil || vols == nil {
		return RunnerObservation{}, nil, errors.Join(ErrRunnerVMIdentity, err)
	}
	if len(vols) != 0 {
		return RunnerObservation{}, nil, &RunnerCheckError{"volumes with its number are left on the runner storage"}
	}
	return RunnerObservation{Absent: true}, nil, nil
}

func (c *Client) ObserveRunnerVM(ctx context.Context, want RunnerVMIdentity) (RunnerObservation, error) {
	ob, _, err := c.runnerConfigOf(ctx, want)
	return ob, err
}

// PrepareRunnerVM configures only a stopped, detached runner and confirms it
// on the node. No name change: the durable build name remains part of proof.
func (c *Client) PrepareRunnerVM(ctx context.Context, want RunnerVMIdentity, poolTag, store string, cpu, memory, diskGiB int, admit func(context.Context) error) error {
	check := func() (VMConfig, int64, error) {
		ob, cfg, err := c.runnerConfigOf(ctx, want)
		if err != nil {
			return nil, 0, err
		}
		root, ok := runnerRoot(cfg, store, want.VMID, want.TemplateID, false)
		if want.UUID == "" || !ob.Stopped || !ok || !runnerIsolatedConfig(cfg) {
			return nil, 0, ErrRunnerVMIdentity
		}
		return cfg, root, nil
	}
	if cpu < 1 || memory < 1 || diskGiB < 1 || diskGiB > 1<<20 || !runnerPoolTag.MatchString(poolTag) {
		return ErrRunnerVMIdentity
	}
	cfg, root, err := check()
	if err != nil {
		return err
	}
	target := int64(diskGiB) << 30
	if root > target {
		return ErrRunnerVMIdentity
	}
	params := map[string]string{"cores": strconv.Itoa(cpu), "sockets": "1", "memory": strconv.Itoa(memory), "balloon": "0", "onboot": "0", "ciupgrade": "0", "tags": poolTag}
	if cfg.Str("digest") == "" {
		return ErrRunnerVMIdentity
	}
	if err := admit(ctx); err != nil {
		return err
	}
	params["digest"] = cfg.Str("digest")
	up, err := c.SetVMConfig(ctx, want.Node, want.VMID, params)
	if err == nil && up == "" {
		err = ErrRunnerVMIdentity
	}
	if err == nil {
		err = c.WaitTask(ctx, up)
	}
	if err != nil {
		return err
	}
	_, root, err = check()
	if err != nil {
		return err
	}
	if root < target {
		if err := admit(ctx); err != nil {
			return err
		}
		up, err = c.ResizeDisk(ctx, want.Node, want.VMID, "scsi0", strconv.Itoa(diskGiB)+"G")
		if err == nil && up == "" {
			err = ErrRunnerVMIdentity
		}
		if err == nil {
			err = c.WaitTask(ctx, up)
		}
		if err != nil {
			return err
		}
	}
	cfg, root, err = check()
	if err != nil {
		return err
	}
	if root != target || cfg.Int("cores") != cpu || cfg.Int("sockets") != 1 || cfg.Int("memory") != memory || cfg.Int("onboot") != 0 || cfg.Str("tags") != poolTag {
		return ErrRunnerVMIdentity
	}
	return nil
}

var runnerPoolTag = regexp.MustCompile(`^pc-runner-[a-zA-Z0-9_-]{1,80}$`)

func (c *Client) StopRunnerVM(ctx context.Context, want RunnerVMIdentity) (UPID, error) {
	ob, _, err := c.runnerConfigOf(ctx, want)
	if err != nil || want.UUID == "" || ob.Absent || ob.Stopped {
		return "", errors.Join(ErrRunnerVMIdentity, err)
	}
	return c.StopVM(ctx, want.Node, want.VMID)
}

func (c *Client) DeleteRunnerVM(ctx context.Context, want RunnerVMIdentity, store string) (UPID, error) {
	ob, cfg, err := c.runnerConfigOf(ctx, want)
	if err != nil || want.UUID == "" || !ob.Stopped || !runnerIsolatedConfig(cfg) {
		return "", errors.Join(ErrRunnerVMIdentity, err)
	}
	if _, ok := runnerRoot(cfg, store, want.VMID, want.TemplateID, false); !ok {
		return "", ErrRunnerVMIdentity
	}
	return c.DeleteVMConfigDisks(ctx, want.Node, want.VMID)
}
