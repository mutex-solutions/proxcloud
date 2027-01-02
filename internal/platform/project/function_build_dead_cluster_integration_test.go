//go:build integration

package project

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// deadCluster answers nothing. With hang it keeps the caller until its timeout, like an address without a host.
type deadCluster struct {
	FunctionBuildExecutor
	hang bool
}

var errDeadCluster = errors.New("cluster unreachable")

func (deadCluster) Enabled(context.Context, FunctionBuildJob) (bool, error) { return true, nil }
func (d deadCluster) Observe(ctx context.Context, _ FunctionBuildJob) (FunctionBuildObservation, error) {
	if d.hang {
		<-ctx.Done()
	}
	return FunctionBuildObservation{}, errDeadCluster
}
func (deadCluster) Logs(context.Context, FunctionBuildJob) ([]sandbox.BuildLogStage, error) {
	return nil, errDeadCluster
}
func (deadCluster) Cleanup(context.Context, FunctionBuildJob) error { return errDeadCluster }

// One location that stops answering must not hold an attempt open for ever: it would stop the project's deletion and
// the site's Remove, and the queue of its location.
func TestFunctionBuildDeadClusterEndsTheAttempt(t *testing.T) {
	e := newFnEnv(t)
	h := e.h
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	h.SetRegistryTokens(e.db.C("registry_tokens"))
	h.buildProjects = map[string]bool{"p": true}
	now := time.Now().UTC().Truncate(time.Millisecond)
	fn, b := queuedFixture(t, now)
	must(h.fns.Upsert(e.ctx, fn.ID, fn))
	open := func(age time.Duration) {
		t.Helper()
		at := now.Add(-age)
		since, seen := at.Add(time.Minute), at.Add(3*time.Minute)
		b.Attempts = []buildAttempt{{ID: "0123456789abcdef01234567", DispatchedAt: at, PodUID: "pod", RunningSince: &since, LastSeen: &seen, VerifiedThrough: &seen}}
		b.OpenAttempt, b.LastAttempt, b.State = b.Attempts[0].ID, &at, functionBuildBuilding
		must(h.buildStore().Upsert(e.ctx, b.ID, b))
	}
	read := func() (out buildRecord) {
		t.Helper()
		if ok, err := h.buildStore().Get(e.ctx, b.ID, &out); err != nil || !ok {
			t.Fatal(ok, err)
		}
		return out
	}
	must(h.regTokens.Upsert(e.ctx, "login", &registryToken{ID: "login", ProjectID: "p", Kind: registry.KindBuild, RefID: "0123456789abcdef01234567"}))

	// A cluster that is away for some minutes keeps its attempt: the pod may still finish.
	h.SetFunctionBuildExecutor(deadCluster{}, 1)
	open(20 * time.Minute)
	h.watchBuilds(e.ctx)
	if got := read(); got.OpenAttempt == "" || got.State != functionBuildBuilding {
		t.Fatal("closed an attempt that may still run", got)
	}
	open(time.Hour)
	h.SetFunctionBuildExecutor(deadCluster{hang: true}, 1)
	h.watchBuilds(e.ctx)
	got := read()
	if a := got.Attempts[0]; got.OpenAttempt != "" || got.State != functionBuildQueued || !got.CleanupPending || a.EndedAt == nil || !a.EndedAt.Equal(*b.Attempts[0].VerifiedThrough) {
		t.Fatal("the attempt is still open, or billed past the last read", got)
	}
	if left, err := h.regTokens.Exists(e.ctx, pgdoc.M{"_id": "login"}); err != nil || left {
		t.Fatal("the push login survived", err)
	}
	if left, err := h.cloud.FindByProjectAndType(e.ctx, "p", cloud.TypeSandbox); err != nil || len(left) != 0 {
		t.Fatal("the attempt's row is still billed", left, err)
	}

	// Its pod is not forgotten at once, but not for ever either.
	h.cleanBuilds(e.ctx)
	h.cleanBuilds(e.ctx)
	if got = read(); !got.CleanupPending || !got.Attempts[0].Lost || got.Attempts[0].ArchivedAt == nil {
		t.Fatal(got)
	}
	past := now.Add(-buildCleanupLimit - time.Minute)
	got.Attempts[0].EndedAt = &past
	must(h.buildStore().Upsert(e.ctx, b.ID, &got))
	h.cleanBuilds(e.ctx)
	if got = read(); got.CleanupPending || got.Attempts[0].CleanedAt == nil {
		t.Fatal("the cleanup of a cluster that never came back still holds the site", got)
	}
}

