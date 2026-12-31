package runners

import (
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// Job is the evidence for one usage total, not a clock that accrues while a
// job runs. Request IDs are not keys: GitHub can send zero for an assignment.
type Job struct {
	RunID           int64          `json:"runId"`
	JobID           string         `json:"jobId"`
	Start           time.Time      `json:"start"`
	Finish          time.Time      `json:"finish"`
	Completed       bool           `json:"completed"`
	Lost            bool           `json:"lost"`
	Deadline        time.Time      `json:"deadline"`
	Repository      string         `json:"repository,omitempty"`  // owner/name as the start event had it
	Result          string         `json:"result,omitempty"`      // as the completion event had it
	WaitSeconds     *int64         `json:"waitSeconds,omitempty"` // from GitHub's queue to the runner; nil is unknown
	IO              *JobIO         `json:"io,omitempty"`          // the VM's logical disk bytes since the first sample; nil is unknown
	IOUnknown       bool           `json:"ioUnknown,omitempty"`   // samples ended: a total can no longer be known
	Sample          *jobSample     `json:"ioSample,omitempty"`
	ClockStart      *jobClockStart `json:"clockStart,omitempty"`
	ClockEnd        *jobClockEnd   `json:"clockEnd,omitempty"`
	Cutoff          time.Time      `json:"siteCutoff,omitzero"`       // earliest planned host stop, never a finish witness
	ClockRejected   bool           `json:"clockRejected,omitempty"`   // irrevocable provider-generation failure at recording
	RecordedMinutes int            `json:"recordedMinutes,omitempty"` // immutable result of the archive transaction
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
	if j := v.Job; j != nil && (j.Cutoff.IsZero() || end.Before(j.Cutoff)) {
		j.Cutoff = end
	}
	v.State = Removing
	return true
}

// ioStartWindow is how late after a job's start its first disk sample may be. A later one misses what the job did before.
const ioStartWindow = 2 * time.Minute

// jobSample holds the disk counters that Proxmox showed for this exact VM in the last pass.
type jobSample struct {
	Uptime    int64 `json:"uptime"`
	DiskRead  int64 `json:"diskRead"`
	DiskWrite int64 `json:"diskWrite"`
}

// observeIO adds what the VM read and wrote since the last pass. Without a sample near the job's start, without
// counters or after a reset the total is unknown for good. It bills nothing.
func (j *Job) observeIO(st *pve.VMStatus, now time.Time) {
	if st == nil || j.IOUnknown {
		return
	}
	last := j.Sample
	if last == nil && (j.Start.IsZero() || now.Sub(j.Start) > ioStartWindow) || st.DiskRead == nil || st.DiskWrite == nil {
		j.IO, j.Sample, j.IOUnknown = nil, nil, true
		return
	}
	j.Sample = &jobSample{st.Uptime, *st.DiskRead, *st.DiskWrite}
	if last == nil {
		return
	}
	d := DiskDelta(pve.VMStatus{Uptime: last.Uptime, DiskRead: &last.DiskRead, DiskWrite: &last.DiskWrite}, *st)
	if d == nil {
		j.IO, j.Sample, j.IOUnknown = nil, nil, true
		return
	}
	if j.IO != nil {
		d.ReadBytes += j.IO.ReadBytes
		d.WrittenBytes += j.IO.WrittenBytes
	}
	j.IO = d
}

// observeIO returns the VM with the job's next sample and leaves the record it was read from alone.
func (v VM) observeIO(st *pve.VMStatus, now time.Time) (VM, bool) {
	j := *v.Job
	j.observeIO(st, now)
	changed := !reflect.DeepEqual(&j, v.Job)
	v.Job = &j
	return v, changed
}

var jobRepository = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,100}/[a-zA-Z0-9._-]{1,100}$`)

// describe keeps what the start event tells the customer about the job. A field that is missing or unfit stays unknown.
func (j *Job) describe(d clockDelivery) {
	if name := d.request.Org + "/" + d.request.Repository; jobRepository.MatchString(name) {
		j.Repository = name
	}
	if !d.queued.IsZero() && !j.Start.Before(d.queued) {
		j.WaitSeconds = new(int64(j.Start.Sub(d.queued) / time.Second))
	}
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
	RunnerIDs          map[string]int64 // SDK events must also match the persisted runner identity
	startClocks        []clockDelivery  // only authored by the authenticated scale-set session
	endClocks          []clockDelivery
}

func validDemand(assigned, running int) bool {
	return assigned >= 0 && running >= 0 && running <= assigned
}

// Apply stages the entire message before replacing the caller's records.
// Assignment is already authoritative in the statistic; there is no accept
// operation. A retry before ACK changes neither job data nor the statistic.
func (p *Pool) Apply(m Message, vms []VM, now time.Time) error {
	if m.ID <= 0 || m.ScaleSetID <= 0 || m.ScaleSetID != p.ScaleSetID || !validDemand(m.Assigned, m.Running) {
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
			if owner := owners[key{j.RunID, j.JobID}]; owner != "" && owner != v.RunnerName {
				return ErrConflict
			}
			owners[key{j.RunID, j.JobID}] = v.RunnerName
		}
	}
	bootReady := false
	for i, e := range m.Started {
		v := byName[e.RunnerName]
		k := key{e.RunID, e.JobID}
		if v == nil || e.RunID <= 0 || e.JobID == "" {
			return ErrInvalid
		}
		exactRunner := v.RunnerID > 0 && m.RunnerIDs[e.RunnerName] == v.RunnerID
		if (v.ScaleSetID != 0 && v.ScaleSetID != m.ScaleSetID) || (m.RunnerIDs != nil && !exactRunner) {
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
		// An exact event can precede the online observation or arrive after
		// the one-job VM has already shut down. Never revive a retiring slot.
		retired := v.State == Removing || v.State == Gone
		handedOff := !v.HandoffAt.IsZero() && (v.Runtime == HandoffIntent || v.Runtime == Registered)
		if v.State != Idle && !(exactRunner && (v.State == Starting && v.Runtime == HandoffIntent || retired && handedOff)) {
			return ErrConflict
		}
		j := &Job{RunID: e.RunID, JobID: e.JobID, Start: e.At, Lost: v.RetireReason == UnconfirmedRemoval}
		if i < len(m.startClocks) {
			j.describe(m.startClocks[i])
		}
		if !e.At.IsZero() {
			j.Deadline = e.At.Add(p.jobLife())
			if i < len(m.startClocks) {
				j.ClockStart = startClock(m.startClocks[i], e, m, *v, *p, now)
			}
		}
		if !retired {
			bootReady = bootReady || v.State == Starting
			v.State = Busy
		}
		v.Job = j
		owners[k] = v.RunnerName
	}
	for i, e := range m.Completed {
		v := byName[e.RunnerName]
		if v == nil || v.Job == nil {
			continue // no proven start: no charge or forced removal
		}
		if (v.ScaleSetID != 0 && v.ScaleSetID != m.ScaleSetID) || (m.RunnerIDs != nil && (v.RunnerID <= 0 || m.RunnerIDs[e.RunnerName] != v.RunnerID)) {
			return ErrConflict
		}
		j := v.Job
		if j.RunID != e.RunID || j.JobID != e.JobID {
			return ErrConflict
		}
		j.Completed = true
		if i < len(m.endClocks) && label.MatchString(m.endClocks[i].result) {
			j.Result = m.endClocks[i].result
		}
		if j.Finish.IsZero() && !e.At.IsZero() && !e.At.Before(j.Start) && (i >= len(m.endClocks) || !e.At.After(now.Add(cloud.RunnerClockSkew))) {
			j.Finish = e.At
			if !j.Deadline.IsZero() && !v.Deadline.IsZero() && v.Deadline.Before(j.Deadline) && e.At.After(v.Deadline) {
				j.Lost = true
			}
		}
		if i < len(m.endClocks) {
			if proof := endClock(m.endClocks[i], e, m, *v, *p, now); proof != nil {
				j.ClockEnd = proof
			}
		}
		if v.State == Busy {
			v.State = Removing
		}
	}
	if bootReady {
		p.noteBootReady()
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
