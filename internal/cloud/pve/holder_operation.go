package pve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// HolderBudgets bound observation, not the lifetime of a PVE worker. Zero uses
// the conservative defaults; operators may increase them without changing WaitTask.
type HolderBudgets struct{ Config, Migration, Settlement, Lease, Renew, DB, Acquire time.Duration }

func (b HolderBudgets) defaults() HolderBudgets {
	for _, p := range []struct {
		v *time.Duration
		d time.Duration
	}{
		{&b.Config, 5 * time.Minute}, {&b.Migration, 15 * time.Minute}, {&b.Settlement, time.Minute},
		{&b.Lease, 90 * time.Second}, {&b.Renew, 20 * time.Second}, {&b.DB, 5 * time.Second}, {&b.Acquire, time.Minute},
	} {
		if *p.v <= 0 {
			*p.v = p.d
		}
	}
	return b
}

type holderVMIdentity struct {
	Node   string            `json:"node"`
	VMID   int               `json:"vmid"`
	UUID   string            `json:"uuid"`
	Digest string            `json:"digest,omitempty"`
	Disks  map[string]string `json:"disks,omitempty"`
}
type holderProof struct {
	Kind       string            `json:"kind"`
	Pool       string            `json:"pool"`
	Source     holderVMIdentity  `json:"source"`
	Target     *holderVMIdentity `json:"target,omitempty"`
	Params     map[string]string `json:"params,omitempty"`
	Delete     []string          `json:"delete,omitempty"`
	Slot       string            `json:"slot,omitempty"`
	TargetSlot string            `json:"targetSlot,omitempty"`
	Disk       string            `json:"disk,omitempty"`
	Volume     *cloud.VolumeMove `json:"volume,omitempty"`
	observed   *KeptVolume       // request-local output only; never part of durable evidence
	allocated  *string           // exact volid observed at allocation, never persisted as a command
}

type holderSessionKey struct{}
type holderSession struct {
	lease   lock.Lease
	scope   string
	store   HolderOperationStore
	budgets HolderBudgets
	cancel  context.CancelFunc
	done    chan struct{}
	work    context.Context // retained even when a cleanup caller uses WithoutCancel
	close   sync.Once
	lost    atomic.Bool
}

func (s *Service) holderScope(projectID string) string {
	return "pve-holders/" + s.ServiceID + "/" + s.PoolFor(projectID)
}
func holderFrom(ctx context.Context) *holderSession {
	v, _ := ctx.Value(holderSessionKey{}).(*holderSession)
	return v
}

// beginHolders joins nested helpers. No connection/session lock spans PVE I/O.
func (s *Service) beginHolders(ctx context.Context, projectID string) (context.Context, func(), error) {
	return s.beginHoldersExpected(ctx, projectID, "")
}
func (s *Service) beginHoldersExpected(ctx context.Context, projectID, expected string) (context.Context, func(), error) {
	if h := holderFrom(ctx); h != nil {
		if h.scope != s.holderScope(projectID) {
			return ctx, nil, errors.New("holder scope mismatch")
		}
		return ctx, func() {}, nil
	}
	if s.HolderOperations == nil {
		rel, err := s.lockHolders(ctx, projectID)
		return ctx, rel, err
	}
	b := s.HolderBudgets.defaults()
	x, err := s.waitHolders(ctx, s.holderScope(projectID), b)
	if err != nil {
		return ctx, nil, err
	}
	work, stop := context.WithCancel(ctx)
	h := &holderSession{lease: *x, scope: x.Name, store: s.HolderOperations, budgets: b, cancel: stop, done: make(chan struct{})}
	work = context.WithValue(work, holderSessionKey{}, h)
	h.work = work
	go func() {
		defer close(h.done)
		ticker := time.NewTicker(b.Renew)
		defer ticker.Stop()
		for {
			select {
			case <-work.Done():
				return
			case <-ticker.C:
				q, c := context.WithTimeout(work, b.DB)
				err := h.store.Renew(q, h.lease, b.Lease)
				c()
				if err != nil {
					h.lost.Store(true)
					stop()
					return
				}
			}
		}
	}()
	release := func() {
		h.close.Do(func() {
			stop()
			<-h.done
			q, c := context.WithTimeout(context.Background(), b.DB)
			defer c()
			// Pending/unknown means no release, even though the lease will expire.
			// The nonexpiring operation, not that expiry, is the safety boundary.
			if !h.lost.Load() && h.store.Check(q, h.lease) == nil {
				_ = h.store.Release(q, h.lease)
			}
		})
	}
	q, c := context.WithTimeout(work, b.DB)
	p, err := h.store.Pending(q, h.scope)
	c()
	if err == nil && p != nil && expected != "" && p.ID != expected {
		err = conflictf("Operation changed; read status first")
	}
	if err == nil && p != nil {
		err = s.observeHolder(work, p, true)
		if err == nil {
			err = conflictf("Previous volume operation %s settled. Refresh before requesting a new change; this retry dispatched nothing", p.ID)
		}
	}
	if err == nil {
		err = s.holderCheck(work)
	}
	if err != nil {
		release()
		return ctx, nil, err
	}
	return work, release, nil
}

