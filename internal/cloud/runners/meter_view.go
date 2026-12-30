package runners

import "time"

// ProvenJobMinutes is the public projection of the recorded interval. The
// presented job DTO must not use Job.Minutes: that uses lifecycle clocks.
// As before, proven minutes need not match a monetary invoice (e.g. no rate).
func ProvenJobMinutes(p Pool, v VM, at time.Time) int {
	j := v.Job
	if j == nil || j.RecordedMinutes <= 0 || j.RecordedMinutes > 7230 || j.ClockRejected || j.Lost || !j.Completed ||
		p.ID == "" || p.ID != v.PoolID || p.ServiceID != v.Placement.ServiceID || j.ClockStart == nil ||
		j.ClockStart.Runner != v.RunnerID || !terminalClockOrder(j.ClockStart, j.ClockEnd, v, j, at) {
		return 0
	}
	// A later pool edit or scale-set replacement must not rewrite history.
	return j.RecordedMinutes
}
