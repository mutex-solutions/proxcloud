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
	Lost, VerifiedStart                         bool
}

func (a RunnerJobArchive) history(profileID string) History {
	id := "runner-job-" + a.SlotID
	return History{ID: id, CloudResourceID: id, ExternalID: id, ProjectID: a.ProjectID, ServiceID: a.ServiceID,
		Type: TypeRunnerJob, DeletedAt: &a.At, Data: map[string]any{
			"poolId": a.PoolID, "runId": strconv.FormatInt(a.RunID, 10), "jobId": a.JobID, "billingProfileId": profileID,
			"start": a.Start.UTC(), "finish": a.Finish.UTC(), "verifiedMinutes": a.Minutes, "evidenceRecordedAt": a.At.UTC(),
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
	if a.Minutes < 0 || a.Minutes > 7230 || a.Minutes > 0 && (!a.VerifiedStart || a.Lost || a.Start.IsZero() || a.Finish.Before(a.Start) || a.Finish.After(a.At) || a.VCPUs < 1 || a.VCPUs > 1024 || a.RAMMiB < 1 || a.RAMMiB > 1<<24) {
		return errors.New("invalid runner archive total")
	}
	h := a.history("")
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
			var profileID string
			if a.VerifiedStart && !a.Lost {
				profileID, err = r.runnerPayer(tc, a.ProjectID)
				if err != nil {
					return err
				}
			}
			_, err = r.history.InsertOne(tc, a.history(profileID))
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
	profileID, _ := old.Data["billingProfileId"].(string)
	h := a.history(profileID)
	if old.Type != h.Type || old.CloudResourceID != h.CloudResourceID || old.ProjectID != h.ProjectID || old.ServiceID != h.ServiceID || old.DeletedAt == nil {
		return nil, errors.New("runner archive identity conflict")
	}
	if old.Data["poolId"] != a.PoolID || old.Data["runId"] != h.Data["runId"] || old.Data["jobId"] != a.JobID ||
		old.Data["start"] != a.Start.UTC().Format(time.RFC3339Nano) || old.Data["vcpus"] != float64(a.VCPUs) || old.Data["ramMiB"] != float64(a.RAMMiB) {
		return nil, errors.New("runner archive generation conflict")
	}
	lost, ok := old.Data["lost"].(bool)
	previous, numeric := old.Data["verifiedMinutes"].(float64)
	if !ok || !numeric || lost || previous != 0 || a.Minutes == 0 && !a.Lost {
		return nil, nil
	}
	if a.At.Before(*old.DeletedAt) {
		return nil, errors.New("runner correction precedes archive")
	}
	h.DeletedAt = old.DeletedAt
	return &h, nil
}

// runnerPayer is a snapshot at the first archive, not a lookup at replay:
// moving a project to another payer cannot invoice the same job a second time.
// Unknown or unrated ownership errs in the customer's favor.
func (r *Repo) runnerPayer(ctx context.Context, projectID string) (string, error) {
	var p struct {
		BillingProfileID string `json:"billingProfileId"`
		OrganizationID   string `json:"organizationId"`
		Status           string `json:"status"`
	}
	ok, err := r.db.C("project").Get(ctx, projectID, &p)
	if err != nil || !ok || p.Status != "ENABLED" {
		return "", err
	}
	if p.BillingProfileID == "" && p.OrganizationID != "" {
		var org struct {
			BillingProfileID string `json:"billingProfileId"`
		}
		ok, err := r.db.C("organization").Get(ctx, p.OrganizationID, &org)
		if err != nil || !ok {
			return "", err
		}
		p.BillingProfileID = org.BillingProfileID
	}
	if p.BillingProfileID == "" {
		return "", nil
	}
	var profile struct {
		Status string `json:"status"`
	}
	ok, err = r.db.C("billingProfile").Get(ctx, p.BillingProfileID, &profile)
	if err != nil || !ok || profile.Status != "ACTIVE" {
		return "", err
	}
	return p.BillingProfileID, nil
}

// FindRunnerJobArchives is deliberately separate from the elapsed-time
// resource read: move/hold/forecast paths must not reinterpret a settled total.
func (r *Repo) FindRunnerJobArchives(ctx context.Context, profileID, serviceID string, from, until time.Time) ([]History, error) {
	var out []History
	err := r.history.Find(ctx, pgdoc.M{"type": TypeRunnerJob, "serviceId": serviceID, "data.billingProfileId": profileID,
		"deletedAt": pgdoc.M{"$gte": from, "$lt": until}}, &out)
	return out, err
}
