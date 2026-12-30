package project

import (
	"context"
	"log/slog"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type pveStaleRowStore interface {
	FindByServiceIDAndExternalID(ctx context.Context, serviceID, externalID string) (*cloud.CloudResource, error)
	DeleteAndArchive(ctx context.Context, res *cloud.CloudResource, now time.Time) error
}

// archiveStalePVERow archives a row still sitting on a vmid PVE just handed out to a new object (the
// old one went away less than a sample ago): the upsert would otherwise give the new object the old
// row and bill item, possibly another project's. The vmid was free when the create started, so only
// a row older than that is stale; a younger one is the sampler having seen this very VM.
func archiveStalePVERow(ctx context.Context, store pveStaleRowStore, cr *cloud.CloudResource, started time.Time) {
	old, err := store.FindByServiceIDAndExternalID(ctx, cr.ServiceID, cr.ExternalID)
	if err != nil || old == nil || (old.CreatedAt != nil && !old.CreatedAt.Before(started)) {
		return
	}
	if err := store.DeleteAndArchive(ctx, old, time.Now().UTC()); err != nil {
		slog.Error("pve create: archive stale row", "externalId", cr.ExternalID, "err", err)
	}
}
