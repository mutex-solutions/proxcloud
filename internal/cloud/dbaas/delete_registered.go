package dbaas

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const acceptanceFinalizer = "proxcloud.io/database-delete-acceptance"

type deleteStore interface {
	PendingDatabaseDeletes(context.Context, string, string, cloud.DatabaseTarget) ([]cloud.PendingDatabaseDelete, error)
	AcceptDatabaseDelete(context.Context, cloud.DatabaseCleanup, cloud.DatabaseTarget, time.Time) error
}

type heldDeleter interface {
	DeleteHeldApplication(context.Context, string, string, string, string) error
}

func (s *Service) startRegisteredDelete(ctx context.Context, a cloud.DatabaseRegistration) error {
	if _, ok := s.cleanup.(deleteStore); !ok {
		return errCleanupIdentity
	}
	if _, ok := s.api.(heldDeleter); !ok {
		return errCleanupIdentity
	}
	app, err := s.api.GetApplication(ctx, a.ArgoNamespace, a.ExternalID)
	if err != nil {
		return err
	}
	if app == nil || digStr(app, "metadata", "uid") != a.ApplicationUID || dig(app, "metadata", "deletionTimestamp") != nil {
		return errCleanupIdentity
	}
	c, _, err := s.bindCleanup(ctx, a.ProjectID, a.ExternalID, a.RowID, app)
	if err != nil {
		return err
	}
	// The original row now owns the intent and the billing hold. The periodic
	// sweep can resume even if this request never reaches the first PATCH.
	return s.driveAcceptance(ctx, cloud.PendingDatabaseDelete{Subject: *c, CreateOperation: a.OperationID})
}

func (s *Service) resumeRegisteredDeletes(ctx context.Context, projectID string) (int, error) {
	store, ok := s.cleanup.(deleteStore)
	if !ok {
		if s.cfg.Lifecycle != nil {
			return 0, errCleanupIdentity
		}
		return 0, nil
	}
	rows, err := store.PendingDatabaseDeletes(ctx, s.serviceID, projectID, s.target())
	if err != nil {
		return 0, err
	}
	var errs []error
	pending := len(rows)
	for _, row := range rows {
		if row.AcceptedAt != nil {
			done, err := s.finishRegisteredDelete(ctx, row)
			if err != nil {
				errs = append(errs, fmt.Errorf("database %s: %w", row.Subject.ExternalID, err))
			}
			if done {
				pending--
			}
			continue
		}
		if err := s.driveAcceptance(ctx, row); err != nil {
			errs = append(errs, fmt.Errorf("database %s: %w", row.Subject.ExternalID, err))
		}
	}
	return pending, errors.Join(errs...)
}

