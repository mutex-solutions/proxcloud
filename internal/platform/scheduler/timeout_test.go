package scheduler

import (
	"testing"
	"time"
)

// A run ends before its lock can be taken by another pod.
func TestRunTimeout(t *testing.T) {
	for atMostFor, want := range map[time.Duration]time.Duration{
		time.Minute:      54 * time.Second,
		2 * time.Minute:  110 * time.Second,
		14 * time.Minute: 14*time.Minute - 10*time.Second,
		time.Hour:        time.Hour - 10*time.Second,
		10 * time.Second: 9 * time.Second,
	} {
		if got := runTimeout(atMostFor); got != want || got >= atMostFor {
			t.Errorf("runTimeout(%s) = %s, want %s", atMostFor, got, want)
		}
	}
}
