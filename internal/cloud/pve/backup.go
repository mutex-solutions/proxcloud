package pve

// backup.go — server backups on PVE's vzdump, to one backup-capable store of the provider (NFS, CephFS, PBS).
// Tenants have no PVE access, so the notes stamp vzdump writes is the ownership proof: every action lists
// the store and only goes on with an archive carrying this project's stamp, never with a volid as given.
//
// A backup belongs to its server and goes when the server goes: PVE lets the token see and delete an archive only
// through VM.Backup on its VM, which is held through the VM's pool. An archive of a VM destroyed outside the portal
// therefore vanishes from the token's listing, and no error reports it (lab, PVE 9.2).
// ponytail: such an archive stays on the store until an operator removes it (its notes name the project); a periodic
// root-side sweep or a narrow /vms ACL would close that, add one if VMs get destroyed behind the portal in practice.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const (
	// backupTimeout bounds one backup or restore. vzdump's own wait for the node's backup lock stays below it,
	// so a queue fails as a task instead of as a timeout on a task still running.
	backupTimeout       = 2 * time.Hour
	backupLockWaitMin   = 60
	maxBackupsPerServer = 7 // ponytail: a fixed cap keeps tenants from filling the shared store, make it a quota once backups are billed
)

// RestoreGrace is how long a restore or a rollback can take, with what the API does around it.
func RestoreGrace() time.Duration { return backupTimeout + opTimeout }

// ServerBackup is one archive as the API shows it. ID is the volid the other actions take.
type ServerBackup struct {
	ID        string `json:"id"`
	CreatedAt int64  `json:"createdAt"`
	SizeBytes int64  `json:"sizeBytes"`
	proof     string
}

// backupStamp is the prefix of an archive's notes. The trailing space ends the project id.
func backupStamp(projectID string) string { return "proxcloud project=" + projectID + " " }

// backupService follows the stamp and names the provider: on a store that two clusters share, both have a server 101.
// Archives made before v0.17.1 do not have it.
const backupService = "service="

// backupDenied names the privilege when PVE refused one: the operator can act on that, a bare 403 tells nobody anything.
func backupDenied(err error, store string) error {
	if IsForbidden(err) {
		return conflictf("The provider's API token cannot use backups (it needs VM.Backup on the server and Datastore.AllocateSpace on storage %s)", store)
	}
	return err
}

// Vzdump backs one VM up to storage, keeping every archive there: prune-backups needs Datastore.Allocate on the
// store and remove would apply the store's retention to tenants' archives behind their back.
func (c *Client) Vzdump(ctx context.Context, node string, vmid int, storage, notes string) (UPID, error) {
	return c.postTask(ctx, "/nodes/"+node+"/vzdump", formVals{
		"vmid": strconv.Itoa(vmid), "storage": storage, "mode": "snapshot", "compress": "zstd", "remove": "0",
		"lockwait": strconv.Itoa(backupLockWaitMin), "notes-template": notes,
	}.values())
}

// BackupConfig reads the VM config inside an archive. Needs VM.Backup on the VM, like the restore itself,
// which makes it the check that refuses before anything was stopped.
func (c *Client) BackupConfig(ctx context.Context, node, volid string) (VMConfig, error) {
	var raw string
	if err := c.get(ctx, "/nodes/"+node+"/vzdump/extractconfig", formVals{"volume": volid}.values(), &raw); err != nil {
		return nil, err
	}
	return parseVMConf(raw), nil
}

// parseVMConf reads a qemu-server config file's current section; snapshots follow in [name] sections.
func parseVMConf(raw string) VMConfig {
	cfg := VMConfig{}
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "[") {
			break
		}
		if k, v, ok := strings.Cut(line, ": "); ok && !strings.HasPrefix(k, "#") {
			cfg[k] = v
		}
	}
	return cfg
}

// backupProof binds an archive checked against a live UUID to the original server and provider.
func (s *Service) backupProof(projectID string, vmid int, b ServerBackup, id uuid.UUID) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q %q %d %q %d %d %s",
		s.ServiceID, projectID, vmid, b.ID, b.CreatedAt, b.SizeBytes, id)))
}

// A failed restore can erase the UUID, but an unreadable config or a different UUID is not proof of that.
func missingRestoreUUID(cfg VMConfig) bool {
	return len(cfg) != 0 && vmConfigUUID(cfg) == "" && restoreCutDown(cfg)
}

// ownedBackups keeps this project's archives, newest first. On a site with several providers a VM number
// alone cannot identify an old backup. Only project teardown (vm == nil) ends the project on every cluster.
func (s *Service) ownedBackups(ctx context.Context, rows []StorageContent, projectID string, vm *ClusterResource) []ServerBackup {
	stamp := backupStamp(projectID)
	currentConfig := sync.OnceValues(func() (VMConfig, error) {
		return s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	})
	out := []ServerBackup{}
	for _, r := range rows {
		rest, ok := strings.CutPrefix(r.Notes, stamp)
		if !ok {
			continue
		}
		b := ServerBackup{ID: r.VolID, CreatedAt: int64(r.CTime), SizeBytes: r.Size}
		if by, named := strings.CutPrefix(rest, backupService); named {
			if id, _, _ := strings.Cut(by, " "); id != s.ServiceID {
				continue
			}
		} else if vm != nil && s.CheckBackupUUID {
			cfg, err := currentConfig()
			current, _ := uuid.Parse(vmConfigUUID(cfg))
			retry := s.BackupRestoreProof != "" && missingRestoreUUID(cfg)
			if err != nil || current == uuid.Nil && !retry {
				slog.Warn("backup: skipping old archive, no usable server UUID", "serviceId", s.ServiceID, "vmid", vm.VMID, "archive", r.VolID, "err", err)
				continue
			}
			archive, err := s.C.BackupConfig(ctx, vm.Node, r.VolID)
			archived, _ := uuid.Parse(vmConfigUUID(archive))
			if err != nil || archived == uuid.Nil {
				slog.Warn("backup: skipping old archive, no usable archive UUID", "serviceId", s.ServiceID, "vmid", vm.VMID, "archive", r.VolID, "err", err)
				continue
			}
			b.proof = s.backupProof(projectID, vm.VMID, b, archived)
			if archived != current && !(retry && s.BackupRestoreProof == b.proof) {
				continue
			}
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b ServerBackup) int { return int(b.CreatedAt - a.CreatedAt) })
	return out
}

// ListServerBackups lists a pool VM's archives on store.
func (s *Service) ListServerBackups(ctx context.Context, projectID, externalID, store string) ([]ServerBackup, error) {
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return nil, err
	}
	rows, err := s.C.StorageContents(ctx, vm.Node, store, "backup", vm.VMID)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, ErrBackupInventoryUnknown
	}
	return s.ownedBackups(ctx, rows, projectID, vm), nil
}

var (
	ErrServerHasBackups       = errors.New("pve: this server has backups")
	ErrBackupInventoryUnknown = errors.New("pve: the server's backup inventory is unknown")
	// ErrGuardedDestroyUncertain requires reconciliation before another delete
	// can use the provider. No successful retirement may be reported for it.
	ErrGuardedDestroyUncertain = errors.New("pve: guarded server destruction requires reconciliation")
)

// destroyRecorded: a guarded destroy whose end nobody saw stays on record, in the holder journal or, without one (tools
// and tests), in the claim that the caller holds.
func (s *Service) destroyRecorded(ctx context.Context) bool {
	return s.HolderOperations != nil || s.ServiceID != "" && ctx.Value(seedLockKey{}) == s.ServiceID
}

// backupsVisible is nil when the token may see every backup of the VMs on store. PVE filters each archive after granting
// the storage listing: an empty list alone does not tell no backups from backups that the token may not read. The grants
// are those of the same token on the exact objects (never fall back to a broader token).
func (c *Client) backupsVisible(ctx context.Context, store string, vmids ...int) error {
	err := c.vmInventoryPermission(ctx, "/storage/"+store, "Datastore.AllocateSpace", false)
	for _, id := range vmids {
		if err != nil {
			break
		}
		err = c.vmInventoryPermission(ctx, "/vms/"+strconv.Itoa(id), "VM.Backup", false)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBackupInventoryUnknown, err)
	}
	return nil
}

