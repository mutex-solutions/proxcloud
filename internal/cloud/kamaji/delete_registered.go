package kamaji

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	clusterDeleteAnnotation = "proxcloud.io/cluster-delete-operation"
	clusterDeleteFinalizer  = "proxcloud.io/cluster-delete-acceptance"
	argoCascade             = "resources-finalizer.argocd.argoproj.io"
)

type releaseStore interface {
	LifecycleStore
	PendingClusterDeletes(context.Context, string, string) ([]cloud.ClusterLifecycle, error)
	BeginClusterDelete(context.Context, cloud.ClusterLifecycle, string) error
	AcceptClusterDelete(context.Context, cloud.ClusterLifecycle, time.Time) error
	RecordClusterRelease(context.Context, cloud.ClusterLifecycle, string, time.Time) error
}

type releaseAPI interface {
	GetCore(context.Context, string, string, string) (map[string]any, error)
	DeleteClusterSecret(context.Context, string, string, string, string) error
	DeleteHeldApplication(context.Context, string, string, string, string) error
	ClusterObjectsLeft(context.Context, string, string) (bool, error)
}

var _ releaseAPI = (*kamajik8s.Client)(nil)

func (s *Service) checkRelease(ctx context.Context, a cloud.ClusterLifecycle) error {
	if !a.Confirmed() || !registeredID.MatchString(a.ClusterID) || a.ServiceID != s.serviceID || a.ArgoNamespace != s.cfg.ArgoNamespace || s.cfg.Lifecycle == nil || *s.cfg.Lifecycle != a.Target || a.SecretUIDs[CloudSecretName(a.ClusterID)] == "" {
		return cloud.ErrClusterLifecycle
	}
	if err := s.checkRegistrationTarget(ctx); err != nil {
		return err
	}
	current, err := s.LifecycleStore.LookupClusterLifecycle(ctx, s.serviceID, a.ProjectID, a.ClusterID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current, &a) {
		return cloud.ErrClusterLifecycle
	}
	return s.guardWorkers(ctx, a.ProjectID, a.ClusterID, a.ApplicationUID)
}

// DeleteClusterRow is the portal's entry. A registered operation must keep
// the original row, including after a timed-out request or a failed enqueue.
func (s *Service) DeleteClusterRow(ctx context.Context, project string, row *cloud.CloudResource) (bool, error) {
	if row == nil || row.Type != cloud.TypeKubernetesCluster || row.ProjectID != project || row.ServiceID != s.serviceID {
		return false, cloud.ErrClusterLifecycle
	}
	if s.LifecycleStore == nil {
		if s.cfg.Lifecycle != nil {
			return false, cloud.ErrClusterLifecycle
		}
		return false, s.DeleteCluster(ctx, project, row.ExternalID)
	}
	work, unlock, err := s.HoldApp(ctx, row.ExternalID)
	if err != nil {
		return false, err
	}
	defer unlock()
	a, err := s.LifecycleStore.LookupClusterLifecycle(work, s.serviceID, project, row.ExternalID)
	if err != nil {
		return false, err
	}
	if a == nil {
		return false, s.DeleteCluster(work, project, row.ExternalID)
	}
	if a.RowID != row.ID || !a.Confirmed() {
		return true, cloud.ErrClusterLifecycle
	}
	if err := s.checkRelease(work, *a); err != nil {
		return true, err
	}
	if a.DeleteID != "" {
		return true, nil
	}
	store, ok := s.LifecycleStore.(releaseStore)
	api, hasAPI := s.api.(releaseAPI)
	if !ok || !hasAPI || s.ReleaseRegistered == nil || s.CheckRegistered == nil || s.ArchiveRegistered == nil {
		return true, cloud.ErrClusterLifecycle
	}
	app, err := s.api.GetApplication(work, a.ArgoNamespace, a.ClusterID)
	if err != nil {
		return true, err
	}
	if !s.ownedApp(app, a) || dig(app, "metadata", "deletionTimestamp") != nil || dig(app, "metadata", "annotations", clusterDeleteAnnotation) != nil {
		return true, cloud.ErrClusterLifecycle
	}
	if _, err := s.checkClusterSecrets(work, api, *a, true); err != nil {
		return true, err
	}
	if err := s.CheckRegistered(work, *a); err != nil {
		return true, err
	}
	if err := s.guardWorkers(work, project, a.ClusterID, a.ApplicationUID); err != nil {
		return true, err
	}
	op := pgdoc.NewID()
	if err := store.BeginClusterDelete(work, *a, op); err != nil {
		return true, err
	}
	started := *a
	started.DeleteID = op
	return true, s.acceptCluster(work, api, store, started, app)
}

