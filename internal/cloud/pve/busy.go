package pve

// busy.go: a VM that is being built is nobody else's, and still a write to it can be refused because somebody is at work: the
// node's own sync holds the VM's lock file, a storage or a firewall file is locked for another VM, the node does not answer
// for a moment. Such a refusal wrote nothing. The customer was told that the server is being made, so the build waits and
// goes on with the same VM, inside the time the build has.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	// vmLockText is how Proxmox ends a task, or answers a request, that did not get the lock of its VM. It takes that lock
	// before it does anything. The same words behind a prefix ("clone failed: ") come from the middle of a task.
	vmLockText = regexp.MustCompile(`^(?:can't lock file '/var/lock/qemu-server/lock-\d+\.conf' - got timeout|VM is locked(?: \([^()]*\))?)$`)
	// storageLockText: a disk could not be allocated because other tasks kept the lock of the storage, a shared one's or
	// that of a storage of the node.
	storageLockText = regexp.MustCompile(`^(?:clone failed: |unable to create VM \d+ - )?(?:cfs-lock 'storage-[^']+' error: got lock request timeout|can't lock file '/var/lock/pve-manager/pve-storage-[^']+' - got timeout)$`)
	// firewallLockText: the lock of the VM's own firewall file. ErrFirewallBusy is the one of the cluster's.
	firewallLockText = regexp.MustCompile(`^cfs-lock 'firewall-[^']+' error: got lock request timeout$`)
)

// endedWith reports that Proxmox ended a task, or refused a request, with exactly a text of re. A wait that failed is neither.
func endedWith(err error, re *regexp.Regexp) bool {
	var task *TaskFailedError
	if errors.As(err, &task) {
		return re.MatchString(strings.TrimSpace(task.ExitStatus))
	}
	var answer *APIError
	if !errors.As(err, &answer) {
		return false
	}
	if re.MatchString(answer.Message) {
		return true
	}
	for _, text := range answer.Errors {
		if re.MatchString(strings.TrimSpace(text)) {
			return true
		}
	}
	return false
}

// errConfigLocked: the config of a VM names a lock, such as a backup's, and nothing was sent to it.
var errConfigLocked = errors.New("VM is locked: its config names a lock")

func vmLocked(err error) bool { return endedWith(err, vmLockText) || errors.Is(err, errConfigLocked) }

// StorageBusy reports a disk that was not made because other tasks kept its storage's lock.
func StorageBusy(err error) bool { return endedWith(err, storageLockText) }

// errNoStartTask: a busy node answered a start without having begun a task for it. It says no more than that, and the task
// may run all the same, so the VM is looked at before the start is sent again. Client.StartVM alone answers it: no other
// write may be sent again on those words.
var errNoStartTask = errors.New("the node began no task for the start")

func noStartTask(err error) error {
	var answer *APIError
	if errors.As(err, &answer) && answer.Status == http.StatusInternalServerError && answer.Message == "got no worker upid - start worker failed" {
		return fmt.Errorf("%w: %w", errNoStartTask, err)
	}
	return err
}

// Busy reports a refusal that ends by itself, of a step that wrote nothing: another task or another writer of the portal was
// at work. The step may be made again on the same VM. A seed claim that a dead process left does not end in the time of a build.
func Busy(err error) bool {
	return vmLocked(err) || StorageBusy(err) || endedWith(err, firewallLockText) ||
		errors.Is(err, ErrFirewallLockBusy) || errors.Is(err, ErrFirewallBusy) || errors.Is(err, errNoStartTask) ||
		errors.Is(err, ErrSeedOperationPending) && !errors.Is(err, errSeedClaimLeft)
}

// nodeGoneFor is how long a build waits for a node that does not answer: the builds of all locations share a few workers,
// and a node that has died does not come back in the time of a build. A variable for the tests alone.
var nodeGoneFor = 3 * time.Minute

// nodeGone is since when a node has not answered, zero = it did.
type nodeGone time.Time

// tooLong notes one more answer, and reports that the node has been out of reach for nodeGoneFor without a break.
func (g *nodeGone) tooLong(unreachable bool) bool {
	if !unreachable {
		*g = nodeGone{}
		return false
	}
	if time.Time(*g).IsZero() {
		*g = nodeGone(time.Now())
	}
	return time.Since(time.Time(*g)) >= nodeGoneFor
}

// ErrStayedBusy is the answer of a build whose time ended while it waited, or whose node stayed out of reach.
var ErrStayedBusy = &ConflictError{Msg: "Other operations kept the host busy for too long. Create it again; if it fails again, contact support."}

