package runners

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"
)

// jobClockLookup is a seam for a first-party source that can attribute actual
// job execution times to the queue's opaque job identity. The scale-set SDK
// does not implement it: RunnerAssignTime alone proves only assignment. A
// future adapter must authenticate the independent evidence and map IDs
// without guessing from job names, arrival times, or a running/online VM.
// There is no production implementation or request-facing input for it.
type jobClockLookup interface {
	TerminalJobClock(context.Context, JobClockRequest) (JobClockProof, error)
}

type JobClockRequest struct {
	Set, Delivery, Runner, Run, Request int64
	RunnerName, Org, Repository, JobID  string
}

type JobClockProof struct {
	JobClockRequest
	// RepositoryID is the first-party immutable repository identity, not the
	// repository slug (which may be renamed). It is part of billing dedupe.
	RepositoryID int64
	// Result is the independently verified terminal conclusion, in scale-set
	// vocabulary. Started/Finished are provider event times, never poll time.
	Result            string
	Started, Finished time.Time
}

type clockDelivery struct {
	request JobClockRequest
	result  string
	queued  time.Time
	proof   JobClockProof
}

type jobClockStart struct {
	Set, Delivery, Runner, Request, Installation int64
	Group                                        int64
	Grant, Repository                            string
	RecordedAt                                   time.Time
}

type jobClockEnd struct {
	Delivery, RepositoryID int64
	Result                 string
	Started, Finished      time.Time
}

func terminalClockOrder(s *jobClockStart, e *jobClockEnd, v VM, j *Job, observed time.Time) bool {
	return s != nil && e != nil && s.Delivery > 0 && e.Delivery >= s.Delivery && e.RepositoryID > 0 && billableClockResult(e.Result) &&
		!s.RecordedAt.IsZero() && !s.RecordedAt.Before(j.Start) && !s.RecordedAt.After(observed) &&
		!e.Started.IsZero() && !e.Finished.IsZero() && !e.Started.Before(v.HandoffAt) && !e.Started.Before(j.Start) && e.Started.Before(v.Deadline) &&
		!e.Finished.Before(e.Started) && !j.Finish.IsZero() && !e.Finished.After(j.Finish) && !j.Finish.After(observed)
}

var clockLabel = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,99}$`)

func clockIdentity(r JobClockRequest, e Event, m Message, v VM, p Pool) bool {
	return r.Set == p.ScaleSetID && r.Set == m.ScaleSetID && r.Delivery == m.ID && r.Runner == v.RunnerID && r.Runner > 0 && r.Runner == m.RunnerIDs[e.RunnerName] &&
		r.Run == e.RunID && r.JobID == e.JobID && r.RunnerName == e.RunnerName && v.RunnerName == "pc-runner-"+v.ID &&
		strings.EqualFold(r.Org, p.Organization) && strings.EqualFold(r.Org, p.Binding.Organization) && clockLabel.MatchString(r.Repository) && r.Request >= 0
}

func clockRepository(r JobClockRequest) string {
	sum := sha256.Sum256([]byte(strings.ToLower(r.Org + "/" + r.Repository)))
	return hex.EncodeToString(sum[:])
}

func clockOwnedSlot(v VM, p Pool) bool {
	return v.PoolID == p.ID && v.Placement.ServiceID == p.ServiceID && v.Prepared && (v.Runtime == HandoffIntent || v.Runtime == Registered) &&
		v.VMID >= 100 && v.ProviderRevision != "" && v.Cluster != "" && v.UUID != "" && v.Attachment.Valid(v.ID, v.Cluster, v.UUID) &&
		!v.ReservedAt.IsZero() && !v.HandoffAt.IsZero() && !v.HandoffAt.Before(v.ReservedAt) && v.Deadline.After(v.HandoffAt) &&
		p.Binding.valid(p.ProjectID, p.Config, p.Binding.CheckedAt) && p.Binding.GrantRevision != ""
}

func startClock(d clockDelivery, e Event, m Message, v VM, p Pool, recorded time.Time) *jobClockStart {
	if !clockIdentity(d.request, e, m, v, p) || !clockOwnedSlot(v, p) || v.RemoveIntent ||
		e.At.IsZero() || e.At.Before(v.HandoffAt) || !e.At.Before(v.Deadline) || e.At.After(recorded) {
		return nil
	}
	return &jobClockStart{Set: m.ScaleSetID, Delivery: m.ID, Runner: v.RunnerID, Request: d.request.Request,
		Installation: p.Binding.InstallationID, Group: p.Binding.GroupID, Grant: p.Binding.GrantRevision,
		Repository: clockRepository(d.request), RecordedAt: recorded.UTC()}
}

// Cancellation may be a requeue, and an unknown/abandoned outcome can be a
// site loss. Require an unambiguous terminal result on the same started job.
func billableClockResult(s string) bool { return s == "succeeded" || s == "failed" }

func endClock(d clockDelivery, e Event, m Message, v VM, p Pool, recorded time.Time) *jobClockEnd {
	j, t, r := v.Job, d.proof, d.request
	if j == nil || j.ClockStart == nil || j.ClockEnd != nil || j.Lost || !clockOwnedSlot(v, p) || !clockIdentity(r, e, m, v, p) {
		return nil
	}
	s := j.ClockStart
	if s.Set != r.Set || s.Runner != r.Runner || s.Installation != p.Binding.InstallationID || s.Group != p.Binding.GroupID || s.Grant != p.Binding.GrantRevision ||
		s.Repository != clockRepository(r) || s.Delivery > r.Delivery || s.Request != r.Request || recorded.Before(s.RecordedAt) ||
		t.JobClockRequest != r || t.RepositoryID <= 0 || !billableClockResult(d.result) || t.Result != d.result || t.Started.IsZero() || t.Finished.IsZero() ||
		t.Started.Before(j.Start) || !t.Started.Before(v.Deadline) || t.Finished.Before(t.Started) || t.Finished.After(recorded) ||
		e.At.IsZero() || e.At.After(recorded) || t.Finished.After(e.At) ||
		!j.Finish.IsZero() && !e.At.Equal(j.Finish) {
		return nil
	}
	return &jobClockEnd{Delivery: m.ID, RepositoryID: t.RepositoryID, Result: d.result, Started: t.Started.UTC(), Finished: t.Finished.UTC()}
}
