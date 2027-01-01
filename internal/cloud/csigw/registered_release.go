package csigw

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

var errClusterNotDrained = errors.New("CSI ownership or drain not verified; keep the cluster and its claims")

func admissionMatches(before, current *Credential) bool {
	return before != nil && current != nil && current.RevokedAt == nil && before.ID == current.ID && before.ProjectID == current.ProjectID && before.ComputeServiceID == current.ComputeServiceID && before.Pool == current.Pool && before.SecretSHA256 == current.SecretSHA256
}

// SettleTasks asks Proxmox for the cluster's tasks that no poll finished and applies the result of those that stopped, so
// a task the cluster never asked about again does not hold its delete. clients build the clients of the compute provider
// to ask with, in turn: Proxmox shows a token its own tasks alone, and the portal's every task where it has Sys.Audit.
func (s *Store) SettleTasks(ctx context.Context, cluster, compute string, clients ...func(context.Context, string) (*pve.Client, error)) error {
	var open []Task
	if err := s.tasks.Find(ctx, pgdoc.M{"clusterId": cluster, "done": pgdoc.M{"$ne": true}}, &open); err != nil {
		return err
	}
	for i := range open {
		if _, err := s.settleTask(ctx, &open[i], compute, clients...); err != nil {
			return fmt.Errorf("csigw: task %s: %w", open[i].ID, err)
		}
	}
	return nil
}

// settleTask applies the result of t when Proxmox says that it stopped. runs: it has not.
func (s *Store) settleTask(ctx context.Context, t *Task, compute string, clients ...func(context.Context, string) (*pve.Client, error)) (runs bool, err error) {
	st, err := askTask(ctx, t.ID, compute, clients)
	switch {
	case noSuchTask(err):
		// Proxmox drops the log of an old task, never of a running one. How it ended is unknown, so no volume changes.
		_, err = s.FinishTask(ctx, t.ID)
		return false, err
	case err != nil && time.Now().After(t.ExpiresAt) && nodeRemoved(ctx, pve.UPID(t.ID).Node(), compute, clients):
		// Nothing runs on a node that left the Proxmox cluster, and nobody can tell how the task ended.
		_, err = s.FinishTask(ctx, t.ID)
		return false, err
	case err != nil:
		return false, err
	case st.Status != "stopped":
		return true, nil
	}
	return false, (&Handler{Reg: s}).finish(ctx, t, pve.TaskOK(st.ExitStatus))
}

// RecoverVolumes opens the cluster's closed rows whose disk is still there (Store.reopen), so that the drain check counts
// them, and the cluster deletes them as any other volume. It is an error when that cannot be told of a row, and when the
// disk of a row closed within the grace is still listed: a store may list it for a moment after its delete. gw and portal
// are as in ReleaseCluster.
func (s *Store) RecoverVolumes(ctx context.Context, cluster, compute string, gw, portal func(context.Context, string) (*pve.Client, error)) error {
	cred, err := s.Credential(ctx, cluster)
	if err != nil || cred == nil || cred.RevokedAt != nil {
		return err
	}
	var closed []Volume
	if err := s.vols.Find(ctx, pgdoc.M{"clusterId": cluster, "computeServiceId": compute, "state": StateDeleted}, &closed); err != nil || len(closed) == 0 {
		return err
	}
	cl, err := gw(ctx, compute)
	if errors.Is(err, ErrNoGatewayToken) {
		return nil
	} else if err != nil {
		return err
	}
	c, now := newCensus(cl), time.Now().UTC()
	c.portal = func(ctx context.Context) (*pve.Client, error) { return portal(ctx, compute) }
	for _, v := range closed {
		_, node, err := c.find(ctx, &v)
		switch {
		case errors.Is(err, errNoPlace), err == nil && node == "":
			continue
		case err == nil && v.DeletedAt != nil && now.Sub(*v.DeletedAt) <= creatingGrace:
			err = errors.New("deleted a moment ago and still on its store")
		case err == nil:
			_, err = s.reopen(ctx, c, v, now)
		}
		if err != nil {
			return fmt.Errorf("csigw: closed volume %s: %w", v.VolID, err)
		}
	}
	return nil
}

func noSuchTask(err error) bool {
	var ae *pve.APIError
	return errors.As(err, &ae) && strings.Contains(ae.Error(), "no such task")
}

// nodeRemoved: the provider lists its nodes, and node is none of them. A node that is only offline is listed.
func nodeRemoved(ctx context.Context, node, compute string, clients []func(context.Context, string) (*pve.Client, error)) bool {
	for _, client := range clients {
		cl, err := client(ctx, compute)
		if err != nil {
			continue
		}
		if nodes, err := cl.AllNodes(ctx); err == nil && len(nodes) > 0 {
			return node != "" && !slices.ContainsFunc(nodes, func(n pve.Node) bool { return n.Node == node })
		}
	}
	return false
}

func askTask(ctx context.Context, upid, compute string, clients []func(context.Context, string) (*pve.Client, error)) (st *pve.TaskStatus, err error) {
	err = errors.New("no Proxmox client to ask")
	for _, client := range clients {
		var cl *pve.Client
		if cl, err = client(ctx, compute); err != nil {
			continue
		}
		if st, err = cl.TaskStatus(ctx, pve.UPID(upid)); err == nil || noSuchTask(err) {
			return st, err
		}
	}
	return nil, err
}

// A volume name, even an exact volid, does not prove the incarnation or that
// an outstanding attachment finished. Registered deletion never dispatches a
// storage delete. All volumes and tasks must be drained by their normal owner.
func (s *Store) CheckClusterDrained(ctx context.Context, cluster, project, compute, pool string, required bool) error {
	c, err := s.Credential(ctx, cluster)
	if err != nil {
		return err
	}
	if (c != nil) != required || c != nil && (c.ID != cluster || c.ProjectID != project || c.ComputeServiceID != compute || c.Pool != pool) {
		return errClusterNotDrained
	}
	for _, check := range []struct {
		store  *pgdoc.Store
		filter pgdoc.M
	}{
		{s.vols, pgdoc.M{"clusterId": cluster, "state": pgdoc.M{"$ne": StateDeleted}}},
		{s.tasks, pgdoc.M{"clusterId": cluster, "done": pgdoc.M{"$ne": true}}},
	} {
		pending, err := check.store.Exists(ctx, check.filter)
		if err != nil {
			return err
		}
		if pending {
			return errClusterNotDrained
		}
	}
	return ctx.Err()
}

// Close admission under the same quota lock that inserts a new volume. An
// already-authorized request must recheck revocation under that lock too.
func (s *Store) CloseDrainedCluster(ctx context.Context, cluster, project, compute, pool string) error {
	for _, store := range []*pgdoc.Store{s.creds, s.vols, s.tasks} {
		if err := store.Ensure(ctx); err != nil {
			return err
		}
	}
	return s.Locked(ctx, quotaLock(compute, project), func(tc context.Context) error {
		if err := s.CheckClusterDrained(tc, cluster, project, compute, pool, true); err != nil {
			return err
		}
		ok, err := s.creds.SetFieldsOne(tc, pgdoc.M{"_id": cluster, "projectId": project, "computeServiceId": compute, "pool": pool}, pgdoc.M{"revokedAt": time.Now().UTC()}, nil)
		if err == nil && !ok {
			return errClusterNotDrained
		}
		return err
	})
}
