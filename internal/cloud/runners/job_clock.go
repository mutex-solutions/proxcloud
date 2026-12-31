package runners

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// The job clock runs from the start event's RunnerAssignTime to the completion
// event's FinishTime. Both come from authenticated scale-set deliveries, often
// two different ones, and are joined by the identity below. A job that starts
// while the site record has not measured S1(l), or after its review, bills zero.
// The portal's own clock only refuses times it cannot explain: it may differ
// from GitHub's by cloud.RunnerClockSkew.
type JobClockRequest struct {
	Set, Delivery, Runner, Run, Request int64
	RunnerName, Org, Repository, JobID  string
}

type clockDelivery struct {
	request JobClockRequest
	result  string
	queued  time.Time
	proven  bool // for a start only: the job began inside the site's measured review
}

type jobClockStart struct {
	Set, Delivery, Runner, Request, Installation int64
	Group                                        int64
	Grant, Repository                            string
	RecordedAt                                   time.Time
	// Proven is false in the rows of builds that recorded a start on every site.
	Proven bool
}

type jobClockEnd struct {
	Delivery int64
	Result   string
	Started  time.Time
	Finished time.Time
}

// RunnerClockGate is the optional verdict of a reviewed site: only a record
// carrying the measured S1(l) case accepts the times of GitHub's job events as
// the billable interval, for jobs that start before the returned end of its
// review. Zero, and every gate without this method, bills no job.
type RunnerClockGate interface {
	ClockProvenUntil(service, organization string) time.Time
}

func terminalClockOrder(s *jobClockStart, e *jobClockEnd, v VM, j *Job, observed time.Time) bool {
	return s != nil && e != nil && s.Delivery > 0 && e.Delivery >= s.Delivery && billableClockResult(e.Result) &&
		!s.RecordedAt.IsZero() && !j.Start.After(s.RecordedAt.Add(cloud.RunnerClockSkew)) && !s.RecordedAt.After(observed) &&
		!e.Started.IsZero() && !e.Finished.IsZero() && !e.Started.Before(v.HandoffAt.Add(-cloud.RunnerClockSkew)) && !e.Started.Before(j.Start) && e.Started.Before(v.Deadline) &&
		!e.Finished.Before(e.Started) && !j.Finish.IsZero() && !e.Finished.After(j.Finish) && !j.Finish.After(observed.Add(cloud.RunnerClockSkew))
}

var clockLabel = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,99}$`)

func clockIdentity(r JobClockRequest, e Event, m Message, v VM, p Pool) bool {
	return r.Set == p.ScaleSetID && r.Set == m.ScaleSetID && r.Delivery == m.ID && r.Runner == v.RunnerID && r.Runner > 0 && r.Runner == m.RunnerIDs[e.RunnerName] &&
		r.Run == e.RunID && r.JobID == e.JobID && r.RunnerName == e.RunnerName && v.RunnerName == "pc-runner-"+v.ID &&
		strings.EqualFold(r.Org, p.Organization) && strings.EqualFold(r.Org, p.Binding.Organization) && clockLabel.MatchString(r.Repository) && r.Request >= 0
}

// repositoryName drops the organization of an "org/repo": which of the two
// shapes GitHub sends is not proven, and both must give one identity. Another
// owner stays in the name, which no check below accepts.
func repositoryName(org, name string) string {
	if owner, repo, ok := strings.Cut(name, "/"); ok && strings.EqualFold(owner, org) {
		return repo
	}
	return name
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
	if !d.proven || !clockIdentity(d.request, e, m, v, p) || !clockOwnedSlot(v, p) || v.RemoveIntent ||
		e.At.IsZero() || e.At.Before(v.HandoffAt.Add(-cloud.RunnerClockSkew)) || !e.At.Before(v.Deadline) || e.At.After(recorded.Add(cloud.RunnerClockSkew)) {
		return nil
	}
	return &jobClockStart{Set: m.ScaleSetID, Delivery: m.ID, Runner: v.RunnerID, Request: d.request.Request,
		Installation: p.Binding.InstallationID, Group: p.Binding.GroupID, Grant: p.Binding.GrantRevision,
		Repository: clockRepository(d.request), RecordedAt: recorded.UTC(), Proven: true}
}

// Cancellation may be a requeue, and an unknown/abandoned outcome can be a
// site loss. Require an unambiguous terminal result on the same started job.
func billableClockResult(s string) bool { return s == "succeeded" || s == "failed" }

func endClock(d clockDelivery, e Event, m Message, v VM, p Pool, recorded time.Time) *jobClockEnd {
	j, r := v.Job, d.request
	if j == nil || j.ClockStart == nil || !j.ClockStart.Proven || j.ClockEnd != nil || j.Lost || !clockOwnedSlot(v, p) || !clockIdentity(r, e, m, v, p) {
		return nil
	}
	s := j.ClockStart
	if s.Set != r.Set || s.Runner != r.Runner || s.Installation != p.Binding.InstallationID || s.Group != p.Binding.GroupID || s.Grant != p.Binding.GrantRevision ||
		s.Repository != clockRepository(r) || s.Delivery > r.Delivery || s.Request != r.Request || recorded.Before(s.RecordedAt) ||
		!billableClockResult(d.result) || j.Start.IsZero() || e.At.IsZero() || e.At.Before(j.Start) || e.At.After(recorded.Add(cloud.RunnerClockSkew)) ||
		!j.Finish.IsZero() && !e.At.Equal(j.Finish) {
		return nil
	}
	return &jobClockEnd{Delivery: m.ID, Result: d.result, Started: j.Start.UTC(), Finished: e.At.UTC()}
}