// CheckServerDeleteBackups is a read-only, fail-closed preflight for guarded
// retirement. Call it with the server binding and the server's admission, which
// backup creation takes too, held through retirement. It is not a fence against
// PVE writers that do not use that admission.
func (s *Service) CheckServerDeleteBackups(ctx context.Context, server *cloud.CloudResource, store string) error {
	projectID, externalID := server.ProjectID, server.ExternalID
	if store == "" || s.ServiceID == "" || !s.destroyRecorded(ctx) {
		return ErrBackupInventoryUnknown
	}
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if vm == nil || vm.NodeDown || vm.StatusErr != nil {
		return ErrBackupInventoryUnknown
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBackupInventoryUnknown, err)
	}
	if err := validVMInventoryConfig(cfg); err != nil {
		return fmt.Errorf("%w: %w", ErrBackupInventoryUnknown, err)
	}
	id, idErr := uuid.Parse(vmConfigUUID(cfg))
	cached, cachedErr := uuid.Parse(vmRowUUID(server))
	if idErr != nil || id == uuid.Nil || cachedErr != nil || cached != id {
		return conflictf("The identity of this server could not be confirmed. Nothing was deleted")
	}
	b := boundTo(ctx, vm.VMID)
	if b == nil {
		return ErrBackupInventoryUnknown
	}
	if err := sameVM(ctx, vm, cfg); err != nil {
		return err
	}
	// The legacy binding tolerates a missing UUID during restore/repair. A
	// guarded delete cannot use that weaker proof after checking the archive.
	b.requireUUID = true
	if isHolder(cfg.Str("tags")) || cfg.Int("template") != 0 || vm.Template != 0 {
		return conflictf("This VM is not a server. Nothing was deleted")
	}
	if cfg.Str("lock") != "" || vm.Lock != "" {
		return conflictf("Server %s is busy with another operation. Nothing was deleted", vm.Name)
	}
	topology, err := s.C.guardedBackupStore(ctx, store, vm.Node)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBackupStoreTopologyUnknown, err)
	}
	if err := s.C.backupsVisible(ctx, store, vm.VMID); err != nil {
		return err
	}
	rows, err := s.C.StorageContents(ctx, vm.Node, store, "backup", vm.VMID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBackupInventoryUnknown, err)
	}
	if rows == nil {
		return ErrBackupInventoryUnknown
	}
	uncertain := false
	for _, r := range rows {
		// A complete row from the provider’s scoped query can still name an
		// unrelated project, provider or VM. An unlabelled or malformed entry
		// cannot be used to prove absence.
		if !strings.HasPrefix(r.VolID, store+":") || r.VolID == store+":" || r.Content != "backup" || r.VMID <= 0 {
			uncertain = true
			continue
		}
		if r.VMID != vm.VMID {
			continue
		}
		fields, stamped := strings.CutPrefix(r.Notes, "proxcloud project=")
		project, rest, complete := strings.Cut(fields, " ")
		if !stamped || !complete || project == "" || rest == "" {
			uncertain = true
			continue
		}
		if project != projectID {
			continue
		}
		if by, named := strings.CutPrefix(rest, backupService); named {
			service, _, _ := strings.Cut(by, " ")
			switch {
			case service == s.ServiceID:
				return ErrServerHasBackups
			case service == "":
				uncertain = true
			}
			continue
		}
		if !s.CheckBackupUUID { // same project and VM on a known single-provider site
			return ErrServerHasBackups
		}
		archive, err := s.C.BackupConfig(ctx, vm.Node, r.VolID)
		archived, parseErr := uuid.Parse(vmConfigUUID(archive))
		if err != nil || parseErr != nil || archived == uuid.Nil {
			uncertain = true
			continue
		}
		if archived == id || s.BackupRestoreProof != "" && s.BackupRestoreProof == s.backupProof(projectID, vm.VMID,
			ServerBackup{ID: r.VolID, CreatedAt: int64(r.CTime), SizeBytes: r.Size}, archived) {
			return ErrServerHasBackups
		}
	}
	if uncertain {
		return ErrBackupInventoryUnknown
	}
	if err := s.C.backupsVisible(ctx, store, vm.VMID); err != nil {
		return err
	}
	currentTopology, err := s.C.guardedBackupStore(ctx, store, vm.Node)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrBackupStoreTopologyUnknown, err)
	}
	if topology != currentTopology {
		return fmt.Errorf("%w: configured backup store changed during inventory", ErrBackupStoreTopologyUnknown)
	}
	// Preserve the legacy bulk path's known-active restore refusal; additionally
	// refuse an observed active backup even if no archive is visible yet.
	for _, task := range []string{"qmrestore", "vzdump"} {
		running, err := s.C.TaskRunning(ctx, vm.Node, vm.VMID, task)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBackupInventoryUnknown, err)
		}
		if running {
			return conflictf("Server %s has an active backup or restore. Nothing was deleted", vm.Name)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Census alone did not pin the VM through inventory. Catch disappearance
	// or replacement before the caller can mark any kept volumes.
	currentVM, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if currentVM == nil || currentVM.Node != vm.Node || currentVM.NodeDown || currentVM.StatusErr != nil {
		return ErrBackupInventoryUnknown
	}
	b.backupDeleteChecked = true
	b.backupDeleteProject = projectID
	return nil
}

