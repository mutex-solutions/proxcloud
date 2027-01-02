package pve

// building.go — a server that is still being built, and what is left of one whose create never finished.
//
// CreateServer is minutes of steps: clone, configure, grow the disk, firewall, seed, start. A process that dies in the
// middle (a rollout, an OOM kill) leaves the VM where it was: a clone with the template's NIC and no firewall, or one
// whose address has no row. The sync used to take any named VM of the project pool for a server, so the leftover
// became a billable server its project could start. (A tenant's create now runs as a durable job, whose next run
// removes or takes what a stopped run left: RemoveBuild, ResumedServer. The rules here stay for every create.)
//
// A clone is therefore made under a build name, "pc-build-<unix>-<nonce>", and gets the name the tenant chose in the
// create's last config write before the start. The clone call itself sets the name, so no moment exists in which the
// clone is in the pool without it, and /cluster/resources shows it: the sync and the sweep need no config read to
// know. (The clone call takes no tags, and a clone copies its source's, so a tag could not say it for the first
// minutes.) While a VM has a build name it is nobody's server: the sync lists no SERVER or VOLUME row for it,
// ResolveVM refuses it, and RemoveStaleBuilds destroys it once it is older than any create can be. The name also says
// whose it is and how old: the nonce tells this create's clone from a VM that took the same vmid, the time needs no
// clock of PVE's. /cluster/resources keeps the build name for seconds after the rename (PVE refreshes it with its
// status broadcast), so ResolveVM goes by the name the node reports, and by the list's only when the node cannot be
// asked or gives no name.
//
// CreateImage and a rebuild's donor use the same idea under imageBuildPrefix. A donor's name carries its time as well
// ("pc-img-build-rebuild-<unix>-<server>"), so RemoveStaleBuilds also takes a donor a rebuild could not destroy. So does
// the VM of an image import ("pc-img-build-import-<unix>-<nonce>"), which becomes the template before it is renamed.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

// buildNamePrefix starts the name of a clone whose create has not finished.
const buildNamePrefix = cloud.BuildNamePrefix

var buildNameRe = regexp.MustCompile(`^pc-build-([0-9]{9,12})-[0-9a-f]{12}$`)

// rebuildDonorRe is the disk donor of a rebuild by a release before v0.20.0, which the stale sweep still takes.
var rebuildDonorRe = regexp.MustCompile(`^pc-img-build-rebuild-([0-9]{9,12})-.`)

// importBuildRe is the VM of an image import that has not ended (newImportBuildName).
var importBuildRe = regexp.MustCompile(`^pc-img-build-import-([0-9]{9,12})-[0-9a-z]+$`)

func newImportBuildName(now time.Time) string {
	return imageBuildPrefix + "import-" + strconv.FormatInt(now.Unix(), 10) + "-" + importSuffix()
}

// ErrBuilding is ResolveVM refusing a VM whose create has not finished. It wraps ErrNotInProject: it is nobody's
// server yet. The API tells the two apart, and answers this one as "still being created, try again".
var ErrBuilding = fmt.Errorf("%w: its create has not finished", ErrNotInProject)

// buildingGrace is the age past which a VM with a build name is a leftover: no create runs longer than
// createTimeout, and its rollback takes opTimeout at most. The rest covers the difference between two pods' clocks.
var buildingGrace = createTimeout + opTimeout + 5*time.Minute

// importGrace is buildingGrace for the VM of an image import.
const importGrace = ImportTimeout + opTimeout + 5*time.Minute

// BuildingGrace is how old an unfinished server gets before the sync removes it.
func BuildingGrace() time.Duration { return buildingGrace }

// NewBuildName is the name of a clone made now: the build name of a create's attempt.
func NewBuildName() string { return newBuildName(nowUTC()) }

func newBuildName(now time.Time) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return buildNamePrefix + strconv.FormatInt(now.Unix(), 10) + "-" + hex.EncodeToString(b[:])
}

