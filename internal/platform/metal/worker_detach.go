package metal

import (
	"context"
	_ "embed"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// DetachStep is how far a detach came. It never goes back.
type DetachStep string

const (
	DetachDrain DetachStep = "drain" // cordon, evict, prove that no volume is in use
	DetachReset DetachStep = "reset" // the operator runs WorkerResetScript on the machine
	DetachFence DetachStep = "fence" // remove the access, the Node and the placement, then release
)

// WorkerResetScript is for a root shell on the drained machine.
//
//go:embed worker_reset.sh
var WorkerResetScript string

// DetachRequest: Force is for a machine that no longer answers. It skips the drain and the reset, never the fence.
// ClusterLost, only with Force, is for a control plane that never answers again: nothing is read or deleted in the cluster.
type DetachRequest struct {
	EvidenceRef string `json:"evidence_ref"`
	Force       bool   `json:"force"`
	ClusterLost bool   `json:"cluster_lost,omitempty"`
}

type WorkerDetach struct {
	DetachRequest
	RequestedAt time.Time  `json:"requested_at"`
	RequestedBy string     `json:"requested_by"`
	Step        DetachStep `json:"step"`
	WaitingFor  string     `json:"waiting_for,omitempty"`
}

// lockIntent runs f with the project, the lease and the intent locked, in the order of every other writer.
func (s *Store) lockIntent(ctx context.Context, held WorkerIntent, f func(context.Context, pgx.Tx, Lease, WorkerIntent) error) error {
	return writeError(s.db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := s.lockProject(ctx, held.ProjectID); err != nil {
			return err
		}
		tx, err := s.db.Tx(ctx)
		if err != nil {
			return err
		}
		l, err := lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, held.LeaseID, held.ProjectID))
		if err != nil {
			return err
		}
		now, err := scanIntent(tx.QueryRow(ctx, intents+` WHERE id=$1 AND lease_id=$2 FOR UPDATE`, held.RequestID, held.LeaseID))
		if err != nil {
			return err
		}
		return f(ctx, tx, l, now)
	}))
}

// DetachWorker records that a bound machine leaves its cluster, whether it joined or not. The job does the work. A
// second request can only add force, for a machine that died during the drain, or that the cluster is lost.
func (s *Store) DetachWorker(ctx context.Context, leaseID, requestID string, in DetachRequest, actor string) (out WorkerIntent, changed bool, err error) {
	if !validID(in.EvidenceRef) || actor == "" {
		return out, false, ErrInvalid
	}
	if in.ClusterLost && !in.Force {
		return out, false, fmt.Errorf("%w: cluster_lost needs force", ErrInvalid)
	}
	held, err := s.WorkerIntent(ctx, leaseID, requestID) // its lease and project never change
	if err != nil {
		return out, false, err
	}
	err = s.lockIntent(ctx, held, func(ctx context.Context, tx pgx.Tx, l Lease, now WorkerIntent) error {
		d := WorkerDetach{DetachRequest: in, RequestedAt: time.Now().UTC(), RequestedBy: actor, Step: DetachDrain}
		if in.Force {
			d.Step = DetachFence
		}
		out = now
		switch {
		case now.Detach != nil && now.Detach.DetachRequest == in:
			return nil
		case now.Cancellation != nil || now.State == WorkerPlanned:
			return fmt.Errorf("%w: the machine is not bound to a cluster. A planning hold is cancelled, not detached", ErrConflict)
		case now.State == WorkerJoining || now.State == WorkerActive:
		case now.State == WorkerLeaving && now.Detach == nil: // a join that may have given access ended here
		case now.State == WorkerLeaving && in.Force && now.Detach.Step != DetachFence:
		case now.State == WorkerLeaving && in.ClusterLost && !now.Detach.ClusterLost:
		default:
			return fmt.Errorf("%w: the detach is past the drain, or was requested with other evidence", ErrConflict)
		}
		if _, err := tx.Exec(ctx, `UPDATE metal_worker_intents SET state='leaving',detach=$2 WHERE id=$1`, requestID, d); err != nil {
			return err
		}
		out.State, out.Detach, changed = WorkerLeaving, &d, true
		return recordPort(ctx, tx, l, l.State, "worker_intent_detach", in.EvidenceRef, nil, actor)
	})
	if err != nil {
		return WorkerIntent{}, false, err
	}
	return out, changed, nil
}

// StepWorkerDetach saves a step, what it waits for and the Node it is about. A pass that began before the detach was
// forced changes nothing.
func (s *Store) StepWorkerDetach(ctx context.Context, held WorkerIntent, step DetachStep, waiting string) error {
	tag, err := s.db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET node_uid=$3,detach=detach||jsonb_build_object('step',$4::text,'waiting_for',$5::text)
WHERE id=$1 AND state='leaving' AND detach->>'step'=$2 AND node_uid IN ('',$3)`, held.RequestID, held.Detach.Step, held.NodeUID, step, waiting)
	if err == nil && tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return err
}

// ReleaseWorker frees the lease and the cluster once. The caller has read back that no rule is left, and no Node unless
// the cluster is lost.
func (s *Store) ReleaseWorker(ctx context.Context, held WorkerIntent) error {
	return s.lockIntent(ctx, held, func(ctx context.Context, tx pgx.Tx, l Lease, now WorkerIntent) error {
		if now.State == WorkerReleased {
			return nil
		}
		if now.State != WorkerLeaving || now.Detach == nil || now.Detach.Step != DetachFence {
			return ErrConflict
		}
		// The kubelet renews its certificate. The last one was issued before the fence and lives as long as the first, which
		// was issued at most 30 minutes before the token's end; the hour covers that and the clocks.
		if _, err := tx.Exec(ctx, `UPDATE metal_worker_intents SET state='released',detach=detach-'waiting_for',
 access_until=now()+(access_until-token_until)+interval '1 hour' WHERE id=$1`, held.RequestID); err != nil {
			return err
		}
		return recordIntentRevision(ctx, tx, l, "worker_intent_release", held.RequestID, systemActor)
	})
}

// LeavingWorkers are the detaches to carry on, whether or not the routes are on. A join that ended in leaving is none
// until the operator asks for it.
func (s *Store) LeavingWorkers(ctx context.Context) ([]WorkerIntent, error) {
	rows, err := s.db.Pool.Query(ctx, intents+` WHERE cancelled IS NULL AND state='leaving' AND detach IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (WorkerIntent, error) { return scanIntent(row) })
}

// BlockedEndpoints are the cluster API addresses that the lease's machine must not reach. A certificate outlives its
// Node, so the block ends only with the last credential (access_until), or with the lease when a machine joined, or may
// have got a certificate (it still has its token_id), and the end is not known. A new binding to the same cluster lifts it.
func (s *Store) BlockedEndpoints(ctx context.Context, leaseID string) ([]string, error) {
	rows, err := s.db.Pool.Query(ctx, `SELECT DISTINCT endpoint FROM metal_worker_intents w WHERE lease_id=$1 AND cancelled IS NULL AND endpoint<>''
AND (state='leaving' AND detach->>'step'='fence' OR state='released' AND (access_until>now() OR access_until IS NULL AND (node_uid<>'' OR token_id<>'')))
AND NOT EXISTS (SELECT 1 FROM metal_worker_intents b WHERE b.lease_id=$1 AND b.endpoint=w.endpoint AND b.cancelled IS NULL
  AND (b.state IN ('joining','active') OR b.state='leaving' AND b.detach->>'step' IS DISTINCT FROM 'fence')) ORDER BY endpoint`, leaseID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
