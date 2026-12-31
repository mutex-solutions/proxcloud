package metal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// lockJoining locks the project, the lease and the intent, and requires what must hold whenever the join goes a step
// further: an enabled project, the machine still delivered to it under the same generation and address, and an intent
// that nobody ended.
func (s *Store) lockJoining(ctx context.Context, held WorkerIntent) (pgx.Tx, Lease, WorkerIntent, error) {
	var l Lease
	var now WorkerIntent
	status, err := s.lockProject(ctx, held.ProjectID)
	if err != nil {
		return nil, l, now, err
	}
	if status != "ENABLED" {
		return nil, l, now, fmt.Errorf("%w: the project is not enabled", ErrConflict)
	}
	tx, err := s.db.Tx(ctx)
	if err != nil {
		return nil, l, now, err
	}
	if l, err = lease(tx.QueryRow(ctx, leases+` WHERE id=$1 AND project_id=$2 FOR UPDATE`, held.LeaseID, held.ProjectID)); err != nil {
		return nil, l, now, err
	}
	var site string
	if err := tx.QueryRow(ctx, `SELECT site FROM metal_deliveries WHERE lease_id=$1`, held.LeaseID).Scan(&site); err != nil {
		return nil, l, now, rowError(err)
	}
	check := held.WorkerCheck
	check.Revision = l.Revision
	c, err := workerCandidate(ctx, tx, held.LeaseID, site, check)
	if errors.Is(err, ErrNotFound) || err == nil && (c.Binding != held.Binding || c.MachineID != held.MachineID) {
		err = fmt.Errorf("%w: the machine is no longer delivered as it was bound", ErrConflict)
	}
	if err != nil {
		return nil, l, now, err
	}
	now, err = scanIntent(tx.QueryRow(ctx, intents+` WHERE id=$1 AND lease_id=$2 FOR UPDATE`, held.RequestID, held.LeaseID))
	if err == nil && (now.Cancellation != nil || now.State != WorkerJoining || now.WorkerIntentRequest != held.WorkerIntentRequest) {
		err = fmt.Errorf("%w: the machine is not bound and waiting to join", ErrConflict)
	}
	return tx, l, now, err
}

// IssueWorkerJoin records a bootstrap token before the cluster gets it, so that no token exists that nobody would
// delete. One token at a time, and none once a certificate request of this intent was chosen.
func (s *Store) IssueWorkerJoin(ctx context.Context, held WorkerIntent, tokenID string, until time.Time, actor string) (out WorkerIntent, err error) {
	if tokenID == "" || actor == "" {
		return out, ErrInvalid
	}
	err = s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, l, now, err := s.lockJoining(ctx, held)
		if err != nil {
			return err
		}
		if err := now.JoinOpen(); err != nil {
			return err
		}
		out, err = scanIntent(tx.QueryRow(ctx, `UPDATE metal_worker_intents SET token_id=$2,token_until=$3,token_revoked_at=NULL,join_reason='' WHERE id=$1
 RETURNING `+intentColumns, held.RequestID, tokenID, until))
		if err != nil {
			return err
		}
		return recordIntentRevision(ctx, tx, l, "worker_intent_join", held.RequestID+"/"+tokenID, actor)
	})
	return out, err
}

// JoinOpen says why no join script may be given out for the intent now, or nil.
func (in WorkerIntent) JoinOpen() error {
	switch {
	case in.State != WorkerJoining || in.Cancellation != nil:
		return fmt.Errorf("%w: bind the machine first; only a hold in the state joining can join", ErrConflict)
	case in.RequestUID != "":
		return fmt.Errorf("%w: this machine was already admitted once. Detach it before it joins again", ErrConflict)
	case in.TokenID != "": // also after the token's deletion, until ExpireWorkerJoin has stored that it gave no access
		return fmt.Errorf("%w: a join script was already given out. It ends at %s, and the portal then checks that it gave no access; ask for another one after that", ErrConflict, in.TokenUntil.UTC().Format(time.RFC3339))
	}
	return nil
}