// ErrBuildBusy: the clone a stopped create left is locked (PVE goes on with a clone task whatever became of the API
// process that started it) or its node is down. It can be removed once that is over.
var ErrBuildBusy = errors.New("pve: the unfinished server is locked or its node is down")

// errBuildHostDown is ErrBuildBusy for a clone that is in its pool, on a node that is down.
var errBuildHostDown = fmt.Errorf("%w (its node is down)", ErrBuildBusy)

// ErrBuildUnproven: the vmid holds a server of the create's name, and nothing on record says whether it is the
// create's or another one's.
var ErrBuildUnproven = errors.New("pve: the vmid holds a server of this name that is not proven to be this create's")

// RemoveBuild destroys the clone a create left under buildName in the project's pool, when the create stopped before
// it named the server, and answers its vmid (0: there is none). The name is what proves the clone is this create's:
// vmid, the clone's number if the create recorded it, only finds a VM that /cluster/resources lists without a name yet.
// Under WithServerIdentity a VM with another uuid is not the clone, whatever its name.
func (s *Service) RemoveBuild(ctx context.Context, projectID, buildName string, vmid int) (int, error) {
	return s.RemoveBuildInPool(ctx, s.PoolFor(projectID), buildName, vmid)
}

// RemoveBuildInPool is RemoveBuild for a build cloned into an explicit pool.
func (s *Service) RemoveBuildInPool(ctx context.Context, pool, buildName string, vmid int) (int, error) {
	if pool == "" {
		return 0, errors.New("pve: no pool for the unfinished build")
	}
	if buildName == "" {
		return 0, errors.New("pve: no name for the unfinished build")
	}
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return 0, err
	}
	for _, r := range rows {
		if r.Type != "qemu" || r.Pool != pool || r.Template == 1 || !(r.Name == buildName || (r.Name == "" && r.VMID == vmid)) {
			continue
		}
		if r.NodeDown {
			return r.VMID, errBuildHostDown
		}
		if r.Lock != "" {
			return r.VMID, ErrBuildBusy
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, r.Node, r.VMID) // a uuid that waits for the next start is not the VM's
		if err != nil {
			return r.VMID, err
		}
		if cfg.Str("name") != buildName {
			continue
		}
		if cfg.Str("lock") != "" {
			return r.VMID, ErrBuildBusy
		}
		uuid := vmConfigUUID(cfg)
		if want, ok := ctx.Value(serverIdentityKey{}).(string); ok && uuid != want {
			continue
		}
		if err := s.undoBuild(ctx, r.Node, r.VMID, buildName, uuid, nil); err != nil {
			return r.VMID, err
		}
		slog.Warn("pve: removed the clone of a create that stopped", "vmid", r.VMID, "name", buildName, "node", r.Node, "pool", pool)
		return r.VMID, nil
	}
	return 0, nil
}

// RemoveStoppedClone is RemoveBuild for a create that stopped before it knew its clone whole: task is the clone's ("" = not
// recorded). PVE puts a clone into its pool, and so in the token's sight, only at the end of the task. Until then
// RemoveBuild finds nothing, and the answer here is ErrBuildBusy. A clone that was cut off, by a crash of its node for
// example, never gets there, and only root can remove it: it is named to the operator and not waited for.
func (s *Service) RemoveStoppedClone(ctx context.Context, projectID, buildName string, vmid int, task UPID) (int, error) {
	cut := false    // the task ended without a whole clone
	if task != "" { // asked first: a clone that ends after the look at the pool would be missed
		st, err := s.C.TaskStatus(ctx, task)
		switch {
		case noSuchTask(err):
			cut = true
		case IsNodeUnreachable(err):
			return vmid, ErrBuildBusy
		case err != nil:
			return vmid, err
		case st.Status != "stopped":
			return vmid, ErrBuildBusy
		default:
			// One that found its number taken made nothing: the VM there is another create's, maybe still a clone at work.
			cut = !TaskOK(st.ExitStatus) && !vmidTaken(&TaskFailedError{UPID: task, ExitStatus: st.ExitStatus}, vmid)
		}
	}
	removed, err := s.RemoveBuild(ctx, projectID, buildName, vmid)
	if err != nil || removed != 0 || !cut {
		return removed, err
	}
	if free, err := s.C.VMIDFree(ctx, vmid); err != nil || free {
		return 0, err
	}
	cfg, err := s.C.GetVMConfigCurrent(ctx, task.Node(), vmid)
	// No name: cut off before its first disk. Any other VM that is seen has taken the number since.
	if IsForbidden(err) || err == nil && cfg.Str("lock") == "clone" && (cfg.Str("name") == "" || cfg.Str("name") == buildName) {
		reportLeftClone(task.Node(), vmid, buildName)
	}
	return 0, nil
}

