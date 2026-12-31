package cloud

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// RunnerClockSkew is how far GitHub's clock may differ from the portal's. A bill uses only GitHub's two times.
const RunnerClockSkew = 2 * time.Minute

// RunnerJobArchive is written only by the locked runner slot transaction.
// At is for invoice attribution, never evidence of time spent running.
type RunnerJobArchive struct {
	SlotID, PoolID, ProjectID, ServiceID, JobID string
	RunID                                       int64
	At, Start, Finish                           time.Time
	Minutes, VCPUs, RAMMiB                      int
	Lost, VerifiedStart                         bool
	ClockID, Conclusion                         string
	StartDelivery, EndDelivery, RunnerID        int64
	ScaleSetID, InstallationID                  int64
}

func (a RunnerJobArchive) history(profileID string) History {
	id := "runner-job-" + a.SlotID
	return History{ID: id, CloudResourceID: id, ExternalID: id, ProjectID: a.ProjectID, ServiceID: a.ServiceID,
		Type: TypeRunnerJob, DeletedAt: &a.At, Data: map[string]any{
			"poolId": a.PoolID, "runId": strconv.FormatInt(a.RunID, 10), "jobId": a.JobID, "billingProfileId": profileID,
			"start": a.Start.UTC(), "finish": a.Finish.UTC(), "verifiedMinutes": a.Minutes, "evidenceRecordedAt": a.At.UTC(),
			"vcpus": a.VCPUs, "ramMiB": a.RAMMiB, "lost": a.Lost,
			"clockId": a.ClockID, "conclusion": a.Conclusion,
			"startDelivery": strconv.FormatInt(a.StartDelivery, 10), "endDelivery": strconv.FormatInt(a.EndDelivery, 10),
			"runnerId": strconv.FormatInt(a.RunnerID, 10), "scaleSetId": strconv.FormatInt(a.ScaleSetID, 10),
		}}
}

