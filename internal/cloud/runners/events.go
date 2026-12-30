package runners

import (
	"slices"
	"time"
)

// Job is the evidence for one usage total, not a clock that accrues while a
// job runs. Request IDs are not keys: GitHub can send zero for an assignment.
type Job struct {
	RunID     int64     `json:"runId"`
	JobID     string    `json:"jobId"`
	Start     time.Time `json:"start"`
	Finish    time.Time `json:"finish"`
	Completed bool      `json:"completed"`
	Lost      bool      `json:"lost"`
	Deadline  time.Time `json:"deadline"`
	// Trusted timestamps are qualified independently of the lifecycle clock.
	// A session that only knows a field exists must not assert this evidence.
	VerifiedStart bool `json:"verifiedStart,omitempty"`
	VerifiedEnd   bool `json:"verifiedEnd,omitempty"`
}

func (j Job) Minutes() int {
	if j.Lost || !j.Completed || j.Start.IsZero() || j.Finish.IsZero() || j.Deadline.IsZero() || j.Finish.Before(j.Start) || !j.Deadline.After(j.Start) {
		return 0
	}
	end := j.Finish
	if j.Deadline.Before(end) {
		end = j.Deadline
	}
	elapsed := end.Sub(j.Start)
	minutes := elapsed / time.Minute
	if elapsed%time.Minute > 0 {
		minutes++
	}
	return max(1, int(minutes))
}

// Expire is independent of listener health. A VM lifetime that cuts short a
// job's own deadline is site loss, even when a timed completion arrives later.
func (v *VM) Expire(now time.Time) bool {
	if v.State == Gone || v.State == Removing || v.Deadline.IsZero() {
		return false
	}
	end := v.Deadline
	if j := v.Job; j != nil && !j.Deadline.IsZero() && j.Deadline.Before(end) {
		end = j.Deadline
	}
	if now.Before(end) {
		return false
	}
	if j := v.Job; j != nil && !j.Completed && (j.Deadline.IsZero() || end.Before(j.Deadline)) {
		j.Lost = true
	}
	v.State = Removing
	return true
}

type Event struct {
	RunnerName string
	RunID      int64
	JobID      string
	At         time.Time // timestamp in the GitHub event; zero means absent
}

type Message struct {
	ScaleSetID, ID     int64
	Assigned, Running  int
	Started, Completed []Event
	// VerifiedJobTimes is set only by a qualified first-party event adapter.
	// No adapter currently sets it; timestamps from unqualified sources are
	// useful for lifecycle/display but never for billing.
	VerifiedJobTimes bool
	RunnerIDs        map[string]int64 // SDK events must also match the persisted runner identity
}

// Apply stages the entire message before replacing the caller's records.
// Assignment is already authoritative in the statistic; there is no accept
// operation. A retry before ACK changes neither job data nor the statistic.
func (p *Pool) Apply(m Message, vms []VM, now time.Time) error {
	if m.ID <= 0 || m.ScaleSetID <= 0 || m.ScaleSetID != p.ScaleSetID || m.Assigned < 0 || m.Running < 0 || m.Running > m.Assigned {
		return ErrInvalid
	}
	if m.ID <= p.Stored {
		return nil
	}
	if p.Stored != p.Acknowledged {
		return ErrConflict
	}
	next := slices.Clone(vms)
	byName := make(map[string]*VM, len(next))
	type key struct {
		run int64
		job string
	}
	owners := map[key]string{}
	for i := range next {
		v := &next[i]
		if v.PoolID != p.ID || v.RunnerName == "" || byName[v.RunnerName] != nil {
			return ErrConflict
		}
		byName[v.RunnerName] = v
		if v.Job != nil {
			j := *v.Job
			v.Job = &j
			owners[key{j.RunID, j.JobID}] = v.RunnerName
		}
	}
	for _, e := range m.Started {
		v := byName[e.RunnerName]
		k := key{e.RunID, e.JobID}
		if v == nil || e.RunID <= 0 || e.JobID == "" {
			return ErrInvalid
		}
		if m.RunnerIDs != nil && (v.RunnerID <= 0 || m.RunnerIDs[e.RunnerName] != v.RunnerID) {
			return ErrConflict
		}
		if name := owners[k]; name != "" && name != v.RunnerName {
			return ErrConflict
		}
		if v.Job != nil {
			if v.Job.JobID != e.JobID || v.Job.RunID != e.RunID {
				return ErrConflict
			}
			continue
		}
		// A job can start before a status poll confirms online. Only the exact
		// immutable runner ID in an SDK event can establish this transition.
		if v.State != Idle && !(v.State == Starting && v.Runtime == HandoffIntent && v.RunnerID > 0 && m.RunnerIDs[e.RunnerName] == v.RunnerID) {
			return ErrConflict
		}
		j := &Job{RunID: e.RunID, JobID: e.JobID, Start: e.At}
		if !e.At.IsZero() {
			j.Deadline = e.At.Add(p.jobLife())
			j.VerifiedStart = m.VerifiedJobTimes && !v.ReservedAt.IsZero() && !e.At.After(now) && !e.At.Before(v.ReservedAt)
		}
		v.State = Busy
		v.Job = j
		owners[k] = v.RunnerName
	}
	for _, e := range m.Completed {
		v := byName[e.RunnerName]
		if v == nil || v.Job == nil {
			continue
		} // no proven start: no charge or forced removal
		if m.RunnerIDs != nil && (v.RunnerID <= 0 || m.RunnerIDs[e.RunnerName] != v.RunnerID) {
			return ErrConflict
		}
		j := v.Job
		if j.RunID != e.RunID || j.JobID != e.JobID {
			return ErrConflict
		}
		j.Completed = true
		if j.Finish.IsZero() && !e.At.IsZero() && !e.At.Before(j.Start) && (!m.VerifiedJobTimes || !e.At.After(now)) {
			j.Finish = e.At
			j.VerifiedEnd = m.VerifiedJobTimes
			if !j.Deadline.IsZero() && !v.Deadline.IsZero() && v.Deadline.Before(j.Deadline) && e.At.After(v.Deadline) {
				j.Lost = true
			}
		}
		if v.State == Busy {
			v.State = Removing
		}
	}
	copy(vms, next)
	p.Stored = m.ID
	p.Assigned = m.Assigned
	p.Running = m.Running
	p.Observed = now
	return nil
}

func (p *Pool) Acknowledge(set, id int64) error {
	if set <= 0 || p.ScaleSetID != set || id <= 0 || p.Stored != id {
		return ErrConflict
	}
	p.Acknowledged = id
	return nil
}
