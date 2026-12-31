package syncjob

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

var errNetworkChanging = errors.New("a network change ran while the subnets were read")

// networkRows is the sync of a project's networks. A removal takes a subnet off its row and the project's file share
// exports before it stages the change, so a list from before the change must not put the subnet back: the exports would
// follow the row, and the range may be another project's by then. A row gets a subnet only from a list during which
// nobody held the sdn-apply lock; the change's own write or the next sync adds a real one.
type networkRows struct {
	*pve.NetworkSyncProvider
	sdnLock *lock.ShedLock // nil: no network change runs
	since   time.Time
}

func (p *networkRows) List(ctx context.Context) ([]cloud.CloudResource, error) {
	if p.sdnLock != nil {
		p.since = p.sdnLock.Now(ctx)
	}
	return p.NetworkSyncProvider.List(ctx)
}

// VerifyInventory runs between the read of the cached rows and the writes, which are held to those rows: a change that
// takes the lock after the question here changes the row, and the write is refused.
func (p *networkRows) VerifyInventory(ctx context.Context, cached, listed []cloud.CloudResource) error {
	if err := p.NetworkSyncProvider.VerifyInventory(ctx, cached, listed); err != nil || p.sdnLock == nil {
		return err
	}
	for i := range listed {
		at := slices.IndexFunc(cached, func(cr cloud.CloudResource) bool { return cr.ExternalID == listed[i].ExternalID })
		if at < 0 {
			continue
		}
		had := pve.NetworkCIDRs(&cached[at])
		if !slices.ContainsFunc(pve.NetworkCIDRs(&listed[i]), func(cidr string) bool { return !slices.Contains(had, cidr) }) {
			continue
		}
		held, err := p.sdnLock.HeldSince(ctx, project.SDNApplyLockName, p.since)
		if err == nil && held {
			err = errNetworkChanging
		}
		return err
	}
	return nil
}
