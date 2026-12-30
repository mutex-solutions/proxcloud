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
		RunID: j.RunID, JobID: j.JobID, At: at.UTC(), Start: j.Start, Lost: j.Lost, VerifiedStart: j.VerifiedStart,
		VCPUs: v.Placement.VCPUs, RAMMiB: v.Placement.RAMMiB,
	}
	validSize := archive.VCPUs > 0 && archive.VCPUs <= 1024 && archive.RAMMiB > 0 && archive.RAMMiB <= 1<<24
	if validSize && j.VerifiedStart && j.VerifiedEnd && !v.ReservedAt.IsZero() && !j.Start.Before(v.ReservedAt) && !v.Deadline.IsZero() && j.Start.Before(v.Deadline) && !j.Finish.After(at) && j.Deadline.Sub(j.Start) <= (5*24*time.Hour+Grace) &&
		(!v.Deadline.Before(j.Deadline) || !j.Finish.After(v.Deadline)) {
		archive.Minutes = j.Minutes()
		if archive.Minutes > 0 {
			archive.Finish = j.Finish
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
