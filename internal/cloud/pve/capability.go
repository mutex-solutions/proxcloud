package pve

// capability.go — storage capability detection (S2/S19 API part). Detect reads the cluster
// storage definitions (GET /storage) plus the per-node status rows (GET /cluster/resources
// type=storage) and derives, per storage, what it can honestly do and a default class from a
// static type table. The installer's fio benchmark only ever SUGGESTS a class and an admin
// override always wins; both live in the provider config (externalservice), not here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// Storage tiers: Full = Ceph, Standard = local ZFS/LVM + NAS.
const (
	TierFull     = "full"
	TierStandard = "standard"
)

// Storage classes (fio buckets: < 1 ms, 1–5 ms, > 5 ms p99 sync write).
const (
	ClassPerformance = "performance"
	ClassStandard    = "standard"
	ClassCapacity    = "capacity"
)

// TypeESXi is the storage type of an ESXi host or vCenter attached to the cluster (`pvesm add esxi`), read-only.
const TypeESXi = "esxi"

// ValidClass reports whether c is one of the three storage classes.
func ValidClass(c string) bool {
	return c == ClassPerformance || c == ClassStandard || c == ClassCapacity
}

// StorageCapability is what one storage can do, as detected. Profiles may only claim a subset.
type StorageCapability struct {
	Storage     string   `json:"storage"`
	Type        string   `json:"type"`
	Shared      bool     `json:"shared"`
	Content     []string `json:"content"`
	Snapshots   bool     `json:"snapshots"`
	LinkedClone bool     `json:"linkedClone"` // offered only on storage types verified for linked clones
	Thin        bool     `json:"thin"`
	LiveMigrate bool     `json:"liveMigrate"`
	Replication bool     `json:"replication"`
	Tier        string   `json:"tier"`
	Class       string   `json:"class"` // detected default class (type table)
	// Nodes is every node PVE reports the storage on; Active = enabled and available there.
	Nodes map[string]StorageNodeState `json:"nodes"`
}

// StorageNodeState is one node's live view of a storage.
type StorageNodeState struct {
	Active bool  `json:"active"`
	Total  int64 `json:"total"`
	Avail  int64 `json:"avail"`
}

// HasContent reports whether the storage accepts a content type ("images", "iso", …). An ESXi host attached as a
// storage lists import content, but Proxmox only reads VMs from it: it takes no file, so it is no import store.
func (s StorageCapability) HasContent(ct string) bool {
	if ct == "import" && s.Type == TypeESXi {
		return false
	}
	for _, c := range s.Content {
		if c == ct {
			return true
		}
	}
	return false
}

// SupportsServerBackups reports whether the store accepts backups, is shared and is active on at least one node.
func (s StorageCapability) SupportsServerBackups() bool {
	if !s.Shared || !s.HasContent("backup") {
		return false
	}
	for _, node := range s.Nodes {
		if node.Active {
			return true
		}
	}
	return false
}

// inherentlyShared are the plugin types PVE treats as shared whatever storage.cfg says
// (pve-storage Plugin.pm @SHARED_STORAGE; parse_config sets shared=1 for them, glusterfs
// kept for PVE 8). Inferring it here is a no-op when GET /storage already returns shared=1.
var inherentlyShared = map[string]bool{
	"rbd": true, "cephfs": true, "nfs": true, "cifs": true, "iscsi": true,
	"iscsidirect": true, "zfs": true, "pbs": true, "glusterfs": true, "drbd": true,
}

// classify derives the capability flags, tier and default class of one storage definition
// from the static type table (plan §3 capability matrix / S19 table). Unknown types get
// nothing claimed and class capacity: an admin override is the way up.
func classify(d StorageDef) StorageCapability {
	shared := d.Shared == 1 || inherentlyShared[d.Type]
	c := StorageCapability{
		Storage: d.Storage, Type: d.Type, Shared: shared, Content: splitList(d.Content),
		LiveMigrate: shared, Replication: d.Type == "zfspool",
		Tier: TierStandard, Class: ClassCapacity, Nodes: map[string]StorageNodeState{},
	}
	switch d.Type {
	case "zfspool":
		c.Class, c.Snapshots, c.Thin, c.LinkedClone = ClassPerformance, true, d.Sparse == 1, true
	case "lvmthin":
		c.Class, c.Snapshots, c.Thin, c.LinkedClone = ClassPerformance, true, true, true
	case "lvm":
		// Thick LVM: local disk → performance; shared (iSCSI/FC LUN, PVE 9) → standard.
		// PVE 9 volume-chain snapshots on shared LVM are a tech preview: not claimed.
		c.Class = ClassPerformance
		if shared {
			c.Class = ClassStandard
		}
	case "rbd":
		c.Tier, c.Class, c.Snapshots, c.Thin = TierFull, ClassPerformance, true, true
	case "cephfs":
		c.Tier, c.Class, c.Snapshots = TierFull, ClassStandard, true
	case "nfs", "cifs":
		// Snapshots are not offered on file storage by design (qcow2 internal snapshots block the VM).
		c.Class, c.Thin = ClassCapacity, true
	case "dir":
		c.Class, c.Thin = ClassCapacity, true
	case "iscsi", "iscsidirect":
		c.Class = ClassStandard
	case "zfs": // ZFS over iSCSI
		c.Class, c.Snapshots, c.Thin = ClassStandard, true, d.Sparse == 1
	}
	return c
}