// lostMachine is a cluster that answers, with a pod whose machine is gone: it says "running" and never ends.
type lostMachine struct {
	deadCluster
	off     bool
	refused bool // the read contradicts itself, so nothing of it may be used
	stopped *int
}

func (l lostMachine) Enabled(context.Context, FunctionBuildJob) (bool, error) { return !l.off, nil }
func (l lostMachine) Observe(_ context.Context, j FunctionBuildJob) (FunctionBuildObservation, error) {
	since := j.DispatchedAt.Add(time.Minute)
	if l.refused {
		since = time.Now().Add(time.Hour)
	}
	return FunctionBuildObservation{AttemptID: j.AttemptID, PodUID: "pod", Destination: j.Destination, RunningSince: since, VerifiedThrough: since.Add(2 * time.Minute)}, nil
}
func (l lostMachine) Stop(context.Context, FunctionBuildJob) error  { *l.stopped++; return nil }
func (lostMachine) Cleanup(context.Context, FunctionBuildJob) error { return nil }

// The attempt of a lost machine must end although the cluster answers, or it holds its location for ever.
func TestFunctionBuildLostMachineEndsTheAttempt(t *testing.T) {
	e := newFnEnv(t)
	h := e.h
	h.SetRegistryTokens(e.db.C("registry_tokens"))
	h.buildProjects = map[string]bool{"p": true}
	stopped := 0
	h.SetFunctionBuildExecutor(lostMachine{stopped: &stopped}, 1)
	now := time.Now().UTC().Truncate(time.Millisecond)
	fn, b := queuedFixture(t, now)
	read := func() (out buildRecord) {
		t.Helper()
		if ok, err := h.buildStore().Get(e.ctx, b.ID, &out); err != nil || !ok {
			t.Fatal(ok, err)
		}
		return out
	}
	watch := func(age time.Duration, uid string) buildRecord {
		t.Helper()
		at := now.Add(-age)
		b.Attempts = []buildAttempt{{ID: "0123456789abcdef01234567", DispatchedAt: at, PodUID: uid}}
		b.OpenAttempt, b.LastAttempt, b.State = b.Attempts[0].ID, &at, functionBuildBuilding
		if err := errors.Join(h.fns.Upsert(e.ctx, fn.ID, fn), h.buildStore().Upsert(e.ctx, b.ID, b)); err != nil {
			t.Fatal(err)
		}
		h.watchBuilds(e.ctx)
		return read()
	}
	if got := watch(20*time.Minute, "pod"); got.OpenAttempt == "" || stopped != 0 {
		t.Fatal("closed an attempt that may still run", got)
	}
	// The first read that succeeds comes late: what it proves is charged, and no more. The pod of a lost start reply
	// is recorded by the same read, so that it is cleaned up by its UID.
	var got buildRecord
	for _, uid := range []string{"pod", ""} {
		got = watch(time.Hour, uid)
		if a := got.Attempts[0]; got.OpenAttempt != "" || got.State != functionBuildQueued || !got.CleanupPending || a.PodUID != "pod" || a.EndedAt == nil || !a.EndedAt.Equal(a.DispatchedAt.Add(3*time.Minute)) {
			t.Fatalf("UID %q: the attempt is still open, or billed past the last proof: %+v", uid, got)
		} else if use := a.usage(fn.ID); use["attemptId"] != a.ID || use["runningSince"] != a.DispatchedAt.Add(time.Minute).Format(time.RFC3339Nano) ||
			use["verifiedThrough"] != a.DispatchedAt.Add(3*time.Minute).Format(time.RFC3339Nano) || use["endedAt"] != use["verifiedThrough"] {
			t.Fatalf("UID %q: the proven time is not billable: %v", uid, use)
		}
		if left, err := h.cloud.FindByProjectAndType(e.ctx, "p", cloud.TypeSandbox); err != nil || len(left) != 0 {
			t.Fatal("the attempt's row is still billed", left, err)
		}
	}
	other := *b
	other.ID, other.FunctionID, other.ProjectID = "other", "fn-other", "p2"
	other.Attempts, other.OpenAttempt, other.State = nil, "", functionBuildQueued
	otherFn := *fn
	source := *fn.SourceBuild
	source.BuildID = other.ID
	otherFn.ID, otherFn.ProjectID, otherFn.SourceBuild = other.FunctionID, other.ProjectID, &source
	if !other.admit(&otherFn, []buildRecord{got}, 1, now) {
		t.Fatal("the location still waits for the lost build")
	}
	// Its pod is deleted and the next attempt may start.
	h.cleanBuilds(e.ctx)
	h.cleanBuilds(e.ctx)
	if got = read(); got.CleanupPending || got.Attempts[0].CleanedAt == nil || !got.admit(fn, nil, 1, now) {
		t.Fatal("the next attempt cannot start", got)
	}
	// A read that is refused neither keeps the attempt open nor is charged, and its pod is still cleaned up.
	h.SetFunctionBuildExecutor(lostMachine{refused: true, stopped: &stopped}, 1)
	for _, uid := range []string{"pod", ""} {
		got = watch(time.Hour, uid)
		if a := got.Attempts[0]; got.OpenAttempt != "" || !got.CleanupPending || a.PodUID != "pod" || a.usage(fn.ID)["attemptId"] != nil {
			t.Fatalf("UID %q: a refused read: %+v", uid, got)
		}
	}
}

