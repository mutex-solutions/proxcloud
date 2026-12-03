package project

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// gateProbe is a release-gate checker the test holds: each check hands the test its own answer channel on calls and
// answers only when the test sends it the verdict there (nil = every gate holds). A check that is never answered
// returns at the test's end, holding.
type gateProbe struct {
	calls chan chan error
	done  chan struct{}
}

func newGateProbe(t *testing.T) *gateProbe {
	p := &gateProbe{calls: make(chan chan error, 64), done: make(chan struct{})}
	t.Cleanup(func() { close(p.done) })
	return p
}

func (p *gateProbe) check(context.Context, *externalservice.ExternalService) []sandbox.Gate {
	answer := make(chan error, 1)
	p.calls <- answer
	var err error
	select {
	case err = <-answer:
	case <-p.done:
	}
	if err != nil {
		return []sandbox.Gate{{Name: "fence", Detail: err.Error()}}
	}
	return []sandbox.Gate{{Name: "fence", OK: true}}
}

// next is the next check that started, failing when none starts within a few seconds.
func (p *gateProbe) next(t *testing.T, why string) chan error {
	t.Helper()
	select {
	case a := <-p.calls:
		return a
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: no check of the release gates started", why)
		return nil
	}
}

// none fails when a check has started that the test did not expect.
func (p *gateProbe) none(t *testing.T, why string) {
	t.Helper()
	select {
	case <-p.calls:
		t.Fatalf("%s: a check of the release gates started", why)
	default:
	}
}

