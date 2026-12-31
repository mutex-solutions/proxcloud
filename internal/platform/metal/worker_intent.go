package metal

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type WorkerState string

const (
	WorkerPlanned  WorkerState = "planned"
	WorkerJoining  WorkerState = "joining"
	WorkerActive   WorkerState = "active"
	WorkerLeaving  WorkerState = "leaving"
	WorkerReleased WorkerState = "released"
)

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
	State        WorkerState         `json:"state"`
	NodeName     string              `json:"node_name,omitempty"`
	NodeUID      string              `json:"node_uid,omitempty"`
	AccessUntil  *time.Time          `json:"access_until,omitempty"`
	Endpoint     string              `json:"-"` // verified management-side address, needed for fencing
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
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, "", false)
}

// Only the portal's narrow binding writer can name the exact joining intent.
func (s *Store) GuardWorkerBinding(ctx context.Context, serviceID, projectID, clusterID, appUID, requestID string) error {
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, requestID, false)
}

// A chart-only prerequisite update may run under an untouched planning hold.
func (s *Store) GuardWorkerChartUpgrade(ctx context.Context, serviceID, projectID, clusterID, appUID string) error {
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, "", true)
}

func (s *Store) guardWorkerChange(ctx context.Context, serviceID, projectID, clusterID, appUID, requestID string, chartUpgrade bool) error {
	if serviceID == "" || clusterID == "" {
		return fmt.Errorf("%w: cluster identity unknown", ErrConflict)
	}
	var heldProject, heldUID, heldID string
	var state WorkerState
	err := s.db.Pool.QueryRow(ctx, `SELECT project_id,app_uid,id,state FROM metal_worker_intents WHERE service_id=$1 AND cluster_id=$2 AND cancelled IS NULL AND state <> 'released'`, serviceID, clusterID).Scan(&heldProject, &heldUID, &heldID, &state)
	if err == nil && heldProject == projectID && appUID != "" && heldUID == appUID && ((chartUpgrade && state == WorkerPlanned) || (requestID != "" && requestID == heldID && state == WorkerJoining)) {
		return nil
	}
	if requestID != "" && errors.Is(err, pgx.ErrNoRows) {
		return ErrConflict
	}
	return workerClusterGuard(heldProject, heldUID, projectID, appUID, err)
}

// WorkerNodeName is stable, DNS-safe and unique to the reserved lease.
func WorkerNodeName(leaseID string) string {
	return fmt.Sprintf("metal-%x", sha256.Sum256([]byte(leaseID)))[:30]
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
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM metal_worker_intents WHERE lease_id=$1 AND cancelled IS NULL AND state <> 'released')`, leaseID).Scan(&held)
	if err != nil {
		return err
	}
	if held {
		return fmt.Errorf("%w: physical worker intent must be reconciled before return", ErrConflict)
	}
	return nil
}
