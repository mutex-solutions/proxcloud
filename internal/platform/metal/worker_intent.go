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
	AccessUntil  *time.Time          `json:"access_until,omitempty"` // end of the first client certificate; the release moves it to the latest end of a renewed one
	Endpoint     string              `json:"-"`                      // verified management-side address, needed for fencing
	Cancellation *WorkerCancellation `json:"cancellation,omitempty"`
	Detach       *WorkerDetach       `json:"detach,omitempty"`
	ResetScript  string              `json:"reset_script,omitempty"` // for a root shell on the machine

	// The join. Only the public part of the bootstrap token is stored: it names the one identity whose request may be
	// approved. RequestUID is that request, chosen once and for good; from then on the machine may hold a certificate.
	TokenID        string     `json:"-"`
	RequestUID     string     `json:"-"`
	TokenUntil     *time.Time `json:"join_until,omitempty"`
	TokenRevokedAt *time.Time `json:"join_ended_at,omitempty"`
	JoinReason     string     `json:"join_reason,omitempty"`
}

// WorkerJoin is given out once. The script holds the bootstrap token.
type WorkerJoin struct {
	Intent WorkerIntent `json:"intent"`
	Script string       `json:"script"`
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
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, "", "")
}

// Only the portal's narrow binding writer can name the exact joining intent.
func (s *Store) GuardWorkerBinding(ctx context.Context, serviceID, projectID, clusterID, appUID, requestID string) error {
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, requestID, WorkerJoining)
}

// GuardWorkerDetach lets only the detach of the exact intent take the binding out of the cluster again.
func (s *Store) GuardWorkerDetach(ctx context.Context, serviceID, projectID, clusterID, appUID, requestID string) error {
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, requestID, WorkerLeaving)
}

// A chart-only prerequisite update may run under an untouched planning hold.
func (s *Store) GuardWorkerChartUpgrade(ctx context.Context, serviceID, projectID, clusterID, appUID string) error {
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, "", WorkerPlanned)
}

// GuardWorkerPause lets the pause of the autoscaler by a suspension, and its end, pass every hold of this cluster: they
// change neither the placement nor the most workers that the hold was checked against.
func (s *Store) GuardWorkerPause(ctx context.Context, serviceID, projectID, clusterID, appUID string) error {
	return s.guardWorkerChange(ctx, serviceID, projectID, clusterID, appUID, "", anyHeldWorker)
}

const anyHeldWorker WorkerState = "any" // for guardWorkerChange alone, never stored

func (s *Store) guardWorkerChange(ctx context.Context, serviceID, projectID, clusterID, appUID, requestID string, allowed WorkerState) error {
	if serviceID == "" || clusterID == "" {
		return fmt.Errorf("%w: cluster identity unknown", ErrConflict)
	}
	var heldProject, heldUID, heldID string
	var state WorkerState
	err := s.db.Pool.QueryRow(ctx, `SELECT project_id,app_uid,id,state FROM metal_worker_intents WHERE service_id=$1 AND cluster_id=$2 AND cancelled IS NULL AND state <> 'released'`, serviceID, clusterID).Scan(&heldProject, &heldUID, &heldID, &state)
	if err == nil && heldProject == projectID && appUID != "" && heldUID == appUID &&
		(allowed == anyHeldWorker || state == allowed && (requestID == heldID || allowed == WorkerPlanned)) {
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
	id, state, err := heldWorker(ctx, tx, leaseID)
	switch {
	case err != nil || id == "":
		return err
	case state == WorkerPlanned:
		return fmt.Errorf("%w: cancel the worker intent %s before the return", ErrConflict, id)
	}
	return errDetachFirst(id)
}

// guardActiveWorker refuses even the record of a return: that closes the port at once, and a machine that is a node
// could then no longer be drained.
func guardActiveWorker(ctx context.Context, tx pgx.Tx, leaseID string) error {
	id, state, err := heldWorker(ctx, tx, leaseID)
	if err != nil || state != WorkerActive {
		return err
	}
	return errDetachFirst(id)
}

func heldWorker(ctx context.Context, tx pgx.Tx, leaseID string) (id string, state WorkerState, err error) {
	err = tx.QueryRow(ctx, `SELECT id,state FROM metal_worker_intents WHERE lease_id=$1 AND cancelled IS NULL AND state <> 'released'`, leaseID).Scan(&id, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return id, state, err
}

func errDetachFirst(id string) error {
	return fmt.Errorf("%w: the machine is a worker of a Kubernetes cluster. Detach it first (worker-intents/%s/detach)", ErrConflict, id)
}
