package cloud

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// DatabaseCleanup names a single portal delete and the two Kubernetes objects
// observed at delete time. It is NOT proof of the Application's creation UID.
type DatabaseCleanup struct {
	RowID          string `json:"rowId"`
	ServiceID      string `json:"serviceId"`
	ProjectID      string `json:"projectId"`
	ExternalID     string `json:"externalId"`
	OperationID    string `json:"operationId"`
	ArgoNamespace  string `json:"argoNamespace"`
	ApplicationUID string `json:"applicationUid"`
	Namespace      string `json:"namespace"`
	MarkerUID      string `json:"markerUid"`
	Engine         string `json:"engine"`
}

// DatabaseServiceCheck records only the absence of the database's Kubernetes
// LoadBalancer Services. Neither a billing cutoff nor proof of backend release.
type DatabaseServiceCheck struct {
	DatabaseCleanup
	MarkerRevision string    `json:"markerRevision"`
	ObservedAt     time.Time `json:"observedAt"`
}

// Keep private evidence out of Data, inventory writes and public projections.
type databaseArchive struct {
	History
	Registration *DatabaseRegistration `json:"databaseRegistration,omitempty"`
	Binding      *DatabaseCleanup      `json:"databaseCleanup,omitempty"`
	Check        *DatabaseServiceCheck `json:"databaseServiceCheck,omitempty"`
	Release      *DatabaseRelease      `json:"databaseRelease,omitempty"`
}

var errDatabaseCheck = errors.New("cloud: database cleanup does not match its archive")

type databaseRow struct {
	CloudResource
	Cluster      *ClusterLifecycle     `json:"clusterLifecycle,omitempty"`
	Registration *DatabaseRegistration `json:"databaseRegistration,omitempty"`
	Binding      *DatabaseCleanup      `json:"databaseCleanup,omitempty"`
	Check        *DatabaseServiceCheck `json:"databaseServiceCheck,omitempty"`
	Release      *DatabaseRelease      `json:"databaseRelease,omitempty"`
}

func (c DatabaseCleanup) matches(row *CloudResource) bool {
	for _, v := range []string{c.RowID, c.ServiceID, c.ProjectID, c.ExternalID, c.OperationID, c.ArgoNamespace,
		c.ApplicationUID, c.Namespace, c.MarkerUID, c.Engine} {
		if strings.TrimSpace(v) == "" {
			return false
		}
	}
	return row.Type == TypeDatabaseCluster && row.ID == c.RowID && row.ProjectID == c.ProjectID &&
		row.ServiceID == c.ServiceID && row.ExternalID == c.ExternalID
}

// BindDatabaseCleanup checkpoints the server-side subject before the marker
// patch. Retrying after a lost answer reuses the operation, never a new UID.
func (r *Repo) BindDatabaseCleanup(ctx context.Context, c DatabaseCleanup, target DatabaseTarget) (DatabaseCleanup, error) {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return DatabaseCleanup{}, err
	}
	if err := r.ensure(ctx); err != nil {
		return DatabaseCleanup{}, err
	}
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		var row databaseRow
		found, err := r.resources.GetForUpdate(tc, c.RowID, &row)
		if err != nil {
			return err
		}
		if !found || !c.matches(&row.CloudResource) || !row.Registration.allows(c, target) {
			return errDatabaseCheck
		}
		if row.Binding != nil {
			c.OperationID = row.Binding.OperationID
			if *row.Binding != c || c.OperationID == "" {
				return errDatabaseCheck
			}
			return nil
		}
		patch := pgdoc.M{"databaseCleanup": c}
		if row.Registration != nil {
			meter, err := row.beginDatabaseDelete(c)
			if err != nil {
				return err
			}
			patch["databaseDeleteMeter"], patch["data.database.status"] = meter, "DELETING"
		}
		ok, err := r.resources.SetByID(tc, c.RowID, patch, nil)
		if err == nil && !ok {
			return errDatabaseCheck
		}
		return err
	})
	return c, err
}

func (h databaseArchive) needsServiceCheck(c DatabaseServiceCheck) (bool, error) {
	row := CloudResource{Type: h.Type, ID: h.CloudResourceID, ProjectID: h.ProjectID, ServiceID: h.ServiceID, ExternalID: h.ExternalID}
	if !c.matches(&row) || h.Binding == nil || *h.Binding != c.DatabaseCleanup || strings.TrimSpace(c.MarkerRevision) == "" ||
		h.DeletedAt == nil || c.ObservedAt.IsZero() {
		return false, errDatabaseCheck
	}
	if h.Check == nil {
		return true, nil
	}
	// A failed marker delete can require another inventory pass. Never replace
	// the first observation with a later time, or reuse it for a new operation.
	if h.Check.DatabaseCleanup != c.DatabaseCleanup || h.Check.ObservedAt.IsZero() || h.Check.MarkerRevision == "" {
		return false, errDatabaseCheck
	}
	return false, nil
}

// RecordDatabaseServiceCheck must commit before the caller may reap the marker.
// If the DELETE handler has not archived yet, leave the marker for the next sweep.
func (r *Repo) RecordDatabaseServiceCheck(ctx context.Context, c DatabaseServiceCheck) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if err := r.ensure(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		var live databaseRow
		found, err := r.resources.GetForUpdate(tc, c.RowID, &live)
		if err != nil {
			return err
		}
		if found {
			if !live.deleting(c.DatabaseCleanup) || live.DatabaseMeter.AcceptedAt == nil || c.MarkerRevision == "" || c.ObservedAt.IsZero() {
				return errDatabaseCheck
			}
			if live.Check != nil {
				if live.Check.DatabaseCleanup != c.DatabaseCleanup || live.Check.ObservedAt.IsZero() {
					return errDatabaseCheck
				}
				return nil
			}
			ok, err := r.resources.SetByID(tc, c.RowID, pgdoc.M{"databaseServiceCheck": c}, nil)
			if err == nil && !ok {
				return errDatabaseCheck
			}
			return err
		}
		var h databaseArchive
		id, found, err := r.history.FindOneForUpdate(tc, pgdoc.M{"cloudResourceId": c.RowID}, &h)
		if err != nil {
			return err
		}
		if !found {
			return errDatabaseCheck
		}
		write, err := h.needsServiceCheck(c)
		if err != nil || !write {
			return err
		}
		ok, err := r.history.SetByID(tc, id, pgdoc.M{"databaseServiceCheck": c}, nil)
		if err == nil && !ok {
			return errDatabaseCheck
		}
		return err
	})
}