// RemoveLBCreateSlot settles a recorded appliance without touching a different VM that reused its ID.
// On a dead job it may also remove a fully configured appliance that was never attached to the balancer.
//
// The uuid is recorded once the clone has ended, and nothing is allocated under the number before that. So without one a
// node that does not answer is not waited for: it can be away for good. A clone that is in the pool, or comes into it
// later, has its build name, and RemoveStaleBuilds takes it. One that was cut off is the operator's.
func (s *Service) RemoveLBCreateSlot(ctx context.Context, req CreateServerReq, buildName string, vmid int, uuid string, dead bool) error {
	err := s.removeLBCreateSlot(ctx, req, buildName, vmid, uuid, dead)
	switch {
	case uuid != "":
		return err
	case IsNodeUnreachable(err):
		reportLeftClone(req.TemplateNode, vmid, buildName)
		return nil
	case errors.Is(err, errBuildHostDown):
		return nil
	}
	return err
}

func (s *Service) removeLBCreateSlot(ctx context.Context, req CreateServerReq, buildName string, vmid int, uuid string, dead bool) error {
	if req.LoadBalancerID == "" {
		return ErrBuildUnproven
	}
	ctx = context.WithValue(ctx, applianceBuildKey{}, true) // the undo ends with the balancer's lease
	build := ctx
	if uuid != "" {
		build = WithServerIdentity(ctx, uuid)
	}
	removed, err := s.RemoveBuild(build, req.ProjectID, buildName, vmid)
	if err != nil || vmid == 0 || removed == vmid {
		return err
	}
	free, err := s.C.VMIDFree(ctx, vmid)
	if err != nil || free {
		return err
	}
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.VMID != vmid || r.NodeDown {
			continue
		}
		if r.Type != "qemu" { // a container took the number: our clone is gone
			return nil
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, r.Node, vmid)
		if err != nil {
			return err
		}
		name, liveUUID := cfg.Str("name"), vmConfigUUID(cfg)
		if uuid != "" && liveUUID != "" && liveUUID != uuid { // another VM, whatever its name
			return nil
		}
		if name == "" || name == buildName {
			break
		}
		tagged := LBOfTags(cfg.Str("tags")) == req.LoadBalancerID
		// Before the UUID checkpoint our clone cannot have been renamed. After it,
		// a missing tag alone is not proof that a still-live UUID lost its addresses.
		if uuid == "" && !tagged {
			return nil
		}
		if dead && tagged && uuid != "" && liveUUID == uuid && name == req.Name && r.Pool == s.PoolFor(req.ProjectID) && r.Template != 1 && r.Lock == "" && cfg.Str("lock") == "" {
			return s.undoBuild(ctx, r.Node, vmid, buildName, uuid, nil)
		}
		break
	}
	if uuid == "" {
		// A clone that was cut off holds nothing of the balancer, and no wait would end it.
		cut, err := s.C.interruptedClone(ctx, req.TemplateNode, req.TemplateVMID, vmid, buildName)
		if err != nil {
			return errors.Join(ErrBuildBusy, err)
		}
		if cut {
			reportLeftClone(req.TemplateNode, vmid, buildName)
			return nil
		}
	}
	return ErrBuildBusy
}

// IsBuildName reports the name of a server whose create has not finished. No tenant's server may carry one: the
// platform refuses it at create and rename.
func IsBuildName(name string) bool { return buildNameRe.MatchString(name) }

