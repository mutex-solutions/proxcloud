package project

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// FunctionBuildExecutor is a trusted in-process adapter, never a tenant API.
// No adapter is installed before the site has a qualified worker. Fence must
// check the live admission/egress policy, capacity and the current site probe
// for each start. Start is create-only; the archive URL and Docker config
// are transient and must never be logged or mounted by the Dockerfile step.
// Observe also recovers a lost Start reply by the attempt's unique identity;
// an uncertain read is an error, never Missing. Stop preserves evidence.
type FunctionBuildExecutor interface {
	// Enabled reads the site's offer and binding in the caller's transaction.
	// False with no error is a confirmed switch-off, not a capacity failure.
	Enabled(context.Context, FunctionBuildJob) (bool, error)
	Fence(context.Context, FunctionBuildJob) error
	Start(ctx context.Context, job FunctionBuildJob, archiveURL string, pushConfig []byte) (podUID string, err error)
	Observe(context.Context, FunctionBuildJob) (FunctionBuildObservation, error)
	Stop(context.Context, FunctionBuildJob) error
	Logs(context.Context, FunctionBuildJob) ([]sandbox.BuildLogStage, error)
	Cleanup(context.Context, FunctionBuildJob) error
}
type FunctionBuildJob = sandbox.FunctionBuildJob
type FunctionBuildObservation = sandbox.FunctionBuildObservation

func (h *Handler) SetFunctionBuildExecutor(exec FunctionBuildExecutor, siteLimit int) {
	h.buildExecutor, h.buildLimit = exec, siteLimit
}

// An unreadable offer defers new work, but must not kill a pod or prevent
// observation of its billable interval. Only confirmed disablement stops it.
// The executor switch is about starts: an attempt that runs goes on without it.
func (h *Handler) buildOffer(ctx context.Context, job FunctionBuildJob) (enabled, disabled bool) {
	if h.buildExecutor == nil || !h.buildProjects[job.ProjectID] {
		return false, true
	}
	on, err := h.buildExecutor.Enabled(ctx, job)
	return on && err == nil && h.buildLimit > 0, !on && err == nil
}

type buildAttempt struct {
	ID              string     `json:"id"`
	DispatchedAt    time.Time  `json:"dispatchedAt"`
	RegistryID      string     `json:"registryId,omitempty"`
	RegistryHost    string     `json:"registryHost,omitempty"`
	PodUID          string     `json:"podUid,omitempty"`
	RunningSince    *time.Time `json:"runningSince,omitempty"`
	LastSeen        *time.Time `json:"lastSeen,omitempty"`
	VerifiedThrough *time.Time `json:"verifiedThrough,omitempty"`
	EndedAt         *time.Time `json:"endedAt,omitempty"`
	Reason          string     `json:"reason,omitempty"`
	Digest          string     `json:"digest,omitempty"`
	ArchivedAt      *time.Time `json:"archivedAt,omitempty"`
	Lost            bool       `json:"lost,omitempty"`
	CleanedAt       *time.Time `json:"cleanedAt,omitempty"`
	Log             []buildLog `json:"log,omitempty"`
}

func (b *buildRecord) activeAttempt() *buildAttempt {
	if b.OpenAttempt == "" || len(b.Attempts) == 0 {
		return nil
	}
	a := &b.Attempts[len(b.Attempts)-1]
	if a.ID != b.OpenAttempt || a.EndedAt != nil {
		return nil
	}
	return a
}
func functionBuildTag(attemptID string) string { return "proxcloud-b-" + attemptID }

func (b *buildRecord) job() FunctionBuildJob {
	j := FunctionBuildJob{ProjectID: b.ProjectID, ServiceID: b.ServiceID, FunctionID: b.FunctionID, BuildID: b.ID, RegistryID: b.RegistryID, Commit: b.Commit, RootDir: b.RootDir, Dockerfile: b.Dockerfile, BuildMethod: b.BuildMethod}
	if len(b.Attempts) != 0 {
		a := &b.Attempts[len(b.Attempts)-1]
		j.AttemptID, j.PodUID, j.DispatchedAt = a.ID, a.PodUID, a.DispatchedAt
		j.Destination = b.RegistryHost + "/" + b.repository() + ":" + functionBuildTag(a.ID)
	}
	return j
}

