package pve

import (
	"context"
	"errors"
	"time"
)

func (s *Service) HolderOperationStatus(ctx context.Context, project string) (*HolderOperation, error) {
	if s.HolderOperations == nil {
		return nil, errors.New("holder journal unavailable")
	}
	q, c := context.WithTimeout(ctx, s.HolderBudgets.defaults().DB)
	defer c()
	return s.HolderOperations.Pending(q, s.holderScope(project))
}

// PollHolderOperation never sends an operation again. The one write it can make takes the operation's own pending change
// back, once its task has ended (takeBackHolder). A
// previous status read pins the operation ID so an administrator cannot unknowingly
// observe/clear a different operation. One without a UPID settles only by the proof of settleUnstarted.
func (s *Service) PollHolderOperation(ctx context.Context, project, id string) error {
	op, err := s.HolderOperationStatus(ctx, project)
	if err != nil {
		return err
	}
	if op == nil {
		return nil
	}
	if op.ID != id {
		return conflictf("Operation changed; read status first")
	}
	// beginHolders only observes existing pending work; even successful recovery
	// returns a refresh-required409 so the triggering request can never replay it.
	_, release, err := s.beginHoldersExpected(ctx, project, id)
	if release != nil {
		defer release()
	}
	if err != nil {
		current, e := s.HolderOperationStatus(ctx, project)
		if e == nil && current == nil {
			return nil
		}
	}
	return err
}

// SettleHolderOperation lets the sync end what an API process left open when it died: it observes the project's open
// operation once its task has ended, and sends only what PollHolderOperation can. nil = none is open any more. An operation that a request still
// waits for is left alone at once: its task runs, or the request holds the lease.
func (s *Service) SettleHolderOperation(ctx context.Context, project string) error {
	if s.HolderOperations == nil {
		return nil
	}
	op, err := s.HolderOperationStatus(ctx, project)
	if err != nil || op == nil {
		return err
	}
	if op.UPID == "" {
		if time.Since(op.CreatedAt) < unstartedAfter {
			return holderPending(op)
		}
	} else if st, err := s.C.TaskStatus(ctx, op.UPID); err != nil && !s.configTaskGone(ctx, op, err) || err == nil && st.Status != "stopped" {
		return errors.Join(holderPending(op), err)
	}
	return s.withoutLeaseWait().PollHolderOperation(ctx, project, op.ID)
}

// withoutLeaseWait is s for a job that goes through all projects: a lease that a request holds is not waited for, and an
// effect that cannot be proved does not cost every other project a minute.
func (s *Service) withoutLeaseWait() *Service {
	quick := *s
	quick.HolderBudgets.Acquire, quick.HolderBudgets.Settlement = time.Second, 10*time.Second
	return &quick
}