// ReservedName reports a name no tenant may give a server or an image. A build name; a name under imageBuildPrefix,
// which the sync and the sampler take for no server and RemoveStaleBuilds destroys when it looks like an old donor's;
// and an image name that would make its VM (imageBuildPrefix + name, while it is made) look like a donor's.
func ReservedName(name string) bool {
	return IsBuildName(name) || strings.HasPrefix(name, imageBuildPrefix) || rebuildDonorRe.MatchString(imageBuildPrefix+name)
}

// buildingSince is when the create that made the build name began.
func buildingSince(name string) (time.Time, bool) { return nameSince(buildNameRe, name) }

// donorSince is when the rebuild that made the donor name began.
func donorSince(name string) (time.Time, bool) { return nameSince(rebuildDonorRe, name) }

func nameSince(re *regexp.Regexp, name string) (time.Time, bool) {
	m := re.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(m[1], 10, 64)
	return time.Unix(sec, 0), err == nil && sec > 0
}

// SkippedVM is a VM of the project pool the sync lists no row for.
type SkippedVM struct {
	VMID   int
	Name   string
	Node   string
	Reason string // SkipBuilding or SkipUnmanaged
}

const (
	// SkipBuilding: the create has not finished (or never will: RemoveStaleBuilds).
	SkipBuilding = "building"
	// SkipUnmanaged: the VM has no TagManaged and the portal holds no row for it. The portal tags every VM it makes,
	// so this is a VM someone put into the pool. An operator who wants it billed adds the tag.
	SkipUnmanaged = "unmanaged"
)

// skipVM decides whether the sync lists r. known is the set of vmids the portal already holds a SERVER row for (nil =
// not known, and then only the build name decides): a VM with a row is never dropped for a missing tag, so no server
// made before this rule, restored from an old backup or retagged by hand loses its row.
func skipVM(r ClusterResource, known map[string]bool) string {
	if IsBuildName(r.Name) {
		return SkipBuilding
	}
	if known != nil && !hasTag(r.Tags, TagManaged) && !isHolder(r.Tags) && !known[strconv.Itoa(r.VMID)] {
		return SkipUnmanaged
	}
	return ""
}

// undoClone is undoBuild for a clone whose task failed or was lost track of. The clone may still run: a destroy
// under it would be refused (the VM is locked) or would race the copy, so the task is stopped and waited for first,
// and while it is not known to have stopped the VM is left (VMLeftError; its name makes it RemoveStaleBuilds's). The
// vmid proves nothing by itself: a clone refused because another create took the number names that create's VM. Only
// a VM that carries this create's own build name is destroyed. A task that ended because the vmid was taken made nothing,
// also when the create's clock ended before the create read that.
func (s *Service) undoClone(ctx context.Context, vmid int, up UPID, buildName string, cause error) error {
	create := ctx
	ctx, cancel := buildCleanup(ctx)
	defer cancel()
	if !s.C.TaskStopped(ctx, up, 3*time.Second) {
		if err := s.C.StopTask(ctx, up); err != nil {
			slog.Warn("pve create: stop a clone that was lost track of", "vmid", vmid, "task", string(up), "err", err)
		}
		if !s.C.TaskStopped(ctx, up, lostTaskWait) {
			reportLeftClone(up.Node(), vmid, buildName)
			return &VMLeftError{VMID: vmid, Err: cause}
		}
	}
	if st, err := s.C.TaskStatus(ctx, up); err == nil {
		if ended := (&TaskFailedError{UPID: up, ExitStatus: st.ExitStatus}); vmidTaken(ended, vmid) {
			return fmt.Errorf("%w; %w", cause, ended)
		}
	}
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return &VMLeftError{VMID: vmid, Err: cause}
	}
	for _, r := range rows {
		if r.Type != "qemu" || r.VMID != vmid {
			continue
		}
		if r.Name != "" && r.Name != buildName {
			return cause // another create's VM holds the number: nothing of this create is left
		}
		return s.undoBuild(create, r.Node, vmid, buildName, "", cause) // the list lags a create by seconds: the config knows
	}
	// A failed clone removes what it made, but not one that its node's crash cut off.
	if free, err := s.C.VMIDFree(ctx, vmid); err == nil && !free {
		reportLeftClone(up.Node(), vmid, buildName)
	}
	return cause
}

