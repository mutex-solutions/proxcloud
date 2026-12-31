package metal

import (
	"context"
	"errors"
	"net/netip"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	intentColumns = `receipt,cancelled,state,node_name,node_uid,access_until,endpoint,token_id,token_until,token_revoked_at,csr_uid,join_reason,detach`
	intents       = `SELECT ` + intentColumns + ` FROM metal_worker_intents`
)

func scanIntent(row pgx.Row) (WorkerIntent, error) {
	var hold, now WorkerIntent // the receipt first: a column of the row is newer than what the receipt says
	err := row.Scan(&hold, &now.Cancellation, &now.State, &now.NodeName, &now.NodeUID, &now.AccessUntil, &now.Endpoint,
		&now.TokenID, &now.TokenUntil, &now.TokenRevokedAt, &now.RequestUID, &now.JoinReason, &hold.Detach)
	hold.Cancellation, hold.State, hold.NodeName, hold.NodeUID, hold.AccessUntil, hold.Endpoint = now.Cancellation, now.State, now.NodeName, now.NodeUID, now.AccessUntil, now.Endpoint
	hold.TokenID, hold.TokenUntil, hold.TokenRevokedAt, hold.RequestUID, hold.JoinReason = now.TokenID, now.TokenUntil, now.TokenRevokedAt, now.RequestUID, now.JoinReason
	if d := hold.Detach; d != nil && (d.Step == DetachReset || d.Force) {
		hold.ResetScript = WorkerResetScript
	}
	return hold, rowError(err)
}

func (s *Store) WorkerIntent(ctx context.Context, leaseID, requestID string) (WorkerIntent, error) {
	if !validID(leaseID) || !validID(requestID) {
		return WorkerIntent{}, ErrInvalid
	}
	return scanIntent(s.db.Pool.QueryRow(ctx, intents+` WHERE id=$1 AND lease_id=$2`, requestID, leaseID))
}

