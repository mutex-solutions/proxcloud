package cloud

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// DatabaseTarget is an operator attestation, not derived from a URL, provider
// name or kubeconfig. Rotate Epoch on replacement or restore, even at one URL.
type DatabaseTarget struct {
	Target           string `json:"target"`
	Epoch            string `json:"epoch"`
	ArgoNamespaceUID string `json:"argoNamespaceUid"`
}

func (t DatabaseTarget) Valid() bool {
	for _, s := range []string{t.Target, t.Epoch, t.ArgoNamespaceUID} {
		if s == "" || strings.TrimSpace(s) != s || len(s) > 128 {
			return false
		}
	}
	return true
}

// DatabaseRegistration is private. An incomplete registration is not a legacy
// row. Neither a GET nor a sync may promote it to a confirmed creation.
type DatabaseRegistration struct {
	Target         DatabaseTarget `json:"target"`
	RowID          string         `json:"rowId"`
	ProjectID      string         `json:"projectId"`
	ServiceID      string         `json:"serviceId"`
	ExternalID     string         `json:"externalId"`
	OperationID    string         `json:"operationId"`
	ArgoNamespace  string         `json:"argoNamespace"`
	Engine         string         `json:"engine"`
	ApplicationUID string         `json:"applicationUid,omitempty"`
	MarkerUID      string         `json:"markerUid,omitempty"`
}

var ErrDatabaseRegistration = errors.New("cloud: database creation identity not confirmed")

func (r *Repo) DatabaseRegistration(ctx context.Context, row *CloudResource) (*DatabaseRegistration, error) {
	var current databaseRow
	ok, err := r.resources.Get(ctx, row.ID, &current)
	if err != nil {
		return nil, err
	}
	if !ok || current.Type != TypeDatabaseCluster || current.ProjectID != row.ProjectID || current.ServiceID != row.ServiceID || current.ExternalID != row.ExternalID {
		return nil, ErrDatabaseRegistration
	}
	if current.Registration != nil && !current.Registration.matches(row) {
		return nil, ErrDatabaseRegistration
	}
	return current.Registration, nil
}

func (a DatabaseRegistration) matches(r *CloudResource) bool {
	return a.Target.Valid() && a.RowID != "" && a.ProjectID != "" && a.ServiceID != "" && a.ExternalID != "" &&
		a.OperationID != "" && a.ArgoNamespace != "" && a.Engine != "" && r.ID == a.RowID && r.ProjectID == a.ProjectID &&
		r.ServiceID == a.ServiceID && r.ExternalID == a.ExternalID && r.Type == TypeDatabaseCluster
}

func (a *DatabaseRegistration) allows(c DatabaseCleanup, target DatabaseTarget) bool {
	if a == nil {
		return true
	}
	return a.Target == target && a.Target.Valid() && a.RowID == c.RowID && a.ProjectID == c.ProjectID && a.ServiceID == c.ServiceID &&
		a.ExternalID == c.ExternalID && a.ArgoNamespace == c.ArgoNamespace && a.Engine == c.Engine && a.OperationID != "" &&
		a.ApplicationUID != "" && a.MarkerUID != "" && a.ApplicationUID == c.ApplicationUID && a.MarkerUID == c.MarkerUID
}

// ReserveDatabase commits a non-billable row before the first object POST. An
// external-id collision is not an upsert, even within the same project.
func (r *Repo) ReserveDatabase(ctx context.Context, a DatabaseRegistration, row CloudResource) error {
	if !a.matches(&row) || a.ApplicationUID != "" || a.MarkerUID != "" || row.CreatedAt == nil {
		return ErrDatabaseRegistration
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if err := r.ensure(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, externalIDLock(a.ServiceID, a.ExternalID)); err != nil {
			return err
		}
		exists, err := r.resources.Exists(tc, matchByServiceExternal(&row))
		if err != nil {
			return err
		}
		if exists {
			return ErrDatabaseRegistration
		}
		doc := toDbRecord(&row)
		doc["id"], doc["createdAt"], doc["databaseRegistration"] = row.ID, row.CreatedAt, a
		_, err = r.resources.InsertOne(tc, doc)
		return err
	})
}

func (r *Repo) ConfirmDatabase(ctx context.Context, a DatabaseRegistration, appUID, markerUID string, data map[string]any) error {
	if strings.TrimSpace(appUID) == "" || strings.TrimSpace(markerUID) == "" || a.ApplicationUID != "" || a.MarkerUID != "" {
		return ErrDatabaseRegistration
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		var row databaseRow
		ok, err := r.resources.GetForUpdate(tc, a.RowID, &row)
		if err != nil {
			return err
		}
		if !ok || !a.matches(&row.CloudResource) || row.Registration == nil || row.Binding != nil {
			return ErrDatabaseRegistration
		}
		bound := a
		bound.ApplicationUID, bound.MarkerUID = appUID, markerUID
		if *row.Registration == bound {
			return nil
		}
		if *row.Registration != a {
			return ErrDatabaseRegistration
		}
		ok, err = r.resources.SetByID(tc, a.RowID, pgdoc.M{"databaseRegistration": bound, "data": data, "updatedAt": time.Now().UTC()}, nil)
		if err == nil && !ok {
			return ErrDatabaseRegistration
		}
		return err
	})
}

// Allows only a projection from this generation to refresh a registered row.
func (r databaseRow) accepts(next *CloudResource) bool {
	if c := r.Cluster; c != nil {
		if c.DeleteID != "" || r.ClusterMeter != nil {
			return false
		}
		if !c.matches(&r.CloudResource) || !c.Confirmed() || next.Type != TypeKubernetesCluster || next.ProjectID != c.ProjectID || next.ExternalID != c.ClusterID || next.ServiceID != c.ServiceID || next.ObservedClusterUID != c.ApplicationUID || next.ObservedClusterTarget != c.Target {
			return false
		}
		if generation, ok := r.Data["gpuClaimGeneration"].(string); ok && generation != "" {
			if next.Data == nil {
				return false
			}
			next.Data["gpuClaimGeneration"] = generation
		}
		return true
	}
	a := r.Registration
	return a == nil || r.DatabaseMeter == nil && a.matches(&r.CloudResource) && next.Type == TypeDatabaseCluster && next.ProjectID == a.ProjectID &&
		next.ExternalID == a.ExternalID && next.ServiceID == a.ServiceID && a.ApplicationUID != "" &&
		next.ObservedDatabaseUID == a.ApplicationUID && next.ObservedDatabaseTarget == a.Target
}
