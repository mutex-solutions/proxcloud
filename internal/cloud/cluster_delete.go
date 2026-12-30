package cloud

import (
	"context"
	"reflect"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Every transition commits independently before the next external effect.
// The original row and exact prior receipt form the compare-and-swap key.
func (r *Repo) changeCluster(ctx context.Context, expected ClusterLifecycle, fn func(context.Context, *databaseRow) error) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if err := r.ensure(ctx); err != nil {
		return err
	}
	return r.changeClusterTx(ctx, expected, fn)
}

func (r *Repo) changeClusterTx(ctx context.Context, expected ClusterLifecycle, fn func(context.Context, *databaseRow) error) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, externalIDLock(expected.ServiceID, expected.ClusterID)); err != nil {
			return err
		}
		var row databaseRow
		found, err := r.resources.GetForUpdate(tc, expected.RowID, &row)
		if err != nil {
			return err
		}
		if !found || !expected.Confirmed() || !expected.matches(&row.CloudResource) || !reflect.DeepEqual(row.Cluster, &expected) || row.PendingMigration != "" {
			return ErrClusterLifecycle
		}
		d, _ := row.Data["cluster"].(map[string]any)
		if d["id"] != expected.ClusterID || d["network_id"] != expected.Bridge {
			return ErrClusterLifecycle
		}
		if expected.DeleteID != "" && (d["status"] != "DELETING" || row.ClusterMeter == nil || !reflect.DeepEqual(row.ClusterMeter.AcceptedAt, expected.AcceptedAt)) {
			return ErrClusterLifecycle
		}
		return fn(tc, &row)
	})
}

func (r *Repo) saveCluster(tc context.Context, row *databaseRow, fields pgdoc.M) error {
	fields["clusterLifecycle"], fields["clusterDeleteMeter"] = row.Cluster, row.ClusterMeter
	ok, err := r.resources.SetByID(tc, row.ID, fields, nil)
	if err == nil && !ok {
		return ErrClusterLifecycle
	}
	return err
}

func (r *Repo) BeginClusterDelete(ctx context.Context, expected ClusterLifecycle, op string) error {
	if op == "" || expected.DeleteID != "" || expected.AcceptedAt != nil || expected.ReleasedAt != nil {
		return ErrClusterLifecycle
	}
	return r.changeCluster(ctx, expected, func(tc context.Context, row *databaseRow) error {
		status, _ := row.Data["cluster"].(map[string]any)["status"].(string)
		switch status {
		case "PENDING", "PROGRESSING", "READY", "DEGRADED", "SUSPENDED", "UNKNOWN":
		default:
			return ErrClusterLifecycle
		}
		if row.ClusterMeter != nil {
			return ErrClusterLifecycle
		}
		row.Cluster.DeleteID = op
		row.ClusterMeter = &DatabaseDeleteMeter{PriorStatus: status}
		return r.saveCluster(tc, row, pgdoc.M{"data.cluster.status": "DELETING"})
	})
}

func (r *Repo) AcceptClusterDelete(ctx context.Context, expected ClusterLifecycle, at time.Time) error {
	if expected.DeleteID == "" || at.IsZero() || expected.AcceptedAt != nil {
		return ErrClusterLifecycle
	}
	return r.changeCluster(ctx, expected, func(tc context.Context, row *databaseRow) error {
		if row.CreatedAt == nil || at.Before(row.CreatedAt.Truncate(time.Second)) {
			return ErrClusterLifecycle
		}
		at = at.UTC()
		row.Cluster.AcceptedAt, row.ClusterMeter.AcceptedAt = &at, &at
		return r.saveCluster(tc, row, pgdoc.M{"data.deleteAcceptedAt": at.Format(time.RFC3339Nano)})
	})
}

func (r *Repo) PendingClusterDeletes(ctx context.Context, service, project string) ([]ClusterLifecycle, error) {
	filter := pgdoc.M{"serviceId": service, "type": TypeKubernetesCluster, "clusterLifecycle.deleteId": pgdoc.M{"$exists": true}}
	if project != "" {
		filter["projectId"] = project
	}
	var rows []databaseRow
	if err := r.resources.Find(ctx, filter, &rows); err != nil {
		return nil, err
	}
	var out []ClusterLifecycle
	for _, row := range rows {
		if row.Cluster == nil || row.Cluster.DeleteID == "" || !row.Cluster.matches(&row.CloudResource) || row.ClusterMeter == nil {
			return nil, ErrClusterLifecycle
		}
		out = append(out, *row.Cluster)
	}
	return out, nil
}

func (r *Repo) RecordClusterRelease(ctx context.Context, expected ClusterLifecycle, revision string, at time.Time) error {
	if expected.DeleteID == "" || expected.AcceptedAt == nil || at.Before(*expected.AcceptedAt) || expected.ReleasedAt != nil || revision == "" {
		return ErrClusterLifecycle
	}
	return r.changeCluster(ctx, expected, func(tc context.Context, row *databaseRow) error {
		at = at.UTC()
		row.Cluster.ReleasedAt, row.Cluster.MarkerRevision = &at, revision
		return r.saveCluster(tc, row, pgdoc.M{"data.releaseVerifiedAt": at.Format(time.RFC3339Nano)})
	})
}

func (r *Repo) ArchiveClusterReleaseTx(ctx context.Context, expected ClusterLifecycle, at time.Time) error {
	if _, err := r.db.Tx(ctx); err != nil {
		return err
	}
	if expected.DeleteID == "" || expected.AcceptedAt == nil || expected.ReleasedAt == nil || expected.ReleasedAt.Before(*expected.AcceptedAt) || at.Before(*expected.ReleasedAt) || expected.MarkerRevision == "" || expected.MarkerGoneAt != nil {
		return ErrClusterLifecycle
	}
	return r.changeClusterTx(ctx, expected, func(tc context.Context, row *databaseRow) error {
		exists, err := r.history.Exists(tc, pgdoc.M{"cloudResourceId": row.ID})
		if err != nil {
			return err
		}
		if exists {
			return ErrClusterLifecycle
		}
		at = at.UTC()
		row.Cluster.MarkerGoneAt = &at
		archive := struct {
			History
			Cluster *ClusterLifecycle `json:"clusterLifecycle"`
		}{historyOf(&row.CloudResource, at), row.Cluster}
		if _, err := r.history.InsertOne(tc, archive); err != nil {
			return err
		}
		ok, err := r.resources.DeleteByID(tc, row.ID)
		if err == nil && !ok {
			return ErrClusterLifecycle
		}
		return err
	})
}