// proposedProfile is the storage profile a storage type is proposed as and the capabilities that profile claims.
var proposedProfile = map[string]struct {
	slug, label string
	flags       []string
}{
	"rbd":     {slug: "ceph", flags: []string{"shared", "snapshots", "thin", "liveMigrate"}},
	"zfspool": {slug: "std", flags: []string{"snapshots", "thin", "replication"}},
	"lvmthin": {slug: "local-lvm", flags: []string{"snapshots", "thin"}},
	"nfs":     {slug: "capacity", label: "Capacity HDD (NFS)", flags: []string{"shared", "liveMigrate"}},
	"cifs":    {slug: "capacity", label: "Capacity HDD (NFS)", flags: []string{"shared", "liveMigrate"}},
}

// ProposeProfiles proposes storage profiles for the detected storages, in the shape of config.storageProfiles
// ({slug: {storages: {"*": id}, <flag>: true, …}}), for an operator to confirm. It is the installer's
// classify_storages (installer/filter_plugins/proxcloud.py) on DetectStorage's output: one profile per slug, the
// first storage by name wins, only storages that take VM disks, and an NFS or CIFS store that also holds ISOs or
// import files is the template store, not a tenant profile. Two things follow from having the detection: a storage
// active on no node is left out, and a profile claims a flag only when the storage has it (a thick zfspool is not
// thin). classes are the operator's class overrides by storage id (config.storageClasses; an invalid one is ignored):
// a storage whose effective class is capacity claims no snapshots, so what is proposed passes the validation of a
// storageProfiles save.
func ProposeProfiles(caps map[string]StorageCapability, classes map[string]string) map[string]any {
	ids := make([]string, 0, len(caps))
	for id := range caps {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := map[string]any{}
	for _, id := range ids {
		c := caps[id]
		p, ok := proposedProfile[c.Type]
		if _, taken := out[p.slug]; !ok || taken || !c.HasContent("images") {
			continue
		}
		if p.slug == "capacity" && (c.HasContent("iso") || c.HasContent("import")) {
			continue
		}
		active := false
		for _, n := range c.Nodes {
			active = active || n.Active
		}
		if !active {
			continue
		}
		class := c.Class
		if o := classes[id]; ValidClass(o) {
			class = o
		}
		has := map[string]bool{"shared": c.Shared, "snapshots": c.Snapshots && class != ClassCapacity, "thin": c.Thin, "liveMigrate": c.LiveMigrate, "replication": c.Replication}
		prof := map[string]any{"storages": map[string]any{"*": id}}
		for _, f := range p.flags {
			if has[f] {
				prof[f] = true
			}
		}
		if p.label != "" {
			prof["label"] = p.label
		}
		out[p.slug] = prof
	}
	return out
}

// rowState is one GET /cluster/resources?type=storage row as a node state (avail clamped at 0).
// Lab-verified (PVE 9.2): an unmounted storage reports status "unknown"; a disabled one has no
// row at all, so it never reaches this.
func rowState(r ClusterResource) StorageNodeState {
	avail := r.MaxDisk - r.Disk
	if avail < 0 {
		avail = 0
	}
	return StorageNodeState{Active: r.Status == "available", Total: r.MaxDisk, Avail: avail}
}

// StorageHasRoom reports whether a storage can take diskBytes more on a node and still keep
// headroomPct % of its capacity free. An inactive storage never has room. Thin storages are
// checked against the full requested size: the disk may fill up to it.
func StorageHasRoom(st StorageNodeState, diskBytes int64, headroomPct float64) bool {
	return st.Active && diskBytes >= 0 && diskBytes <= st.Avail && float64(st.Avail-diskBytes) >= float64(st.Total)*headroomPct/100
}

// TemplateShared reports whether every volume of a template sits on shared storage, the first
// half of PVE's cross-node clone rule (qemu-server check_storage_access_clone: disks, EFI/TPM
// state and cloud-init / ISO drives count, a physical "cdrom" and unusedN do not). The other
// half, a shared clone target storage, is the caller's (pvePlacement). caps is DetectStorage's
// output; an unknown storage or a raw device path counts as local.
func TemplateShared(cfg VMConfig, caps map[string]StorageCapability) bool {
	for key := range cfg {
		if p, ok := diskSlotPrefix(key); (!ok || p == "unused") && key != "efidisk0" && key != "tpmstate0" {
			continue
		}
		vol, _, _ := strings.Cut(cfg.Str(key), ",")
		if vol == "" || vol == "none" || vol == "cdrom" {
			continue
		}
		sid, _, ok := strings.Cut(vol, ":")
		if !ok || !caps[sid].Shared {
			return false
		}
	}
	return true
}

// CheckCrossNodeClone applies create placement's shared-storage rule to an
// already selected source and destination. An empty destination store means
// the clone uses the template's own stores.
func (c *Client) CheckCrossNodeClone(ctx context.Context, image VMConfig, storage string) error {
	caps, err := c.DetectStorage(ctx)
	if err != nil {
		return err
	}
	if !TemplateShared(image, caps) {
		return conflictf("This image is stored on another node and cannot be cloned here because its storage is not shared")
	}
	if storage != "" && !caps[storage].Shared {
		return conflictf("This image is on another node and cannot be cloned here because the destination storage is not shared")
	}
	return nil
}

// checkLinkedClone verifies the template's disk stores, not the requested full-clone target.
func (c *Client) checkLinkedClone(ctx context.Context, node string, vmid int) error {
	cfg, err := c.GetVMConfig(ctx, node, vmid)
	if err != nil {
		return err
	}
	if cfg.Int("template") != 1 {
		return fmt.Errorf("VM %d is not a template", vmid)
	}
	caps, err := c.DetectStorage(ctx)
	if err != nil {
		return err
	}
	for slot := range cfg {
		if p, ok := diskSlotPrefix(slot); (!ok || p == "unused") && slot != "efidisk0" && slot != "tpmstate0" {
			continue
		}
		raw := cfg.Str(slot)
		vol := diskVol(raw)
		// A CD-ROM is referenced, or regenerated in the case of cloud-init, not linked.
		if vol == "" || vol == "none" || vol == "cdrom" || strings.Contains(raw, ",media=cdrom") {
			continue
		}
		store := slotStorage(vol)
		if !caps[store].LinkedClone {
			return fmt.Errorf("storage %q for template %d disk %s does not support linked clones", store, vmid, slot)
		}
		if !caps[store].Nodes[node].Active {
			return fmt.Errorf("storage %q for template %d disk %s is not active on %s", store, vmid, slot, node)
		}
	}
	return nil
}

// DetectStorage reads every cluster storage and returns its detected capabilities keyed by
// storage id. A storage disabled cluster-wide (disable=1) or outside its `nodes` restriction is
// never active on a node.
func (c *Client) DetectStorage(ctx context.Context) (map[string]StorageCapability, error) {
	defs, err := c.ListStorage(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := c.ClusterResources(ctx, "storage")
	if err != nil {
		return nil, err
	}
	out := map[string]StorageCapability{}
	restrict := map[string]map[string]bool{}
	disabled := map[string]bool{}
	for _, d := range defs {
		out[d.Storage] = classify(d)
		disabled[d.Storage] = d.Disable == 1
		if ns := splitList(d.Nodes); len(ns) > 0 {
			restrict[d.Storage] = map[string]bool{}
			for _, n := range ns {
				restrict[d.Storage][n] = true
			}
		}
	}
	for _, r := range rows {
		cp, ok := out[r.Storage]
		if r.Type != "storage" || !ok {
			continue
		}
		if rn := restrict[r.Storage]; rn != nil && !rn[r.Node] {
			continue
		}
		st := rowState(r)
		st.Active = st.Active && !disabled[r.Storage]
		cp.Nodes[r.Node] = st
	}
	return out, nil
}

// ErrBackupStoreTopologyUnknown is specific to guarded server deletion. An
// existing store may continue to support CREATE_BACKUP without satisfying it.
var ErrBackupStoreTopologyUnknown = errors.New("pve: backup-store backing or current-node status is unverified")

// guardedBackupStore corroborates DetectStorage's cluster-level view with
// uncached node status and explicit backing locators before trusting a single
// node's empty backup inventory. This proof does not change CREATE_BACKUP.
func (c *Client) guardedBackupStore(ctx context.Context, store, node string) (string, error) {
	var defs []json.RawMessage
	if err := c.inventoryRead(ctx, "/storage", nil, &defs); err != nil {
		return "", err
	}
	var selected string
	var selectedType string
	var restrictedNodes []string
	for _, raw := range defs {
		var d struct {
			StorageDef
			Shared    json.RawMessage `json:"shared"`
			Disable   json.RawMessage `json:"disable"`
			Export    string          `json:"export"`
			Datastore string          `json:"datastore"`
			FSName    string          `json:"fs-name"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return "", err
		}
		if d.Storage != store {
			continue
		}
		if selected != "" || (d.Type != "pbs" && d.Type != "nfs" && d.Type != "cephfs") ||
			(len(d.Shared) != 0 && string(d.Shared) != "1") || (len(d.Disable) != 0 && string(d.Disable) != "0") {
			return "", fmt.Errorf("backup store does not have a unique enabled shared definition")
		}
		capability := classify(d.StorageDef)
		if !capability.Shared || !capability.HasContent("backup") ||
			(d.Nodes != "" && !slices.Contains(splitList(d.Nodes), node)) {
			return "", fmt.Errorf("backup store is not a shared backup store available to this node")
		}
		switch d.Type {
		case "nfs":
			if !knownBackupLocator(d.Server) || !knownBackupLocator(d.Export) || !strings.HasPrefix(d.Export, "/") {
				return "", fmt.Errorf("NFS backing requires an explicit server and absolute export")
			}
		case "pbs":
			if !knownBackupLocator(d.Server) || !knownBackupLocator(d.Datastore) {
				return "", fmt.Errorf("PBS backing requires an explicit server and datastore")
			}
		case "cephfs":
			// Without monhost PVE uses the nodes' own Ceph configuration. This
			// read cannot identify that backing or prove an implicit filesystem.
			if !knownBackupLocator(d.Monhost) || !knownBackupLocator(d.FSName) {
				return "", fmt.Errorf("CephFS backing requires explicit monitors and a filesystem name for guarded deletion")
			}
		}
		// Compare backing properties as well as classification on the second
		// read. The order of a list and a storage.cfg digest can vary.
		var props map[string]any
		if err := json.Unmarshal(raw, &props); err != nil {
			return "", err
		}
		delete(props, "digest")
		sortStorageLists(props)
		encoded, err := json.Marshal(props)
		if err != nil {
			return "", err
		}
		selected = string(encoded)
		selectedType = d.Type
		restrictedNodes = splitList(d.Nodes)
	}
	if selected == "" {
		return "", fmt.Errorf("configured backup store is not visible in the cluster definitions")
	}
	var rows []ClusterResource
	if err := c.inventoryRead(ctx, "/cluster/resources", url.Values{"type": {"storage"}}, &rows); err != nil {
		return "", err
	}
	seen := make(map[string]bool)
	for _, row := range rows {
		if row.Storage != store {
			continue
		}
		if row.Type != "storage" || row.Node == "" || seen[row.Node] || row.Shared != 1 ||
			(len(restrictedNodes) != 0 && !slices.Contains(restrictedNodes, row.Node)) ||
			(row.Content != "" && !slices.Contains(splitList(row.Content), "backup")) {
			return "", fmt.Errorf("backup store has incomplete or inconsistent shared node status")
		}
		seen[row.Node] = true
		if row.Node == node && !rowState(row).Active {
			return "", fmt.Errorf("backup store is not active on the server's node")
		}
	}
	if !seen[node] {
		return "", fmt.Errorf("backup store activity on the server's node is unproved")
	}
	// pmxcfs's cluster census may still show the last known storage state.
	// Require the exact local-aware status row as well, not a fallback or the
	// absence of an error when listing a different store on this node.
	var direct []NodeStorage
	if err := c.inventoryRead(ctx, "/nodes/"+url.PathEscape(node)+"/storage", nil, &direct); err != nil {
		return "", err
	}
	observed := false
	for _, row := range direct {
		if row.Storage != store {
			continue
		}
		if observed || row.Type != selectedType || row.Active != 1 || row.Enabled != 1 || row.Shared != 1 ||
			!slices.Contains(splitList(row.Content), "backup") {
			return "", fmt.Errorf("the server's node did not confirm a unique active, enabled, shared backup store of the configured type")
		}
		observed = true
	}
	if !observed {
		return "", fmt.Errorf("the backup store is missing from the server node's storage status")
	}
	// The definition is only compared in memory; it is not logged or returned
	// to API callers. Capacity is intentionally not part of this observation.
	return selected, nil
}

func knownBackupLocator(s string) bool {
	return s != "" && s == strings.TrimSpace(s) && !strings.ContainsAny(s, "\x00\r\n\t")
}

func splitList(s string) []string {
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
