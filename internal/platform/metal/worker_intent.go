package metal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// WorkerIntent is a planning hold only. It has no active/joined transition.
// Never infer cancellation, detach or revocation from VM or Node inventory.
type WorkerIntentRequest struct {
	WorkerCheck
	ApplicationUID string `json:"application_uid"`
	RequestID      string `json:"request_id"`
}

type WorkerIntent struct {
	WorkerIntentRequest
	LeaseID      string              `json:"lease_id"`
	MachineID    string              `json:"machine_id"`
	ServiceID    string              `json:"kubernetes_service_id"`
	ClusterID    string              `json:"cluster_id"`
	Binding      NetworkBinding      `json:"network"`
	VMMaximum    int                 `json:"vm_workers_at_maximum"`
	CreatedAt    time.Time           `json:"created_at"`
	CreatedBy    string              `json:"created_by"`
	Cancellation *WorkerCancellation `json:"cancellation,omitempty"`
}

type CancelWorkerIntent struct {
	WorkerIntentRequest
	NeverJoinedRef string `json:"never_joined_ref"`
	NoAccessRef    string `json:"no_cluster_access_ref"`
}
type WorkerCancellation struct {
	CancelWorkerIntent
	RecordedAt time.Time `json:"recorded_at"`
	RecordedBy string    `json:"recorded_by"`
}

func (in WorkerIntentRequest) valid() bool {
	return validID(in.ProjectID) && validID(in.ClusterRowID) && in.Generation > 0 && in.Revision > 0 && validID(in.ApplicationUID) && validID(in.RequestID)
}

// Find by service and external id, not by UID or project alone: if a name is
// rebound while the old hold exists, this is uncertainty, not a free cluster.
func (s *Store) GuardWorkerRelease(ctx context.Context, serviceID, projectID, clusterID, appUID string) error {
	if serviceID == "" || clusterID == "" {
		return fmt.Errorf("%w: cluster identity unknown", ErrConflict)
	}
	var heldProject, heldUID string
	err := s.db.Pool.QueryRow(ctx, `SELECT project_id,app_uid FROM metal_worker_intents WHERE service_id=$1 AND cluster_id=$2 AND cancelled IS NULL`, serviceID, clusterID).Scan(&heldProject, &heldUID)
	return workerClusterGuard(heldProject, heldUID, projectID, appUID, err)
}
func workerClusterGuard(heldProject, heldUID, project, uid string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	msg := "Cluster change blocked by a physical worker intent"
	if heldProject != project || uid == "" || heldUID != uid {
		msg = "Cluster identity cannot be reconciled with an open physical worker intent"
	}
	return httpx.NewError(409, 409, msg)
}

// The intent writer and delivery transitions lock the same lease before this
// lookup. Even a generation mismatch must block return, not suppress the hold.
func guardWorkerReturn(ctx context.Context, tx pgx.Tx, leaseID string) error {
	var held bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM metal_worker_intents WHERE lease_id=$1 AND cancelled IS NULL)`, leaseID).Scan(&held)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("%w: physical worker intent must be reconciled before return", ErrConflict)
	}
	return nil
}