const (
	functionAttemptLimit    = 3
	projectOpenBuildLimit   = 2
	projectHourlyBuildLimit = 20
)

// rows include open attempts and this project's recent attempts even when
// the owning function has been deleted. Retry starts count toward the cap.
func (b *buildRecord) admit(fn *functionDoc, rows []buildRecord, limit int, now time.Time) bool {
	if !b.matches(fn) || b.State != functionBuildQueued || b.OpenAttempt != "" || len(b.Attempts) >= functionAttemptLimit || limit <= 0 || len(b.Attempts) > 0 && b.Attempts[len(b.Attempts)-1].CleanedAt == nil {
		return false
	}
	// Without a pod GitHub, the registry or the cluster did not answer before
	// the start. The next attempt comes 5 and then 20 minutes later, so that a
	// short outage does not use up all three.
	if n := len(b.Attempts); n > 0 {
		if last := &b.Attempts[n-1]; last.PodUID == "" && last.EndedAt != nil && now.Before(last.EndedAt.Add(time.Duration(n*n)*5*time.Minute)) {
			return false
		}
	}
	var site, project, recent int
	for i := range rows {
		other := &rows[i]
		if other.OpenAttempt != "" {
			if other.FunctionID == b.FunctionID {
				return false
			}
			if other.ServiceID == b.ServiceID {
				site++
			}
			if other.ProjectID == b.ProjectID {
				project++
			}
		}
		if other.ProjectID == b.ProjectID {
			for _, a := range other.Attempts {
				if a.DispatchedAt.After(now.Add(-time.Hour)) {
					recent++
				}
			}
		}
	}
	if site >= limit || project >= projectOpenBuildLimit || recent >= projectHourlyBuildLimit {
		return false
	}
	id := pgdoc.NewID()
	started, ok := markFunctionBuildStarted(b.transition(), fn.SourceBuild.key(), functionBuildKey{b.FunctionID, b.ID}, b.Revision, id)
	if !ok {
		return false
	}
	b.Attempts = append(b.Attempts, buildAttempt{ID: id, DispatchedAt: now})
	b.OpenAttempt, b.LastAttempt, b.State, b.Reason = id, &now, started.State, ""
	return true
}