// F2-a of the rc.1 drill: a wake (wakeReleaseGate) does not wait for the release gates when the verdict it has is a
// stale "they hold": it answers at once and the check runs in the background, one at a time. It waits for a check of
// its own with no verdict, with a refusal, and when the background check has not answered within its bound. The
// clock is the verdict's age, set back by the test: twenty idle periods of 61 s.
func TestWakeReleaseGateDoesNotWait(t *testing.T) {
	p := newGateProbe(t)
	h := &Handler{sandboxGates: p.check}
	es := &externalservice.ExternalService{ID: "svc"}
	ctx := t.Context()
	call := func(f func(context.Context, *externalservice.ExternalService) error) chan error {
		done := make(chan error, 1)
		go func() { done <- f(ctx, es) }()
		return done
	}
	// quick is the answer of f, which must not wait for any check.
	quick := func(why string, f func(context.Context, *externalservice.ExternalService) error) error {
		t.Helper()
		select {
		case err := <-call(f):
			return err
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: waited for the release gates", why)
			return nil
		}
	}
	// waits is the answer of f, which must wait for a check of its own: the check gets answer.
	waits := func(why string, f func(context.Context, *externalservice.ExternalService) error, answer error) error {
		t.Helper()
		done := call(f)
		check := p.next(t, why)
		select {
		case err := <-done:
			t.Fatalf("%s: answered %v before its check did", why, err)
		case <-time.After(50 * time.Millisecond):
		}
		check <- answer
		return <-done
	}
	verdict := func() gateVerdict {
		h.gateMu.Lock()
		defer h.gateMu.Unlock()
		return h.gateCache[es.ID]
	}
	// idle sets the clock d on: the verdict, and a check in progress, were taken d earlier.
	idle := func(d time.Duration) {
		h.gateMu.Lock()
		defer h.gateMu.Unlock()
		v := h.gateCache[es.ID]
		v.at = v.at.Add(-d)
		if !v.refreshing.IsZero() {
			v.refreshing = v.refreshing.Add(-d)
		}
		h.gateCache[es.ID] = v
	}
	// fresh waits until a background check has replaced the verdict.
	fresh := func(why string) gateVerdict {
		t.Helper()
		for range 500 {
			if v := verdict(); v.refreshing.IsZero() && time.Since(v.at) < sandboxGateTTL {
				return v
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s: the background check left no new verdict: %+v", why, verdict())
		return gateVerdict{}
	}

	if err := quick("no checker wired", (&Handler{}).wakeReleaseGate); err == nil {
		t.Fatal("a wake with no gate checker wired was let through")
	}
	// No verdict yet (the portal has just started): the first wake waits for one.
	if err := waits("the first wake", h.wakeReleaseGate, nil); err != nil {
		t.Fatal(err)
	}
	checks := 1
	var took []time.Duration
	for round := range 20 {
		idle(sandboxGateTTL + time.Second)
		start := time.Now()
		if err := quick("a wake after an idle minute", h.wakeReleaseGate); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		took = append(took, time.Since(start))
		check := p.next(t, "a wake after an idle minute") // in the background, unanswered
		checks++
		for range 5 { // the wakes that come while it runs: answered at once, and no second check
			if err := quick("a wake while the check runs", h.wakeReleaseGate); err != nil {
				t.Fatal(err)
			}
		}
		p.none(t, "the wakes while a check runs")
		check <- nil
		fresh("round")
	}
	slices.Sort(took)
	t.Logf("wake after an idle minute, with the gate check unanswered: p50 %v, max %v (%d checks, all in the background but the first)", took[len(took)/2], took[len(took)-1], checks)
	if took[len(took)-1] > time.Second {
		t.Errorf("a wake took %v with the gate check unanswered", took[len(took)-1])
	}

	// Everything else that adds usage still waits for a fresh verdict.
	idle(sandboxGateTTL + time.Second)
	if err := waits("a create after an idle minute", h.sandboxReleaseGate, nil); err != nil {
		t.Fatal(err)
	}

	// A background check that finds a gate broken: from its answer on, wakes are refused, from the cache while it is
	// fresh, and once it is stale only after a check of their own.
	idle(sandboxGateTTL + time.Second)
	if err := quick("a wake after an idle minute", h.wakeReleaseGate); err != nil {
		t.Fatal(err)
	}
	p.next(t, "a wake after an idle minute") <- errors.New("a machine is not fenced")
	if v := fresh("a refusal"); v.err == nil {
		t.Fatal("the background check's refusal was not kept")
	}
	if err := quick("a wake after a refusal", h.wakeReleaseGate); err == nil {
		t.Fatal("a wake was let through on a fresh refusal")
	}
	p.none(t, "a wake on a fresh refusal")
	idle(sandboxGateTTL + time.Second)
	if err := waits("a wake after a stale refusal", h.wakeReleaseGate, errors.New("still not fenced")); err == nil {
		t.Fatal("a wake was let through on a stale refusal")
	}
	idle(sandboxGateTTL + time.Second)
	if err := waits("a wake after a stale refusal", h.wakeReleaseGate, nil); err != nil {
		t.Fatal(err)
	}

	// A background check that does not answer covers the wakes for sandboxGateRefreshBound, not longer.
	idle(sandboxGateTTL + time.Second)
	if err := quick("a wake after an idle minute", h.wakeReleaseGate); err != nil {
		t.Fatal(err)
	}
	hung := p.next(t, "a wake after an idle minute")
	if err := quick("a wake within the bound", h.wakeReleaseGate); err != nil {
		t.Fatal(err)
	}
	idle(sandboxGateRefreshBound)
	if err := waits("a wake past the bound", h.wakeReleaseGate, nil); err != nil {
		t.Fatal(err)
	}
	// The hung check answers at last, a refusal from before: the newer verdict stays.
	hung <- errors.New("an answer from before")
	time.Sleep(100 * time.Millisecond)
	if v := verdict(); v.err != nil {
		t.Fatalf("an older check's answer replaced the newer verdict: %v", v.err)
	}

	// Two checks that answer out of order: the one that started later decides.
	older := call(h.checkReleaseGates)
	a := p.next(t, "the older check")
	newer := call(h.checkReleaseGates)
	b := p.next(t, "the newer check")
	b <- nil
	<-newer
	a <- errors.New("an answer from before")
	if err := <-older; err == nil {
		t.Fatal("the older check did not refuse")
	}
	if v := verdict(); v.err != nil {
		t.Fatalf("the older check's answer replaced the newer verdict: %v", v.err)
	}
}