// ErrNodeGone is in the chain of an ErrStayedBusy whose node stayed out of reach.
var ErrNodeGone = errors.New("the node does not answer")

// busyReason is what the log and ErrStayedBusy say of such a refusal. Proxmox's own answer stays out of both: it can hold
// other fields of the VM's config.
func busyReason(err error) string {
	reason := "the VM ID or its source is taken"
	switch {
	case vmLocked(err):
		reason = "the VM is locked"
	case StorageBusy(err):
		reason = "the storage is locked"
	case errors.Is(err, ErrSeedOperationPending):
		reason = "an earlier write of its start-up data has no known end"
	case errors.Is(err, errNoStartTask):
		reason = errNoStartTask.Error()
	case IsNodeUnreachable(err):
		reason = ErrNodeGone.Error()
	case Busy(err):
		reason = "the firewall is locked"
	}
	var task *TaskFailedError
	var answer *APIError
	if errors.As(err, &task) {
		return fmt.Sprintf("%s (task %s)", reason, task.UPID)
	}
	if errors.As(err, &answer) {
		return fmt.Sprintf("%s (HTTP %d)", reason, answer.Status)
	}
	return reason
}

func stayedBusy(err error) error {
	if IsNodeUnreachable(err) {
		return fmt.Errorf("%w (%w)", ErrStayedBusy, ErrNodeGone)
	}
	return fmt.Errorf("%w (%s)", ErrStayedBusy, busyReason(err))
}

// WhenFree makes one step of a build on the VM of uuid, and makes it again for as long as the VM, its storage or its node is
// busy and ctx lasts, a node that does not answer for nodeGoneFor at most (ErrStayedBusy then). step has to bear a repeat: a
// node that did not answer may have done it. Before each repeat the number is asked whether it still holds that VM:
// ErrOtherVM, also when there is no uuid to tell it by.
func (s *Service) WhenFree(ctx context.Context, node string, vmid int, uuid string, step func() error) error {
	return whenFree(ctx, node, vmid, func() error {
		if uuid == "" {
			return ErrOtherVM
		}
		_, err := s.VMConfigOf(ctx, node, vmid, uuid)
		return err
	}, step)
}

// whenFree is WhenFree with its own question before each repeat (nil = none, for a step that only reads).
func whenFree(ctx context.Context, node string, vmid int, same, step func() error) error {
	var busy error
	var gone nodeGone
	for attempt := 0; ; attempt++ {
		var err error
		if busy != nil && same != nil {
			err = same()
		}
		if err == nil {
			err = step()
		}
		switch {
		case err == nil:
			return nil
		case busy != nil && ctx.Err() != nil && !errors.Is(err, ErrOtherVM):
			return stayedBusy(busy)
		case !Busy(err) && !IsNodeUnreachable(err):
			return err
		case gone.tooLong(IsNodeUnreachable(err)):
			return stayedBusy(err)
		}
		busy = err
		slog.Warn("pve: a step of a build found its VM or node busy; it is made again", "vmid", vmid, "node", node, "attempt", attempt+1, "reason", busyReason(err))
		if !sleepCtx(ctx, cloneBackoff(attempt)) {
			return stayedBusy(err)
		}
	}
}

// startBusyFor is how long a server that is made waits for its start while it is busy. It exists by then: one that does not
// get its start stays, stopped. A variable for the tests alone.
var startBusyFor = 3 * time.Minute

// startBuilt starts the VM of a whole build. wanted (nil = not asked) is asked before each repeat: the project may have been
// suspended during the wait.
func (s *Service) startBuilt(ctx context.Context, node string, vmid int, uuid string, wanted func(context.Context) error) error {
	wait, cancel := context.WithTimeout(ctx, startBusyFor)
	defer cancel()
	again := false
	return s.WhenFree(wait, node, vmid, uuid, func() error {
		if again {
			if wanted != nil {
				if err := wanted(ctx); err != nil {
					return err
				}
			}
			if st, err := s.C.GetVMStatus(ctx, node, vmid); err != nil || st.Status == "running" {
				return err // a start whose answer was lost
			}
		}
		again = true
		up, err := s.C.StartVM(ctx, node, vmid)
		if err != nil {
			return err
		}
		return s.C.WaitTask(ctx, up)
	})
}

// gaveWay reports that the clone or create of o under vmid failed for a busy storage and left no VM: it may be made again.
func (s *Service) gaveWay(ctx context.Context, vmid int, o CloneOpts, err error) bool {
	return StorageBusy(err) && s.C.vacated(ctx, vmid, o.Name) == nil
}