// CreateServerBackup archives a pool VM to the store and waits for it. A store that is not shared would
// leave the archives behind when the VM migrates, so it is refused rather than half working.
func (s *Service) CreateServerBackup(ctx context.Context, projectID, externalID, store string, capability StorageCapability, headroomPct float64) error {
	if s.SeedArtifacts != nil {
		if err := s.SeedArtifacts.PinRecovery(ctx, s.ServiceID, externalID); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, backupTimeout)
	defer cancel()
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if !capability.SupportsServerBackups() {
		return conflictf("Storage %s cannot hold server backups: it must be shared, allow backup content and be active on at least one node", store)
	}
	nodeStorage := capability.Nodes[vm.Node]
	if !nodeStorage.Active {
		return conflictf("Backup storage %s is not available on this server's node. Ask your operator to check the backup storage", store)
	}
	existing, err := s.ListServerBackups(ctx, projectID, externalID, store)
	if err != nil {
		return err
	}
	if len(existing) >= maxBackupsPerServer {
		return conflictf("Server %s has %d backups, the most it can keep. Delete one first", vm.Name, len(existing))
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if err := refuseMetalPort(vm.Pool, cfg.Str("tags")); err != nil {
		return err
	}
	if !StorageHasRoom(nodeStorage, int64(diskGbOf(cfg))<<30, headroomPct) {
		return conflictf("Backup storage %s has no room for server %s right now. Try again later", store, vm.Name)
	}
	up, err := s.C.Vzdump(ctx, vm.Node, vm.VMID, store, backupStamp(projectID)+backupService+s.ServiceID+" server={{guestname}}")
	if err != nil {
		return backupDenied(err, store)
	}
	warned, err := s.C.WaitTaskWarned(ctx, up)
	if err != nil || !warned {
		return err
	}
	// "unable to add notes" is a warning too, and an archive without the stamp is one nobody can list or restore.
	after, err := s.ListServerBackups(ctx, projectID, externalID, store)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(after, func(b ServerBackup) bool {
		return !slices.ContainsFunc(existing, func(was ServerBackup) bool { return was.ID == b.ID })
	}) {
		// Nobody could list, count or delete it, so it goes.
		volid, derr := s.archiveOfTask(ctx, vm.VMID, store, up)
		if derr == nil {
			derr = s.deleteArchive(ctx, vm.Node, store, volid)
		}
		slog.Error("pve backup: the task ended with warnings and left no archive with the project's notes", "project", projectID, "vmid", vm.VMID, "storage", store, "upid", up,
			"archive", volid, "deleted", derr == nil, "err", derr)
		return conflictf("The backup of server %s could not be labelled, so it cannot be used. Ask your operator to check the backup storage", vm.Name)
	}
	return nil
}

// vzdumpArchive is the line with which a backup task names its archive: a file, or a snapshot on a Proxmox Backup Server.
var vzdumpArchive = regexp.MustCompile(`^INFO: creating (?:vzdump|Proxmox Backup Server) archive '(?:/.*/)?((?:vzdump-qemu-|vm/)(\d+)[-/][^/']+)'\s*$`)

// archiveOfTask is the volid of the archive that a backup task of one VM made, by the task's own log. Nothing else tells it
// from one without notes that is the operator's.
func (s *Service) archiveOfTask(ctx context.Context, vmid int, store string, up UPID) (string, error) {
	lines, err := s.C.TaskLog(ctx, up, 500) // from its start, where the name is
	if err != nil {
		return "", err
	}
	volid := ""
	for _, line := range lines {
		m := vzdumpArchive.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if volid != "" || m[2] != strconv.Itoa(vmid) {
			return "", errors.New("pve: the backup task names another archive")
		}
		volid = store + ":backup/" + m[1]
	}
	if volid == "" {
		return "", errors.New("pve: the backup task does not name its archive")
	}
	return volid, nil
}

// RestoreVolume is what the portal knows about one disk of a server: the name a tenant knows it by, how old its data
// is (a disk only a restore brought back dates from that backup), and which volids it had when. Since comes from the
// VOLUME row: a disk from elsewhere is a new row, one that stays (extended, detached and attached again, recreated by a
// restore) keeps its row. A retype dates the volid (NamedSince) and records no former one, since the move can hand it
// the name of a disk that left. Created is the row's own age: for a disk that a restore brought back, nothing is known of
// the time between that backup and the row, and its names can have been another disk's then.
type RestoreVolume struct {
	Name       string
	Since      time.Time
	Created    time.Time
	NamedSince *time.Time
	Former     []cloud.FormerID
}

// volidAt is the volid the disk had when a backup began, "" when it was not on the server or that is not known.
func (v RestoreVolume) volidAt(now string, at int64) string {
	if v.Since.IsZero() || v.Since.Unix() > at {
		return ""
	}
	from := v.NamedSince
	for _, f := range v.Former {
		if at < f.Until.Unix() {
			now, from = f.ExternalID, f.From
			break
		}
	}
	if from == nil && at != v.Since.Unix() { // Since itself is the backup it came from, which does name it
		from = &v.Created
	}
	if from != nil && from.Unix() > at {
		return ""
	}
	return now
}

// renamedAround reports a backup from the time when it is not known which of two names the disk had (cloud.FormerID).
func (v RestoreVolume) renamedAround(at int64) bool {
	return v.Created.Unix() <= at && v.volidAt("?", at) == "" && slices.ContainsFunc(v.Former, func(f cloud.FormerID) bool { return f.Until.Unix() <= at })
}

// RestoreGuard runs right before a restore goes ahead, on what the server has now and what the archive would make of
// it. It answers with the server's volumes by volid, or refuses with an error.
type RestoreGuard func(ctx context.Context, cur, archive VMConfig) (map[string]RestoreVolume, error)

// archivedDisks is what the archive holds and brings back: PVE leaves out detached disks and any with backup=0.
func archivedDisks(archive VMConfig) []VMDisk {
	var out []VMDisk
	for _, d := range ParseDisks(archive) {
		if !strings.HasPrefix(d.Slot, "unused") && !slices.Contains(strings.Split(archive.Str(d.Slot), ","), "backup=0") {
			out = append(out, d)
		}
	}
	return out
}

// restoreConflict says what a restore over cur would lose beyond the tenant's own rollback: PVE destroys every disk
// of the VM first, a detached one too, and only brings back what the archive holds. NICs must match as well, or a
// public address the portal holds would lose its NIC (or a restored NIC would keep a released address).
//
// A disk counts as held only if the archive names the volid it had when the backup started (archivedSlots).
// A slot says nothing, since the next disk takes the free one. A volid alone says nothing either: PVE names a disk with
// the lowest free number, so a disk added after the first one left gets that one's name (lab, PVE 9.2).
// The boot disk is the exception. It cannot leave its server, so rolling it back is what a restore is, a rebuild included:
// the archive has to hold a boot disk on the same slot, and one with backup=0 is only a line in the archive's config.
// ponytail: this also refuses a disk that did leave and came back, or was retyped and back, though the archive has an older
// copy. Moving it away or taking a new backup gets past that; a per-volume id in the archive would tell them apart.
//
// A server a failed restore left cut down has nothing to lose, so anything goes: another restore is the way back. The
// addresses are held against the allocations after every restore (RestoreAddress): equal cards do not say whose they are.
func restoreConflict(cur, archive VMConfig, archivedAt int64, vols map[string]RestoreVolume) string {
	if reason := mediaRestoreConflict(cur, archive); reason != "" {
		return reason
	}
	if restoreCutDown(cur) {
		return ""
	}
	held := archivedSlots(cur, archive, archivedAt, vols)
	disks := ParseDisks(cur)
	slices.SortFunc(disks, func(a, b VMDisk) int { return strings.Compare(a.Slot, b.Slot) })
	for _, d := range disks {
		if held[d.VolID] == "" {
			name := vols[d.VolID].Name
			if name == "" {
				name = d.Slot
			}
			if vols[d.VolID].renamedAround(archivedAt) {
				return fmt.Sprintf("This backup is from the time when the disk of volume %s got another name, and the portal cannot tell which disk of the backup it is. Choose another backup, or take a new one", name)
			}
			return fmt.Sprintf("Volume %s is not in this backup and would be lost. Delete it, move it to another server, or take a new backup first", name)
		}
	}
	if !maps.Equal(nicMACs(cur), nicMACs(archive)) {
		return "The server's network interfaces changed since this backup. Put them back first, or take a new backup"
	}
	return ""
}

// archivedSlots says for each disk of cur, by its volid, which slot of the archive holds an older copy of it. A disk that
// is missing is not in the archive. After the restore the slot is all that tells the disks apart: PVE frees them and
// names the new ones in the order of their slots, each with the lowest free number (qemu-server restore_allocate_devices),
// so two of them can have swapped their volids.
func archivedSlots(cur, archive VMConfig, archivedAt int64, vols map[string]RestoreVolume) map[string]string {
	slot, boot := map[string]string{}, ""
	for _, d := range archivedDisks(archive) {
		slot[d.VolID] = d.Slot
		if d.Boot {
			boot = d.Slot
		}
	}
	out, taken := map[string]string{}, map[string]bool{}
	for _, d := range ParseDisks(cur) {
		if d.Boot && d.Slot == boot {
			out[d.VolID], taken[boot] = boot, true
		}
	}
	for _, d := range ParseDisks(cur) {
		at := slot[vols[d.VolID].volidAt(d.VolID, archivedAt)]
		if out[d.VolID] == "" && at != "" && !taken[at] && !strings.HasPrefix(d.Slot, "unused") {
			out[d.VolID], taken[at] = at, true
		}
	}
	return out
}

// restoreCutDown reports the config PVE leaves a VM with while a restore runs, and for good when one fails: {memory: 128}
// with the name, tags, NICs and disks gone, and the disks destroyed (lab, PVE 9.2). There is no lock on it. Detached disks
// are allowed for: purgeRestoreLeftovers puts them there on its way.
func restoreCutDown(cfg VMConfig) bool {
	if cfg.Str("name") != "" || cfg.Str("tags") != "" || len(nicMACs(cfg)) != 0 {
		return false
	}
	for _, d := range ParseDisks(cfg) {
		if !strings.HasPrefix(d.Slot, "unused") {
			return false
		}
	}
	return true
}

// purgeRestoreLeftovers frees what a failed restore left on the storage. A task killed halfway (a restart, a stopped task)
// leaves the volumes it had allocated in no config, and the next restore then fails on them: "dataset already exists" (lab,
// PVE 9.2). The token cannot delete a volume from the storage (that takes Datastore.Allocate), but it can list one as a
// detached disk of its own VM and drop that entry, which frees it. Only for a cut-down VM with no restore running, or this
// would take the volumes of the one that is.
func (s *Service) purgeRestoreLeftovers(ctx context.Context, vm *ClusterResource) error {
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err == nil {
		err = sameVM(ctx, vm, cfg)
	}
	if err != nil || !restoreCutDown(cfg) {
		return err
	}
	running, err := s.C.RestoreRunning(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if running {
		return conflictf("Server %s is being restored right now", vm.Name)
	}
	set := func(params map[string]string, del ...string) error {
		up, err := s.C.SetVMConfig(ctx, vm.Node, vm.VMID, params, del...)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		return err
	}
	for _, d := range ParseDisks(cfg) {
		if err := set(nil, d.Slot); err != nil {
			return err
		}
	}
	caps, err := s.C.DetectStorage(ctx)
	if err != nil {
		return err
	}
	for store, c := range caps {
		if !c.HasContent("images") || !c.Nodes[vm.Node].Active {
			continue
		}
		rows, err := s.C.StorageContents(ctx, vm.Node, store, "images", vm.VMID)
		if IsForbidden(err) { // not a store the token can restore to either
			continue
		}
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := set(map[string]string{"unused0": r.VolID}); err != nil {
				return err
			}
			if err := set(nil, "unused0"); err != nil {
				return err
			}
		}
	}
	return nil
}

// RestoreCutDown is restoreCutDown for the caller that has to count such a server by what it knows of it.
func RestoreCutDown(cfg VMConfig) bool { return restoreCutDown(cfg) }

// RestoreDemand is what a restore adds to the server as it is now, per quota key. Negative when it would free some.
func RestoreDemand(cur, archive VMConfig) (vcpus, ramMb, diskGb int) {
	return RestoreDemandOver(configVCPUs(cur), configRAMMb(cur), diskGbOf(cur)+mediaStateOf(cur), archive)
}

// RestoreDemandOver is what a restore adds to a server counted as having this much now.
func RestoreDemandOver(curVCPUs, curRAMMb, curDiskGb int, archive VMConfig) (vcpus, ramMb, diskGb int) {
	disk := mediaStateOf(archive)
	for _, d := range archivedDisks(archive) {
		disk += d.SizeGiB
	}
	return configVCPUs(archive) - curVCPUs, configRAMMb(archive) - curRAMMb, disk - curDiskGb
}

// configVCPUs is the vCPU count of a config: PVE's defaults are one socket and one core.
func configVCPUs(cfg VMConfig) int { return max(cfg.Int("sockets"), 1) * max(cfg.Int("cores"), 1) }

// configRAMMb is the memory of a config, "2048" or "current=2048,...". PVE's default is 512.
func configRAMMb(cfg VMConfig) int {
	first, _, _ := strings.Cut(cfg.Str("memory"), ",")
	mb, err := strconv.Atoi(strings.TrimPrefix(first, "current="))
	if err != nil {
		return 512
	}
	return mb
}

var nicKeyRe = regexp.MustCompile(`^net\d+$`)

// nicMACs maps each NIC slot to its model=MAC part, the NIC's identity.
func nicMACs(cfg VMConfig) map[string]string {
	out := map[string]string{}
	for k := range cfg {
		if nicKeyRe.MatchString(k) {
			out[k], _, _ = strings.Cut(cfg.Str(k), ",")
		}
	}
	return out
}

// RestoreServerBackup replaces a pool VM's disks and config with an archive of it; a running VM comes back running.
// A task that fails before PVE frees the disks changes nothing, and the server goes back to how it was. After that point
// there is no way back: it leaves the VM cut down (restoreCutDown) and only another restore helps, which restoreConflict
// lets through. guard runs before the server stops and again once it has, since a stop can take
// minutes and a disk added meanwhile would go too. It answers with when the archive was taken once the server has the
// archive's disks, also with an error of a later step, and with the zero time when it does not have them.
func (s *Service) RestoreServerBackup(ctx context.Context, projectID, externalID, store, volid string, guard RestoreGuard) (time.Time, error) {
	if s.SeedArtifacts != nil {
		if err := s.SeedArtifacts.PinRecovery(ctx, s.ServiceID, externalID); err != nil {
			return time.Time{}, err
		}
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, backupTimeout)
	defer cancel()
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return time.Time{}, err
	}
	if HasTag(vm.Tags, tagProtected) {
		return time.Time{}, conflictf("Server %s is protected, and its replica would not follow a restore. Remove the protection first", vm.Name)
	}
	// Keep the lock for the final group repair past the backup timeout, but never past loss of the parent lock.
	groupsWork, release, err := s.lockServerGroups(parent, vm, firewallLockWait)
	if err != nil {
		return time.Time{}, err
	}
	defer release()
	deadline, _ := ctx.Deadline()
	ctx, stop := context.WithDeadline(groupsWork, deadline)
	defer stop()
	owned, err := s.ownBackup(ctx, projectID, externalID, store, volid)
	if err != nil {
		return time.Time{}, err
	}
	archivedAt := time.Unix(owned.CreatedAt, 0)
	backup, err := s.C.BackupConfig(ctx, vm.Node, volid)
	if err != nil {
		return time.Time{}, backupDenied(err, store)
	}
	if err := refuseMetalPort("", backup.Str("tags")); err != nil {
		return time.Time{}, err
	}
	var before VMConfig
	var slotOf map[string]string
	check := func() error {
		cur, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
		if err == nil {
			err = sameVM(ctx, vm, cur)
		}
		if err != nil {
			return err
		}
		if HasTag(cur.Str("tags"), tagProtected) {
			return conflictf("Server %s is protected, and its replica would not follow a restore. Remove the protection first", vm.Name)
		}
		vols, err := guard(ctx, cur, backup)
		if err != nil {
			return err
		}
		if msg := restoreConflict(cur, backup, owned.CreatedAt, vols); msg != "" {
			return conflictf("%s", msg)
		}
		rememberGateway(vm, cur)
		before, slotOf = cur, archivedSlots(cur, backup, owned.CreatedAt, vols)
		return nil
	}
	if err := check(); err != nil {
		return time.Time{}, err
	}
	running := vm.Status == "running"
	restart := func() {
		if running && s.beforeMediaStart(ctx, projectID, vm, false) == nil {
			_ = s.startAgain(ctx, vm)
		}
	}
	// Which groups a server is in stands in its firewall file alone, and the restore replaces that file.
	rules, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
	if err != nil {
		return time.Time{}, err
	}
	groups := groupRules(rules)
	lost, err := s.pendingRestore(ctx, vm.VMID)
	if err != nil {
		return time.Time{}, err
	}
	if lost == nil || lost.End != cloud.RestoreLostDisks || !restoreCutDown(before) {
		lost = &cloud.VolumeRestore{}
	} else if err := json.Unmarshal([]byte(lost.Groups), &groups); err != nil { // the file can be that of the failed restore's archive
		return time.Time{}, err
	}
	scopeGatewayGroups(vm, groups)
	if running {
		if err := s.keepStartAgain(ctx, &cloud.StartAgain{Groups: groupsKey(groups)}); err != nil {
			return time.Time{}, err
		}
	}
	if vm.PoweredOn() {
		up, err := s.C.StopVM(ctx, vm.Node, vm.VMID)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("pve restore: stop: %w", err)
		}
		if err := check(); err != nil {
			restart()
			return time.Time{}, err
		}
	}
	if err := s.purgeRestoreLeftovers(ctx, vm); err != nil {
		restart()
		return time.Time{}, err
	}
	recoveryProof := s.BackupRestoreProof
	if owned.proof != "" || s.BackupRestoreProof != "" {
		cur, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
		if err == nil {
			err = sameVM(ctx, vm, cur)
		}
		if err != nil {
			restart()
			return time.Time{}, err
		}
		retry := missingRestoreUUID(cur)
		if owned.proof != "" {
			archived, _ := uuid.Parse(vmConfigUUID(backup))
			current, _ := uuid.Parse(vmConfigUUID(cur))
			if archived == uuid.Nil || s.backupProof(projectID, vm.VMID, owned, archived) != owned.proof ||
				(archived != current && !(retry && s.BackupRestoreProof == owned.proof)) {
				restart()
				return time.Time{}, notFoundf("This server has no backup %s", volid)
			}
		}
		// On a cut-down VM a stamped restore attempt need not discard the previous recovery option.
		if s.SaveBackupRestoreProof != nil && (owned.proof != "" || !retry) {
			if err := s.SaveBackupRestoreProof(ctx, owned.proof); err != nil {
				restart()
				return time.Time{}, err
			}
			recoveryProof = owned.proof
		}
	}
	if s.FenceRestoreVolumes != nil {
		rec := restoreRecord(before)
		rec.Groups, rec.VMUUID = groupsKey(groups), cmp.Or(vmConfigUUID(before), lost.VMUUID)
		if err := s.FenceRestoreVolumes(ctx, rec, slotOf); err != nil {
			restart()
			if errors.Is(err, cloud.ErrVolumeIdentity) {
				err = conflictf("A volume of server %s is still moving. Try again when it is done", vm.Name)
			}
			return time.Time{}, err
		}
	}
	// The rows are settled whatever happened to ctx meanwhile.
	settle := func(end cloud.RestoreEnd, cfg VMConfig, repair bool) error {
		if s.FinishRestoreVolumes == nil {
			return nil
		}
		if end == cloud.RestoreNotBegun && restoreCutDown(cfg) { // a retry that changed nothing: the next one still needs the groups
			end, repair = cloud.RestoreLostDisks, true
		}
		work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		err := s.FinishRestoreVolumes(work, end, cfg, repair)
		if err != nil {
			slog.Error("pve restore: the volumes stay held", "project", projectID, "vmid", vm.VMID, "err", err)
		}
		return err
	}
	up, err := s.C.CreateVM(ctx, vm.Node, map[string]string{"vmid": strconv.Itoa(vm.VMID), "archive": volid, "force": "1"})
	if err != nil {
		var refused *APIError
		end, cfg := cloud.RestoreNotBegun, before
		if !errors.As(err, &refused) || transientPoll(ctx, err) { // the answer was lost, not the request
			end, cfg = s.restoreEnd(ctx, vm, restoreRecord(before), false)
		}
		if end != cloud.RestoreNotBegun {
			slog.Error("pve restore: no answer to the request", "project", projectID, "vmid", vm.VMID, "archive", volid, "err", err)
			return time.Time{}, restoreEndUnknown(vm)
		}
		// Refused before it began: the disks are intact, so the server goes back to how it was.
		if settle(end, cfg, false) == nil {
			restart()
		}
		return time.Time{}, backupDenied(err, store)
	}
	err = s.waitKeepingGroups(ctx, vm, up, groups)
	if err == nil { // on record before anything else can fail: the config alone may not tell it later
		_ = settle(cloud.RestoreDone, nil, true)
	}
	if checkErr := s.checkRestoredGateway(groupsWork, vm); checkErr != nil {
		if err != nil {
			return time.Time{}, checkErr
		}
		return archivedAt, checkErr
	}
	groupsErr := s.setServerGroups(groupsWork, vm, groups)
	if groupsErr != nil { // the sync still takes out a group that is gone (CheckFirewall)
		slog.Error("pve restore: security groups not set", "project", projectID, "vmid", vm.VMID, "err", groupsErr)
	}
	// The archive's file also holds the outbound policy of its time.
	egressErr := s.restoreEgress(groupsWork, vm)
	if egressErr != nil {
		slog.Error("pve restore: outbound filter not set", "project", projectID, "vmid", vm.VMID, "err", egressErr)
	}
	// A server whose firewall file could not be put right is not started.
	var unset, first []string
	if groupsErr != nil {
		unset, first = append(unset, "security groups"), append(first, "check its security groups")
	}
	if egressErr != nil {
		unset, first = append(unset, "outbound filter"), append(first, "set its outbound policy again")
	}
	stays := fmt.Sprintf("its %s could not be set, so it is stopped. Before you start it, %s", strings.Join(unset, " and "), strings.Join(first, " and "))
	if err != nil {
		slog.Error("pve restore: task failed", "project", projectID, "vmid", vm.VMID, "archive", volid, "err", err)
		var failed *TaskFailedError
		known := errors.As(err, &failed)
		after, cancel := context.WithTimeout(groupsWork, opTimeout) // the wait may have used up ctx
		defer cancel()
		ctx = after
		end, cfg := s.restoreEnd(ctx, vm, restoreRecord(before), known)
		switch end {
		case cloud.RestoreNotBegun:
			settleErr := settle(end, cfg, unset != nil)
			if unset != nil {
				return time.Time{}, conflictf("The restore of server %s failed. Its disks are as they were, but %s", vm.Name, stays)
			}
			if settleErr == nil {
				restart()
			}
			return time.Time{}, conflictf("The restore of server %s failed before it changed anything. Its disks are as they were. Try again, or ask your operator to look at the failed task", vm.Name)
		case cloud.RestoreLostDisks:
			_ = settle(end, cfg, true)
			s.dropStartAgain(ctx)
			if perr := s.purgeRestoreLeftovers(ctx, vm); perr != nil { // the retry tries again, or the server's delete takes them
				slog.Warn("pve restore: leftovers stay", "project", projectID, "vmid", vm.VMID, "err", perr)
			}
			return time.Time{}, conflictf("The restore of server %s failed and its disks are gone. Restore a backup again, or delete the server", vm.Name)
		case cloud.RestoreUnknown:
			return time.Time{}, restoreEndUnknown(vm)
		case cloud.RestoreDone: // the task did its work, only its answer was lost
			_ = settle(end, nil, true)
		}
	}
	if recoveryProof != "" && s.SaveBackupRestoreProof != nil {
		if err := s.SaveBackupRestoreProof(ctx, ""); err != nil {
			slog.Warn("pve restore: could not clear backup proof", "project", projectID, "vmid", vm.VMID, "err", err)
		}
	}
	after, cancelAfter := context.WithTimeout(groupsWork, opTimeout) // the restore may have used up ctx
	defer cancelAfter()
	restored, settleErr := s.C.GetVMConfigCurrent(after, vm.Node, vm.VMID)
	if settleErr == nil {
		settleErr = sameVM(after, vm, restored)
	}
	var tagErr, roleErr, addressErr error
	if settleErr == nil {
		if HasTag(vm.Tags, TagGateway) && !HasTag(restored.Str("tags"), TagGateway) {
			var tagged VMConfig
			if tagged, roleErr = s.putBackGatewayTag(after, vm, restored); roleErr == nil {
				restored = tagged
			}
		}
		if roleErr == nil {
			tagErr = s.putProtectionTags(after, vm, restored, before.Str("tags"))
		}
		if addressErr = s.restoreAddress(after, vm); addressErr != nil {
			slog.Error("pve restore: the addresses are not settled", "project", projectID, "vmid", vm.VMID, "err", addressErr)
		}
		settleErr = settle(cloud.RestoreDone, restored, unset != nil || tagErr != nil || roleErr != nil || addressErr != nil)
	}
	if roleErr != nil { // the record of the restore stays and holds every start until the sync has put the role back
		return archivedAt, roleErr
	}
	s.speedBeforeStart(after, projectID, vm)
	ctx, cancelStart := context.WithTimeout(groupsWork, opTimeout) // ctx may have ended meanwhile
	defer cancelStart()
	if err := s.beforeMediaStart(ctx, projectID, vm, true); err != nil {
		return archivedAt, err
	}
	if unset != nil {
		return archivedAt, conflictf("Server %s was restored, but %s", vm.Name, stays)
	}
	if errors.Is(addressErr, ErrAddressTaken) {
		return archivedAt, conflictf("Server %s was restored, but another server has its private address now, so it is stopped and cannot be started. Delete one of the two servers, or ask your operator", vm.Name)
	}
	if addressErr != nil {
		return archivedAt, conflictf("Server %s was restored, but the portal could not yet check its addresses, so it is stopped. It cannot be started until that is done. Try again in a few minutes", vm.Name)
	}
	if tagErr != nil {
		return archivedAt, fmt.Errorf("pve restore: protection tags: %w", tagErr)
	}
	if settleErr != nil {
		return archivedAt, conflictf("Server %s was restored, but the portal could not yet match its volumes to the restored disks. They cannot be changed until it has. Try again in a few minutes", vm.Name)
	}
	if running {
		if err := s.startAgain(ctx, vm); err != nil {
			return archivedAt, fmt.Errorf("pve restore: restart: %w", err)
		}
	}
	return archivedAt, nil
}

