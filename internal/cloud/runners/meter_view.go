package runners

import "time"

// ProvenJobMinutes is the public projection of the recorded interval. The
// presented job DTO must not use Job.Minutes: that uses lifecycle clocks.
// As before, proven minutes need not match a monetary invoice (e.g. no rate).
func ProvenJobMinutes(p Pool, v VM, at time.Time) int {
	if v.Job == nil || !v.Job.ClockRecorded {
		return 0
	}
	if a := jobArchive(p, v, at); a != nil {
		return a.Minutes
	}
	return 0
}
