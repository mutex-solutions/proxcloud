package runners

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// jobArchive is a projection of the same slot generation that accepted the
// start. An unfinished job stays in the slot ledger, never the billing cache.
// A timestamp-less completion or a gone slot can seal a zero for correction.
// ReserveOne's immutable placement, not a mutable pool flavor, owns the size.
func jobArchive(p Pool, v VM, at time.Time) *cloud.RunnerJobArchive {
	j := v.Job
	if j == nil || (!j.Completed && !j.Lost && v.State != Gone) || p.ID != v.PoolID || p.ServiceID != v.Placement.ServiceID || v.ID == "" || j.RunID <= 0 || j.JobID == "" {
		return nil
	}
	archive := cloud.RunnerJobArchive{
		SlotID: v.ID, PoolID: p.ID, ProjectID: p.ProjectID, ServiceID: p.ServiceID,
		RunID: j.RunID, JobID: j.JobID, At: at.UTC(), Start: j.Start, Lost: j.Lost,
		VCPUs: v.Placement.VCPUs, RAMMiB: v.Placement.RAMMiB,
	}
	validSize := archive.VCPUs > 0 && archive.VCPUs <= 1024 && archive.RAMMiB > 0 && archive.RAMMiB <= 1<<24
	if start := j.ClockStart; start != nil && clockOwnedSlot(v, p) && start.Runner == v.RunnerID && start.Set == p.ScaleSetID && start.Delivery > 0 &&
		start.Installation == p.Binding.InstallationID && start.Group == p.Binding.GroupID && start.Grant == p.Binding.GrantRevision {
		archive.VerifiedStart = true // preserve payer for a zero/late correction; not a verified execution timestamp yet
		archive.ClockID = start.Repository
		archive.StartDelivery, archive.RunnerID, archive.ScaleSetID = start.Delivery, start.Runner, start.Set
		if end := j.ClockEnd; validSize && !archive.Lost && j.Completed && terminalClockOrder(start, end, v, j, at) {
			// Preserve the existing configured cutoff from the actual start.
			// If this site's planned stop came before that limit and before the
			// provider finish, it is LOST rather than a shorter charge.
			life := j.Deadline.Sub(j.Start) // immutable setting captured at the queued start
			limit := end.Started.Add(life)
			host := v.Deadline
			if !j.Cutoff.IsZero() && j.Cutoff.Before(host) {
				host = j.Cutoff
			}
			if host.Before(limit) && end.Finished.After(host) {
				archive.Lost = true
			} else if life > 0 && life <= 5*24*time.Hour+Grace {
				archive.Start, archive.Finish = end.Started, end.Finished
				archive.Minutes = (Job{Start: end.Started, Finish: end.Finished, Completed: true, Deadline: limit}).Minutes()
				archive.EndDelivery, archive.RepositoryID, archive.Conclusion = end.Delivery, end.RepositoryID, end.Result
			}
		}
	}
	if archive.Minutes == 0 && !archive.Lost && v.State != Gone {
		return nil // uncertain end: wait until the slot's removal is proven
	}
	return &archive
}

func (s *Store) archiveJob(ctx context.Context, p Pool, v VM, at time.Time) error {
	if archive := jobArchive(p, v, at); archive != nil {
		return s.cloud.RecordRunnerJob(ctx, *archive)
	}
	return nil
}