// ErrHoldersBusy: the project's holder lock stayed taken for the whole wait. The caller has changed nothing under it.
var ErrHoldersBusy error = conflictf("Other changes of this project's servers and volumes are still running. Try again in a minute")

// waitHolders asks for the lease of scope until b.Acquire is over (ErrHoldersBusy) or ctx ends. Who asked first gets it
// first, on any replica.
func (s *Service) waitHolders(ctx context.Context, scope string, b HolderBudgets) (*lock.Lease, error) {
	wait, cancel := context.WithTimeout(ctx, b.Acquire)
	defer cancel()
	owner := uuid.NewString()
	for {
		q, c := context.WithTimeout(wait, b.DB)
		x, err := s.HolderOperations.Acquire(q, scope, owner, b.Lease)
		c()
		if err == nil && x != nil {
			return x, nil
		}
		if err == nil && sleepCtx(wait, 250*time.Millisecond) {
			continue
		}
		q, c = context.WithTimeout(context.WithoutCancel(ctx), b.DB)
		defer c()
		_ = s.HolderOperations.Leave(q, scope, owner) // else the place ends after seconds, and a lease nobody heard of with its TTL
		switch {
		case ctx.Err() != nil:
			return nil, cmp.Or(err, ctx.Err())
		case wait.Err() != nil: // in the pause or in the database
			return nil, ErrHoldersBusy
		}
		return nil, err
	}
}
func (s *Service) holderCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h := holderFrom(ctx)
	if h == nil {
		return nil
	}
	if err := h.work.Err(); err != nil {
		return err
	}
	q, c := context.WithTimeout(ctx, h.budgets.DB)
	defer c()
	err := h.store.Check(q, h.lease)
	if err != nil {
		h.lost.Store(true)
		h.cancel()
	}
	return err
}
func (s *Service) holderIdentity(ctx context.Context, pool string, vm holderVMIdentity) (VMConfig, error) {
	info, err := s.holderPool(ctx, pool)
	if err != nil {
		return nil, err
	}
	owned := false
	if info != nil {
		for _, m := range info.Members {
			if m.Type == "qemu" && m.VMID == vm.VMID && m.Node == vm.Node {
				owned = true
			}
		}
	}
	if !owned {
		return nil, errors.New("holder VM is not positively owned on its expected node")
	}
	cfg, err := s.holderCurrentConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return nil, err
	}
	if vm.UUID == "" || cfg.Str("smbios1") != vm.UUID {
		return nil, errors.New("holder VM identity changed or missing")
	}
	return cfg, nil
}

