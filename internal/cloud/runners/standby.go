package runners

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// standing reports a pool that keeps its idle target for the customer: standby is charged for that
// configured target, also while the VMs of it boot or run jobs. Three failed boots in a row stop it.
func (p Pool) standing() bool {
	return p.State == Active && p.MinIdle > 0 && p.BootFailures < degradedBoots
}

func standbyFilter(p Pool) pgdoc.M {
	return pgdoc.M{"projectId": p.ProjectID, "serviceId": p.ServiceID, "type": cloud.TypeRunnerStandby, "externalId": "runner-standby-" + p.ID}
}

// followStandby opens or closes the pool's standby row in the transaction that changes the pool. Each
// window is a row of its own with the size it had; the charge reads live and archived ones like any resource.
func (s *Store) followStandby(ctx context.Context, before, after Pool, now time.Time) error {
	switch was := before.standing(); {
	case was && !after.standing():
		_, err := s.cloud.EndRows(ctx, standbyFilter(before), now)
		return err
	case !was:
		return s.openStandby(ctx, after, now)
	}
	return nil
}

// openStandby is a no-op for a pool that has its window open or keeps no standby.
func (s *Store) openStandby(ctx context.Context, p Pool, now time.Time) error {
	if !p.standing() {
		return nil
	}
	var es externalservice.ExternalService
	if _, err := s.db.C("externalService").Get(ctx, p.ServiceID, &es); err != nil {
		return err
	}
	_, err := s.cloud.InsertIfAbsent(ctx, &cloud.CloudResource{ProjectID: p.ProjectID, ServiceID: p.ServiceID, Region: es.PVERegion(),
		Type: cloud.TypeRunnerStandby, ExternalID: "runner-standby-" + p.ID, CreatedAt: &now, UpdatedAt: &now,
		Data: map[string]any{"name": p.Name, "poolId": p.ID, "flavorId": p.FlavorID, "minIdle": p.MinIdle,
			"vcpus": p.Size.VCPUs, "ramMb": p.Size.RAMMiB, "diskGb": p.Size.DiskGiB}})
	return err
}

// NoteUnplaced records a pass that found no room for a pool without a VM. When that lasts for
// StandbyWait the window ends at the first such pass; the next reservation opens a new one. The wait
// keeps a short shortage (another pool's VM is booting) from cutting an hour into two charged ones.
func (s *Store) NoteUnplaced(ctx context.Context, project, id string, now time.Time) error {
	return s.locked(ctx, project, id, func(tc context.Context, p *Pool) error {
		if !p.standing() {
			return nil
		}
		if n, err := s.live(tc, id); err != nil || n > 0 {
			return err
		}
		if p.UnplacedSince.IsZero() {
			p.UnplacedSince = now
			_, err := s.pools.Replace(tc, id, p)
			return err
		}
		if now.Before(p.UnplacedSince.Add(StandbyWait)) {
			return nil
		}
		_, err := s.cloud.EndRows(tc, standbyFilter(*p), p.UnplacedSince)
		return err
	})
}
