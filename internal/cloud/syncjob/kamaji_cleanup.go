package syncjob

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// No insert or upsert: a row removed during a list must stay removed. Both
// methods compare the entire pre-list snapshot under the row lock.
type kamajiCleanupStore interface {
	UpdateIfUnchanged(context.Context, *cloud.CloudResource, *cloud.CloudResource) (bool, error)
	DeleteAndArchiveIfUnchanged(context.Context, *cloud.CloudResource, time.Time) (bool, error)
}

func applyKamajiCleanup(ctx context.Context, store kamajiCleanupStore, before, list []cloud.CloudResource, now time.Time, grace time.Duration) (int, error) {
	byID := make(map[string]cloud.CloudResource, len(list))
	for _, item := range list {
		if _, duplicate := byID[item.ExternalID]; duplicate || item.ExternalID == "" || item.Type != cloud.TypeKubernetesCluster {
			return 0, errors.New("invalid Kamaji cleanup list")
		}
		byID[item.ExternalID] = item
	}
	updated := 0
	for i := range before {
		old := &before[i]
		if old.Type != cloud.TypeKubernetesCluster || old.ID == "" || old.ExternalID == "" || old.Moving(now) ||
			old.UpdatedAt != nil && !old.UpdatedAt.Before(now) {
			continue
		}
		item, present := byID[old.ExternalID]
		if !present {
			if old.CreatedAt != nil && now.Sub(*old.CreatedAt) < grace {
				continue
			}
			if _, err := store.DeleteAndArchiveIfUnchanged(ctx, old, now); err != nil && !errors.Is(err, cloud.ErrClusterLifecycle) {
				return updated, err
			}
			continue
		}
		if item.ProjectID != old.ProjectID || reflect.DeepEqual(old.Data, item.Data) {
			continue
		}
		next := *old
		next.Data, next.UpdatedAt = item.Data, &now
		next.ObservedClusterUID, next.ObservedClusterTarget = item.ObservedClusterUID, item.ObservedClusterTarget
		changed, err := store.UpdateIfUnchanged(ctx, old, &next)
		if err != nil {
			return updated, err
		}
		if changed {
			updated++
		}
	}
	return updated, nil
}