// observe only accepts evidence for the currently open attempt. A late
// success closes usage but can never revive a superseded build. Never store
// raw pod diagnostics (they can contain signed archive URLs).
func (b *buildRecord) observe(o FunctionBuildObservation, now time.Time) bool {
	a := b.activeAttempt()
	if a == nil || o.AttemptID != a.ID || o.Destination != b.job().Destination || (b.State != functionBuildBuilding && b.State != functionBuildSuperseded) {
		return false
	}
	if o.Missing {
		if o.Digest != "" || o.PodUID != "" && o.PodUID != a.PodUID || a.PodUID == "" && now.Before(a.DispatchedAt.Add(2*time.Minute)) {
			return false
		}
		o.Failed, o.Retryable, o.EndedAt = true, true, now
		if a.VerifiedThrough != nil {
			o.EndedAt = *a.VerifiedThrough
		}
	} else {
		if o.PodUID == "" || (a.PodUID != "" && a.PodUID != o.PodUID) || (a.LastSeen != nil && now.Before(*a.LastSeen)) {
			return false
		}
		if !o.RunningSince.IsZero() && (o.RunningSince.After(now) || a.RunningSince != nil && !a.RunningSince.Equal(o.RunningSince)) {
			return false
		}
		if o.EndedAt.IsZero() && (o.Failed || o.Digest != "") {
			return false
		}
		if !o.EndedAt.IsZero() && (o.EndedAt.After(now) || o.EndedAt.Before(o.RunningSince) || a.RunningSince != nil && o.EndedAt.Before(*a.RunningSince)) {
			return false
		}
		if !o.EndedAt.IsZero() && !o.Failed && (o.RunningSince.IsZero() && a.RunningSince == nil || !digestRe.MatchString(o.Digest)) {
			return false
		}
		if o.Failed && o.Digest != "" {
			return false
		}
		a.PodUID, a.LastSeen = o.PodUID, &now
		if !o.RunningSince.IsZero() {
			a.RunningSince = &o.RunningSince
		}
		// A successful API read alone is not proof that a container still
		// runs. Preserve the last proven prefix across inconclusive reads.
		through := o.VerifiedThrough
		if !o.EndedAt.IsZero() && !o.RunningSince.IsZero() {
			through = o.EndedAt
		}
		if a.RunningSince != nil && !through.Before(*a.RunningSince) && !through.After(now) &&
			(a.VerifiedThrough == nil || through.After(*a.VerifiedThrough)) {
			a.VerifiedThrough = &through
		}
	}
	if o.EndedAt.IsZero() {
		return true
	}
	a.EndedAt = &o.EndedAt
	b.OpenAttempt = ""
	b.CleanupPending = true
	if o.Missing && a.PodUID == "" {
		a.ArchivedAt, a.CleanedAt, a.Lost = &now, &now, true
		b.CleanupPending = false
	}
	if b.State == functionBuildSuperseded {
		a.Reason = "superseded"
		return true
	}
	key := functionBuildKey{b.FunctionID, b.ID}
	if o.Failed {
		a.Reason = "build attempt failed"
		if o.Missing {
			a.Reason = "build worker unavailable"
		}
		if o.Reason != "" {
			a.Reason = o.Reason
		}
		if o.Retryable && len(b.Attempts) < functionAttemptLimit {
			b.State = functionBuildQueued
			return true
		}
		failed, _ := markFunctionBuildFailed(b.transition(), key, a.Reason)
		b.State, b.Reason, b.EndedAt = failed.State, failed.Reason, &now
		return true
	}
	built, _ := markFunctionBuildSucceeded(b.transition(), key, o.Digest)
	a.Digest, b.Digest, b.State = o.Digest, built.Digest, built.State
	return true
}

func (a *buildAttempt) usage(fn string) map[string]any {
	data := map[string]any{"kind": "function-build", "template": "function-build:" + fn, "name": "function build " + fn, "cpu": 1, "memoryGiB": 2, "diskGiB": 10, "status": sandbox.StatusPending}
	if a.ID != "" && a.PodUID != "" && a.RunningSince != nil && a.VerifiedThrough != nil && a.LastSeen != nil &&
		!a.VerifiedThrough.After(*a.LastSeen) && !a.RunningSince.Before(a.DispatchedAt.Truncate(time.Second)) {
		data["status"], data["runningSince"] = sandbox.StatusRunning, a.RunningSince.UTC().Format(time.RFC3339Nano)
		data["attemptId"], data["verifiedThrough"] = a.ID, a.VerifiedThrough.UTC().Format(time.RFC3339Nano)
	}
	if a.EndedAt != nil {
		data["status"], data["endedAt"] = sandbox.StatusDeleted, a.EndedAt.UTC().Format(time.RFC3339Nano)
	}
	return data
}

// The cache row, final billing interval and attempt transition commit together.
func (h *Handler) saveAttempt(ctx context.Context, b *buildRecord, now time.Time) error {
	a := &b.Attempts[len(b.Attempts)-1]
	if a.EndedAt != nil {
		if err := h.RevokeRegistryTokens(ctx, b.ProjectID, a.ID); err != nil {
			return err
		}
	}
	row, err := h.cloud.UpsertOwn(ctx, &cloud.CloudResource{ServiceID: b.ServiceID, Region: b.Region, ProjectID: b.ProjectID, Type: cloud.TypeSandbox, ExternalID: sandbox.BuildResourceID(a.ID), Data: a.usage(b.FunctionID), CreatedAt: &a.DispatchedAt, UpdatedAt: &now}, nil)
	if err != nil {
		return err
	}
	if a.EndedAt != nil {
		if err := h.cloud.DeleteAndArchive(ctx, row, now); err != nil {
			return err
		}
	}
	_, err = h.buildStore().Replace(ctx, b.ID, b)
	return err
}
