package dbaas

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

type CleanupStore interface {
	BindDatabaseCleanup(context.Context, cloud.DatabaseCleanup) (cloud.DatabaseCleanup, error)
	RecordDatabaseServiceCheck(context.Context, cloud.DatabaseServiceCheck) error
}

// SetCleanupStore is shared by project deletes, teardown and the periodic reaper.
func (s *Service) SetCleanupStore(store CleanupStore) { s.cleanup = store }

const (
	cleanupRow         = "proxcloud.io/cleanup-row"
	cleanupOperation   = "proxcloud.io/cleanup-operation"
	cleanupApplication = "proxcloud.io/cleanup-application-uid"
	cleanupMarker      = "proxcloud.io/cleanup-marker-uid"
)

var errCleanupIdentity = errors.New("dbaas: incomplete or changed database cleanup identity")

func (s *Service) cleanupObject(obj map[string]any, projectID, ns, name string) bool {
	return managedBy(obj) && digStr(obj, "metadata", "labels", LabelProject) == projectID &&
		digStr(obj, "metadata", "labels", LabelService) == s.serviceID &&
		digStr(obj, "metadata", "namespace") == ns && digStr(obj, "metadata", "name") == name &&
		strings.TrimSpace(digStr(obj, "metadata", "uid")) != "" &&
		strings.TrimSpace(digStr(obj, "metadata", "resourceVersion")) != ""
}

// The marker is a retry cursor, not an authority. The archived row must agree
// with every field before the sweep can record the observation.
func (s *Service) markerCleanup(sec map[string]any, ns, projectID, dbID string) (*cloud.DatabaseCleanup, error) {
	a, _ := dig(sec, "metadata", "annotations").(map[string]any)
	var tagged bool
	for _, k := range []string{cleanupRow, cleanupOperation, cleanupApplication, cleanupMarker} {
		if _, exists := a[k]; exists {
			tagged = true
			if strings.TrimSpace(digStr(a, k)) == "" {
				return nil, errCleanupIdentity
			}
		}
	}
	if !tagged {
		return nil, nil // legacy marker or a create that never reached its Application
	}
	if s.cleanup == nil || ns != NamespaceFor(projectID) || !s.cleanupObject(sec, projectID, ns, MarkerSecretName(dbID)) ||
		digStr(a, cleanupMarker) != digStr(sec, "metadata", "uid") || digStr(a, cleanupRow) == "" ||
		digStr(a, cleanupOperation) == "" || digStr(a, cleanupApplication) == "" || digStr(a, AnnotationEngine) == "" ||
		digStr(a, AnnotationDeleteRequested) == "" {
		return nil, errCleanupIdentity
	}
	return &cloud.DatabaseCleanup{RowID: digStr(a, cleanupRow), ServiceID: s.serviceID, ProjectID: projectID, ExternalID: dbID,
		OperationID: digStr(a, cleanupOperation), ArgoNamespace: s.cfg.ArgoNamespace, ApplicationUID: digStr(a, cleanupApplication),
		Namespace: ns, MarkerUID: digStr(a, cleanupMarker), Engine: digStr(a, AnnotationEngine)}, nil
}

// DeleteDatabaseRow binds the actual row, never a client-supplied id. A retry
// after the Application disappeared must not issue another delete by name.
func (s *Service) DeleteDatabaseRow(ctx context.Context, projectID string, row *cloud.CloudResource) error {
	if row == nil || row.Type != cloud.TypeDatabaseCluster || row.ProjectID != projectID || projectID == "" ||
		row.ServiceID != s.serviceID || row.ID == "" || !restoreDatabaseID.MatchString(row.ExternalID) || s.cleanup == nil {
		return errCleanupIdentity
	}
	return s.deleteDatabase(ctx, projectID, row.ExternalID, row.ID)
}

func (s *Service) bindCleanup(ctx context.Context, projectID, dbID, rowID string, app map[string]any) (*cloud.DatabaseCleanup, string, error) {
	ns := NamespaceFor(projectID)
	sec, err := s.api.GetCore(ctx, "secrets", ns, MarkerSecretName(dbID))
	if err != nil {
		return nil, "", err
	}
	old, err := s.markerCleanup(sec, ns, projectID, dbID)
	if err != nil || old != nil && old.RowID != rowID {
		return nil, "", errCleanupIdentity
	}
	if app == nil {
		// Preserve a bound operation. Legacy markers still need the old
		// delete note to authorize MariaDB volume cleanup; never invent a UID.
		return old, "", nil
	}
	if !s.cleanupObject(sec, projectID, ns, MarkerSecretName(dbID)) ||
		!s.cleanupObject(app, projectID, s.cfg.ArgoNamespace, dbID) ||
		digStr(app, "spec", "destination", "namespace") != ns ||
		digStr(app, "spec", "destination", "server") != "https://kubernetes.default.svc" ||
		digStr(appValues(app), "proxcloud", "resourceId") != dbID ||
		digStr(appValues(app), "proxcloud", "projectId") != projectID {
		return nil, "", errCleanupIdentity
	}
	revision := digStr(sec, "metadata", "resourceVersion")
	c, err := s.cleanup.BindDatabaseCleanup(ctx, cloud.DatabaseCleanup{RowID: rowID, ServiceID: s.serviceID,
		ProjectID: projectID, ExternalID: dbID, OperationID: pgdoc.NewID(), ArgoNamespace: s.cfg.ArgoNamespace,
		ApplicationUID: digStr(app, "metadata", "uid"), Namespace: ns, MarkerUID: digStr(sec, "metadata", "uid"),
		Engine: digStr(appValues(app), "engine")})
	if err != nil {
		return nil, "", err
	}
	if old != nil && c != *old {
		return nil, "", errCleanupIdentity
	}
	return &c, revision, nil
}

// Check the directly read marker before inventory. Never certify a different
// engine or a replacement marker using a stale list's checks.
func (s *Service) checkCleanup(ctx context.Context, ns, projectID, dbID string, listed, marker map[string]any) (bool, error) {
	c, err := s.markerCleanup(marker, ns, projectID, dbID)
	if err != nil {
		return false, err
	}
	if digStr(listed, "metadata", "uid") != digStr(marker, "metadata", "uid") {
		return false, errCleanupIdentity
	}
	left, err := s.loadBalancerServiceLeft(ctx, ns, dbID, digStr(marker, "metadata", "annotations", AnnotationEngine))
	if err != nil || left || c == nil {
		return left, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, s.cleanup.RecordDatabaseServiceCheck(ctx, cloud.DatabaseServiceCheck{DatabaseCleanup: *c,
		MarkerRevision: digStr(marker, "metadata", "resourceVersion"), ObservedAt: time.Now().UTC()})
}
