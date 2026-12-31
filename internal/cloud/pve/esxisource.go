package pve

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ESXiEntry identifies a VM by its full VMX volume, never its display name.
// listvms.py can skip unreadable VMs and collapse names within a datacenter.
type ESXiEntry struct {
	Volume string `json:"volid"`
	Name   string `json:"name"`
}

type ESXiDisk struct {
	Volume string `json:"volid"`
	Bytes  int64  `json:"size"`
}

type ESXiNIC struct {
	Model string `json:"model"`
	MAC   string `json:"macaddr"`
}

type ESXiWarning struct {
	Type  string `json:"type"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

type ESXiVM struct {
	ESXiEntry
	UUID      string             `json:"uuid"`
	Firmware  string             `json:"firmware"` // "bios" | "uefi"
	OSType    string             `json:"osType"`
	SCSIHW    string             `json:"scsiHw"`
	VCPUs     int                `json:"vcpus"`
	MemoryMiB int                `json:"memoryMiB"`
	Disks     []ESXiDisk         `json:"disks"`
	NICs      map[string]ESXiNIC `json:"nics"`
	Warnings  []ESXiWarning      `json:"warnings"`
}

// Power is what the metadata said about the guest. It is an observation, not a lock: the VM can start right after it.
func (v ESXiVM) Power() ESXiPower {
	if slices.ContainsFunc(v.Warnings, func(w ESXiWarning) bool { return w.Type == "guest-is-running" }) {
		return ESXiOn
	}
	return ESXiOff
}

// Seen binds a confirmation to this VM and its ordered disks, not the power
// state or display name. It says nothing about the contents of the disks.
func (v ESXiVM) Seen() string {
	b, _ := json.Marshal([]any{v.Volume, v.UUID, v.Disks})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

type ESXiPower int

const (
	ESXiUnknown ESXiPower = iota
	ESXiOn                // running or suspended
	ESXiOff
)

type ESXiReading struct {
	Node, Seen            string
	StartedAt, FinishedAt time.Time
	Power                 ESXiPower
}

const esxiConfirmGap = 60 * time.Second

// ConfirmsOff requires two matching reads on one node. ESXiPlugin caches its
// manifest per node and store until mtime + 30 < time, in whole seconds.
// Its power states are read while it lists the VMs, before that mtime, so the gap
// leaves 30 seconds for a listing that another request had started.
// Count from the end of the first read. Even two reads are not a power lock.
func (r ESXiReading) ConfirmsOff(first ESXiReading) bool {
	return first.Power == ESXiOff && r.Power == ESXiOff && first.Node != "" && first.Node == r.Node &&
		first.Seen != "" && first.Seen == r.Seen && !first.StartedAt.IsZero() && !first.FinishedAt.Before(first.StartedAt) &&
		!r.FinishedAt.Before(r.StartedAt) && r.StartedAt.Sub(first.FinishedAt) >= esxiConfirmGap
}

func esxiVolume(vol, store, suffix string) bool {
	path, ok := strings.CutPrefix(vol, store+":")
	return ok && validStagingVolume(vol) && fs.ValidPath(path) && strings.Count(path, "/") >= 2 && strings.HasSuffix(path, suffix)
}

// ListESXiVMs reads just the inventory. An unavailable store is not an empty one.
func (c *Client) ListESXiVMs(ctx context.Context, node, store string) ([]ESXiEntry, error) {
	if !ValidVMName(node) || !stagingStore.MatchString(store) {
		return nil, errors.New("invalid ESXi node or store")
	}
	var rows []struct {
		ESXiEntry
		Content string `json:"content"`
		Format  string `json:"format"`
	}
	if err := c.inventoryRead(ctx, "/nodes/"+node+"/storage/"+store+"/content", url.Values{"content": {"import"}}, &rows); err != nil {
		return nil, err
	}
	entries := make([]ESXiEntry, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.Content != "import" || row.Format != "vmx" || !esxiVolume(row.Volume, store, ".vmx") || seen[row.Volume] {
			return nil, errors.New("invalid or duplicate ESXi inventory entry")
		}
		seen[row.Volume] = true
		entries = append(entries, row.ESXiEntry)
	}
	return entries, nil
}

// ReadESXiVM always asks the same node for both halves. A VMX can still be
// readable after the VM disappears from the manifest. Do not cache either here.
func (c *Client) ReadESXiVM(ctx context.Context, node, volume string) (ESXiVM, error) {
	store, vmx, _ := strings.Cut(volume, ":")
	entries, err := c.ListESXiVMs(ctx, node, store)
	if err != nil {
		return ESXiVM{}, err
	}
	i := slices.IndexFunc(entries, func(e ESXiEntry) bool { return e.Volume == volume })
	if i < 0 {
		return ESXiVM{}, &NotFoundError{Msg: "ESXi VM is not listed"}
	}
	var meta struct {
		Type     string                     `json:"type"`
		Source   string                     `json:"source"`
		Args     VMConfig                   `json:"create-args"`
		Disks    map[string]json.RawMessage `json:"disks"`
		Net      map[string]ESXiNIC         `json:"net"`
		Warnings []ESXiWarning              `json:"warnings"`
	}
	// The import-metadata endpoint prepends the store itself. Reject duplicate
	// JSON keys: a second warnings or disks field could hide the first.
	raw, err := c.Raw(ctx, http.MethodGet, "/nodes/"+node+"/storage/"+store+"/import-metadata", url.Values{"volume": {vmx}})
	if err != nil {
		return ESXiVM{}, err
	}
	if err := jsonv2.Unmarshal(raw, &meta); err != nil {
		return ESXiVM{}, err
	}
	if meta.Type != "vm" || meta.Source != TypeESXi || meta.Warnings == nil {
		return ESXiVM{}, errors.New("incomplete ESXi metadata")
	}
	cfg := meta.Args
	biosUUID := vmConfigUUID(cfg)
	if biosUUID == "" {
		return ESXiVM{}, conflictf("ESXi VM has no BIOS UUID; start it once in VMware, then shut it down before import")
	}
	id, err := uuid.Parse(biosUUID)
	if err != nil || id == uuid.Nil {
		return ESXiVM{}, errors.New("ESXi VM has no valid BIOS UUID")
	}
	vm := ESXiVM{ESXiEntry: entries[i], UUID: id.String(), VCPUs: configVCPUs(cfg), MemoryMiB: cfg.Int("memory"),
		OSType: cfg.Str("ostype"), SCSIHW: cfg.Str("scsihw"), NICs: meta.Net, Warnings: meta.Warnings}
	switch cfg.Str("bios") {
	case "seabios":
		vm.Firmware = "bios"
	case "ovmf":
		// This marker requests new EFI variables. It is not a source disk.
		if string(meta.Disks["efidisk0"]) != "1" {
			return ESXiVM{}, errors.New("invalid ESXi EFI disk marker")
		}
		delete(meta.Disks, "efidisk0")
		vm.Firmware = "uefi"
	default:
		return ESXiVM{}, errors.New("unknown ESXi firmware")
	}
	vm.Disks, err = esxiDisks(store, cfg, meta.Disks)
	if err != nil {
		return ESXiVM{}, err
	}
	// The plugin warns before resolving each NVMe drive and appends resolved
	// drives last, in order. Match the entire VMX-relative path. Absolute VMFS
	// paths need a datastore map that import-metadata does not return.
	vmxDir, _ := path.Split(volume)
	n := len(vm.Disks)
	for _, w := range slices.Backward(vm.Warnings) {
		switch w.Type {
		case "guest-is-running", "cdrom-image-ignored", "efi-state-lost", "ovmf-with-lsi-unsupported", "serial-port-socket-only":
		case "nvme-unsupported":
			n--
			if n < 0 || vm.Disks[n].Volume != vmxDir+w.Value {
				return ESXiVM{}, errors.New("cannot verify ESXi NVMe disk path")
			}
		default:
			return ESXiVM{}, errors.New("unrecognized ESXi warning")
		}
	}
	return vm, nil
}

var esxiSnapshot = regexp.MustCompile(`-[0-9]{6}\.vmdk$`)

// get_create_args puts every resolved drive in boot order, including CDs,
// and presents NVMe as additional SCSI slots. Only the operator can check
// for drives omitted by the plugin from both the order and the disk map.
func esxiDisks(store string, cfg VMConfig, disks map[string]json.RawMessage) ([]ESXiDisk, error) {
	order, ok := strings.CutPrefix(cfg.Str("boot"), "order=")
	if !ok || len(disks) == 0 || len(disks) > 16 { // virtio0 through virtio15
		return nil, errors.New("expected 1 to 16 ordered ESXi disks")
	}
	out := make([]ESXiDisk, 0, len(disks))
	for slot := range strings.SplitSeq(order, ";") {
		raw, found := disks[slot]
		if !found && cfg.Str(slot) == "none,media=cdrom" {
			continue
		}
		var d ESXiDisk
		if !found || jsonv2.Unmarshal(raw, &d) != nil || !esxiVolume(d.Volume, store, ".vmdk") || d.Bytes <= 0 {
			return nil, fmt.Errorf("missing or invalid ESXi disk or size at %s", slot)
		}
		if esxiSnapshot.MatchString(d.Volume) {
			return nil, conflictf("consolidate the VM's snapshots in VMware before import")
		}
		if slices.ContainsFunc(out, func(prev ESXiDisk) bool { return d.Volume == prev.Volume }) {
			return nil, errors.New("duplicate ESXi disk")
		}
		out = append(out, d)
		delete(disks, slot)
	}
	if len(disks) != 0 {
		return nil, errors.New("ESXi boot order omits a disk")
	}
	return out, nil
}

// ReadESXiPower checks the recorded identity before interpreting any warning.
// On every error the returned reading is unknown, even if metadata was readable.
func (c *Client) ReadESXiPower(ctx context.Context, node string, recorded ESXiVM) (ESXiReading, error) {
	r := ESXiReading{Node: node, Seen: recorded.Seen(), StartedAt: time.Now()}
	vm, err := c.ReadESXiVM(ctx, node, recorded.Volume)
	r.FinishedAt = time.Now()
	if err != nil {
		return r, err
	}
	if vm.Seen() != r.Seen {
		return r, errors.New("ESXi VM or disk list changed")
	}
	r.Power = vm.Power()
	return r, nil
}