// ClaimWorkerRequest chooses the one certificate request that may ever be approved for the intent. It is recorded before
// the approval: after a crash the same request can be approved, never another one.
func (s *Store) ClaimWorkerRequest(ctx context.Context, held WorkerIntent, requestUID string) error {
	if requestUID == "" {
		return ErrInvalid
	}
	return s.db.WithTx(ctx, func(ctx context.Context) error {
		tx, _, now, err := s.lockJoining(ctx, held)
		if err != nil {
			return err
		}
		if now.TokenID != held.TokenID || now.TokenRevokedAt != nil || now.RequestUID != "" && now.RequestUID != requestUID {
			return ErrConflict
		}
		return changedOne(tx.Exec(ctx, `UPDATE metal_worker_intents SET csr_uid=$2,join_reason='' WHERE id=$1 AND token_until>now()`, held.RequestID, requestUID))
	})
}

// SetWorkerAccess records until when the certificate that the node got at first is valid.
func (s *Store) SetWorkerAccess(ctx context.Context, held WorkerIntent, until time.Time) error {
	return changedOne(s.db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET access_until=$3 WHERE id=$1 AND csr_uid=$2 AND csr_uid<>''`, held.RequestID, held.RequestUID, until))
}

// ActivateWorker stores the Node that registered with the approved certificate.
func (s *Store) ActivateWorker(ctx context.Context, held WorkerIntent, nodeUID string) error {
	if nodeUID == "" {
		return ErrInvalid
	}
	return changedOne(s.db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET state='active',node_uid=$3,join_reason='' WHERE id=$1 AND csr_uid=$2 AND csr_uid<>'' AND state='joining' AND cancelled IS NULL`, held.RequestID, held.RequestUID, nodeUID))
}

// WorkerTokenRevoked records that the cluster no longer has the token.
func (s *Store) WorkerTokenRevoked(ctx context.Context, held WorkerIntent) error {
	_, err := s.db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET token_revoked_at=now() WHERE id=$1 AND token_id=$2 AND token_revoked_at IS NULL`, held.RequestID, held.TokenID)
	return err
}

// ExpireWorkerJoin ends a join that did not become a Node in time. Without a certificate the machine is bound and not
// joined, as before the script, and may try again: the hold lets go of the token, which must be deleted. If it got one, or if that cannot be excluded, the hold leaves: every
// fence stays until the detach has proven the access gone.
func (s *Store) ExpireWorkerJoin(ctx context.Context, held WorkerIntent, access bool, reason string) error {
	return changedOne(s.db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET state=CASE WHEN $3 OR csr_uid<>'' THEN 'leaving' ELSE 'joining' END,
 token_id=CASE WHEN $3 OR csr_uid<>'' THEN token_id ELSE '' END,join_reason=$4
 WHERE id=$1 AND token_id=$2 AND state='joining' AND cancelled IS NULL AND token_until<=now() AND ($3 OR token_revoked_at IS NOT NULL)`, held.RequestID, held.TokenID, access, reason))
}

// WithdrawWorkerJoin lets go of a deleted token that gave no access before its end: nobody got the script, or a detach
// found no approved request.
func (s *Store) WithdrawWorkerJoin(ctx context.Context, held WorkerIntent, reason string) error {
	return changedOne(s.db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET token_id='',join_reason=$3
 WHERE id=$1 AND token_id=$2 AND state IN ('joining','leaving') AND csr_uid='' AND token_revoked_at IS NOT NULL`, held.RequestID, held.TokenID, reason))
}

// NoteWorkerJoin shows the operator what the join waits for.
func (s *Store) NoteWorkerJoin(ctx context.Context, held WorkerIntent, reason string) error {
	_, err := s.db.Pool.Exec(ctx, `UPDATE metal_worker_intents SET join_reason=$3 WHERE id=$1 AND token_id=$2 AND state='joining'`, held.RequestID, held.TokenID, reason)
	return err
}

// WorkerJoins are the intents with a token in the cluster, and those whose join has no stored result yet: a pass that
// deleted the token and then failed is repeated.
func (s *Store) WorkerJoins(ctx context.Context) ([]WorkerIntent, error) {
	rows, err := s.db.Pool.Query(ctx, intents+` WHERE cancelled IS NULL AND state<>'released' AND token_id<>'' AND (token_revoked_at IS NULL OR state='joining') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (WorkerIntent, error) { return scanIntent(row) })
}

func changedOne(tag pgconn.CommandTag, err error) error {
	if err == nil && tag.RowsAffected() != 1 {
		return ErrConflict
	}
	return err
}
