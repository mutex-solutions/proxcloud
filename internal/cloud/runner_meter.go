package cloud

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// RunnerJobArchive is written only by the locked runner slot transaction.
// At is for invoice attribution, never evidence of time spent running.
type RunnerJobArchive struct {
	SlotID, PoolID, ProjectID, ServiceID, JobID string
	RunID                                       int64
	At, Start, Finish                           time.Time
	Minutes, VCPUs, RAMMiB                      int
	Lost                                        bool
}

func (a RunnerJobArchive) history() History {
	id := "runner-job-" + a.SlotID
	return History{ID: id, CloudResourceID: id, ExternalID: id, ProjectID: a.ProjectID, ServiceID: a.ServiceID,
		Type: TypeRunnerJob, DeletedAt: &a.At, Data: map[string]any{
			"poolId": a.PoolID, "runId": strconv.FormatInt(a.RunID, 10), "jobId": a.JobID,
			"start": a.Start, "finish": a.Finish, "verifiedMinutes": a.Minutes,
			"vcpus": a.VCPUs, "ramMiB": a.RAMMiB, "lost": a.Lost,
		}}
}

// RecordRunnerJob archives a slot once. A zero may be corrected once without
// rewriting its invoice month; LOST stays terminal. The deterministic key and
// row lock make replay/update independent of a process or the GitHub cursor.
func (r *Repo) RecordRunnerJob(ctx context.Context, a RunnerJobArchive) error {
	if a.SlotID == "" || a.PoolID == "" || a.ProjectID == "" || a.ServiceID == "" || a.JobID == "" || a.RunID <= 0 || a.At.IsZero() {
		return errors.New("invalid runner archive identity")
	}
	if a.Minutes < 0 || a.Minutes > 7230 || a.Minutes > 0 && (a.Lost || a.Start.IsZero() || a.Finish.Before(a.Start) || a.Finish.After(a.At) || a.VCPUs < 1 || a.VCPUs > 1024 || a.RAMMiB < 1 || a.RAMMiB > 1<<24) {
		return errors.New("invalid runner archive total")
	}
	h := a.history()
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, h.ID); err != nil {
			return err
		}
		var old History
		found, err := r.history.GetForUpdate(tc, h.ID, &old)
		if err != nil {
			return err
		}
		if !found {
			_, err := r.history.InsertOne(tc, h)
			return err
		}
		next, err := a.correct(old)
		if err != nil || next == nil {
			return err
		}
		_, err = r.history.Replace(tc, h.ID, next)
		return err
	})
}

func (a RunnerJobArchive) correct(old History) (*History, error) {
	h := a.history()
	if old.Type != h.Type || old.CloudResourceID != h.CloudResourceID || old.ProjectID != h.ProjectID || old.ServiceID != h.ServiceID || old.DeletedAt == nil {
		return nil, errors.New("runner archive identity conflict")
	}
	if old.Data["poolId"] != a.PoolID || old.Data["runId"] != h.Data["runId"] || old.Data["jobId"] != a.JobID ||
		old.Data["start"] != a.Start.Format(time.RFC3339Nano) || old.Data["vcpus"] != float64(a.VCPUs) || old.Data["ramMiB"] != float64(a.RAMMiB) {
		return nil, errors.New("runner archive generation conflict")
	}
	lost, ok := old.Data["lost"].(bool)
	previous, numeric := old.Data["verifiedMinutes"].(float64)
	if !ok || !numeric || lost || previous != 0 || a.Minutes == 0 && !a.Lost {
		return nil, nil
	}
	h.DeletedAt = old.DeletedAt
	return &h, nil
}