// holderCurrentConfig does not change global GetVMConfig semantics. PVE's
// default config merges pending state; that cannot prove a disk effect landed.
// A pending deletion of a non-disk device (pendingDeviceDelete) leaves every disk, lock and identity key settled.
func (s *Service) holderCurrentConfig(ctx context.Context, node string, id int) (VMConfig, error) {
	path := qemuPath(node, id)
	var current, merged VMConfig
	if err := s.C.get(ctx, path+"/config", url.Values{"current": {"1"}}, &current); err != nil {
		return nil, err
	}
	if err := s.C.get(ctx, path+"/config", url.Values{"current": {"0"}}, &merged); err != nil {
		return nil, err
	}
	if current.Str("lock") != "" || merged.Str("lock") != "" {
		return nil, errConfigLocked
	}
	var pending []struct {
		Key     string          `json:"key"`
		Pending json.RawMessage `json:"pending"`
		Delete  int             `json:"delete"`
	}
	if err := s.C.get(ctx, path+"/pending", nil, &pending); err != nil {
		return nil, err
	}
	if pending == nil {
		return nil, errors.New("VM pending configuration is unknown")
	}
	pendingDeleted := map[string]bool{}
	for _, p := range pending {
		if len(p.Pending) > 0 && string(p.Pending) != "null" {
			return nil, errors.New("VM config still pending")
		}
		if p.Delete != 0 {
			if (p.Delete != 1 && p.Delete != 2) || !pendingDeviceDelete(p.Key) {
				return nil, errors.New("VM config still pending")
			}
			pendingDeleted[p.Key] = true
		}
	}
	digest := current.Str("digest")
	delete(current, "digest")
	delete(merged, "digest")
	if !configsMatchWithPendingDeletes(current, merged, pendingDeleted) {
		return nil, errors.New("VM current and pending config differ")
	}
	if digest != "" {
		current["digest"] = digest
	}
	return current, nil
}
func diskIdentity(cfg VMConfig) map[string]string {
	out := map[string]string{}
	for _, d := range ParseDisks(cfg) {
		out[d.Slot] = cfg.Str(d.Slot)
	}
	if mediaStateOf(cfg) > 0 {
		for _, slot := range []string{"efidisk0", "tpmstate0"} {
			if raw := cfg.Str(slot); raw != "" {
				out[slot] = raw
			}
		}
	}
	return out
}
func (s *Service) holderProofFor(ctx context.Context, project, kind string, vm *ClusterResource) (holderProof, error) {
	return s.holderProofForChecked(ctx, project, kind, vm, nil)
}

// holderProofForChecked permits a keep-only check against each source read, including
// the final ownership read. Other callers retain their existing proof semantics.
func (s *Service) holderProofForChecked(ctx context.Context, project, kind string, vm *ClusterResource, check func(VMConfig) error) (holderProof, error) {
	p := holderProof{Kind: kind, Pool: s.PoolFor(project), Source: holderVMIdentity{Node: vm.Node, VMID: vm.VMID}}
	if holderFrom(ctx) == nil {
		if check != nil {
			for range 2 {
				cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
				if err == nil {
					err = sameVM(ctx, vm, cfg)
				}
				if err == nil {
					err = check(cfg)
				}
				if err != nil {
					return p, err
				}
			}
		}
		return p, nil
	}
	cfg, err := s.holderCurrentConfig(ctx, vm.Node, vm.VMID)
	if err == nil {
		err = sameVM(ctx, vm, cfg)
	} else if _, guarded := ctx.Value(guardedRolesKey{}).(guardedRoles); guarded && boundTo(ctx, vm.VMID) != nil {
		err = errors.Join(errGuardedRolesChanged, err)
	}
	if err != nil {
		return p, err
	}
	if check != nil {
		if err = check(cfg); err != nil {
			return p, err
		}
	}
	p.Source.UUID = cfg.Str("smbios1")
	p.Source.Disks = diskIdentity(cfg)
	current, err := s.holderIdentity(ctx, p.Pool, p.Source)
	if err == nil && check != nil {
		if err = sameVM(ctx, vm, current); err == nil {
			err = check(current)
		}
	}
	if roles, guarded := ctx.Value(guardedRolesKey{}).(guardedRoles); guarded && boundTo(ctx, vm.VMID) != nil {
		// The ownership proof reads the source again. Do not dispatch on a
		// stale slot or an unproved second read, even when disk counts match.
		if err != nil || roles.check(current) != nil || !maps.Equal(p.Source.Disks, diskIdentity(current)) {
			return p, errors.Join(errGuardedRolesChanged, err)
		}
	}
	if moves, _ := ctx.Value(volumeMovesKey{}).(VolumeMoves); err == nil && moves.tracked() && (kind == "move" || kind == "retype" || kind == "config") {
		if !maps.Equal(p.Source.Disks, diskIdentity(current)) || current.Str("digest") == "" {
			return p, cloud.ErrVolumeIdentity
		}
		p.Source.Digest = current.Str("digest")
	}
	if err == nil && check != nil {
		// Journal the final observation only after comparing both guarded maps.
		p.Source.Disks = diskIdentity(current)
	}
	return p, err
}