// restoreEgress calls RestoreEgress, with a time of its own.
func (s *Service) restoreEgress(ctx context.Context, vm *ClusterResource) error {
	if s.RestoreEgress == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return s.RestoreEgress(ctx, vm)
}

// ErrAddressTaken: a restored server has a private address that is allocated to another server.
var ErrAddressTaken = errors.New("pve: the private address of the restored server is allocated to another server")

// restoreAddress calls RestoreAddress, with a time of its own.
func (s *Service) restoreAddress(ctx context.Context, vm *ClusterResource) error {
	if s.RestoreAddress == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return s.RestoreAddress(ctx, vm)
}

func restoreEndUnknown(vm *ClusterResource) error {
	return conflictf("The portal does not know how the restore of server %s ended. Its volumes cannot be changed until it does. Look at the server again in a few minutes", vm.Name)
}

// restoreRecord is what tells later whether a restore over cfg took place.
func restoreRecord(cfg VMConfig) cloud.VolumeRestore {
	rec := cloud.VolumeRestore{GenID: cfg.Str("vmgenid"), Disks: map[string]string{}}
	for _, d := range ParseDisks(cfg) {
		rec.Disks[d.Slot] = d.VolID
	}
	return rec
}

// restoreEnd reads off the server how a restore ended. failed = its task is known to have ended with an error. The volids
// alone cannot say it, since the restored disks can have the names of the old ones, but every restore gives the server a new
// vmgenid (qemu-server restore_update_config_line). A server without one, whose task nobody saw end, stays unknown, unless
// it had no attached disk, as after a failed restore: then a disk that is there now came with the restore, and there was no
// volume that could be taken for another.
func (s *Service) restoreEnd(ctx context.Context, vm *ClusterResource, rec cloud.VolumeRestore, failed bool) (cloud.RestoreEnd, VMConfig) {
	if running, err := s.C.RestoreRunning(ctx, vm.Node, vm.VMID); err != nil || running {
		return cloud.RestoreUnknown, nil
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil || len(cfg) == 0 {
		return cloud.RestoreUnknown, nil
	}
	now := restoreRecord(cfg)
	empty := rec.GenID == "" && !hasAttachedDisk(rec)
	switch {
	case restoreCutDown(cfg):
		return cloud.RestoreLostDisks, cfg
	case cfg.Str("lock") != "": // something works on it
	case rec.End != cloud.RestoreUnknown:
		return rec.End, cfg
	case now.GenID == rec.GenID && (failed || empty || rec.GenID != "") && maps.Equal(now.Disks, rec.Disks):
		return cloud.RestoreNotBegun, cfg
	case !failed && rec.GenID != "" && now.GenID != "" && now.GenID != rec.GenID, !failed && empty && hasAttachedDisk(now):
		return cloud.RestoreDone, cfg
	}
	return cloud.RestoreUnknown, nil
}

func hasAttachedDisk(rec cloud.VolumeRestore) bool {
	for slot := range rec.Disks {
		if !strings.HasPrefix(slot, "unused") {
			return true
		}
	}
	return false
}

// RestoredDisks is what each slot of cfg holds, for cloud.Repo.FinishVolumeRestore.
func RestoredDisks(cfg VMConfig) map[string]cloud.RestoredDisk {
	out := map[string]cloud.RestoredDisk{}
	for _, d := range ParseDisks(cfg) {
		out[d.Slot] = cloud.RestoredDisk{VolID: d.VolID, Storage: d.Storage, SizeGiB: d.SizeGiB}
	}
	return out
}

// SettleVolumeRestore retries disk settlement and VM settings repair after an interrupted restore.
// An error keeps the restart guard, even if the disk outcome could be settled.
func (s *Service) SettleVolumeRestore(ctx context.Context, repo *cloud.Repo, server *cloud.CloudResource) error {
	rec, err := repo.PendingVolumeRestore(ctx, server)
	if err != nil || rec == nil {
		return err
	}
	vm, err := s.ResolveVM(ctx, server.ProjectID, server.ExternalID)
	if err != nil {
		return err
	}
	if vm == nil {
		vmid, _ := strconv.Atoi(server.ExternalID)
		if free, err := s.C.VMIDFree(ctx, vmid); err != nil || !free {
			return errors.Join(cloud.ErrVolumeIdentity, err)
		}
		return repo.FinishVolumeRestore(ctx, server, cloud.RestoreLostDisks, nil, false)
	}
	// The restore holds this lock for as long as it runs, from before the record is written.
	work, release, err := s.lockServerGroups(ctx, vm, 0)
	if err != nil {
		return err
	}
	defer release()
	if rec, err = repo.PendingVolumeRestore(work, server); err != nil || rec == nil {
		return err
	}
	end, cfg := s.restoreEnd(work, vm, *rec, false)
	expected := cmp.Or(rec.VMUUID, vmRowUUID(server))
	if end == cloud.RestoreLostDisks {
		if rec.End != cloud.RestoreLostDisks {
			return repo.FinishVolumeRestore(work, server, end, nil, true)
		}
		// The groups wait for a retry. Only a VM that has the server's identity again, restored in Proxmox itself, takes them.
		if restoreCutDown(cfg) || expected == "" || expected != vmConfigUUID(cfg) {
			return nil
		}
		end = cloud.RestoreDone
	}
	if (end == cloud.RestoreDone || end == cloud.RestoreNotBegun) && expected != "" && expected != vmConfigUUID(cfg) {
		return cloud.ErrVolumeIdentity
	}
	var repairErr error
	if end == cloud.RestoreDone || end == cloud.RestoreNotBegun {
		// A restore interrupted before tag repair can still be identified by its original row and UUID.
		srv, _ := server.Data["server"].(map[string]any)
		rememberGateway(vm, cfg)
		if end == cloud.RestoreDone && srv["gateway"] == true && expected != "" && expected == vmRowUUID(server) {
			vm.Tags = addTag(vm.Tags, TagGateway)
		}
		// The archive's firewall file is there from the start of the task, with the outbound policy of its time.
		repairErr = errors.Join(s.repairRestoredVM(work, vm, cfg, expected, rec.Groups, end == cloud.RestoreDone), s.restoreEgress(work, vm))
		if end == cloud.RestoreDone { // the address can have been given back while nobody knew how the restore ended
			repairErr = errors.Join(repairErr, s.restoreAddress(work, vm))
		}
	}
	return errors.Join(repairErr, repo.FinishVolumeRestore(work, server, end, RestoredDisks(cfg), repairErr != nil))
}

func (s *Service) repairRestoredVM(ctx context.Context, vm *ClusterResource, cfg VMConfig, expected, groups string, restored bool) error {
	var want []FirewallRule
	var fixGroups bool
	if groups != "" {
		if err := json.Unmarshal([]byte(groups), &want); err != nil {
			return err
		}
		rules, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
		if err != nil {
			return err
		}
		scopeGatewayGroups(vm, want)
		fixGroups = !slices.Equal(groupRules(rules), want)
	}
	// A protected server cannot be a restore target. Any protection tags in the restored config came from the archive.
	tags := cfg.Str("tags")
	if restored {
		tags = withoutProtectionTags(tags)
		if HasTag(vm.Tags, TagGateway) {
			tags = addTag(tags, TagGateway)
		}
	}
	fixTags := tags != cfg.Str("tags")
	if !fixGroups && !fixTags {
		return nil
	}
	if expected == "" || expected != vmConfigUUID(cfg) {
		return cloud.ErrVolumeIdentity
	}
	if vm.NodeDown || vm.StatusErr != nil || vm.Status != "stopped" {
		return conflictf("The server must be stopped before its restore can be recovered")
	}
	if fixTags {
		if err := s.putVMTags(ctx, vm, cfg, tags); err != nil {
			return err
		}
	}
	if fixGroups {
		return s.setServerGroups(ctx, vm, want)
	}
	return nil
}

// The restore replaces the config before group and egress repair, not just before boot.
func (s *Service) checkRestoredGateway(ctx context.Context, vm *ClusterResource) error {
	if gatewayRow(ctx, vm, nil) == nil {
		return nil
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil || vmConfigUUID(cfg) == "" {
		return gatewayStartError(ctx, err)
	}
	return sameVM(ctx, vm, cfg)
}

// restoreGroupsEvery is how often a running restore is held to the server's groups (a variable so tests can shrink it).
var restoreGroupsEvery = 5 * time.Second

// waitKeepingGroups waits for a restore task and meanwhile keeps the server's group rules at groups. Proxmox writes the
// archive's firewall file as the task begins, and the disks can take hours: a missing group named there would stop the
// firewall changes of the node for as long.
func (s *Service) waitKeepingGroups(ctx context.Context, vm *ClusterResource, up UPID, groups []FirewallRule) error {
	waiting, done := context.WithCancel(ctx)
	var watch sync.WaitGroup
	watch.Go(func() {
		for sleepCtx(waiting, restoreGroupsEvery) {
			rules, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
			if err == nil && !slices.Equal(groupRules(rules), groups) {
				if err = s.checkRestoredGateway(ctx, vm); err == nil {
					err = s.setServerGroups(ctx, vm, groups)
				}
			}
			if err != nil {
				slog.Warn("pve restore: security groups not set yet", "vmid", vm.VMID, "err", err)
			}
		}
	})
	err := s.C.WaitTask(ctx, up)
	done()
	watch.Wait() // a write under way ends before the caller's own
	return err
}

// ownBackup is the ownership check of the actions that take a volid.
func (s *Service) ownBackup(ctx context.Context, projectID, externalID, store, volid string) (ServerBackup, error) {
	backups, err := s.ListServerBackups(ctx, projectID, externalID, store)
	if err != nil {
		return ServerBackup{}, err
	}
	i := slices.IndexFunc(backups, func(b ServerBackup) bool { return b.ID == volid })
	if i < 0 {
		return ServerBackup{}, notFoundf("This server has no backup %s", volid)
	}
	return backups[i], nil
}

// DeleteServerBackup removes one archive of a pool VM.
func (s *Service) DeleteServerBackup(ctx context.Context, projectID, externalID, store, volid string) error {
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if _, err := s.ownBackup(ctx, projectID, externalID, store, volid); err != nil {
		return err
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if cfg == nil {
		return conflictf("The current configuration of server %s could not be read. Try again later", vm.Name)
	}
	if cfg.Str("lock") != "" {
		return conflictf("Server %s is busy with another operation. Try again in a moment", vm.Name)
	}
	// A token-visible restore may still read this archive without a config lock.
	// These current checks do not fence a task that starts after they finish.
	if running, err := s.C.RestoreRunning(ctx, vm.Node, vm.VMID); err != nil || running {
		if err != nil {
			return err
		}
		return conflictf("Server %s is being restored right now. Try again when it has finished", vm.Name)
	}
	return s.deleteArchive(ctx, vm.Node, store, volid)
}

func (s *Service) deleteArchive(ctx context.Context, node, store, volid string) error {
	if err := s.holderCheck(ctx); err != nil {
		return err
	}
	up, err := s.C.deleteTask(ctx, "/nodes/"+node+"/storage/"+url.PathEscape(store)+"/content/"+url.PathEscape(volid), nil)
	if err == nil {
		err = s.C.WaitTask(ctx, up)
	}
	return backupDenied(err, store)
}

// DeleteServerBackups removes every archive of a pool VM, as the last step before the VM goes: nothing brings an archive
// back, and PVE only lets the token delete one while the VM exists (see the note on top). So a locked VM, whose destroy
// PVE would refuse, keeps them. A VM already gone has nothing that can be resolved, so nothing to do here.
// Under WithServerIdentity only archives of the VM with that uuid go: the notes name project and provider, which a VM that
// had the number before shares. One that cannot be read ends it before the first delete.
func (s *Service) DeleteServerBackups(ctx context.Context, projectID, externalID, store string) error {
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil || vm == nil {
		return err
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if cfg.Str("lock") != "" {
		return conflictf("Server %s is busy with another operation. Try again in a moment", vm.Name)
	}
	// A running restore holds no lock on the config it has cut down, and may be reading one of these archives.
	if running, err := s.C.RestoreRunning(ctx, vm.Node, vm.VMID); err != nil || running {
		if err != nil {
			return err
		}
		return conflictf("Server %s is being restored right now. Try again when it has finished", vm.Name)
	}
	backups, err := s.ListServerBackups(ctx, projectID, externalID, store)
	if err != nil {
		return err
	}
	if id, ok := ctx.Value(serverIdentityKey{}).(string); ok {
		own := []ServerBackup{}
		for _, b := range backups {
			archive, err := s.C.BackupConfig(ctx, vm.Node, b.ID)
			if err != nil {
				return fmt.Errorf("read which VM the backup %s is of: %w", b.ID, backupDenied(err, store))
			}
			if id == "" || vmConfigUUID(archive) != id {
				slog.Warn("backup: an archive that is not proven to be of this server stays", "serviceId", s.ServiceID, "vmid", vm.VMID, "archive", b.ID)
				continue
			}
			own = append(own, b)
		}
		backups = own
	}
	for _, b := range backups {
		if err := s.deleteArchive(ctx, vm.Node, store, b.ID); err != nil {
			return err
		}
	}
	return nil
}

// RetireServer deletes a server for good. It lists the backups first: a
// store that cannot answer would refuse further on, with the server already stopped and its volumes on the holder, and now
// it refuses with nothing changed. When keeping volumes, verify their roles before removing protection. Then wait for
// pvesr to remove the replica: HA would restart the VM, and a replicated disk cannot leave it. Check the volume roles
// again before moving them; if one cannot move the server stays, and its data with it. Then a hard stop, which must work: the
// destroy refuses a running VM. Its backups next, since nothing brings one back, and they cannot wait for the destroy (see
// DeleteServerBackups). When keeping volumes, refuse the final destroy if a data disk remains in the VM config or the boot
// disk is no longer the original one. backupStore "" = the provider keeps no backups. It answers the volumes it kept, and that list
// counts with an error too: they are on the holder whether or not the server went (see KeepServerVolumes).
// ponytail: a tenant's backup or snapshot that takes the VM's lock between DeleteServerBackups' check and the destroy still
// leaves the server standing, stopped, with its backups gone, and a retried delete finishes it. A portal-side lock across
// the server's actions would close it, add one if that ever happens.
func (s *Service) RetireServer(ctx context.Context, projectID, externalID, backupStore string, keepVolumes bool) ([]KeptVolume, error) {
	return s.retireServer(ctx, projectID, externalID, backupStore, keepVolumes, false, nil)
}

// RetireServerWithoutBackupPurge completes a guarded delete after successful
// preflight under the server's admission. A pending operation is observed
// before prepare; losing the holder lease or leaving an unresolved intent
// suppresses finish even when the caller's VM admission is still live.
func (s *Service) RetireServerWithoutBackupPurge(ctx context.Context, projectID, externalID string, keepVolumes bool,
	prepare func(context.Context, []VMDisk) error, finish func(context.Context, []KeptVolume, []VMDisk) error) error {
	vmid, _ := strconv.Atoi(externalID)
	if b := boundTo(ctx, vmid); b == nil || !b.backupDeleteChecked || b.backupDeleteProject != projectID || !s.destroyRecorded(ctx) {
		return ErrBackupInventoryUnknown
	}
	if s.HolderOperations != nil {
		var release func()
		var err error
		ctx, release, err = s.beginHolders(ctx, projectID)
		if err != nil {
			return err
		}
		defer release()
	}
	vm, disks, err := s.guardedSourceDisks(ctx, projectID, externalID, keepVolumes)
	if err == nil && keepVolumes {
		err = s.refuseSnapshotted(ctx, vm, keepDiskRoles(disks))
	}
	if err != nil {
		return err
	}
	if err := prepare(ctx, disks); err != nil {
		return err
	}
	if keepVolumes {
		// Only this guarded invocation owns these marks. Never reconstruct a
		// selection on retry from holder slots or a previously settled task.
		ctx = context.WithValue(ctx, guardedRolesKey{}, newGuardedRoles(disks))
	}
	kept, retireErr := s.retireServer(ctx, projectID, externalID, "", keepVolumes, true, disks)
	if err := s.holderCheck(ctx); err != nil {
		return errors.Join(retireErr, err)
	}
	var remaining []VMDisk
	if retireErr != nil && keepVolumes && s.HolderOperations != nil && !errors.Is(retireErr, errGuardedRolesChanged) {
		// A stopped FAILED task can still have applied a move. No positive
		// source readback means no authority to clear an unmatched mark.
		_, remaining, _ = s.guardedSourceDisks(ctx, projectID, externalID, true)
		if err := s.holderCheck(ctx); err != nil {
			return errors.Join(retireErr, err)
		}
	}
	return errors.Join(retireErr, finish(ctx, kept, remaining))
}

// A request-local source manifest, reduced only after each proved move. It
// follows volume IDs rather than slot order (a detach changes the slot).
type guardedRolesKey struct{}
type guardedRoles map[string]bool // true = boot

var errGuardedRolesChanged = conflictf("Server disk roles changed or could not be verified. Reconcile the volumes and protection before continuing")

func newGuardedRoles(disks []VMDisk) guardedRoles {
	return keepDiskRoles(disks)
}

func (roles guardedRoles) check(cfg VMConfig) error {
	disks, err := keepServerDisks(cfg)
	if err != nil || len(cfg) == 0 || len(disks) != len(roles) || !maps.Equal(roles, newGuardedRoles(disks)) {
		return errGuardedRolesChanged
	}
	return nil
}

func (s *Service) guardedSourceDisks(ctx context.Context, projectID, externalID string, keepVolumes bool) (*ClusterResource, []VMDisk, error) {
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return nil, nil, err
	}
	if vm == nil {
		return nil, nil, ErrBackupInventoryUnknown
	}
	read := s.C.GetVMConfigCurrent
	if s.HolderOperations != nil {
		read = s.holderCurrentConfig
	}
	cfg, err := read(ctx, vm.Node, vm.VMID)
	if err != nil {
		return nil, nil, err
	}
	if err := sameVM(ctx, vm, cfg); err != nil {
		return nil, nil, err
	}
	var disks []VMDisk
	if keepVolumes {
		disks, err = verifiedKeepServerDisks(vm, cfg)
	} else {
		disks, err = guardedCascadeDisks(cfg)
	}
	return vm, disks, err
}

func (s *Service) retireServer(ctx context.Context, projectID, externalID, backupStore string, keepVolumes, guarded bool, prepared []VMDisk) ([]KeptVolume, error) {
	if s.HolderOperations != nil {
		var release func()
		var err error
		ctx, release, err = s.beginHolders(ctx, projectID)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	var expected map[string]bool
	if guarded {
		// The guarded preflight verified the source before marking. The
		// binding rechecks that manifest at protection removal and the mover.
		if keepVolumes {
			expected = keepDiskRoles(prepared)
		}
	} else if backupStore != "" || keepVolumes {
		vm, err := s.ResolveVM(ctx, projectID, externalID)
		if err != nil {
			return nil, err
		}
		if vm == nil && keepVolumes {
			// ResolveVM records absence in the operation's binding. Do not
			// turn an earlier proven VM into a success based on the same
			// filtered list. A fresh retry can confirm an initially absent VM.
			vmid, _ := strconv.Atoi(externalID) // ResolveVM already accepted this ID.
			if b := boundTo(ctx, vmid); b != nil && b.seen {
				return nil, conflictf("The server disappeared from the VM list while preparing to keep its volumes. Reload the page and try again")
			}
			// For a request that started without proof of a VM, require
			// two absent reads and refuse a VM that appears between them.
			vm, err = s.ResolveVM(ctx, projectID, externalID)
			if err != nil || vm == nil {
				return nil, err
			}
			return nil, conflictf("The server disappeared from the VM list while preparing to keep its volumes. Reload the page and try again")
		}
		if vm != nil && backupStore != "" { // an absent VM has no archive the token could reach
			rows, err := s.C.StorageContents(ctx, vm.Node, backupStore, "backup", vm.VMID)
			if err == nil && rows == nil {
				err = ErrBackupInventoryUnknown
			}
			if err != nil {
				return nil, fmt.Errorf("list the server's backups: %w", backupDenied(err, backupStore))
			}
		}
		if keepVolumes {
			cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
			if err == nil {
				err = sameVM(ctx, vm, cfg)
			}
			if err != nil {
				return nil, fmt.Errorf("keep the server's volumes: %w", err)
			}
			disks, err := verifiedKeepServerDisks(vm, cfg)
			if err != nil {
				return nil, fmt.Errorf("keep the server's volumes: %w", err)
			}
			expected = keepDiskRoles(disks)
			// Before the protection goes. keepServerVolumes asks again before its first write.
			if err := s.refuseSnapshotted(ctx, vm, expected); err != nil {
				return nil, fmt.Errorf("keep the server's volumes: %w", err)
			}
		}
	}
	if err := s.DisableProtectionAndWait(ctx, projectID, externalID); err != nil {
		return nil, fmt.Errorf("disable protection: %w", err)
	}
	var kept []KeptVolume
	if keepVolumes {
		var err error
		if kept, err = s.keepServerVolumes(ctx, projectID, externalID, expected); err != nil {
			return kept, fmt.Errorf("keep the server's volumes: %w", err)
		}
		if guarded {
			// Marking and moving read different configurations. A disk changing
			// role between them cannot silently disappear from the keep set.
			pending := make(map[string]bool)
			for _, d := range prepared {
				if !d.Boot {
					pending[d.VolID] = true
				}
			}
			for _, k := range kept {
				if !pending[k.VolID] {
					return kept, errGuardedRolesChanged
				}
				delete(pending, k.VolID)
			}
			if len(pending) != 0 {
				return kept, errGuardedRolesChanged
			}
		}
	}
	if backupStore != "" || guarded {
		if err := s.stopForDelete(ctx, projectID, externalID); err != nil {
			return kept, fmt.Errorf("stop the server: %w", err)
		}
	}
	if backupStore != "" && !guarded {
		if err := s.DeleteServerBackups(ctx, projectID, externalID, backupStore); err != nil {
			return kept, fmt.Errorf("delete the server's backups: %w", err)
		}
	}
	return kept, s.deleteServer(ctx, projectID, externalID, expected)
}

// stopForDelete hard-stops a VM and reports any failure. It reads the VM's own status: /cluster/resources lags a stop.
func (s *Service) stopForDelete(ctx context.Context, projectID, externalID string) error {
	if err := s.holderCheck(ctx); err != nil {
		return err
	}
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil || vm == nil {
		return err
	}
	st, err := s.C.GetVMStatus(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if st.Status == "stopped" {
		return nil
	}
	if holderFrom(ctx) != nil {
		return s.holderStop(ctx, projectID, vm)
	}
	up, err := s.C.StopVM(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	return s.C.WaitTask(ctx, up)
}

// DeleteProjectBackups removes every archive of the project the token can see, while its VMs still exist. Fail-closed
// like the rest of teardown: one that lists but cannot go stops it, and the error names it. So does a store that is active
// on no node (where it is not, its listing can be empty while the archives are there), and a VM in pool whose backups the
// token may not see.
func (s *Service) DeleteProjectBackups(ctx context.Context, projectID, pool, store string) error {
	if s.HolderOperations != nil {
		var release func()
		var err error
		ctx, release, err = s.beginHolders(ctx, projectID)
		if err != nil {
			return err
		}
		defer release()
	}
	nodes, err := s.C.AllNodes(ctx)
	if err != nil {
		return err
	}
	node := ""
	var unread error
	for _, n := range nodes {
		if n.Status != "online" {
			continue
		}
		stores, err := s.C.NodeStorages(ctx, n.Node)
		if err != nil {
			unread = errors.Join(unread, err)
		} else if slices.ContainsFunc(stores, func(st NodeStorage) bool { return st.Storage == store && st.Active == 1 }) {
			node = n.Node
			break
		}
	}
	if node == "" {
		return errors.Join(fmt.Errorf("pve teardown: storage %s is not active on any online node", store), unread)
	}
	info, err := s.holderPool(ctx, pool) // an answer without the members is no empty pool
	if err != nil && !IsNotFound(err) && !poolMissing(pool, err) {
		return fmt.Errorf("pve teardown: read pool %s: %w", pool, err)
	}
	if err == nil { // without the pool no VM is left whose backups could be hidden
		var vmids []int
		for _, m := range info.Members {
			if m.Type == "qemu" {
				vmids = append(vmids, m.VMID)
			}
		}
		if err := s.C.backupsVisible(ctx, store, vmids...); err != nil {
			return fmt.Errorf("pve teardown: storage %s: %w", store, err)
		}
	}
	rows, err := s.C.StorageContents(ctx, node, store, "backup", 0)
	if err != nil {
		return err
	}
	if rows == nil {
		return fmt.Errorf("pve teardown: storage %s: %w", store, ErrBackupInventoryUnknown)
	}
	for _, b := range s.ownedBackups(ctx, rows, projectID, nil) {
		if err := s.deleteArchive(ctx, node, store, b.ID); err != nil {
			return fmt.Errorf("pve teardown: backup %s: %w", b.ID, err)
		}
	}
	return nil
}