func (s *Service) sweepRegistered(ctx context.Context, project string) (int, error) {
	store, ok := s.LifecycleStore.(releaseStore)
	if !ok {
		if s.cfg.Lifecycle != nil {
			return 1, cloud.ErrClusterLifecycle
		}
		return 0, nil
	}
	rows, err := store.PendingClusterDeletes(ctx, s.serviceID, project)
	if err != nil {
		return 1, err
	}
	pending := len(rows)
	var errs []error
	for _, a := range rows {
		done, err := s.resumeCluster(ctx, a)
		if errors.Is(err, ErrAppBusy) {
			continue // the release job is at this cluster: pending, not failed
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("cluster %s: %w", a.ClusterID, err))
		} else if done {
			pending--
		}
	}
	return pending, errors.Join(errs...)
}

func (s *Service) resumeCluster(ctx context.Context, a cloud.ClusterLifecycle) (bool, error) {
	store, ok := s.LifecycleStore.(releaseStore)
	api, hasAPI := s.api.(releaseAPI)
	if !ok || !hasAPI || s.ReleaseRegistered == nil || a.DeleteID == "" {
		return false, cloud.ErrClusterLifecycle
	}
	work, unlock, err := s.HoldApp(ctx, a.ClusterID)
	if err != nil {
		return false, err
	}
	defer unlock()
	// Whoever had the lock before may have moved this release on, or ended it. Only its progress may differ.
	current, err := s.LifecycleStore.LookupClusterLifecycle(work, s.serviceID, a.ProjectID, a.ClusterID)
	if err != nil {
		return false, err
	}
	if current == nil {
		return false, nil // archived: the next look finds nothing left
	}
	same := *current
	same.AcceptedAt, same.ReleasedAt, same.MarkerRevision = a.AcceptedAt, a.ReleasedAt, a.MarkerRevision
	if !reflect.DeepEqual(same, a) {
		return false, cloud.ErrClusterLifecycle
	}
	a = *current
	if err := s.checkRelease(work, a); err != nil {
		return false, err
	}
	app, err := s.api.GetApplication(work, a.ArgoNamespace, a.ClusterID)
	if err != nil {
		return false, err
	}
	if app != nil {
		if a.ReleasedAt != nil || !s.ownedApp(app, &a) {
			return false, cloud.ErrClusterLifecycle
		}
		return false, s.acceptCluster(work, api, store, a, app)
	}
	if a.AcceptedAt == nil {
		return false, cloud.ErrClusterLifecycle
	}
	return s.finishCluster(work, api, store, a)
}