// The caller holds the compute placement and Application locks from observation
// through this commit. The final check is local DB work ONLY: require exact
// provider, cluster generation and a nondeleting lifecycle receipt in this tx.
func (s *Store) RecordWorkerIntent(ctx context.Context, leaseID string, in WorkerIntentRequest, candidate WorkerCandidate, report WorkerReport, serviceID, clusterID, actor string, current func(context.Context) error) (WorkerIntent, bool, error) {
	if !in.valid() || !validID(leaseID) || !validID(serviceID) || !validID(clusterID) || actor == "" || current == nil {
		return WorkerIntent{}, false, ErrInvalid
	}
	if report.LeaseID != leaseID || report.ClusterRowID != in.ClusterRowID || report.Generation != in.Generation || report.Revision != in.Revision || report.ApplicationUID != in.ApplicationUID || report.JoinAuthorized || report.VMWorkersAtMaximum < 1 || report.VMWorkersAtMaximum > 14 {
		return WorkerIntent{}, false, ErrConflict
	}
	var out WorkerIntent
	var applied bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		status, err := s.lockProject(ctx, in.ProjectID)
		if err != nil {
			return err
		}
		if status != "ENABLED" {
			return ErrConflict
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, leaseID, in.ProjectID))
		if err != nil {
			return err
		}
		out, err = scanIntent(tx.QueryRow(ctx, intents+` WHERE id=$1`, in.RequestID))
		if err == nil {
			if out.LeaseID != leaseID || out.WorkerIntentRequest != in {
				return ErrConflict
			}
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
		now, err := workerCandidate(ctx, tx, leaseID, candidate.Site, in.WorkerCheck)
		if err != nil {
			return err
		}
		if now != candidate || l.MachineID != now.MachineID {
			return ErrConflict
		}
		if err := current(ctx); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		out = WorkerIntent{WorkerIntentRequest: in, LeaseID: leaseID, MachineID: l.MachineID, ServiceID: serviceID, ClusterID: clusterID, Binding: now.Binding, VMMaximum: report.VMWorkersAtMaximum, State: WorkerPlanned, CreatedAt: time.Now().UTC(), CreatedBy: actor}
		_, err = tx.Exec(ctx, `INSERT INTO metal_worker_intents(id,lease_id,generation,project_id,service_id,cluster_id,app_uid,receipt) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, in.RequestID, leaseID, in.Generation, in.ProjectID, serviceID, clusterID, in.ApplicationUID, out)
		if err == nil {
			err = recordIntentRevision(ctx, tx, l, "worker_intent", in.RequestID, actor)
		}
		applied = err == nil
		return err
	})
	if err != nil {
		return WorkerIntent{}, false, writeError(err)
	}
	return out, applied, nil
}

// Cancel an intent that never joined. The operator attests independently to
// both facts, not just absence of a VM/Node. No transition for an active worker.
func (s *Store) CancelWorkerIntent(ctx context.Context, id string, in CancelWorkerIntent, actor string) (WorkerIntent, bool, error) {
	if !validID(id) || !in.valid() || !validID(in.NeverJoinedRef) || !validID(in.NoAccessRef) || actor == "" {
		return WorkerIntent{}, false, ErrInvalid
	}
	var out WorkerIntent
	var applied bool
	err := s.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.lockProject(ctx, in.ProjectID); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, id, in.ProjectID))
		if err != nil {
			return err
		}
		out, err = scanIntent(tx.QueryRow(ctx, intents+` WHERE id=$1 AND lease_id=$2 FOR UPDATE`, in.RequestID, id))
		if err != nil {
			return err
		}
		// Isolating the machine must not take away the way to end the plan: a detach is no change of the hold.
		held := l
		var detached int64
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM metal_receipts WHERE lease_id=$1 AND revision>$2 AND action=$3`, id, in.Revision, DetachPort).Scan(&detached); err != nil {
			return err
		}
		held.Revision -= detached
		var returning bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM metal_deliveries WHERE lease_id=$1 AND phase IN ($2,$3))`, id, ReturnHeld, Isolated).Scan(&returning); err != nil {
			return err
		}
		if err := checkWorkerCancellation(held, out, in, returning); err != nil {
			return err
		}
		if out.Cancellation != nil {
			return nil
		}
		c := &WorkerCancellation{CancelWorkerIntent: in, RecordedAt: time.Now().UTC(), RecordedBy: actor}
		tag, err := tx.Exec(ctx, `UPDATE metal_worker_intents SET cancelled=$1 WHERE id=$2 AND lease_id=$3 AND generation=$4 AND app_uid=$5 AND cancelled IS NULL`, c, in.RequestID, id, in.Generation, in.ApplicationUID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return ErrConflict
		}
		if err := recordIntentRevision(ctx, tx, l, "worker_intent_cancel", in.RequestID, actor); err != nil {
			return err
		}
		out.Cancellation = c
		applied = true
		return nil
	})
	if err != nil {
		return WorkerIntent{}, false, err
	}
	return out, applied, nil
}

func checkWorkerCancellation(l Lease, hold WorkerIntent, in CancelWorkerIntent, returning bool) error {
	if l.Mode != Dedicated || hold.WorkerIntentRequest != in.WorkerIntentRequest || hold.LeaseID != l.ID || hold.ProjectID != l.ProjectID || hold.MachineID != l.MachineID || hold.Generation != l.Generation {
		return ErrConflict
	}
	if hold.Cancellation != nil {
		if hold.Cancellation.CancelWorkerIntent != in {
			return ErrConflict
		}
		return nil
	}
	if hold.State != "" && hold.State != WorkerPlanned {
		return ErrConflict
	}
	// The create advanced the lease exactly once. A delayed competing create
	// with the old revision can never reopen a hold after its cancellation.
	// An authorized return came after it and waits for this cancellation.
	if returning && l.Revision > in.Revision+1 {
		return nil
	}
	if l.Revision != in.Revision+1 || l.State != HandoverVerified {
		return ErrConflict
	}
	return nil
}

func recordIntentRevision(ctx context.Context, tx pgx.Tx, l Lease, action, requestID, actor string) error {
	_, err := tx.Exec(ctx, `INSERT INTO metal_receipts(lease_id,revision,state,action,evidence_ref,recorded_at,recorded_by) VALUES($1,$2,$3,$4,$5,$6,$7)`, l.ID, l.Revision+1, l.State, action, action+"/"+requestID, time.Now().UTC(), actor)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `UPDATE metal_leases SET revision=revision+1 WHERE id=$1 AND generation=$2 AND revision=$3`, l.ID, l.Generation, l.Revision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return nil
}

// BoundWorker returns the hold for a cluster once it owns policy. The caller
// must still verify the project and Application UID before trusting it.
func (s *Store) BoundWorker(ctx context.Context, serviceID, clusterID string) (WorkerIntent, error) {
	return scanIntent(s.db.Pool.QueryRow(ctx, intents+` WHERE service_id=$1 AND cluster_id=$2 AND cancelled IS NULL AND state IN ('joining','active','leaving')`, serviceID, clusterID))
}

func (s *Store) BoundWorkerForLease(ctx context.Context, leaseID string) (WorkerIntent, error) {
	return scanIntent(s.db.Pool.QueryRow(ctx, intents+` WHERE lease_id=$1 AND cancelled IS NULL AND state IN ('joining','active','leaving')`, leaseID))
}

// BeginWorkerBinding fences cancellation and return before the first remote
// write. A retry can finish policy for the same worker, never change identity. It
// reports whether this call made the binding.
func (s *Store) BeginWorkerBinding(ctx context.Context, held WorkerIntent, candidate WorkerCandidate, revision int64, endpoint netip.Addr, actor string) (bound bool, err error) {
	if !endpoint.Is4() || endpoint.IsUnspecified() || actor == "" {
		return false, ErrInvalid
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		status, err := s.lockProject(ctx, held.ProjectID)
		if err != nil {
			return err
		}
		if status != "ENABLED" {
			return ErrConflict
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, held.LeaseID, held.ProjectID))
		if err != nil {
			return err
		}
		in := held.WorkerCheck
		in.Revision = revision
		c, err := workerCandidate(ctx, tx, held.LeaseID, candidate.Site, in)
		if err != nil {
			return err
		}
		if c != candidate || c.Binding != held.Binding || c.MachineID != held.MachineID {
			return ErrConflict
		}
		now, err := scanIntent(tx.QueryRow(ctx, intents+` WHERE id=$1 AND lease_id=$2 FOR UPDATE`, held.RequestID, held.LeaseID))
		if err != nil {
			return err
		}
		if now.Cancellation != nil || now.WorkerIntentRequest != held.WorkerIntentRequest {
			return ErrConflict
		}
		if now.State == WorkerJoining && now.Endpoint == endpoint.String() {
			return nil
		}
		if now.State != WorkerPlanned {
			return ErrConflict
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_worker_intents SET state='joining',node_name=$2,endpoint=$3 WHERE id=$1`, held.RequestID, WorkerNodeName(held.LeaseID), endpoint.String()); err != nil {
			return err
		}
		bound = true
		return recordIntentRevision(ctx, tx, l, "worker_intent_bind", held.RequestID, actor)
	})
	return bound && err == nil, err
}