// RemoveStaleBuilds destroys the VMs of the project's pool whose create never finished: under a build name,
// unlocked, and older than buildingGrace. It calls removed once the build is gone, with its vmid, config UUID (if
// known), and the time the destroy began. The caller frees the build's address and policy record before the sweep
// goes on: a new create may already have the freed vmid, so only older state from the build can be cleared. Every
// doubt leaves the VM for the next sync: a lock, a node that is down, a config that cannot be read or no longer has
// the name (a create that finished meanwhile). A rebuild's donor left as old goes the same way; it held no address,
// so removed is not called for it, and so does the VM or template of an image import that was cut. A lock that outlives
// the grace is logged (a task that died can leave one, and only an operator can clear it).
func (s *Service) RemoveStaleBuilds(ctx context.Context, projectID string, removed func(vmid int, vmUUID string, destroyBegan time.Time)) error {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	pool := s.PoolFor(projectID)
	var problems []error
	for _, r := range rows {
		if r.Type != "qemu" || r.Pool != pool || r.NodeDown {
			continue
		}
		since, ok := buildingSince(r.Name)
		donor, imported, grace := !ok, false, buildingGrace
		if donor {
			since, ok = donorSince(r.Name)
		}
		if !ok {
			since, ok = nameSince(importBuildRe, r.Name)
			imported, grace = ok, importGrace
		}
		if !ok && r.Template != 1 && oldImportVM(r.Name) {
			slog.Warn("pve: the VM of an image build of an earlier release is left in the project's pool; if no image import runs in the project, remove it (qm destroy <vmid>)",
				"vmid", r.VMID, "name", r.Name, "node", r.Node, "pool", pool)
		}
		if !ok || r.Template == 1 && !imported || time.Since(since) < grace {
			continue
		}
		if r.Lock != "" {
			slog.Warn("pve: an unfinished build is still locked past its grace and is left; clear the lock (qm unlock) if no task is at work on it",
				"vmid", r.VMID, "name", r.Name, "node", r.Node, "pool", pool, "lock", r.Lock, "since", since.UTC())
			continue
		}
		cfg, err := s.C.GetVMConfigCurrent(ctx, r.Node, r.VMID) // as undoBuild reads it
		if err != nil || cfg.Str("name") != r.Name || cfg.Str("lock") != "" || cfg.Int("template") == 1 && !imported {
			continue
		}
		var left *VMLeftError
		began := time.Now()
		vmUUID := vmConfigUUID(cfg)
		if err := s.undoBuild(ctx, r.Node, r.VMID, r.Name, vmUUID, nil); errors.As(err, &left) {
			problems = append(problems, fmt.Errorf("pve: remove unfinished build %d: not confirmed destroyed", r.VMID))
			continue
		}
		if imported {
			slog.Warn("pve: removed the VM of an image import that never finished", "vmid", r.VMID, "name", r.Name, "node", r.Node, "pool", pool, "since", since.UTC())
			continue
		}
		if donor {
			slog.Warn("pve: removed the disk donor of a rebuild that was left behind", "vmid", r.VMID, "name", r.Name, "node", r.Node, "pool", pool, "since", since.UTC())
			continue
		}
		slog.Warn("pve: removed a server whose create never finished", "vmid", r.VMID, "name", r.Name, "node", r.Node, "pool", pool, "since", since.UTC())
		if removed != nil {
			removed(r.VMID, vmUUID, began)
		}
		if s.Media != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			err := s.Media.BuildGone(cleanup, s.ServiceID, projectID, r.Name)
			cancel()
			if err != nil {
				problems = append(problems, fmt.Errorf("pve: release installation media of removed build %s: %w", r.Name, err))
			}
		}
	}
	if s.Media != nil {
		problems = append(problems, s.releaseLostBuilds(ctx, projectID, rows), s.ReleaseRetiredServers(ctx, projectID))
	}
	return errors.Join(problems...)
}

