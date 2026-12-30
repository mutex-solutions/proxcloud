package project

import (
	"context"
	"fmt"
	"net/http"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// SetMetalBlockingLease wires the persistent Metal hold regardless of whether
// operator Metal routes are enabled. Use the same primary DB as this repo.
func (r *Repo) SetMetalBlockingLease(check func(context.Context, string) (string, error)) {
	r.metalBlockingLease = check
}

func (r *Repo) checkNoMetalLease(ctx context.Context, id string) error {
	if r.metalBlockingLease == nil {
		return nil
	}
	leaseID, err := r.metalBlockingLease(ctx, id)
	if err != nil {
		return fmt.Errorf("check Metal deletion hold: %w", err)
	}
	if leaseID != "" {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, "Project deletion is blocked by Metal lease "+leaseID)
	}
	return nil
}

// ScheduleDeletionByOperator routes the internal admin mutation through the
// same locked status change as customer scheduling and immediate deletion.
func (s *Service) ScheduleDeletionByOperator(ctx context.Context, id, expect string) error {
	p, err := s.GetProjectByID(ctx, id)
	if err != nil {
		return err
	}
	if p.Status != expect {
		return errProjectChanged
	}
	_, err = s.ScheduleDeletion(ctx, p, false)
	return err
}