// RecordRunnerJob archives a slot once. A zero may be corrected once without
// rewriting its invoice month; LOST stays terminal. The deterministic key and
// row lock make replay/update independent of a process or the GitHub cursor.
// Return only minutes actually recorded by this call. A rejected duplicate
// or an ineligible correction must not publish a positive total on the VM.
func (r *Repo) RecordRunnerJob(ctx context.Context, a RunnerJobArchive) (int, error) {
	if a.SlotID == "" || a.PoolID == "" || a.ProjectID == "" || a.ServiceID == "" || a.JobID == "" || a.RunID <= 0 || a.At.IsZero() {
		return 0, errors.New("invalid runner archive identity")
	}
	if a.Minutes < 0 || a.Minutes > 7230 || a.Minutes > 0 && (!a.VerifiedStart || a.Lost || a.Start.IsZero() || a.Finish.Before(a.Start) || a.Finish.After(a.At.Add(RunnerClockSkew)) || a.VCPUs < 1 || a.VCPUs > 1024 || a.RAMMiB < 1 || a.RAMMiB > 1<<24 || !a.clockValid()) {
		return 0, errors.New("invalid runner archive total")
	}
	h := a.history("")
	recorded := 0
	err := r.db.WithTx(ctx, func(tc context.Context) error {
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
			if a.Minutes > 0 {
				ok, err := r.claimRunnerClock(tc, a)
				if err != nil {
					return err
				}
				if !ok {
					profileID = ""
					a.Minutes = 0 // another slot already owns this job or registration
				}
			}
			_, err = r.history.InsertOne(tc, a.history(profileID))
			recorded = a.Minutes
			return err
		}
		next, err := a.correct(old)
		if err != nil || next == nil {
			return err
		}
		if a.Minutes > 0 {
			ok, err := r.claimRunnerClock(tc, a)
			if err != nil || !ok {
				return err
			}
		}
		saved, err := r.history.Replace(tc, h.ID, next)
		if err == nil && !saved {
			return errors.New("runner history disappeared during correction")
		}
		recorded = a.Minutes
		if err == nil && recorded > 0 {
			return r.enqueueRunnerCorrection(tc, *next)
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	return recorded, nil
}

// RunnerCorrection contains only the pointer to a positive replacement of an
// already archived zero. No pending work for regular jobs or legacy history
// is synthesized, and the old archive still owns month and payer.
type RunnerCorrection struct {
	ID      string     `json:"id"`
	Profile string     `json:"profileId"`
	Service string     `json:"serviceId"`
	Archive time.Time  `json:"archiveAt"`
	Proof   time.Time  `json:"proofAt"`
	RetryAt *time.Time `json:"retryAt,omitempty"`
}

// The queue is independent of invoice delivery and is populated atomically
// with the corrected history. Reads never scan old history for late proof.
func (r *Repo) enqueueRunnerCorrection(ctx context.Context, h History) error {
	pending, err := runnerCorrectionOf(h)
	if err != nil || pending == nil {
		return err
	}
	_, err = r.db.C("runnerUsageCorrection").InsertOne(ctx, pending)
	return err
}

func runnerCorrectionOf(h History) (*RunnerCorrection, error) {
	profile, _ := h.Data["billingProfileId"].(string)
	if profile == "" {
		return nil, nil
	}
	proof, ok := h.Data["evidenceRecordedAt"].(time.Time)
	if h.DeletedAt == nil || !ok || proof.Before(*h.DeletedAt) {
		return nil, errors.New("invalid runner correction evidence")
	}
	// Even in-month proof can commit after the closing worker has already
	// read the archive (e.g. an in-flight delivery just before midnight).
	return &RunnerCorrection{ID: h.ID, Profile: profile, Service: h.ServiceID, Archive: h.DeletedAt.UTC(), Proof: proof.UTC()}, nil
}

func EnsureRunnerCorrections(ctx context.Context, db *pgdoc.DB) error {
	t := db.C("runnerUsageCorrection")
	if err := t.Ensure(ctx); err != nil {
		return err
	}
	return t.EnsureIndex(ctx, "profile_archive_proof", false, pgdoc.F("profileId"), pgdoc.IndexField{Field: "archiveAt", Kind: pgdoc.KTime}, pgdoc.IndexField{Field: "proofAt", Kind: pgdoc.KTime})
}

func (r *Repo) PendingRunnerCorrections(ctx context.Context, profile string, endedBy, observedBy time.Time, limit int64) ([]RunnerCorrection, error) {
	tx, err := r.db.Tx(ctx)
	if err != nil {
		return nil, err // caller owns the payer lock on this transaction
	}
	// Match the same timestamp expression as the queue index in the range
	// predicate; pgdoc's generic range casts timestamps inline instead.
	rows, err := tx.Query(ctx, `SELECT id,doc FROM "runnerUsageCorrection"
		WHERE doc->>'profileId'=$1 AND pgdoc_ts(doc->>'proofAt') <= $2 AND pgdoc_ts(doc->>'archiveAt') < $3
		AND (doc->>'retryAt' IS NULL OR pgdoc_ts(doc->>'retryAt') <= $2)
		ORDER BY pgdoc_ts(doc->>'archiveAt'), pgdoc_ts(doc->>'proofAt'), id LIMIT $4`, profile, observedBy, endedBy, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c RunnerCorrection, err error) {
		var id string
		var doc []byte
		if err = row.Scan(&id, &doc); err == nil {
			err = pgdoc.Unmarshal(doc, id, &c)
		}
		return c, err
	})
}

func (r *Repo) RunnerCorrectionHistory(ctx context.Context, c RunnerCorrection) (History, bool, error) {
	var h History
	found, err := r.history.Get(ctx, c.ID, &h)
	return h, found, err
}

func (r *Repo) FinishRunnerCorrection(ctx context.Context, id string) error {
	_, err := r.db.C("runnerUsageCorrection").DeleteByID(ctx, id)
	return err
}

func (r *Repo) DeferRunnerCorrection(ctx context.Context, id string, retryAt time.Time) error {
	_, err := r.db.C("runnerUsageCorrection").SetByID(ctx, id, pgdoc.M{"retryAt": retryAt.UTC()}, nil)
	return err
}

func (a RunnerJobArchive) correct(old History) (*History, error) {
	profileID, _ := old.Data["billingProfileId"].(string)
	h := a.history(profileID)
	if old.Type != h.Type || old.CloudResourceID != h.CloudResourceID || old.ProjectID != h.ProjectID || old.ServiceID != h.ServiceID || old.DeletedAt == nil {
		return nil, errors.New("runner archive identity conflict")
	}
	if old.Data["poolId"] != a.PoolID || old.Data["runId"] != h.Data["runId"] || old.Data["jobId"] != a.JobID ||
		old.Data["vcpus"] != float64(a.VCPUs) || old.Data["ramMiB"] != float64(a.RAMMiB) {
		return nil, errors.New("runner archive generation conflict")
	}
	lost, ok := old.Data["lost"].(bool)
	previous, numeric := old.Data["verifiedMinutes"].(float64)
	if !ok || !numeric || lost || previous != 0 || a.Minutes == 0 && !a.Lost {
		return nil, nil
	}
	if a.Minutes > 0 && (!a.clockValid() || old.Data["clockId"] != a.ClockID || old.Data["startDelivery"] != h.Data["startDelivery"] ||
		old.Data["runnerId"] != h.Data["runnerId"] || old.Data["scaleSetId"] != h.Data["scaleSetId"]) {
		return nil, nil // old lifecycle-only history is never upgraded into a charge
	}
	if a.At.Before(*old.DeletedAt) {
		return nil, errors.New("runner correction precedes archive")
	}
	h.DeletedAt = old.DeletedAt
	return &h, nil
}

func (a RunnerJobArchive) clockValid() bool {
	digest, err := hex.DecodeString(a.ClockID)
	return err == nil && len(digest) == 32 && a.StartDelivery > 0 && a.EndDelivery >= a.StartDelivery && a.RunnerID > 0 && a.ScaleSetID > 0 && a.InstallationID > 0 &&
		(a.Conclusion == "succeeded" || a.Conclusion == "failed")
}

// Claim both identities in the archive transaction, across pools, payers,
// and invoice cycles. A registration is one-job-only; never bill a second
// interval on it, overlapping or not. The org/repository hash (ClockID)
// separates jobs that share display names or a runner request ID of zero.
// GitHub numbers runners per organization, so the App's installation there scopes the number.
func (a RunnerJobArchive) clockClaims() [2]string {
	job := fmt.Sprintf("runner-clock-job:%x", sha256.Sum256(fmt.Appendf(nil, "%s\x00%d\x00%s", a.ClockID, a.RunID, a.JobID)))
	runner := fmt.Sprintf("runner-clock-runner:%d:%d", a.InstallationID, a.RunnerID)
	return [2]string{job, runner}
}

func (r *Repo) claimRunnerClock(ctx context.Context, a RunnerJobArchive) (bool, error) {
	// Serialize the uncommon final-record path, including multi-job delivery
	// batches whose key order could otherwise deadlock across different pools.
	if err := r.db.LockXact(ctx, "runner-usage-clock-claims"); err != nil {
		return false, err
	}
	claims, keys := r.db.C("runnerUsageClaim"), a.clockClaims()
	return claimRunnerClockKeys(keys, a.SlotID, func(key string) (string, bool, error) {
		var old struct {
			Slot string `json:"slot"`
		}
		ok, err := claims.Get(ctx, key, &old)
		return old.Slot, ok, err
	}, func(key, slot string) error { return claims.Upsert(ctx, key, pgdoc.M{"slot": slot}) })
}

func claimRunnerClockKeys(keys [2]string, slot string, get func(string) (string, bool, error), put func(string, string) error) (bool, error) {
	for _, key := range keys {
		owner, ok, err := get(key)
		if err != nil || ok && owner != slot {
			return false, err
		}
	}
	for _, key := range keys {
		if err := put(key, slot); err != nil {
			return false, err
		}
	}
	return true, nil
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
