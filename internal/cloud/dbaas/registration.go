package dbaas

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const createOperation = "proxcloud.io/database-create-operation"

type createObjects interface {
	CreateDatabaseObject(context.Context, map[string]any) (map[string]any, error)
}

type registrationStore interface {
	ReserveDatabase(context.Context, cloud.DatabaseRegistration, cloud.CloudResource) error
	ConfirmDatabase(context.Context, cloud.DatabaseRegistration, string, string, map[string]any) error
}

type databaseCreation struct {
	store     registrationStore
	api       createObjects
	request   cloud.DatabaseRegistration
	row       *cloud.CloudResource
	markerUID string
}

func (s *Service) target() cloud.DatabaseTarget {
	if s.cfg.Lifecycle == nil {
		return cloud.DatabaseTarget{}
	}
	return *s.cfg.Lifecycle
}

func (s *Service) checkTarget(ctx context.Context) error {
	if s.cfg.Lifecycle == nil {
		return nil
	}
	if !s.cfg.Lifecycle.Valid() {
		return cloud.ErrDatabaseRegistration
	}
	ns, err := s.api.GetNamespace(ctx, s.cfg.ArgoNamespace)
	if err != nil {
		return err
	}
	if ns["kind"] != "Namespace" || ns["apiVersion"] != "v1" || digStr(ns, "metadata", "name") != s.cfg.ArgoNamespace ||
		digStr(ns, "metadata", "uid") != s.cfg.Lifecycle.ArgoNamespaceUID || dig(ns, "metadata", "deletionTimestamp") != nil {
		return cloud.ErrDatabaseRegistration
	}
	return nil
}

// CreateRegisteredDatabase returns the original non-billable row even if a
// response was lost. Never free a create key for a dispatched, unconfirmed POST.
func (s *Service) CreateRegisteredDatabase(ctx context.Context, spec DatabaseSpec, region string) (*cloud.CloudResource, error) {
	store, ok := s.cleanup.(registrationStore)
	api, supported := s.api.(createObjects)
	if !ok || !supported || s.cfg.Lifecycle == nil || !restoreDatabaseID.MatchString(spec.ID) {
		return nil, cloud.ErrDatabaseRegistration
	}
	if err := s.checkTarget(ctx); err != nil {
		return nil, err
	}
	// Do not opt a site into a lifecycle its maintenance credential cannot
	// verify. This reads only inventory and never authorizes a mutation.
	inventory, ok := s.api.(releaseInventory)
	if !ok {
		return nil, cloud.ErrDatabaseRegistration
	}
	if left, err := inventory.DatabaseObjectsLeft(ctx, NamespaceFor(spec.ProjectID), spec.ID); err != nil || left {
		return nil, cloud.ErrDatabaseRegistration
	}
	if app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, spec.ID); err != nil || app != nil {
		return nil, cloud.ErrDatabaseRegistration
	}
	c := &databaseCreation{store: store, api: api, row: &cloud.CloudResource{Region: region}}
	_, err := s.createDatabase(ctx, spec, c)
	if c.row.ID == "" {
		return nil, err
	}
	return c.row, err
}

func (c *databaseCreation) start(ctx context.Context, s *Service, spec DatabaseSpec) error {
	a := cloud.DatabaseRegistration{RowID: pgdoc.NewID(), ServiceID: s.serviceID, ProjectID: spec.ProjectID,
		ExternalID: spec.ID, Engine: spec.Engine, OperationID: pgdoc.NewID(), ArgoNamespace: s.cfg.ArgoNamespace, Target: s.target()}
	now := time.Now().UTC()
	row := cloud.CloudResource{ID: a.RowID, Type: cloud.TypeDatabaseCluster, ProjectID: a.ProjectID, ServiceID: a.ServiceID,
		ExternalID: a.ExternalID, Region: c.row.Region, CreatedAt: &now, UpdatedAt: &now,
		Data: map[string]any{"database": map[string]any{"id": spec.ID, "engine": spec.Engine, "name": spec.DisplayName,
			"status": "CREATE_UNCONFIRMED", "status_message": "Creation not confirmed. Keep this row and contact the operator before retrying."}}}
	if err := c.store.ReserveDatabase(ctx, a, row); err != nil {
		return err
	}
	c.request, c.row = a, &row
	ns, name := NamespaceFor(spec.ProjectID), MarkerSecretName(spec.ID)
	marker, err := c.api.CreateDatabaseObject(ctx, map[string]any{"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
		"metadata": map[string]any{"namespace": ns, "name": name,
			"labels":      map[string]any{LabelProject: a.ProjectID, LabelService: a.ServiceID, LabelManagedBy: ManagedByValue},
			"annotations": map[string]any{AnnotationEngine: a.Engine, createOperation: a.OperationID}}})
	if err != nil || !s.cleanupObject(marker, a.ProjectID, ns, name) || digStr(marker, "metadata", "annotations", createOperation) != a.OperationID ||
		digStr(marker, "metadata", "annotations", AnnotationEngine) != a.Engine {
		return cloud.ErrDatabaseRegistration
	}
	c.markerUID = digStr(marker, "metadata", "uid")
	return nil
}

func (c *databaseCreation) finish(ctx context.Context, s *Service, app map[string]any) (map[string]any, error) {
	a := c.request
	dig(app, "metadata", "annotations").(map[string]any)[createOperation] = a.OperationID
	created, err := c.api.CreateDatabaseObject(ctx, app)
	if err != nil || !s.cleanupApplicationMatches(created, a.ProjectID, a.ExternalID) || digStr(appValues(created), "engine") != a.Engine ||
		digStr(created, "metadata", "annotations", createOperation) != a.OperationID {
		return nil, cloud.ErrDatabaseRegistration
	}
	if err := s.checkTarget(ctx); err != nil {
		return nil, err
	}
	// Project only the known inputs. The response is identity evidence, not a
	// tenant DTO, and must not inject status, credentials or billable endpoints.
	data := databaseData(app, &databaseSource{svc: s, projectID: a.ProjectID, dbID: a.ExternalID})
	if err := c.store.ConfirmDatabase(ctx, a, digStr(created, "metadata", "uid"), c.markerUID, data); err != nil {
		return nil, err
	}
	c.row.Data = data
	return data, nil
}