// oldImportVM reports a name that a release before v0.20.0 gave the VM of an image build. It says no time, so the sweep
// cannot tell it from one still at work. The jobs of today (image_job.go, rebuild_job.go) remove their own.
func oldImportVM(name string) bool {
	rest, ok := strings.CutPrefix(name, imageBuildPrefix)
	return ok && !strings.HasPrefix(rest, "job-") && !strings.HasPrefix(rest, "rjob-")
}

// releaseLostBuilds frees the installation media of builds that are gone but were not released with their destroy (the
// process stopped, the database failed, or PVE finished the destroy after it was given up on). Past the grace, no VM of
// vms may have the build's name or its server's tag, and no guest may refer to the file of a project's disc. Servers of
// other projects may have a disc of the catalog: its removal checks the guests itself.
func (s *Service) releaseLostBuilds(ctx context.Context, projectID string, vms []ClusterResource) error {
	discs, err := s.Media.BuildDiscs(ctx, s.ServiceID, projectID)
	if err != nil {
		return fmt.Errorf("pve: read the installation media of unfinished builds: %w", err)
	}
	var problems []error
	for _, d := range discs {
		for _, b := range d.BuildClaims {
			since, ok := buildingSince(b.Name)
			if !ok || b.ProjectID != projectID || d.Volume == "" || time.Since(since) < buildingGrace ||
				slices.ContainsFunc(vms, func(r ClusterResource) bool { return r.Name == b.Name || MediaServerID(r.Tags) == b.ServerID }) {
				continue
			}
			var err error
			if d.ProjectID != "" {
				err = s.MediaUnreferenced(ctx, d.ProjectID, path.Base(d.Volume))
			}
			if err == nil {
				err = s.Media.BuildGone(ctx, s.ServiceID, projectID, b.Name)
			}
			if err != nil {
				problems = append(problems, fmt.Errorf("pve: release installation media of lost build %s: %w", b.Name, err))
			}
		}
	}
	return errors.Join(problems...)
}

// ReleaseRetiredServers frees the discs of the project's servers that are gone but were not released with their destroy: a
// disc attached after the build, which has no claim that releaseLostBuilds knows. The server's row must be archived. Each
// disc is judged alone: one that cannot be freed yet holds back no other. The last claim of a project's disc goes only once
// no guest refers to the file. A disc that others claim too, or one of the catalog, stays in use without this server: its
// removal needs every claim gone and checks the guests itself. The disc of a build within its grace waits: its clone may
// still appear.
func (s *Service) ReleaseRetiredServers(ctx context.Context, projectID string) error {
	held, err := s.Media.RetiredClaims(ctx, s.ServiceID, projectID)
	if err != nil {
		return fmt.Errorf("pve: read the media of deleted servers: %w", err)
	}
	var problems []error
	for server, discs := range held {
		var keep []string
		for _, d := range discs {
			if slices.ContainsFunc(d.BuildClaims, func(b media.BuildClaim) bool {
				since, ok := buildingSince(b.Name)
				return b.ServerID == server && (!ok || time.Since(since) < buildingGrace)
			}) {
				keep = append(keep, d.ID)
				continue
			}
			if d.ProjectID == "" || slices.ContainsFunc(d.UsedBy, func(other string) bool { return held[other] == nil }) {
				continue
			}
			err := errors.New("the disc has no file name")
			if d.Volume != "" {
				err = s.MediaUnreferenced(ctx, d.ProjectID, path.Base(d.Volume))
			}
			if err != nil {
				keep = append(keep, d.ID)
				problems = append(problems, fmt.Errorf("pve: release disc %s of deleted server %s: %w", d.ID, server, err))
			}
		}
		if err := s.Media.ServerGone(ctx, s.ServiceID, projectID, server, keep...); err != nil {
			problems = append(problems, fmt.Errorf("pve: release the media of deleted server %s: %w", server, err))
		}
	}
	return errors.Join(problems...)
}