// Deliberately do not reuse legacy taskRefused's all-4xx classification. A
// proxy408/499 may be a lost response AFTER dispatch, not a PVE refusal.
func holderRefused(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403 || ae.Status == 400 && len(ae.Errors) > 0 ||
		ae.Status == 500 && (strings.Contains(ae.Error(), "VM is locked (") || syncRefusal.MatchString(ae.Message)))
}

// digestTexts: the configuration is not the one whose digest was sent.
const digestTexts = `(?:VM \d+: )?detected modified configuration - file changed by other user\? Try again\.|checksum mismatch \(file change by other user\?\)`

var digestRefusal = regexp.MustCompile(`^(?:` + digestTexts + `)$`)

// digestRefused: Proxmox wrote nothing because the configuration had changed. It looks before the task and again in it.
func digestRefused(err error) bool {
	var answer *APIError
	var task *TaskFailedError
	return errors.As(err, &answer) && digestRefusal.MatchString(answer.Message) ||
		errors.As(err, &task) && digestRefusal.MatchString(strings.TrimSpace(task.ExitStatus))
}

// syncRefusal: the plain "die" of Proxmox's own checks, which run before it forks the worker (qemu-server
// API2/Qemu.pm: move_vm_disk, update_vm, destroy_vm, migrate_vm) or before it takes the lock of the file it would
// write. It answers them as a 500 with the text in the status line and no errors map. The same text from a worker is a
// task's exit status, never an HTTP answer. Each text is matched whole: any other 500 stays unknown.
var syncRefusal = regexp.MustCompile(`^(?:` + strings.Join([]string{
	// move_disk
	`Can't move disk used by a snapshot to another VM`,
	`you can't move a disk with snapshots and delete the source`,
	`you can't move to the same storage with same format`,
	`Can't move disks from or to template VMs`,
	`Can't move disks from protected VMs - protection mode enabled`,
	`Cannot move disk to another VM while the source VM is running - detach first`,
	`Cannot move disk to a replicated VM\. Storage does not support replication!`,
	`Storage does not support moving of this disk to another VM`,
	`Both VMs need to be on the same node \(.*\)`,
	`could not find (?:target )?VM \d+`,
	`Target disk key '[^']+' is already in use for VM '\d+'`,
	`[Dd]isk '[^']+' (?:for VM '\d+' )?does not exist`,
	`disk '[^']+' has no associated volume`,
	`Volume '[^']+' not managed by PVE`,
	// config, destroy, migrate
	`cannot add (?:non-managed/pass-through|non-replicatable) volume to a replicated VM`,
	`can't remove VM \d+ - protection mode enabled`,
	`VM \d+ is running - destroy failed`,
	`unable to destroy VM \d+ - .*`,
	`can't migrate running VM without --online`,
	`node '[^']+' runs Proxmox VE .*, keeping the guest identity requires .*`,
	// any of them
	digestTexts,
	`can't lock file '/var/lock/qemu-server/lock-\d+\.conf' - got timeout`,
	`Configuration file '[^']+' does not exist`,
	`storage '[^']+' (?:does not exist|is disabled|is not available on node '[^']+')`,
	`cluster not ready - no quorum\?`,
	// the HA resources and the replication jobs: the prefix says that the lock was not taken, so nothing was written
	`(?:.*: )?cfs-lock '(?:domain-ha|file-replication_cfg)' error: .*`,
	`no such job '[^']+'`,
}, "|") + `)$`)

