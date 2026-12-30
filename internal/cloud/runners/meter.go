package runners

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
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
		RunID: j.RunID, JobID: j.JobID, At: at.UTC(), Start: j.Start, Lost: j.Lost || j.ClockRejected,
		VCPUs: v.Placement.VCPUs, RAMMiB: v.Placement.RAMMiB,
	}
	validSize := archive.VCPUs > 0 && archive.VCPUs <= 1024 && archive.RAMMiB > 0 && archive.RAMMiB <= 1<<24
	if start := j.ClockStart; start != nil && clockOwnedSlot(v, p) && start.Runner == v.RunnerID && start.Set == p.ScaleSetID && start.Delivery > 0 &&
		start.Installation == p.Binding.InstallationID && start.Group == p.Binding.GroupID && start.Grant == p.Binding.GrantRevision {
		archive.VerifiedStart = !j.ClockRejected // preserve payer for a zero/late correction; not a verified execution timestamp yet
		archive.ClockID = start.Repository
		archive.StartDelivery, archive.RunnerID, archive.ScaleSetID = start.Delivery, start.Runner, start.Set
		if end := j.ClockEnd; validSize && archive.VerifiedStart && !archive.Lost && j.Completed && terminalClockOrder(start, end, v, j, at) {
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
	if v.Job != nil && v.Job.RecordedMinutes > 0 {
		// The positive proof marker, usage decision and claims previously
		// committed in one transaction. Future provider changes cannot reopen it.
		return nil
	}
	if archive := jobArchive(p, v, at); archive != nil {
		if archive.Minutes <= 0 {
			_, err := s.cloud.RecordRunnerJob(ctx, *archive)
			return err
		}
		var es externalservice.ExternalService
		found, err := s.db.C("externalService").Get(ctx, p.ServiceID, &es)
		if err != nil {
			return err
		}
		if !found || !runnerUsageProvider(es, p, v) {
			// A delivery cannot authorize billing for a replaced/disabled
			// provider. Keep the terminal usage zero; do not stall its ACK.
			archive.Minutes, archive.VerifiedStart, archive.Lost = 0, false, true
			archive.Start, archive.Finish = v.Job.Start, time.Time{}
			archive.EndDelivery, archive.RepositoryID, archive.Conclusion = 0, 0, ""
		}
		// RecordRunnerJob joins this transaction. A successful no-op (e.g.
		// another slot owns the job) is not an accepted execution interval.
		recorded, err := s.cloud.RecordRunnerJob(ctx, *archive)
		if err != nil {
			return err
		}
		job := *v.Job
		job.RecordedMinutes = recorded
		job.ClockRejected = recorded == 0
		v.Job = &job
		if saved, err := s.vms.Replace(ctx, v.ID, &v); err != nil {
			return err
		} else if !saved {
			return ErrConflict
		}
	}
	return nil
}

func runnerUsageProvider(es externalservice.ExternalService, p Pool, v VM) bool {
	return es.ID == p.ServiceID && es.IsProxmox() && !es.IsDisabled() && externalservice.RawPVEObservationGeneration(&es) == v.ProviderRevision
}