// A build that the operator's switch stops says so, and its function does not go on showing BUILDING.
func TestFunctionBuildSwitchOffSaysWhy(t *testing.T) {
	e := newFnEnv(t)
	h := e.h
	h.SetRegistryTokens(e.db.C("registry_tokens"))
	h.buildProjects = map[string]bool{"p": true}
	stopped := 0
	h.SetFunctionBuildExecutor(lostMachine{off: true, stopped: &stopped}, 1)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, tc := range []struct {
		why, image    string
		state         functionBuildState
		reason, error string
	}{
		{"a first build", "", functionBuildBuilding, buildStoppedOff, buildStoppedOff},
		{"a function that serves", "nginx:1", functionBuildBuilding, buildStoppedOff, ""},
		{"a build that a newer one replaced", "", functionBuildSuperseded, "", ""},
	} {
		fn, b := queuedFixture(t, now)
		fn.Image = tc.image
		at := now.Add(-5 * time.Minute)
		b.Attempts = []buildAttempt{{ID: pgdoc.NewID(), DispatchedAt: at, PodUID: "pod"}}
		b.OpenAttempt, b.LastAttempt, b.State = b.Attempts[0].ID, &at, tc.state
		if err := errors.Join(h.fns.Upsert(e.ctx, fn.ID, fn), h.buildStore().Upsert(e.ctx, b.ID, b)); err != nil {
			t.Fatal(err)
		}
		before := stopped
		h.watchBuilds(e.ctx)
		h.watchBuilds(e.ctx) // the pod takes a moment to end: the reason stays
		var got buildRecord
		if ok, err := h.buildStore().Get(e.ctx, b.ID, &got); err != nil || !ok {
			t.Fatal(ok, err)
		}
		saved := e.fn(fn.ID)
		if got.State != functionBuildSuperseded || got.Reason != tc.reason || saved.LastError != tc.error || stopped != before+2 {
			t.Errorf("%s: %s %q, function %q, %d stops", tc.why, got.State, got.Reason, saved.LastError, stopped-before)
		}
		if tc.error != "" && functionStatus(&saved, 0) != fnFailed {
			t.Errorf("%s: the function shows %s", tc.why, functionStatus(&saved, 0))
		}
		if _, err := h.buildStore().DeleteByID(e.ctx, b.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// A build that cannot start says why, and the reason goes with the state it explains.
func TestFunctionBuildWaitingReason(t *testing.T) {
	e := newFnEnv(t)
	h := e.h
	h.SetRegistryTokens(e.db.C("registry_tokens"))
	h.buildProjects = map[string]bool{"p": true}
	fn, b := queuedFixture(t, time.Now().UTC())
	if err := errors.Join(h.fns.Upsert(e.ctx, fn.ID, fn), h.buildStore().Upsert(e.ctx, b.ID, b)); err != nil {
		t.Fatal(err)
	}
	reason := func(want string) {
		t.Helper()
		var got buildRecord
		if ok, err := h.buildStore().Get(e.ctx, b.ID, &got); err != nil || !ok || got.Reason != want {
			t.Fatalf("reason %q, want %q (%v)", got.Reason, want, err)
		}
	}
	h.SetFunctionBuildExecutor(deadCluster{}, 0)
	h.advanceBuilds(e.ctx)
	reason(buildWaitsStarts)
	h.SetFunctionBuildExecutor(deadCluster{}, 1)
	h.advanceBuilds(e.ctx) // the fixture's provider belongs to no installation, so it has no paired registry
	reason(buildWaitsLocation)
	h.noteBuildWait(e.ctx, b, buildWaitsLocation, &buildWait{reason: buildWaitsSite, cause: errDeadCluster})
	reason(buildWaitsSite)
	h.noteBuildWait(e.ctx, b, buildWaitsSite, errBuildDeferred)
	reason("")
	h.noteBuildWait(e.ctx, b, "", &buildWait{reason: buildWaitsTurn})
	if err := h.supersedeBuilds(e.ctx, fn.ID); err != nil {
		t.Fatal(err)
	}
	reason("")
	h.noteBuildWait(e.ctx, b, "", &buildWait{reason: buildWaitsTurn}) // no longer queued
	reason("")
}

// goneCluster has lost the pod, so its log is lost and its cleanup has nothing left to do.
type goneCluster struct{ deadCluster }

func (goneCluster) Enabled(context.Context, FunctionBuildJob) (bool, error) { return false, nil }
func (goneCluster) Observe(_ context.Context, j FunctionBuildJob) (FunctionBuildObservation, error) {
	return FunctionBuildObservation{AttemptID: j.AttemptID, Destination: j.Destination, Missing: true}, nil
}
func (goneCluster) Cleanup(context.Context, FunctionBuildJob) error { return nil }

// An older portal cannot observe or clean a Buildpacks pod. The query an operator runs before going back to one
// (docs/github-app-registration.md) must name a build until the new portal has closed, archived and cleaned it.
func TestFunctionBuildpacksDowngradeQuery(t *testing.T) {
	doc, err := os.ReadFile("../../../docs/github-app-registration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, steps, _ := strings.Cut(string(doc), "### Before you go back to a portal version without Buildpacks")
	blocks := strings.Split(steps, "```sql\n")
	if len(blocks) < 3 {
		t.Fatal("the downgrade steps need the query of open builds and the one of a recorded pod")
	}
	query, _, _ := strings.Cut(blocks[1], "```")
	recorded, _, _ := strings.Cut(blocks[2], "```")
	e := newFnEnv(t)
	h := e.h
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	rows := func(want ...string) {
		t.Helper()
		got := []string{}
		must(e.db.WithTx(e.ctx, func(tc context.Context) error {
			tx, err := e.db.Tx(tc)
			if err != nil {
				return err
			}
			r, err := tx.Query(tc, query)
			if err != nil {
				return err
			}
			defer r.Close()
			for r.Next() {
				var kind, id, state string
				if err := r.Scan(&kind, &id, &state); err != nil {
					return err
				}
				got = append(got, kind+" "+state)
			}
			return r.Err()
		}))
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("rows %q, want %q", got, want)
		}
	}
	h.SetRegistryTokens(e.db.C("registry_tokens"))
	h.SetFunctionBuildExecutor(goneCluster{}, 1)
	h.buildProjects = map[string]bool{"p": true}
	now := time.Now().UTC().Truncate(time.Millisecond)
	fn, b := queuedFixture(t, now)
	must(h.fns.Upsert(e.ctx, fn.ID, fn))
	must(h.buildStore().Upsert(e.ctx, b.ID, b))
	rows() // a Dockerfile build holds nothing up

	fn.SourceBuild.BuildMethod, fn.SourceBuild.Dockerfile = sandbox.FunctionBuildpacksMethod, ""
	b.BuildMethod, b.Dockerfile = sandbox.FunctionBuildpacksMethod, ""
	must(h.fns.Upsert(e.ctx, fn.ID, fn))
	must(h.buildStore().Upsert(e.ctx, b.ID, b))
	rows("build QUEUED", "function has a Buildpacks source")

	at := now.Add(-20 * time.Minute)
	seen := at.Add(3 * time.Minute)
	b.Attempts = []buildAttempt{{ID: "0123456789abcdef01234567", DispatchedAt: at, PodUID: "pod", RunningSince: &at, LastSeen: &seen, VerifiedThrough: &seen}}
	b.OpenAttempt, b.LastAttempt, b.State = b.Attempts[0].ID, &at, functionBuildBuilding
	must(h.buildStore().Upsert(e.ctx, b.ID, b))
	if _, err := h.fns.SetByID(e.ctx, fn.ID, nil, []string{"sourceBuild"}); err != nil {
		t.Fatal(err)
	}
	must(h.supersedeBuilds(e.ctx, fn.ID))
	rows("build SUPERSEDED") // the attempt is open
	h.watchBuilds(e.ctx)
	rows("build SUPERSEDED") // it has ended; its log and pod have not been settled
	h.cleanBuilds(e.ctx)     // the log
	rows("build SUPERSEDED")
	pod := "build-" + b.Attempts[0].ID
	identity := func(name string) (got []string) {
		t.Helper()
		must(e.db.WithTx(e.ctx, func(tc context.Context) error {
			tx, err := e.db.Tx(tc)
			if err != nil {
				return err
			}
			r, err := tx.Query(tc, strings.ReplaceAll(recorded, "build-ATTEMPT", name))
			if err != nil {
				return err
			}
			defer r.Close()
			for r.Next() {
				var line string
				if err := r.Scan(&line); err != nil {
					return err
				}
				got = append(got, line)
			}
			return r.Err()
		}))
		return got
	}
	if got := identity(pod); len(got) != 0 {
		t.Fatalf("offers a pod for deletion that the portal still cleans: %q", got)
	}
	h.cleanBuilds(e.ctx) // the pod
	rows()
	// The order of the words is the one TestFunctionBuildManualCleanupIdentity reads from the pod.
	want := strings.Join([]string{pod, "pod", b.ServiceID, b.ProjectID, b.FunctionID, b.RegistryID, b.ID, b.Commit}, " ")
	if got := identity(pod); !slices.Equal(got, []string{want}) {
		t.Fatalf("recorded pod %q, want %q", got, want)
	}
	if got := identity("build-unknown"); len(got) != 0 {
		t.Fatalf("an unknown pod is recorded: %q", got)
	}

	b.Attempts, b.OpenAttempt, b.State = nil, "", functionBuildDeploying
	must(h.buildStore().Upsert(e.ctx, b.ID, b))
	rows("build DEPLOYING")
}