func (s *Service) holderTask(ctx context.Context, p holderProof, budget time.Duration, dispatch func(context.Context) (UPID, error)) error {
	h := holderFrom(ctx)
	if h == nil {
		up, err := dispatch(ctx)
		if err != nil {
			return err
		}
		return s.C.WaitTask(ctx, up)
	}
	// A cleanup caller may have stripped cancellation. Never strip the lease
	// owner's cancellation/deadline when dispatching or observing a mutation.
	if err := bindVolumeMove(ctx, &p); err != nil {
		return err
	}
	moves, _ := ctx.Value(volumeMovesKey{}).(VolumeMoves)
	ctx = h.work
	if err := s.holderCheck(ctx); err != nil {
		return err
	}
	q, c := context.WithTimeout(ctx, h.budgets.DB)
	op, err := h.store.Begin(q, h.lease, p)
	c()
	if err != nil {
		return err
	}
	// Once Begin commits, ALL exits leave a pending row unless proved settled.
	if ctx.Err() != nil || h.work.Err() != nil {
		return holderPending(op)
	}
	d := ctx
	c = func() {}
	if budget > 0 {
		d, c = context.WithTimeout(ctx, budget)
	}
	up, err := dispatch(d)
	c()
	if err != nil {
		if holderRefused(err) || p.Kind == "create" && vmidCreateRefused(err, p.Source.VMID) {
			q, c := context.WithTimeout(ctx, h.budgets.DB)
			e := h.store.Settle(q, h.lease, op, "REFUSED")
			c()
			if e != nil {
				return holderPending(op)
			}
			return err
		}
		return fmt.Errorf("%w: %v", holderPending(op), err)
	}
	if !validHolderUPID(up, p.Source) || p.Volume != nil && !validVolumeTask(up, p) {
		return fmt.Errorf("%w: mutation returned no valid task identity", holderPending(op))
	}
	op.UPID = up
	q, c = context.WithTimeout(ctx, h.budgets.DB)
	err = h.store.RecordUPID(q, h.lease, op.ID, up)
	c()
	if err != nil {
		return fmt.Errorf("%w: task reply could not be saved", holderPending(op))
	}
	op.State = "OBSERVING"
	if err := s.observeHolder(ctx, op, false); err != nil {
		return err
	}
	if op.volumeResult != nil {
		// The next cross-node hop must start at this exact carrier.
		delete(moves, p.Disk)
		moves[op.volumeResult.ExternalID] = op.volumeResult
	}
	return nil
}
func (s *Service) observeHolder(ctx context.Context, op *HolderOperation, recovery bool) error {
	h := holderFrom(ctx)
	if h == nil {
		return errors.New("holder recovery requires a lease")
	}
	if recovery && op.UPID == "" {
		return s.settleUnstarted(ctx, h, op)
	}
	if recovery && op.Proof.Volume != nil && !validVolumeTask(op.UPID, op.Proof) {
		return holderPending(op)
	}
	budget := h.budgets.Config
	if op.Proof.Kind == "migrate" {
		budget = h.budgets.Migration
	}
	if recovery {
		budget = h.budgets.Settlement
	}
	r := BoundedTaskResult{Outcome: TaskSucceeded}
	if op.UPID != "" {
		if op.Proof.Kind == "retype" && !recovery {
			// Existing heavy-copy observation budget is the caller's context. No
			// new five-minute (or arbitrary 24-hour) ceiling in this phase.
			err := s.C.WaitTask(ctx, op.UPID)
			if err == nil {
				r.Outcome = TaskSucceeded
			} else {
				r = s.C.WaitTaskBounded(ctx, op.UPID, h.budgets.Settlement)
				if r.Outcome == TaskUncertain {
					r.Err = err
				}
			}
		} else {
			r = s.C.WaitTaskBounded(ctx, op.UPID, budget)
		}
	}
	if recovery && r.Outcome == TaskUncertain && s.configTaskGone(ctx, op, r.Err) {
		r.Outcome, r.Err = TaskSucceeded, nil // or not: the read back decides
	}
	if r.Outcome == TaskUncertain {
		return fmt.Errorf("%w: %v", holderPending(op), r.Err)
	}
	settle, c := context.WithTimeout(ctx, h.budgets.Settlement)
	defer c()
	proof := op.Proof
	if recovery {
		proof = s.holderWhereNow(settle, proof)
	}
	took := false // the change was found pending, and its revert was sent
	for {
		landed := false
		// A create rejected before writing the destination cannot have an effect to read back.
		ok := op.Proof.Kind == "create" && vmidTaken(r.Err, op.Proof.Source.VMID)
		var err error
		if op.Proof.Volume != nil {
			op.volumeResult, ok, err = s.observeVolumeMove(settle, proof, r.Outcome == TaskFailed)
		} else if !ok {
			ok, err = s.holderEffect(settle, proof, r.Outcome == TaskFailed)
		}
		if !ok && r.Outcome == TaskSucceeded && op.Proof.Kind == "delete" {
			ok, err = s.holderDeleteEffect(settle, op)
		}
		if !ok && !took {
			// The task has ended, so its change does not come any more: what is still pending waits for the VM's next stop.
			var e error
			if took, e = s.takeBackHolder(settle, proof); took {
				slog.Warn("pve: a running server did not take a volume change", "operation", op.ID, "vmid", op.Proof.Source.VMID, "task", r.Err, "revert", e)
				r.Outcome, r.Err = TaskFailed, notTaken(op.Proof)
				continue
			}
		}
		if !ok && (recovery || r.Outcome == TaskFailed) {
			// A change that was made although its task failed: proved as every one is, a move for the slot where the disk is now.
			var p holderProof
			if p, landed = s.holderLanded(settle, proof); landed {
				if p.Volume != nil {
					op.volumeResult, ok, err = s.observeVolumeMove(settle, p, false)
				} else {
					ok, err = s.holderEffect(settle, p, false)
				}
			}
		}
		if !ok && recovery && r.Outcome == TaskSucceeded && op.Proof.Kind == "config" {
			// Taken back by a process that ended before it could settle.
			if same, e := s.holderEffect(settle, proof, true); e == nil && same {
				r.Outcome, r.Err = TaskFailed, notTaken(op.Proof)
				continue
			}
		}
		if err == nil && ok {
			state := "SUCCEEDED"
			if r.Outcome == TaskFailed && !landed {
				state = "FAILED"
			}
			q, c := context.WithTimeout(settle, h.budgets.DB)
			err = h.store.Settle(q, h.lease, op, state)
			c()
			if err != nil {
				return holderPending(op)
			}
			if recovery {
				return nil // another request's change: the caller only hears that it is settled
			}
			return r.Err
		}
		t := time.NewTimer(200 * time.Millisecond)
		select {
		case <-settle.Done():
			t.Stop()
			if took {
				return conflictf("Volume operation %s is unresolved (%s): the server did not take the change, and it waits for the server's next stop. Stop the server, then try again", op.ID, op.State)
			}
			return fmt.Errorf("%w: node identity/effect not proved", holderPending(op))
		case <-t.C:
		}
	}
}

