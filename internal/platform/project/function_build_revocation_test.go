package project

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

func TestFunctionBuildInstallationLossAcrossTwentyHeads(t *testing.T) {
	// The first attempt's create reply is lost. Its push result arrives only
	// after the poller has observed 19 more distinct heads of the same source.
	_, fn := buildFixture(t)
	s := fn.SourceBuild
	now := time.Unix(10000, 0).UTC()
	var first, latest *buildRecord
	var firstJob FunctionBuildJob
	for i := 1; i <= 20; i++ {
		var changed bool
		old := *s
		latest, changed = s.applyHead(fn, old, fmt.Sprintf("%040x", i), fmt.Sprint(i), nil, now)
		if !changed || latest == nil {
			t.Fatalf("head %d not queued", i)
		}
		latest.RegistryID, latest.RegistryHost = "r", "registry.invalid"
		if i == 1 {
			first = latest
			if !first.admit(fn, nil, 1, now) {
				t.Fatal("start")
			}
			firstJob = first.job()
			continue
		}
		first.State = supersedeFunctionBuilds([]functionBuild{first.transition()}, fn.ID)[0].State
		if first.matches(fn) {
			t.Fatalf("head %d: old build is current", i)
		}
		if replay, ok := s.applyHead(fn, old, first.Commit, "old", nil, now); ok || replay != nil {
			t.Fatal("late poll rewound latest head")
		}
	}
	if latest.admit(fn, []buildRecord{*first}, 1, now) {
		t.Fatal("old worker has not closed")
	}
	o, _ := (fakeBuildWorker{now: now.Add(time.Minute)}).Observe(t.Context(), firstJob)
	if !first.observe(o, now.Add(time.Minute)) || first.State != functionBuildSuperseded || first.digestImage() != "" || first.OpenAttempt != "" || first.Attempts[0].PodUID != o.PodUID || first.Attempts[0].EndedAt == nil {
		t.Fatal("late published result revived old attempt or lost its accounting", first)
	}
	if !latest.admit(fn, nil, 1, now.Add(time.Minute)) {
		t.Fatal("head 20 not admitted")
	}
	// A confirmed suspension is about the grant, not a stale head snapshot.
	// It must not cancel the other installation, or a later reconnect to the
	// same IDs. Other installations can then report their own suspension.
	sel := githubapp.Selection{UserID: 8, Installations: []githubapp.Installation{{ID: 12, Repositories: []githubapp.Repository{{ID: 34, FullName: "org/repo"}}}, {ID: 17, Repositories: []githubapp.Repository{{ID: 56, FullName: "other/repo"}}}}}
	legacy := ghGrant{Choices: ghEnvelope{Blob: []byte("opaque old grant")}}
	stamp := legacy.stamp()
	next, changed := withoutBuildInstallation(sel, stamp, stamp, 12)
	if !changed || len(sel.Installations) != 2 || next.UserID != sel.UserID || !reflect.DeepEqual(next.Installations, sel.Installations[1:]) {
		t.Fatal(next)
	}
	other := *s
	other.LinkID = "17"
	untouched := other
	if other.pauseUnavailableInstallation("12") || other != untouched {
		t.Fatal("changed unrelated source")
	}
	before := *s
	job := latest.job()
	if !s.pauseUnavailableInstallation("12") || !s.Paused || s.BuildID != "" || s.Revision == before.Revision || s.Manual {
		t.Fatal("suspension did not fence source")
	}
	latest.State = supersedeFunctionBuilds([]functionBuild{latest.transition()}, fn.ID)[0].State
	o, _ = (fakeBuildWorker{now: now.Add(2 * time.Minute)}).Observe(t.Context(), job)
	if !latest.observe(o, now.Add(2*time.Minute)) || latest.State != functionBuildSuperseded || latest.digestImage() != "" || latest.matches(fn) {
		t.Fatal("late push after suspension")
	}
	if r, ok := s.applyHead(fn, before, first.Commit, "delayed", nil, now); r != nil || ok {
		t.Fatal("stale poll crossed suspension")
	}
	legacy.Revision = stamp
	legacy.Choices.Blob = []byte("narrowed selection")
	if _, changed := withoutBuildInstallation(next, stamp, legacy.stamp(), 12); changed {
		t.Fatal("duplicate suspension")
	}
	last, changed := withoutBuildInstallation(next, stamp, legacy.stamp(), 17)
	if !changed || len(last.Installations) != 0 {
		t.Fatal("second suspension lost")
	}
	if got, changed := withoutBuildInstallation(sel, stamp, "new connection", 12); changed || !reflect.DeepEqual(got, sel) {
		t.Fatal("stale suspension crossed reconnect")
	}
}
