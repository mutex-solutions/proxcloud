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
	// SUSPENDED before IN_PROGRESS, operator marks before missing marks: a duplicate must not hide either.
	found, err := r.suspensions.FindOne(ctx, filter, &sp, pgdoc.Sort(pgdoc.Desc("status"), pgdoc.Asc("suspendedBy"), pgdoc.Asc("_id")))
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

// lockStatus locks the profile's row until the transaction ends and answers its status now. An operator's suspension and the
// job's own both take it first, so the job never acts on a profile that an operator has suspended since the job read it.
func (r *Repo) lockStatus(ctx context.Context, bpID string) (string, error) {
	var bp BillingProfile
	_, err := r.profiles.GetForUpdate(ctx, bpID, &bp)
	return bp.Status, err
}

// operatorSuspension updates the same rows in the same order as applySuspension. Older releases could
// leave several open processes, so mark all of them on suspend and end all suspended ones on resume.
func (r *Repo) operatorSuspension(ctx context.Context, bp *BillingProfile, status, source string) error {
	if err := r.suspensions.Ensure(ctx); err != nil {
		return err
	}
	filter := pgdoc.M{"billingProfileId": bp.ID, "status": SuspensionSuspended}
	set := pgdoc.M{"status": SuspensionResolved, "updatedAt": time.Now().UTC()}
	if status == StatusSuspended {
		filter["status"] = pgdoc.M{"$in": []string{SuspensionInProgress, SuspensionSuspended}}
		set["status"], set["suspendedBy"] = SuspensionSuspended, source
	}
	err := r.profiles.DB().WithTx(ctx, func(tc context.Context) error {
		if _, err := r.lockStatus(tc, bp.ID); err != nil {
			return err
		}
		if _, err := r.suspensions.SetFields(tc, filter, set, nil); err != nil {
			return err
		}
		return r.setFields(tc, bp, pgdoc.M{"status": status})
	})
	if err == nil {
		bp.Status = status
	}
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

// openSuspension is SaveSuspensionProcess while the profile is still ACTIVE. Without a process an operator's suspension has
// nothing to mark, and one opened after it would be the job's own, which the next pass ends.
func (r *Repo) openSuspension(ctx context.Context, sp *SuspensionProcess) (opened bool, err error) {
	if err := r.suspensions.Ensure(ctx); err != nil {
		return false, err
	}
	err = r.profiles.DB().WithTx(ctx, func(tc context.Context) error {
		status, err := r.lockStatus(tc, sp.BillingProfileID)
		if err != nil || status != StatusActive {
			return err
		}
		// Another pass may have opened one while we waited for the profile.
		exists, err := r.ExistsSuspensionByStatusIn(tc, sp.BillingProfileID, SuspensionInProgress, SuspensionSuspended)
		if err != nil || exists {
			return err
		}
		opened = true
		return r.SaveSuspensionProcess(tc, sp)
	})
	return opened, err
}

// applySuspension claims the process the job reviewed and changes the profile in the same transaction.
// Only an ACTIVE profile is suspended. A resume keeps the process open through the cloud walk and mail, so an operator can
// mark it again.
func (r *Repo) applySuspension(ctx context.Context, sp *SuspensionProcess, bp *BillingProfile, status string) (bool, error) {
	var claimed bool
	err := r.profiles.DB().WithTx(ctx, func(tc context.Context) error {
		now, err := r.lockStatus(tc, bp.ID)
		if err != nil || status == StatusSuspended && now != StatusActive {
			return err
		}
		ok, err := r.setSuspension(tc, sp, pgdoc.M{"status": SuspensionSuspended})
		if err != nil || !ok {
			return err
		}
		if status == StatusActive {
			if err := r.resolveDuplicates(tc, sp); err != nil {
				return err
			}
		}
		claimed = true
		return r.setFields(tc, bp, pgdoc.M{"status": status})
	})
	if err == nil && claimed {
		bp.Status, sp.Status = status, SuspensionSuspended
	}
	return claimed, err
}

// endWarning resolves a warning as it was reviewed. It takes its turn with a suspension of the profile.
func (r *Repo) endWarning(ctx context.Context, sp *SuspensionProcess) (ok bool, err error) {
	err = r.profiles.DB().WithTx(ctx, func(tc context.Context) error {
		status, err := r.lockStatus(tc, sp.BillingProfileID)
		if err != nil || status == StatusSuspended {
			return err
		}
		ok, err = r.setSuspension(tc, sp, pgdoc.M{"status": SuspensionResolved})
		if err != nil || !ok {
			return err
		}
		return r.resolveDuplicates(tc, sp)
	})
	return ok, err
}

// Older releases could open several warnings for one debt. Close the others
// under the profile lock only after claiming the process we reviewed.
func (r *Repo) resolveDuplicates(ctx context.Context, sp *SuspensionProcess) error {
	filter := pgdoc.M{"billingProfileId": sp.BillingProfileID, "status": SuspensionInProgress}
	if sp.Status == SuspensionSuspended {
		// Older passes could each suspend the profile. Only the claimed process
		// needs to stay open during a resume in case an operator suspends again.
		filter["status"] = pgdoc.M{"$in": []string{SuspensionInProgress, SuspensionSuspended}}
		filter["_id"] = pgdoc.M{"$ne": sp.ID}
	}
	_, err := r.suspensions.SetFields(ctx, filter, pgdoc.M{"status": SuspensionResolved, "updatedAt": time.Now().UTC()}, nil)
	return err
}

// setSuspension updates only the process the job reviewed. During a warning or resume an operator can suspend
// the profile again, even with the same status and suspendedBy. operatorSuspension changes updatedAt in that case too.
func (r *Repo) setSuspension(ctx context.Context, sp *SuspensionProcess, set pgdoc.M) (bool, error) {
	filter := pgdoc.M{"_id": sp.ID, "status": sp.Status, "updatedAt": nil}
	if sp.UpdatedAt != nil {
		filter["updatedAt"] = *sp.UpdatedAt
	}
	now := time.Now().UTC()
	set["updatedAt"] = now
	ok, err := r.suspensions.SetFieldsOne(ctx, filter, set, nil)
	if ok {
		sp.UpdatedAt = &now // a warning and a suspension can fall in the same pass
	}
	return ok, err
}