// unstartedAfter is how old an operation without a task ID has to be before settleUnstarted looks at it: far past any
// request that could still be on its way to a worker (Client's timeout, Proxmox's own lock waits).
const unstartedAfter = 15 * time.Minute

// configTaskGone: err says that Proxmox has removed the log of op's task, as its daily cleanup does with old ones, and the
// node runs no task on the VM. The change of a config is over then, and the config itself shows whether it was made.
func (s *Service) configTaskGone(ctx context.Context, op *HolderOperation, err error) bool {
	if op.Proof.Kind != "config" || op.Proof.Volume != nil || op.CreatedAt.IsZero() || time.Since(op.CreatedAt) < unstartedAfter || !noSuchTask(err) {
		return false
	}
	busy, err := s.rebuildTaskActive(ctx, op.Proof.Source.Node, op.Proof.Source.VMID)
	return err == nil && !busy
}

// settleUnstarted closes a row whose dispatch brought no task ID back: a refusal the portal did not know, or a lost
// answer. Age alone settles nothing. Proxmox must run no task on the VM, and the VMs must read back where they were, with
// the disks they had. An operation that did change a disk stays held.
func (s *Service) settleUnstarted(ctx context.Context, h *holderSession, op *HolderOperation) error {
	if op.CreatedAt.IsZero() || time.Since(op.CreatedAt) < unstartedAfter {
		return holderPending(op)
	}
	ctx, cancel := context.WithTimeout(ctx, h.budgets.Settlement)
	defer cancel()
	p := op.Proof
	if busy, err := s.rebuildTaskActive(ctx, p.Source.Node, p.Source.VMID); err != nil || busy {
		return holderPending(op)
	}
	p = s.holderWhereNow(ctx, p)
	var same bool
	var err error
	switch {
	case p.Volume != nil:
		_, same, err = s.observeVolumeMove(ctx, p, true)
	case p.Kind == "create":
		same, err = s.holderNotCreated(ctx, p)
	default:
		same, err = s.holderUnchanged(ctx, p)
	}
	if err != nil || !same {
		return holderPending(op)
	}
	q, c := context.WithTimeout(ctx, h.budgets.DB)
	defer c()
	if h.store.Settle(q, h.lease, op, "REFUSED") != nil {
		return holderPending(op)
	}
	return nil
}

