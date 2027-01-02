package pve

// startagain.go: a restore, a rollback and a resize stop a running server and start it again at their end. The API can end
// in between, so the server's row keeps from before the stop that the start is still to come, and the sync makes up for it.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// groupsKey encodes the server's pre-restore group rules in its recovery records.
func groupsKey(groups []FirewallRule) string {
	raw, _ := json.Marshal(groups)
	return string(raw)
}

// keepStartAgain writes the record. The server is not stopped without it.
func (s *Service) keepStartAgain(ctx context.Context, rec *cloud.StartAgain) error {
	if s.StartAgain == nil {
		return nil
	}
	return s.StartAgain(ctx, rec)
}

// dropStartAgain ends the record. One that stays costs nothing: the sync looks at the server first.
func (s *Service) dropStartAgain(ctx context.Context) {
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.keepStartAgain(work, nil); err != nil {
		slog.Warn("pve: the record of a server to start again stays for the sync", "err", err)
	}
}

// startAgain starts the server that the caller stopped, and ends the record once Proxmox started it or refused to.
func (s *Service) startAgain(ctx context.Context, vm *ClusterResource) error {
	answered, err := s.startAndWait(ctx, vm)
	if answered {
		s.dropStartAgain(ctx)
	}
	return err
}

// startTries bounds the starts sent in one go while the node is too busy to begin one. The record stays after the last,
// and the sync goes on from there.
const startTries = 5

func (s *Service) startAndWait(ctx context.Context, vm *ClusterResource) (answered bool, err error) {
	up, err := s.C.StartVM(ctx, vm.Node, vm.VMID)
	uuid := ""
	look := func() (runs bool, err error) {
		cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
		if err == nil {
			err = sameVM(ctx, vm, cfg)
		}
		if err != nil {
			return false, err
		}
		now := vmConfigUUID(cfg)
		uuid = cmp.Or(uuid, now)
		if now == "" || now != uuid {
			return false, ErrOtherVM
		}
		if s.MayStart != nil {
			if err := s.MayStart(ctx); err != nil {
				return false, err
			}
		}
		st, err := s.C.GetVMStatus(ctx, vm.Node, vm.VMID)
		return err == nil && st.Status == "running", err
	}
	for try := 1; errors.Is(err, errNoStartTask) && try < startTries; try++ {
		if try == 1 { // which VM it is, before the wait
			if runs, err := look(); runs || err != nil {
				return runs, err
			}
		}
		if !sleepCtx(ctx, cloneBackoff(try)) {
			break
		}
		if runs, err := look(); runs || err != nil {
			return runs, err
		}
		up, err = s.C.StartVM(ctx, vm.Node, vm.VMID)
	}
	if err != nil {
		return startAnswered(ctx, err), err
	}
	// After submission a refused status read is not a refused start.
	err = s.C.WaitTask(ctx, up)
	return err == nil || errors.As(err, new(*TaskFailedError)), err
}

// startAnswered reports whether the restart record has served its purpose.
func startAnswered(ctx context.Context, err error) bool {
	// A busy firewall is a conflict, but the gateway check can retry before starting the VM.
	if errors.Is(err, ErrFirewallLockBusy) || errors.Is(err, ErrFirewallBusy) {
		return false
	}
	var failed *TaskFailedError
	var refused *ConflictError
	var answer *APIError
	return err == nil || errors.As(err, &failed) || errors.As(err, &refused) ||
		errors.As(err, &answer) && answer.Status < 500 && !transientPoll(context.WithoutCancel(ctx), err)
}

type unansweredKey struct{}

// noteUnanswered tells StartStopped that a request of the checks before its start got no answer. Those of a server with an
// ISO make a refusal (ConflictError) of each read that fails, and that refusal is not the last word.
func noteUnanswered(ctx context.Context, err error) {
	if seen, _ := ctx.Value(unansweredKey{}).(*atomic.Bool); seen != nil && !startAnswered(ctx, err) {
		seen.Store(true)
	}
}

// StartStopped starts the server of a record that no action is left to serve. The caller has the server's admission. done =
// the record has served: the server runs, or the start was asked for (up, its task) or refused. Not done = ask again later.
func (s *Service) StartStopped(ctx context.Context, projectID, externalID string, rec cloud.StartAgain) (up UPID, done bool, err error) {
	vm, err := s.ResolveVM(ctx, projectID, externalID)
	if err != nil || vm == nil || vm.NodeDown || vm.StatusErr != nil {
		return "", false, err
	}
	// The stop, the restore or the change of the action that is gone can still run.
	if busy, err := s.C.TaskRunning(ctx, vm.Node, vm.VMID, ""); err != nil || busy {
		return "", false, err
	}
	if vm.PoweredOn() {
		return "", true, nil
	}
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil || len(cfg) == 0 || cfg.Str("lock") != "" {
		return "", false, err
	}
	if restoreCutDown(cfg) {
		return "", true, conflictf("The restore of server %s failed and its disks are gone", vm.Name)
	}
	if (rec.VMUUID != "" || len(rec.Cards) != 0) && !strings.EqualFold(rec.VMUUID, vmConfigUUID(cfg)) {
		return "", true, conflictf("The number of server %s belongs to another VM than the one that was rolled back", vm.Name)
	}
	rememberGateway(vm, cfg)
	if HasTag(vm.Tags, TagGateway) {
		if err := sameVM(ctx, vm, cfg); err != nil {
			return "", false, err
		}
	}
	// A rollback that ended before it set the network back. Another card or address than the snapshot's is from a later
	// attach or detach, and stays.
	rolledBack := len(rec.SnapshotCards) != 0
	for key, value := range rec.SnapshotCards {
		has, _, _ := strings.Cut(cfg.Str(key), ",")
		was, _, _ := strings.Cut(value, ",")
		rolledBack = rolledBack && has == was
	}
	if rolledBack {
		if err := s.setNetworkBack(ctx, vm, rec.Cards); err != nil {
			return "", false, err
		}
	}
	if rec.Groups != "" {
		rules, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
		if err != nil {
			return "", false, err
		}
		groups := groupRules(rules)
		if HasTag(vm.Tags, TagGateway) {
			var saved []FirewallRule
			if err := json.Unmarshal([]byte(rec.Groups), &saved); err != nil {
				return "", false, err
			}
			scopeGatewayGroups(vm, saved)
			scopeGatewayGroups(vm, groups)
			rec.Groups = groupsKey(saved)
		}
		if groupsKey(groups) != rec.Groups {
			return "", true, conflictf("The security groups of server %s are not those from before its restore. Check them, then start it", vm.Name)
		}
		if err := s.restoreEgress(ctx, vm); err != nil {
			return "", false, err
		}
	}
	// Not PowerAction: it asks for the power state again, and when the node does not answer it goes by the cluster list, which
	// can still say that the server runs.
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	var unanswered atomic.Bool
	if err := s.beforeMediaStart(context.WithValue(ctx, unansweredKey{}, &unanswered), projectID, vm, false); err != nil {
		return "", startAnswered(ctx, err) && !unanswered.Load(), err
	}
	up, err = s.C.StartVM(ctx, vm.Node, vm.VMID)
	return up, startAnswered(ctx, err), err
}