// Once the operation finalizer is on the Application a zero-grace delete
// cannot lose its timestamp, even if the process dies before the response.
// A retry reads the same incarnation and never resends a terminating delete.
func (s *Service) driveAcceptance(ctx context.Context, row cloud.PendingDatabaseDelete) error {
	c := row.Subject
	if c.ServiceID != s.serviceID || c.ArgoNamespace != s.cfg.ArgoNamespace || c.Namespace != NamespaceFor(c.ProjectID) || !restoreDatabaseID.MatchString(c.ExternalID) || row.CreateOperation == "" {
		return errCleanupIdentity
	}
	app, err := s.api.GetApplication(ctx, c.ArgoNamespace, c.ExternalID)
	if err != nil {
		return err
	}
	if app == nil && row.AcceptedAt != nil {
		return s.endRebuild(ctx, c.ProjectID, c.ExternalID)
	}
	if err := s.checkCleanupApplication(&c, app); err != nil {
		return err
	}
	marker, err := s.api.GetCore(ctx, "secrets", c.Namespace, MarkerSecretName(c.ExternalID))
	if err != nil {
		return err
	}
	if !s.cleanupObject(marker, c.ProjectID, c.Namespace, MarkerSecretName(c.ExternalID)) || digStr(marker, "metadata", "uid") != c.MarkerUID || digStr(marker, "metadata", "annotations", createOperation) != row.CreateOperation {
		return errCleanupIdentity
	}
	old, err := s.markerCleanup(marker, c.Namespace, c.ProjectID, c.ExternalID)
	if err != nil || old != nil && *old != c {
		return errCleanupIdentity
	}
	if old == nil {
		if row.AcceptedAt != nil || dig(app, "metadata", "deletionTimestamp") != nil {
			return errCleanupIdentity
		}
		if err := s.noteDelete(ctx, c.ProjectID, c.ExternalID, app, &c, digStr(marker, "metadata", "resourceVersion")); err != nil {
			return err
		}
	}
	if dig(app, "metadata", "deletionTimestamp") == nil {
		if row.AcceptedAt != nil {
			return errCleanupIdentity
		}
		app, err = s.armDatabaseDelete(ctx, c, app)
		if err != nil {
			return err
		}
		api, ok := s.api.(heldDeleter)
		if !ok {
			return errCleanupIdentity
		}
		if err := api.DeleteHeldApplication(ctx, c.ArgoNamespace, c.ExternalID, c.ApplicationUID, digStr(app, "metadata", "resourceVersion")); err != nil {
			return err
		}
		app, err = s.api.GetApplication(ctx, c.ArgoNamespace, c.ExternalID)
		if err != nil {
			return err
		}
	}
	if err := s.checkCleanupApplication(&c, app); err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, digStr(app, "metadata", "deletionTimestamp"))
	if err != nil || digStr(app, "metadata", "annotations", cleanupOperation) != c.OperationID {
		return errCleanupIdentity
	}
	if grace := dig(app, "metadata", "deletionGracePeriodSeconds"); grace != nil && grace != float64(0) {
		return errCleanupIdentity
	}
	finalizers, _ := dig(app, "metadata", "finalizers").([]any)
	if row.AcceptedAt == nil {
		if !slices.Contains(finalizers, any(acceptanceFinalizer)) {
			return errCleanupIdentity
		}
		if err := s.cleanup.(deleteStore).AcceptDatabaseDelete(ctx, c, s.target(), at.UTC()); err != nil {
			return err
		}
	} else if !row.AcceptedAt.Equal(at) {
		return errCleanupIdentity
	}
	s.endSync(ctx, app, c.ExternalID)
	s.deleteEngineObject(ctx, app, c.Namespace, c.ExternalID)
	if c.Engine == EnginePostgreSQL {
		if err := s.endRebuild(ctx, c.ProjectID, c.ExternalID); err != nil {
			return err
		}
	}
	if slices.Contains(finalizers, any(acceptanceFinalizer)) {
		keep := slices.DeleteFunc(slices.Clone(finalizers), func(v any) bool { return v == acceptanceFinalizer })
		_, err = s.patchDatabaseFinalizers(ctx, c, app, keep)
	}
	return err
}

func (s *Service) armDatabaseDelete(ctx context.Context, c cloud.DatabaseCleanup, app map[string]any) (map[string]any, error) {
	finalizers, _ := dig(app, "metadata", "finalizers").([]any)
	if slices.Contains(finalizers, any(acceptanceFinalizer)) {
		if digStr(app, "metadata", "annotations", cleanupOperation) != c.OperationID {
			return nil, errCleanupIdentity
		}
		return app, nil
	}
	const argo = "resources-finalizer.argocd.argoproj.io"
	finalizers = slices.Clone(finalizers)
	if i := slices.Index(finalizers, any(argo)); i >= 0 {
		if c.Engine == EngineMariaDB {
			finalizers[i] = argo + "/background"
		}
	} else if !slices.Contains(finalizers, any(argo+"/background")) {
		return nil, errCleanupIdentity
	}
	updated, err := s.patchDatabaseFinalizers(ctx, c, app, append(finalizers, acceptanceFinalizer))
	if err != nil {
		return nil, err
	}
	got, _ := dig(updated, "metadata", "finalizers").([]any)
	if s.checkCleanupApplication(&c, updated) != nil || dig(updated, "metadata", "deletionTimestamp") != nil || digStr(updated, "metadata", "annotations", cleanupOperation) != c.OperationID || !slices.Contains(got, any(acceptanceFinalizer)) {
		return nil, errCleanupIdentity
	}
	return updated, nil
}

func (s *Service) patchDatabaseFinalizers(ctx context.Context, c cloud.DatabaseCleanup, app map[string]any, finalizers []any) (map[string]any, error) {
	return s.api.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", c.ArgoNamespace, c.ExternalID, map[string]any{"metadata": map[string]any{
		"uid": c.ApplicationUID, "resourceVersion": digStr(app, "metadata", "resourceVersion"), "finalizers": finalizers,
		"annotations": map[string]any{cleanupOperation: c.OperationID},
	}})
}