// holderWhereNow is p with the nodes on which the project's pool lists its VMs now: after a failover, or a move made in
// Proxmox, a VM is no longer where its operation ran. Only for a recovery, once the operation's task has ended. It proves
// nothing: the readers still compare the SMBIOS UUID and the disks there, and an unread pool leaves p as it is. The proof
// of a delete and of a migration is about the node itself.
func (s *Service) holderWhereNow(ctx context.Context, p holderProof) holderProof {
	if p.Kind == "delete" || p.Kind == "migrate" {
		return p
	}
	pool, err := s.holderPool(ctx, p.Pool)
	if err != nil {
		return p
	}
	if p.Target != nil {
		target := *p.Target // the journal row keeps its own
		p.Target = &target
	}
	for _, m := range pool.Members {
		if m.Type == "qemu" && m.VMID == p.Source.VMID {
			p.Source.Node = m.Node
		}
		if m.Type == "qemu" && p.Target != nil && m.VMID == p.Target.VMID {
			p.Target.Node = m.Node
		}
	}
	return p
}

// holderNotCreated: a create puts its VM in the pool, so a pool without the number has no VM of this operation, and
// neither has one where the number is another VM's.
func (s *Service) holderNotCreated(ctx context.Context, p holderProof) (bool, error) {
	pool, err := s.holderPool(ctx, p.Pool)
	if err != nil || pool == nil {
		return false, err
	}
	for _, m := range pool.Members {
		if m.Type == "qemu" && m.VMID == p.Source.VMID {
			cfg, err := s.holderCurrentConfig(ctx, m.Node, m.VMID)
			return err == nil && cfg.Str("smbios1") != "" && cfg.Str("smbios1") != p.Source.UUID, err
		}
	}
	return true, nil
}

// holderUnchanged: the VMs of p are where they were, with the disks they had.
func (s *Service) holderUnchanged(ctx context.Context, p holderProof) (bool, error) {
	cfg, err := s.holderIdentity(ctx, p.Pool, p.Source)
	if err != nil || !maps.Equal(diskIdentity(cfg), p.Source.Disks) {
		return false, err
	}
	if p.Target != nil && p.Kind == "move" {
		target, err := s.holderIdentity(ctx, p.Pool, *p.Target)
		return err == nil && maps.Equal(diskIdentity(target), p.Target.Disks), err
	}
	return true, nil
}
func configHasVolume(cfg VMConfig, vol string) bool {
	for _, d := range ParseDisks(cfg) {
		if d.VolID == vol {
			return true
		}
	}
	return false
}
func diskVol(v string) string { v, _, _ = strings.Cut(v, ","); return v }

