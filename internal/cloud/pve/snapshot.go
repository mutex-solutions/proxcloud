package pve

// snapshot.go — the server snapshot product (S13), on PVE's own VM snapshots. Disk only (vmstate
// off keeps it storage-cheap; the guest agent freezes the filesystems while it runs). Storage decides
// what is honest to offer: a storage without snapshots refuses up front (capacity NFS by design),
// and ZFS rolls back to the newest snapshot only, so an older one is refused rather than attempted.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// ServerSnapshot is one snapshot as the API shows it.
type ServerSnapshot struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
	Latest      bool   `json:"latest"`
	State       string `json:"state,omitempty"` // SnapshotIncomplete, or "" for one to roll back to
}

// SnapshotIncomplete is a snapshot that Proxmox still makes or removes, or whose task was cut off: some disks may lack it.
const SnapshotIncomplete = "incomplete"

var snapshotNameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_-]{1,39}$`)

// ValidSnapshotName reports whether PVE accepts name, and it is not a replication snapshot's.
func ValidSnapshotName(name string) bool {
	return snapshotNameRe.MatchString(name) && !isPlatformSnapshot(name) && !strings.EqualFold(name, "pending")
}

func isPlatformSnapshot(name string) bool {
	return name == "current" || strings.HasPrefix(name, "__") || strings.HasPrefix(name, "vzdump")
}

// ListServerSnapshots lists a pool VM's snapshots, newest first, without PVE's "current" row and the
// replication machinery's.
func (s *Service) ListServerSnapshots(ctx context.Context, projectID, externalID string) ([]ServerSnapshot, error) {
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return nil, err
	}
	rows, err := s.C.ListSnapshots(ctx, vm.Node, vm.VMID)
	if err != nil {
		return nil, err
	}
	latest := ""
	for _, r := range rows {
		if r.Name == "current" {
			latest = r.Parent
		}
	}
	out := []ServerSnapshot{}
	for _, r := range rows {
		if isPlatformSnapshot(r.Name) {
			continue
		}
		state := ""
		if r.SnapState != "" {
			state = SnapshotIncomplete
		}
		out = append(out, ServerSnapshot{Name: r.Name, Description: r.Description, CreatedAt: r.SnapTime, Latest: r.Name == latest, State: state})
	}
	slices.SortFunc(out, func(a, b ServerSnapshot) int { return int(b.CreatedAt - a.CreatedAt) })
	return out, nil
}

const maxServerSnapshots = 32

// CreateServerSnapshot checks the space all attached disks could pin on each store.
// hold reserves the same provisioned GiB that StampSnapshots records for billing.
func (s *Service) CreateServerSnapshot(ctx context.Context, projectID, externalID, name, description string, caps map[string]StorageCapability, headroomPct float64, hold func(int) error) error {
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	need := map[string]int{}
	for _, d := range ParseDisks(cfg) {
		if strings.HasPrefix(d.Slot, "unused") {
			continue
		}
		if !caps[d.Storage].Snapshots {
			return conflictf("Disk %s of server %s is on storage %s, which has no snapshots. Move it to another volume type first", d.Slot, vm.Name, d.Storage)
		}
		if d.SizeGiB <= 0 {
			return conflictf("Cannot check the size of disk %s for a snapshot", d.Slot)
		}
		need[d.Storage] += d.SizeGiB
	}
	if len(need) == 0 {
		return conflictf("No attached disks found for a snapshot")
	}
	for store, size := range need {
		bytes, err := volumeTargetBytes(size)
		if err != nil || !StorageHasRoom(caps[store].Nodes[vm.Node], bytes, headroomPct) {
			return conflictf("Storage %s does not have room for a %d GiB snapshot with the required headroom", store, size)
		}
	}
	rows, err := s.C.ListSnapshots(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	rows, err = tenantSnapshots(rows)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Name == name {
			return conflictf("Server %s already has a snapshot named %s", vm.Name, name)
		}
	}
	if len(rows) >= maxServerSnapshots {
		return conflictf("Server %s has reached the limit of %d snapshots. Delete a snapshot first", vm.Name, maxServerSnapshots)
	}
	if err := hold(diskGbOf(cfg)); err != nil {
		return err
	}
	up, err := s.C.CreateSnapshot(ctx, vm.Node, vm.VMID, name, description)
	if err != nil {
		return err
	}
	return s.C.WaitTask(ctx, up)
}

// RollbackServerSnapshot returns a pool VM to a snapshot; a running VM comes back running. onlyLatest
// reports whether a storage rolls back to its newest snapshot only (ZFS). The guest's disk state after
// the snapshot is gone, so the caller confirms with the tenant first. A rollback brings back the snapshot's cores, memory
// and devices too (lab, PVE 9.2), so guard gets the VM's config and the snapshot's and can refuse. The network stays as it
// is now (networkChange): an address that the server gave back since can be another customer's.
func (s *Service) RollbackServerSnapshot(ctx context.Context, projectID, externalID, name string, onlyLatest func(storage string) bool, guard func(ctx context.Context, cur, target VMConfig) error) error {
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	snaps, err := s.ListServerSnapshots(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(snaps, func(x ServerSnapshot) bool { return x.Name == name })
	if idx < 0 {
		return notFoundf("Server %s has no snapshot named %s", vm.Name, name)
	}
	if snaps[idx].State == SnapshotIncomplete {
		return conflictf("Snapshot %s is not complete, so the server cannot go back to it. If it stays like this, delete it", name)
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err == nil {
		err = sameVM(ctx, vm, cfg)
	}
	if err != nil {
		return err
	}
	rememberGateway(vm, cfg)
	target, err := s.C.SnapshotConfig(ctx, vm.Node, vm.VMID, name)
	if err != nil {
		return err
	}
	if reason := mediaRestoreConflict(cfg, target); reason != "" {
		return conflictf("%s", reason)
	}
	if err := guard(ctx, cfg, target); err != nil {
		return err
	}
	if !snaps[idx].Latest {
		for _, d := range ParseDisks(cfg) {
			if !strings.HasPrefix(d.Slot, "unused") && onlyLatest(d.Storage) {
				return conflictf("Disk %s is on storage %s, which only rolls back to the newest snapshot. Delete the newer snapshots first", d.Slot, d.Storage)
			}
		}
	}
	// The firewall file is not part of a snapshot: the server's group rules stay as they are now.
	cards, was := networkChange(cfg, target)
	if vm.Status == "running" {
		if err := s.keepStartAgain(ctx, &cloud.StartAgain{VMUUID: vmConfigUUID(cfg), Cards: cards, SnapshotCards: was}); err != nil {
			return err
		}
	}
	up, err := s.C.RollbackSnapshot(ctx, vm.Node, vm.VMID, name)
	if err == nil {
		err = s.C.WaitTask(ctx, up)
	}
	if err != nil {
		return err
	}
	tagErr := s.keepProtectionTags(ctx, vm, cfg.Str("tags"))
	if err := s.setNetworkBack(ctx, vm, cards); err != nil {
		slog.Error("pve rollback: the network of the server is the snapshot's", "project", projectID, "vmid", vm.VMID, "err", err)
		if vm.Status == "running" { // the record of the start is there
			return conflictf("Server %s was rolled back, but its network could not be set back yet, so it is stopped. The portal tries again in a few minutes and then starts it", vm.Name)
		}
		return conflictf("Server %s was rolled back, but its network could not be set back. Before you start it, attach its public network again, or detach it if it had none", vm.Name)
	}
	s.speedBeforeStart(ctx, projectID, vm)
	if err := s.beforeMediaStart(ctx, projectID, vm, true); err != nil {
		return err
	}
	// Rollback leaves a snapshot without vmstate stopped.
	if vm.Status == "running" {
		if err := s.startAgain(ctx, vm); err != nil {
			return fmt.Errorf("pve rollback: restart: %w", err)
		}
	}
	if tagErr != nil {
		return fmt.Errorf("pve rollback: protection tags: %w", tagErr)
	}
	return nil
}

var networkKeyRe = regexp.MustCompile(`^(net|ipconfig)\d+$`)

// networkChange says what a rollback from cur to target changes of the server's network: its cards, their addresses and
// the platform's seed CD, which tells them to the guest. now has the values of cur and was those of target, "" = not there.
func networkChange(cur, target VMConfig) (now, was map[string]string) {
	now, was = map[string]string{}, map[string]string{}
	note := func(key string) {
		if a, b := cur.Str(key), target.Str(key); a != b {
			now[key], was[key] = a, b
		}
	}
	for _, cfg := range []VMConfig{cur, target} {
		for key := range cfg {
			if networkKeyRe.MatchString(key) {
				note(key)
			}
		}
	}
	// Proxmox makes its own cloud-init drive anew at each start, and a slot with anything else in it is not touched.
	if slot, seed := seedMediaOf(cur); seed != "" {
		if old, was := seedMediaOf(target); old == slot && was != "" || target.Str(slot) == "" {
			note(slot)
		}
	}
	return now, was
}

// setNetworkBack writes the values that networkChange answered for the config before a rollback.
func (s *Service) setNetworkBack(ctx context.Context, vm *ClusterResource, now map[string]string) error {
	if len(now) == 0 {
		return nil
	}
	params, drop := map[string]string{}, []string(nil)
	for key, value := range now {
		if value == "" {
			drop = append(drop, key)
		} else {
			params[key] = value
		}
	}
	for attempt := 1; ; attempt++ {
		up, err := s.C.SetVMConfig(ctx, vm.Node, vm.VMID, params, drop...)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		// Right after a rollback the config lock can still be held (DeleteServerSnapshot).
		if err == nil || ctx.Err() != nil || attempt == snapshotLockAttempts || !strings.Contains(err.Error(), "can't lock file") {
			return err
		}
	}
}

// DeleteServerSnapshot removes a snapshot of a pool VM.
func (s *Service) DeleteServerSnapshot(ctx context.Context, projectID, externalID, name string) error {
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return err
	}
	if isPlatformSnapshot(name) {
		return conflictf("Snapshot %s belongs to the platform", name)
	}
	// A missing name needs no delete task. Keep the listed creation time to detect a replacement
	// of the same name before retrying after a lock timeout.
	target, err := s.snapshotForDelete(ctx, vm, name)
	if err != nil {
		return err
	}
	if target == nil {
		return notFoundf("Server %s has no snapshot named %s", vm.Name, name)
	}
	// PVE waits 10 s for the VM's config lock and then fails the task with "can't lock file ... got timeout", before
	// it changed anything. Right after a rollback the lock is still held for longer than that (production, PVE 9:
	// the delete asked 4 s after the rollback and its restart were done failed that way), so ask again: with PVE's own
	// wait that is up to 30 s for the lock.
	for attempt := 1; ; attempt++ {
		force, err := s.snapshotCutOff(ctx, vm, target)
		if err != nil {
			return err
		}
		if force {
			slog.Warn("pve snapshot: removing a snapshot that was cut off; a part of it may stay on the storage", "project", projectID, "vmid", vm.VMID, "node", vm.Node, "snapshot", name, "state", target.SnapState)
		}
		up, err := s.C.DeleteSnapshot(ctx, vm.Node, vm.VMID, name, force)
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		if err == nil || ctx.Err() != nil || IsUnauthorized(err) || IsForbidden(err) {
			return err
		}
		var tf *TaskFailedError
		if errors.As(err, &tf) && snapshotWaitsForReplication(tf.ExitStatus) {
			// A job that is being removed makes no next copy, and a migration or a rollback holds the same lock.
			jobs, jerr := s.C.ListReplicationJobs(ctx)
			if jerr == nil && slices.ContainsFunc(jobs, func(j ReplicationJob) bool { return j.Guest == vm.VMID && j.RemoveJob == "" }) {
				return conflictf("Snapshot %s cannot be deleted until the server's next copy to the second node is done. See Protection for its state", name)
			}
			return conflictf("The server is busy with another operation. Try again in a moment")
		}
		// Another delete can finish after the first list, either before the provider accepts this
		// request or while its task runs. Only a readable list proves that the snapshot is gone.
		current, readErr := s.snapshotForDelete(ctx, vm, name)
		if readErr == nil && current == nil {
			return notFoundf("Server %s has no snapshot named %s", vm.Name, name)
		}
		if readErr == nil && current.SnapTime != target.SnapTime {
			return conflictf("Snapshot %s was replaced. Refresh the server's snapshots before trying again", name)
		}
		if snapshotDeleteInProgress(err) {
			return conflictf("A snapshot delete is already running. Try again in a moment")
		}
		if readErr != nil || attempt == snapshotLockAttempts || target.SnapTime <= 0 || !strings.Contains(err.Error(), "can't lock file") {
			return err
		}
	}
}

// snapshotCutOff reports that the task which made or removed snap is gone and left it halfway: Proxmox would fail every
// delete on the first disk that lacks it, unless it is forced. A task at work has the VM's lock, so there must be none, and no
// task either. Until then it refuses, since a delete without force is known to fail.
func (s *Service) snapshotCutOff(ctx context.Context, vm *ClusterResource, snap *Snapshot) (bool, error) {
	if snap.SnapState == "" {
		return false, nil
	}
	busy, err := s.C.TaskRunning(ctx, vm.Node, vm.VMID, "")
	if err != nil {
		return false, err
	}
	if !busy {
		now, err := s.snapshotForDelete(ctx, vm, snap.Name)
		if err != nil {
			return false, err
		}
		if now == nil {
			return false, notFoundf("Server %s has no snapshot named %s", vm.Name, snap.Name)
		}
		if now.SnapTime != snap.SnapTime {
			return false, conflictf("Snapshot %s was replaced. Refresh the server's snapshots before trying again", snap.Name)
		}
		if now.SnapState == "" { // it was finished meanwhile
			return false, nil
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
		if err != nil {
			return false, err
		}
		busy = len(cfg) == 0 || cfg.Str("lock") != ""
	}
	if busy {
		return false, conflictf("The server is busy with another operation. Try again in a moment")
	}
	return true, nil
}

func snapshotDeleteInProgress(err error) bool {
	const busy = "VM is locked (snapshot-delete)"
	var task *TaskFailedError
	var api *APIError
	return (errors.As(err, &task) && task.ExitStatus == busy) ||
		(errors.As(err, &api) && api.Message == busy)
}

// snapshotForDelete distinguishes an absent snapshot from an unreadable list.
func (s *Service) snapshotForDelete(ctx context.Context, vm *ClusterResource, name string) (*Snapshot, error) {
	rows, err := s.C.ListSnapshots(ctx, vm.Node, vm.VMID)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("snapshot inventory unknown")
	}
	var found *Snapshot
	for i := range rows {
		if rows[i].Name == "" || (rows[i].Name == name && found != nil) {
			return nil, errors.New("snapshot inventory has an invalid name")
		}
		if rows[i].Name == name {
			found = &rows[i]
		}
	}
	return found, nil
}

// snapshotLockAttempts is how often a snapshot delete asks for a VM's config lock before it reports the VM busy.
const snapshotLockAttempts = 3

// snapshotWaitsForReplication reports PVE's two refusals of a snapshot delete, both before it changed anything: the VM's
// replication job has not run yet (or not since a rollback that removed its replication snapshot), or it runs now.
func snapshotWaitsForReplication(exitStatus string) bool {
	return strings.Contains(exitStatus, "run replication first") ||
		strings.Contains(exitStatus, "Failed to obtain guest migration lock")
}

// StampSnapshots adds a VM's tenant snapshots to its row for billing, each with its own start time so a new one
// is not charged back to when the VM was created. PVE reports no per-snapshot usage on any storage (a volume's
// "used" excludes its snapshots), so the metered size is the VM's provisioned disks.
// ponytail: provisioned GiB per snapshot is a proxy for the blocks each one pins; real usage needs a node-side read
// (zfs list -t snapshot, rbd du), add it if the price is ever to follow the actual delta.
// Best effort: a failed read answers false and leaves data as it is. Without them they end on the bill, so data comes with
// what the row had (cloud.CopyServerAddons).
func (s *Service) StampSnapshots(ctx context.Context, r ClusterResource, data map[string]any) bool {
	srv, ok := data["server"].(map[string]any)
	if !ok {
		return false
	}
	rows, err := s.C.ListSnapshots(ctx, r.Node, r.VMID)
	if err != nil {
		return false
	}
	items, err := snapshotItems(rows)
	if err != nil {
		return false
	}
	if len(items) == 0 {
		delete(srv, "snapshots")
		return true
	}
	cfg, err := s.C.GetVMConfig(ctx, r.Node, r.VMID)
	if err != nil || cfg == nil {
		return false
	}
	srv["snapshots"] = map[string]any{"items": items, "diskGb": diskGbOf(cfg)}
	return true
}

// CountSnapshots is how many tenant snapshots of a pool VM count now (snapshotItems).
func (s *Service) CountSnapshots(ctx context.Context, projectID, externalID string) (int, error) {
	vm, err := s.resolveOwned(ctx, projectID, externalID)
	if err != nil {
		return 0, err
	}
	rows, err := s.C.ListSnapshots(ctx, vm.Node, vm.VMID)
	if err != nil {
		return 0, err
	}
	items, err := snapshotItems(rows)
	return len(items), err
}

// RollbackDiskGb is how much larger a rollback from cur to target makes each snapshot of the server count (StampSnapshots):
// it attaches the disks again that were detached since. Negative when it gets smaller.
func RollbackDiskGb(cur, target VMConfig) int { return diskGbOf(target) - diskGbOf(cur) }

// tenantSnapshots filters in place. Only accept an inventory that can also be metered:
// a snapshot's name and start time identify it on the bill.
func tenantSnapshots(rows []Snapshot) ([]Snapshot, error) {
	if rows == nil {
		return nil, errors.New("snapshot inventory unknown")
	}
	seen := map[string]bool{}
	for _, row := range rows {
		if row.Name == "" || seen[row.Name] || !isPlatformSnapshot(row.Name) && row.SnapTime <= 0 {
			return nil, errors.New("snapshot identity/time malformed")
		}
		seen[row.Name] = true
	}
	return slices.DeleteFunc(rows, func(r Snapshot) bool { return isPlatformSnapshot(r.Name) }), nil
}

// snapshotItems returns the tenant's snapshots in a stable order for the server row: what is billed and counts in the
// quota. One that is not complete is no restore point and is left out.
func snapshotItems(rows []Snapshot) ([]any, error) {
	rows, err := tenantSnapshots(rows)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(a, b Snapshot) int { return strings.Compare(a.Name, b.Name) })
	items := make([]any, 0, len(rows))
	for _, row := range rows {
		if row.SnapState != "" {
			continue
		}
		items = append(items, map[string]any{"name": row.Name, "createdAt": time.Unix(row.SnapTime, 0).UTC().Format(time.RFC3339)})
	}
	return items, nil
}

func (s *Service) resolveOwned(ctx context.Context, projectID, externalID string) (*ClusterResource, error) {
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil {
		return nil, err
	}
	if vm == nil {
		return nil, fmt.Errorf("pve: vm %s not found", externalID)
	}
	return vm, nil
}
