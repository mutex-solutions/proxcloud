package cloud

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// ClusterLifecycle is private to the portal. The request is committed before
// marker POST; only direct create acknowledgements can publish its UIDs.
type ClusterLifecycle struct {
	RowID          string            `json:"rowId"`
	ProjectID      string            `json:"projectId"`
	ServiceID      string            `json:"serviceId"`
	ClusterID      string            `json:"clusterId"`
	ComputeID      string            `json:"computeId"`
	Target         DatabaseTarget    `json:"target"`
	ArgoNamespace  string            `json:"argoNamespace"`
	Pool           string            `json:"pool"`
	Bridge         string            `json:"bridge"`
	CreateID       string            `json:"createId"`
	DeleteID       string            `json:"deleteId,omitempty"`
	MarkerUID      string            `json:"markerUid,omitempty"`
	ApplicationUID string            `json:"applicationUid,omitempty"`
	SecretUIDs     map[string]string `json:"secretUids,omitempty"`
	Addresses      []string          `json:"addresses,omitempty"`
	AddressStamp   time.Time         `json:"addressStamp,omitzero"`
	AcceptedAt     *time.Time        `json:"acceptedAt,omitempty"`
	ReleasedAt     *time.Time        `json:"releasedAt,omitempty"`
	MarkerRevision string            `json:"markerRevision,omitempty"`
	MarkerGoneAt   *time.Time        `json:"markerGoneAt,omitempty"`
}

var ErrClusterLifecycle = errors.New("cloud: cluster ownership or release cannot be verified")

// Always before the per-service external ID lock. Cluster credentials are
// global even when a stale inventory is submitted by a different provider.
func (r *Repo) lockClusterInsert(tc context.Context, row *CloudResource) error {
	if row.Type != TypeKubernetesCluster {
		return nil
	}
	return r.db.LockXact(tc, "cluster-create:"+row.ExternalID)
}

// A generic create or legacy cleanup may not take a registered identity,
// including one whose tombstone is now only in history.
func (r *Repo) CheckClusterName(ctx context.Context, id string) error {
	for _, store := range []*pgdoc.Store{r.resources, r.history} {
		exists, err := store.Exists(ctx, pgdoc.M{"externalId": id, "clusterLifecycle": pgdoc.M{"$exists": true}})
		if err != nil {
			return err
		}
		if exists {
			return ErrClusterLifecycle
		}
	}
	return nil
}

func (a ClusterLifecycle) matches(row *CloudResource) bool {
	for _, v := range []string{a.RowID, a.ProjectID, a.ServiceID, a.ClusterID, a.ComputeID, a.ArgoNamespace, a.CreateID, a.Pool, a.Bridge} {
		if v == "" || strings.TrimSpace(v) != v {
			return false
		}
	}
	return a.Target.Valid() && row.Type == TypeKubernetesCluster && row.ID == a.RowID && row.ProjectID == a.ProjectID && row.ServiceID == a.ServiceID && row.ExternalID == a.ClusterID
}

func (a ClusterLifecycle) Confirmed() bool {
	return a.MarkerUID != "" && a.ApplicationUID != "" && len(a.SecretUIDs) > 0
}

func (r *Repo) ReserveCluster(ctx context.Context, a ClusterLifecycle, row CloudResource) error {
	if !a.matches(&row) || a.DeleteID != "" || a.AcceptedAt != nil || a.ReleasedAt != nil || a.MarkerUID != "" || a.ApplicationUID != "" || len(a.SecretUIDs) != 0 || row.CreatedAt == nil {
		return ErrClusterLifecycle
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if err := r.ensure(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		// Cluster gateway and VM tokens are keyed by cluster ID, not by
		// Kubernetes service. Never reuse a retired ID on another provider.
		if err := r.lockClusterInsert(tc, &row); err != nil {
			return err
		}
		if err := r.db.LockXact(tc, externalIDLock(a.ServiceID, a.ClusterID)); err != nil {
			return err
		}
		for _, store := range []*pgdoc.Store{r.resources, r.history} {
			found, err := store.Exists(tc, pgdoc.M{"type": TypeKubernetesCluster, "externalId": a.ClusterID})
			if err != nil {
				return err
			}
			if found {
				return ErrClusterLifecycle
			}
		}
		doc := toDbRecord(&row)
		doc["id"], doc["createdAt"], doc["clusterLifecycle"] = a.RowID, row.CreatedAt, a
		_, err := r.resources.InsertOne(tc, doc)
		return err
	})
}

// ConfirmCluster joins the transaction that hands the GPU hold to this row.
func (r *Repo) ConfirmCluster(ctx context.Context, a ClusterLifecycle, data map[string]any) (*CloudResource, error) {
	if !a.Confirmed() || a.DeleteID != "" || a.AcceptedAt != nil || a.ReleasedAt != nil || a.MarkerGoneAt != nil || a.MarkerRevision != "" {
		return nil, ErrClusterLifecycle
	}
	var saved CloudResource
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		var row databaseRow
		ok, err := r.resources.GetForUpdate(tc, a.RowID, &row)
		if err != nil {
			return err
		}
		if !ok || row.Cluster == nil || !a.matches(&row.CloudResource) || !row.Cluster.matches(&row.CloudResource) || row.Cluster.CreateID != a.CreateID || row.Cluster.Target != a.Target || row.Cluster.ComputeID != a.ComputeID || row.Cluster.ArgoNamespace != a.ArgoNamespace || row.Cluster.Pool != a.Pool || row.Cluster.Bridge != a.Bridge {
			return ErrClusterLifecycle
		}
		if row.Cluster.Confirmed() {
			if !reflect.DeepEqual(row.Cluster, &a) {
				return ErrClusterLifecycle
			}
			saved = row.CloudResource
			return nil
		}
		if row.Cluster.MarkerUID != "" || row.Cluster.ApplicationUID != "" || len(row.Cluster.SecretUIDs) != 0 {
			return ErrClusterLifecycle
		}
		now := time.Now().UTC()
		ok, err = r.resources.SetByID(tc, a.RowID, pgdoc.M{"clusterLifecycle": a, "data": data, "updatedAt": now}, nil)
		if err != nil {
			return err
		}
		if !ok {
			return ErrClusterLifecycle
		}
		saved = row.CloudResource
		saved.Data, saved.UpdatedAt = data, &now
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &saved, nil
}

// LookupClusterLifecycle distinguishes a legacy row from an unresolved create.
func (r *Repo) LookupClusterLifecycle(ctx context.Context, service, project, id string) (*ClusterLifecycle, error) {
	var row databaseRow
	ok, err := r.resources.FindOne(ctx, pgdoc.M{"type": TypeKubernetesCluster, "serviceId": service, "externalId": id}, &row)
	if err != nil || !ok {
		return nil, err
	}
	if row.ProjectID != project || row.Cluster != nil && !row.Cluster.matches(&row.CloudResource) {
		return nil, ErrClusterLifecycle
	}
	return row.Cluster, nil
}

// ClusterNetworkHeld also covers the gap between address release and archive.
func (r *Repo) ClusterNetworkHeld(ctx context.Context, project, compute, bridge string) (bool, error) {
	return r.resources.Exists(ctx, pgdoc.M{"type": TypeKubernetesCluster, "projectId": project, "clusterLifecycle.computeId": compute, "clusterLifecycle.bridge": bridge})
}
