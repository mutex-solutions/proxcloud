package externalservice

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const PVESDNReloadFailuresKey = "sdnReloadFailures"

type sdnReloadFailure struct {
	Start  int64  `json:"start"`
	Reason string `json:"reason"`
}

func (e *ExternalService) sdnReloadFailures() map[string]sdnReloadFailure {
	failures := make(map[string]sdnReloadFailure)
	e.leaf(PVESDNReloadFailuresKey, &failures)
	return failures
}

// PVESDNReloadWarnings is the operator's view of the last failed apply on each affected node.
func (e *ExternalService) PVESDNReloadWarnings() []string {
	failures := e.sdnReloadFailures()
	var warnings []string
	for _, node := range slices.Sorted(maps.Keys(failures)) {
		warnings = append(warnings, fmt.Sprintf("Proxmox node %s could not reload networking after an SDN apply: %s. Repair /etc/network/interfaces on the node, then run `pvesh set /cluster/sdn` or a provider sync that reapplies SDN.", node, failures[node].Reason))
	}
	return warnings
}

// RefreshPVESDNReloads is best effort and holds no SDN write lock. Serialize the read and update across portal
// replicas so the same failed task is logged once. A warning clears on a matched successful reload or when the
// node is no longer in the cluster.
func (s *Service) RefreshPVESDNReloads(ctx context.Context, es *ExternalService, c *pve.Client, log *slog.Logger) error {
	return s.repo.db.WithTryAdvisoryLock(ctx, "pve-sdn-reloads:"+es.ID, func(ctx context.Context) error {
		live, err := s.repo.FindByID(ctx, es.ID)
		if err != nil || live == nil || live.IsDisabled() || RawPVEObservationGeneration(live) != es.ObservationGeneration {
			return err
		}
		read, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		prev := live.sdnReloadFailures()
		members, tasks := c.SDNReloads(read)
		next := mergeSDNReloads(prev, members, tasks, func(task pve.NodeTask) string { return c.SDNReloadFailure(read, task) })
		if maps.Equal(prev, next) {
			return nil
		}
		written := false
		if err := s.repo.db.WithTx(ctx, func(ctx context.Context) error {
			var current ExternalService
			ok, err := s.repo.col.GetForUpdate(ctx, es.ID, &current)
			if err != nil || !ok || RawPVEObservationGeneration(&current) != es.ObservationGeneration {
				return err
			}
			written, err = s.repo.col.SetByID(ctx, es.ID, pgdoc.M{"config." + PVESDNReloadFailuresKey: next}, nil)
			return err
		}); err != nil {
			return err
		}
		if written {
			for node, failure := range next {
				if failure != prev[node] {
					log.Warn("Proxmox node could not reload networking after an SDN apply", "serviceId", es.ID, "node", node, "reason", failure.Reason)
				}
			}
		}
		return nil
	})
}

func mergeSDNReloads(prev map[string]sdnReloadFailure, members map[string]struct{}, tasks map[string]pve.NodeTask, reason func(pve.NodeTask) string) map[string]sdnReloadFailure {
	next := make(map[string]sdnReloadFailure, len(prev))
	for node, failure := range prev {
		if _, present := members[node]; len(members) == 0 || present {
			next[node] = failure
		}
	}
	for node, task := range tasks {
		if task.StartTime <= prev[node].Start {
			continue // an unreadable parent list can expose only older tasks
		}
		if pve.TaskOK(task.Status) {
			delete(next, node)
		} else {
			next[node] = sdnReloadFailure{Start: task.StartTime, Reason: reason(task)}
		}
	}
	return next
}
