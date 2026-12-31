package billing

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// SuspensionProcessStatus values.
const (
	SuspensionInProgress = "IN_PROGRESS"
	SuspensionSuspended  = "SUSPENDED"
	SuspensionResolved   = "RESOLVED"
)

// SuspensionProcess is the "suspension" document tracking record for a billing
// profile's dunning/auto-suspension lifecycle.
type SuspensionProcess struct {
	ID               string                           `json:"id,omitempty"`
	Status           string                           `json:"status,omitempty"`
	BillingProfileID string                           `json:"billingProfileId,omitempty"`
	SuspendedBy      string                           `json:"suspendedBy,omitempty"` // the source of a suspension that was not the job's own
	Notifications    []pricing.SuspensionNotification `json:"notifications,omitempty"`
	CreatedAt        *time.Time                       `json:"createdAt,omitempty"`
	UpdatedAt        *time.Time                       `json:"updatedAt,omitempty"`
}

// FindFirstSuspensionByStatus finds the first suspension by billing profile + status.
func (r *Repo) FindFirstSuspensionByStatus(ctx context.Context, bpID, status string) (*SuspensionProcess, error) {
	return r.findFirstSuspension(ctx, pgdoc.M{"billingProfileId": bpID, "status": status})
}

// FindFirstSuspensionByStatusIn finds the first suspension by billing profile + status-in.
func (r *Repo) FindFirstSuspensionByStatusIn(ctx context.Context, bpID string, statuses ...string) (*SuspensionProcess, error) {
	return r.findFirstSuspension(ctx, pgdoc.M{"billingProfileId": bpID, "status": pgdoc.M{"$in": statuses}})
}

func (r *Repo) findFirstSuspension(ctx context.Context, filter pgdoc.M) (*SuspensionProcess, error) {
	var sp SuspensionProcess
	found, err := r.suspensions.FindOne(ctx, filter, &sp)
	if err != nil || !found {
		return nil, err
	}
	return &sp, nil
}

// ExistsSuspensionByStatusIn reports whether a suspension exists by billing profile + status-in.
func (r *Repo) ExistsSuspensionByStatusIn(ctx context.Context, bpID string, statuses ...string) (bool, error) {
	return r.suspensions.Exists(ctx, pgdoc.M{"billingProfileId": bpID, "status": pgdoc.M{"$in": statuses}})
}

// AllSuspensionsByBillingProfile returns all suspensions for a billing profile.
func (r *Repo) AllSuspensionsByBillingProfile(ctx context.Context, bpID string) ([]SuspensionProcess, error) {
	return findTyped[SuspensionProcess](ctx, r.suspensions, pgdoc.M{"billingProfileId": bpID})
}

// markSuspensions marks every open process of the profile as suspended by source, not by the job. An older release can have
// left more than one.
func (r *Repo) markSuspensions(ctx context.Context, bpID, source string) error {
	_, err := r.suspensions.SetFields(ctx, pgdoc.M{"billingProfileId": bpID, "status": pgdoc.M{"$in": []string{SuspensionInProgress, SuspensionSuspended}}},
		pgdoc.M{"status": SuspensionSuspended, "suspendedBy": source, "updatedAt": time.Now().UTC()}, nil)
	return err
}

// resolveSuspensions ends every SUSPENDED process of the profile.
func (r *Repo) resolveSuspensions(ctx context.Context, bpID string) error {
	_, err := r.suspensions.SetFields(ctx, pgdoc.M{"billingProfileId": bpID, "status": SuspensionSuspended},
		pgdoc.M{"status": SuspensionResolved, "updatedAt": time.Now().UTC()}, nil)
	return err
}

// SaveSuspensionProcess inserts a new process (generated id, createdAt set). setSuspension changes one.
func (r *Repo) SaveSuspensionProcess(ctx context.Context, sp *SuspensionProcess) error {
	now := time.Now().UTC()
	sp.CreatedAt, sp.UpdatedAt = &now, &now
	id, err := r.suspensions.InsertOne(ctx, sp)
	if err != nil {
		return err
	}
	sp.ID = id
	return nil
}

// setSuspension writes the named fields of a process and no other: an operator can mark it (markSuspensions) while the
// job, which read it before, sends a mail.
func (r *Repo) setSuspension(ctx context.Context, id string, set pgdoc.M) error {
	set["updatedAt"] = time.Now().UTC()
	_, err := r.suspensions.SetByID(ctx, id, set, nil)
	return err
}