// An operation finalizer keeps the original zero-grace acceptance time
// recoverable. A missing Application cannot establish acceptance.
func (s *Service) acceptCluster(ctx context.Context, api releaseAPI, store releaseStore, a cloud.ClusterLifecycle, app map[string]any) error {
	if err := s.checkRelease(ctx, a); err != nil {
		return err
	}
	if _, err := s.checkClusterSecrets(ctx, api, a, dig(app, "metadata", "deletionTimestamp") == nil); err != nil {
		return err
	}
	patch := func(finalizers []any) (map[string]any, error) {
		if err := s.guardWorkers(ctx, a.ProjectID, a.ClusterID, a.ApplicationUID); err != nil {
			return nil, err
		}
		return s.api.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", a.ArgoNamespace, a.ClusterID, map[string]any{"metadata": map[string]any{
			"uid": a.ApplicationUID, "resourceVersion": digStr(app, "metadata", "resourceVersion"), "finalizers": finalizers, "annotations": map[string]any{clusterDeleteAnnotation: a.DeleteID}}})
	}
	finalizers, _ := dig(app, "metadata", "finalizers").([]any)
	if dig(app, "metadata", "deletionTimestamp") == nil {
		if a.AcceptedAt != nil || !slices.Contains(finalizers, any(argoCascade)) {
			return cloud.ErrClusterLifecycle
		}
		// A resumed intent may be much older than the original preflight.
		if s.CheckRegistered == nil {
			return cloud.ErrClusterLifecycle
		}
		if err := s.CheckRegistered(ctx, a); err != nil {
			return err
		}
		// Recheck volume admission under its quota lock after committing intent
		// and before the first Application mutation. Never delete a disk here.
		if a.SecretUIDs[CSIGatewaySecretName(a.ClusterID)] != "" {
			if s.CloseRegisteredCSI == nil {
				return cloud.ErrClusterLifecycle
			}
			if err := s.guardWorkers(ctx, a.ProjectID, a.ClusterID, a.ApplicationUID); err != nil {
				return err
			}
			if err := s.CloseRegisteredCSI(ctx, a); err != nil {
				return err
			}
		}
		if !slices.Contains(finalizers, any(clusterDeleteFinalizer)) {
			if dig(app, "metadata", "annotations", clusterDeleteAnnotation) != nil {
				return cloud.ErrClusterLifecycle
			}
			updated, err := patch(append(slices.Clone(finalizers), clusterDeleteFinalizer))
			if err != nil {
				return err
			}
			app = updated
		}
		finalizers, _ = dig(app, "metadata", "finalizers").([]any)
		if !s.ownedApp(app, &a) || digStr(app, "metadata", "annotations", clusterDeleteAnnotation) != a.DeleteID || !slices.Contains(finalizers, any(clusterDeleteFinalizer)) || !slices.Contains(finalizers, any(argoCascade)) || dig(app, "metadata", "deletionTimestamp") != nil {
			return cloud.ErrClusterLifecycle
		}
		if err := s.checkRelease(ctx, a); err != nil {
			return err
		}
		if _, err := s.checkClusterSecrets(ctx, api, a, true); err != nil {
			return err
		}
		if err := api.DeleteHeldApplication(ctx, a.ArgoNamespace, a.ClusterID, a.ApplicationUID, digStr(app, "metadata", "resourceVersion")); err != nil {
			return err
		}
		current, err := s.api.GetApplication(ctx, a.ArgoNamespace, a.ClusterID)
		if err != nil {
			return err
		}
		app = current
	}
	if !s.ownedApp(app, &a) || digStr(app, "metadata", "annotations", clusterDeleteAnnotation) != a.DeleteID {
		return cloud.ErrClusterLifecycle
	}
	if grace := dig(app, "metadata", "deletionGracePeriodSeconds"); grace != nil && grace != float64(0) {
		return cloud.ErrClusterLifecycle
	}
	at, err := time.Parse(time.RFC3339Nano, digStr(app, "metadata", "deletionTimestamp"))
	if err != nil {
		return cloud.ErrClusterLifecycle
	}
	finalizers, _ = dig(app, "metadata", "finalizers").([]any)
	if a.AcceptedAt == nil {
		if !slices.Contains(finalizers, any(clusterDeleteFinalizer)) {
			return cloud.ErrClusterLifecycle
		}
		if err := store.AcceptClusterDelete(ctx, a, at.UTC()); err != nil {
			return err
		}
	} else if !a.AcceptedAt.Equal(at) {
		return cloud.ErrClusterLifecycle
	}
	if slices.Contains(finalizers, any(clusterDeleteFinalizer)) {
		_, err = patch(slices.DeleteFunc(slices.Clone(finalizers), func(v any) bool { return v == clusterDeleteFinalizer }))
	}
	return err
}