// holderEffect never treats a cluster census, task404 or empty config as proof.
func (s *Service) holderEffect(ctx context.Context, p holderProof, failed bool) (bool, error) {
	if p.Kind == "delete" {
		// The pre-dispatch UUID was positively read; the exact node config must now
		// report its canonical missing-config error AND retain VM.Audit authority.
		cfg, err := s.holderCurrentConfig(ctx, p.Source.Node, p.Source.VMID)
		if err == nil {
			return failed && cfg.Str("smbios1") == p.Source.UUID && maps.Equal(diskIdentity(cfg), p.Source.Disks), nil
		}
		var ae *APIError
		exact := fmt.Sprintf("Configuration file 'nodes/%s/qemu-server/%d.conf' does not exist", p.Source.Node, p.Source.VMID)
		if !errors.As(err, &ae) || ae.Status != 500 {
			return false, err
		}
		match := strings.TrimSpace(ae.Message) == exact
		for _, v := range ae.Errors {
			if strings.TrimSpace(v) == exact {
				match = true
			}
		}
		if !match {
			return false, err
		}
		missing, e := s.C.MissingPrivileges(ctx, []PrivCheck{{Path: "/vms/" + strconv.Itoa(p.Source.VMID), Privs: []string{"VM.Audit"}}})
		return e == nil && len(missing) == 0, e
	}
	if failed { // before the migrate case: a failed one leaves the VM on its node, unless it failed after the move
		if same, err := s.holderUnchanged(ctx, p); err == nil && same {
			return true, nil
		}
		if p.Kind == "config" {
			if cfg, err := s.holderIdentity(ctx, p.Pool, p.Source); err == nil && holderTakenBack(p, diskIdentity(cfg)) {
				return true, nil
			}
		}
	}
	if p.Kind == "migrate" {
		if p.Target == nil {
			return false, nil
		}
		p.Source.Node = p.Target.Node
	}
	cfg, err := s.holderIdentity(ctx, p.Pool, p.Source)
	if err != nil {
		return false, err
	}
	switch p.Kind {
	case "ha-rule-delete", "ha-delete", "replication-delete":
		return s.holderProtectionEffect(ctx, p)
	case "create":
		return true, nil // exact preselected smbios UUID, node and pool
	case "stop":
		st, e := s.C.GetVMStatus(ctx, p.Source.Node, p.Source.VMID)
		return e == nil && st.Status == "stopped", e
	case "migrate":
		return maps.Equal(diskIdentity(cfg), p.Source.Disks), nil
	case "move":
		if configHasVolume(cfg, p.Disk) || p.Target == nil {
			return false, nil
		}
		target, e := s.holderIdentity(ctx, p.Pool, *p.Target)
		if e != nil {
			return false, e
		}
		v := diskVol(target.Str(p.TargetSlot))
		storage, _, _ := strings.Cut(p.Disk, ":")
		// PVE reassign renames the disk. The task is stopped, the exact old disk
		// left the source and a NEW same-storage disk occupies the reserved slot.
		ok := p.Target.Disks[p.TargetSlot] == "" && strings.HasPrefix(v, storage+":") && strings.Contains(v, "vm-"+strconv.Itoa(p.Target.VMID)+"-")
		if ok && !failed && p.observed != nil {
			// A single source removal and a single target addition; never
			// use a later occupant of the same slot as the observed result.
			before := maps.Clone(p.Source.Disks)
			delete(before, p.Slot)
			after := diskIdentity(target)
			if diskVol(after[p.TargetSlot]) != v || vmConfigUUID(target) == "" {
				return false, nil
			}
			delete(after, p.TargetSlot)
			if !maps.Equal(before, diskIdentity(cfg)) || !maps.Equal(after, p.Target.Disks) {
				return false, nil
			}
			for _, raw := range after {
				if diskVol(raw) == v {
					return false, nil
				}
			}
			p.observed.TargetVolID, p.observed.TargetUUID = v, vmConfigUUID(target)
		}
		return ok, nil
	case "retype":
		return !configHasVolume(cfg, p.Disk) && strings.HasPrefix(cfg.Str(p.Slot), p.Params["storage"]+":"), nil
	case "resize":
		for _, d := range ParseDisks(cfg) {
			if d.Slot == p.Slot && d.VolID == p.Disk {
				n, _ := strconv.Atoi(p.Params["size"])
				return d.SizeGiB >= n, nil
			}
		}
		return false, nil
	case "config":
		for k, v := range p.Params {
			if p.allocated != nil && !failed {
				volid, ok := allocatedVolumeID(p.Source.Disks, k, v, cfg)
				if !ok {
					return false, nil
				}
				*p.allocated = volid
				continue
			}
			if k == "tags" {
				if !SameTags(cfg.Str(k), v) {
					return false, nil
				}
			} else if store, asked := allocationStore(v); asked && strings.HasPrefix(k, "scsi") {
				n, _ := strconv.Atoi(v[len(store)+1:])
				found := false
				for _, d := range ParseDisks(cfg) {
					if d.Slot == k && d.Storage == store && d.SizeGiB >= n {
						found = true
					}
				}
				if !found {
					return false, nil
				}
			} else if strings.HasPrefix(k, "scsi") && strings.Contains(v, ":") {
				if diskVol(cfg.Str(k)) != diskVol(v) {
					return false, nil
				}
			} else if cfg.Str(k) != v {
				return false, nil
			}
		}
		for _, k := range p.Delete {
			if cfg.Str(k) != "" {
				return false, nil
			}
			v := diskVol(p.Source.Disks[k])
			if strings.HasPrefix(k, "unused") {
				if configHasVolume(cfg, v) {
					return false, nil
				}
			} else if v != "" && !configHasVolume(cfg, v) {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}
