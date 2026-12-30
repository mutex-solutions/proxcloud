package csigw

import (
	"context"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

var errClusterNotDrained = errors.New("CSI ownership or drain not verified; keep the cluster and its claims")

func admissionMatches(before, current *Credential) bool {
	return before != nil && current != nil && current.RevokedAt == nil && before.ID == current.ID && before.ProjectID == current.ProjectID && before.ComputeServiceID == current.ComputeServiceID && before.Pool == current.Pool && before.SecretSHA256 == current.SecretSHA256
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
	return s.Locked(ctx, "csigw-quota:"+compute+"/"+project, func(tc context.Context) error {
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
