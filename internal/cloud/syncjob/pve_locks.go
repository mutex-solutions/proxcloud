package syncjob

// pve_locks.go: a backup or a snapshot whose node or worker dies leaves its lock on the VM (pve.LeftLocks). The customer can
// then do nothing with the server, its metering may go on without a word, and only the operator can take the lock away.

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// checkLeftLocks keeps which locks of page no task holds, and announces each once, when every sample of
// cloud.LeftLockAfter has seen it so. A sample that cannot tell starts that time again, and says nothing against a lock
// that was announced. Nothing is unlocked here.
func (j *Job) checkLeftLocks(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, page []pve.ClusterResource) {
	state, err := j.cloud.MeterState(ctx, es.ID)
	if err != nil {
		j.log.Error("syncjob: read meter state", "serviceId", es.ID, "err", err)
		return
	}
	was := map[string]cloud.LeftLock{}
	if state != nil && state.Locks != nil {
		was = state.Locks
	}
	left, unsure, err := ps.C.LeftLocks(ctx, page)
	if err != nil {
		j.log.Warn("syncjob: cannot tell whether a task is at work on a locked VM", "serviceId", es.ID, "err", err)
	}
	now := j.now()
	next := map[string]cloud.LeftLock{}
	for _, r := range left {
		id := strconv.Itoa(r.VMID)
		l := was[id]
		if l.Node != r.Node || l.Lock != r.Lock || l.AlertedAt == nil && now.Sub(l.At) > cloud.LeftLockAfter {
			l = cloud.LeftLock{Since: now}
		}
		l.Name, l.Node, l.Lock, l.At = r.Name, r.Node, r.Lock, now
		l.ProjectID, l.Project = "", ""
		if pid, ok := strings.CutPrefix(r.Pool, ps.PoolPrefix); ok && pid != "" {
			// Whatever its status: a disabled project's VM is somebody's too, and a left lock holds up the end of a project.
			if p, err := j.projects.FindByID(ctx, pid); err != nil {
				j.log.Warn("syncjob: read the project of a locked VM", "serviceId", es.ID, "project", pid, "err", err)
				l.ProjectID = pid
			} else if p != nil {
				l.ProjectID, l.Project = p.ID, p.Name
			}
		}
		if l.AlertedAt == nil && now.Sub(l.Since) >= cloud.LeftLockAfter {
			l.AlertedAt = &now
			j.log.Error("a VM is locked and no task is at work on it: nothing can be done with it until the lock is taken away. Check the VM on its node, then run qm unlock there",
				"alert", "pve_lock_left", "serviceId", es.ID, "service", es.Name, "project", l.ProjectID, "vmid", r.VMID, "name", r.Name, "node", r.Node, "lock", r.Lock, "since", l.Since)
			j.providerAudit(es, "VM_LOCK_LEFT", audit.OutcomeFailure, "VM "+id+" on node "+r.Node+" is locked ("+r.Lock+") and no task is at work on it", now, lockAbout(id, l))
		}
		next[id] = l
	}
	for _, id := range slices.Sorted(maps.Keys(was)) {
		l := was[id]
		if _, stays := next[id]; stays || l.AlertedAt == nil {
			continue
		}
		// A task that began later does not have the lock: Proxmox refuses it on a locked VM. A site's backup job of several VMs,
		// or a clone of another VM, would else end and repeat the announcement each night.
		// ponytail: unlocked and locked anew by a real task between two samples, it stays named until that task ends.
		if vmid, _ := strconv.Atoi(id); unsure[vmid] == l.Lock {
			next[id] = l
			continue
		}
		j.log.Info("the lock that was left on a VM is gone", "serviceId", es.ID, "service", es.Name, "project", l.ProjectID, "vmid", id, "node", l.Node, "lock", l.Lock)
		j.providerAudit(es, "VM_LOCK_GONE", audit.OutcomeSuccess, "", now, lockAbout(id, l))
	}
	if len(was)+len(next) == 0 {
		return
	}
	if err := j.cloud.SetMeterFields(ctx, es.ID, pgdoc.M{"locks": next}); err != nil {
		j.log.Error("syncjob: save the locks that were left", "serviceId", es.ID, "err", err)
	}
}

func lockAbout(id string, l cloud.LeftLock) map[string]any {
	return map[string]any{"vmid": id, "name": l.Name, "node": l.Node, "lock": l.Lock, "projectId": l.ProjectID, "project": l.Project}
}
