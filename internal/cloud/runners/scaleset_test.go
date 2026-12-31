package runners

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
)

type runnerSessionFake struct {
	out                 *scaleset.RunnerScaleSetMessage
	setCapacity, cursor int
	deleted             int
	acquired            []int64
	deleteErr           error
}

func (f *runnerSessionFake) GetMessage(_ context.Context, cursor, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	f.cursor, f.setCapacity = cursor, capacity
	return f.out, nil
}
func (f *runnerSessionFake) DeleteMessage(_ context.Context, id int) error {
	f.deleted = id
	return f.deleteErr
}
func (f *runnerSessionFake) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	f.acquired = ids
	return ids, nil
}

func allowRunner(context.Context) error { return nil }

func TestRunnerScaleSetSessionPreservesCursorAndTimes(t *testing.T) {
	p := fixture(t)
	v := online(t, p, 9)
	base := scaleset.JobMessageBase{JobID: "job-A", WorkflowRunID: 44, RunnerRequestID: 0, QueueTime: now.Add(-time.Hour), RunnerAssignTime: now, OwnerName: "acme", RepositoryName: ".github"}
	f := &runnerSessionFake{out: &scaleset.RunnerScaleSetMessage{
		MessageID: 100000003, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 5, TotalRunningJobs: 1},
		JobAssignedMessages:  []*scaleset.JobAssigned{{JobMessageBase: base}},
		JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: base, RunnerID: 9, RunnerName: v.RunnerName}},
		JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: base, RunnerID: 9, RunnerName: v.RunnerName, Result: "failed"}, {Result: "canceled"}},
	}}
	session := ScaleSession{sdk: f, set: p.ScaleSetID, fence: allowRunner, until: time.Now().Add(time.Hour)}
	m, err := session.Poll(t.Context(), p.ScaleSetID, 100000002, p.Max)
	if err != nil || f.cursor != 100000002 || f.setCapacity != p.Max || m.Assigned != 5 || len(m.Started) != 1 || len(m.Completed) != 1 || !m.Started[0].At.Equal(now) || !m.Completed[0].At.IsZero() || len(f.acquired) != 0 {
		t.Fatalf("unexpected transition %+v fake=%+v err=%v", m, f, err)
	}
	vms := []VM{v}
	m.RunnerIDs[v.RunnerName]++
	if err := p.Apply(m, vms, now); !errors.Is(err, ErrConflict) || p.Stored != 0 || vms[0].State != Idle {
		t.Fatalf("wrong GitHub runner ID changed ledger: %+v %+v %v", p, vms, err)
	}
	m.RunnerIDs[v.RunnerName]--
	if err := p.Apply(m, vms, now); err != nil || p.Want(10) != p.Max || vms[0].State != Removing || vms[0].Job.Minutes() != 0 {
		t.Fatalf("valid start/finish failed: %+v %+v %v", p, vms, err)
	}
	if j := vms[0].Job; j.Repository != "acme/.github" || j.Result != "failed" || j.WaitSeconds == nil || *j.WaitSeconds != 3600 || j.IO != nil {
		t.Fatalf("the job is described as %+v", j)
	}
	if err := session.Delete(t.Context(), 999, m.ID); err == nil || f.deleted != 0 {
		t.Fatal("another scale set's ACK was sent")
	}
}

func TestRunnerScaleSetLegacyOffersAndEmptyPoll(t *testing.T) {
	f := &runnerSessionFake{out: &scaleset.RunnerScaleSetMessage{MessageID: 8, Statistics: &scaleset.RunnerScaleSetStatistic{}, JobAvailableMessages: []*scaleset.JobAvailable{
		{AcquireJobURL: "https://untrusted.invalid/", JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 5}},
		{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 5}},
	}}}
	session := ScaleSession{sdk: f, set: 10, fence: allowRunner, until: time.Now().Add(time.Hour)}
	if _, err := session.Poll(t.Context(), 10, 0, 0); err != nil || len(f.acquired) != 0 {
		t.Fatalf("draining accepted legacy jobs: %v %+v", err, f)
	}
	if _, err := session.Poll(t.Context(), 10, 0, 4); err != nil || !reflect.DeepEqual(f.acquired, []int64{5}) {
		t.Fatalf("typed legacy request missing or repeated: %v %+v", err, f)
	}
	f.out = nil
	if _, err := session.Poll(t.Context(), 10, 8, 4); !errors.Is(err, ErrNoMessage) {
		t.Fatal(err)
	}
	f.deleteErr = scaleset.NotFoundError
	if err := session.Delete(t.Context(), 10, 8); err != nil || f.deleted != 8 {
		t.Fatalf("retry of already acknowledged message failed: %v", err)
	}
}

func TestRunnerPollCommitsBeforeAckAndRecovers(t *testing.T) {
	p := fixture(t)
	p.Acknowledged, p.Stored = 6, 6
	f := &runnerSessionFake{out: &scaleset.RunnerScaleSetMessage{MessageID: 7, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}}
	session := ScaleSession{sdk: f, set: p.ScaleSetID, fence: allowRunner, until: time.Now().Add(time.Hour)}
	writes, acks := 0, 0
	commit := func(_ context.Context, before Pool, m Message) error {
		if f.deleted != 0 || before != p || m.ID != 7 {
			t.Fatal("unexpected prior side effect or cursor")
		}
		writes++
		p.Stored = m.ID
		return nil
	}
	ack := func(_ context.Context, after Pool) error {
		if f.deleted != 7 || after.Stored != 7 || writes != 1 {
			t.Fatal("ACK cursor advanced out of order")
		}
		acks++
		p.Acknowledged = after.Stored
		return nil
	}
	lost := errors.New("commit lost")
	if err := pollMessage(t.Context(), p, &session, func(context.Context, Pool, Message) error { return lost }, ack); !errors.Is(err, lost) || f.deleted != 0 || acks != 0 {
		t.Fatalf("ACK after failed commit: %v", err)
	}
	f.deleteErr = errors.New("ACK lost")
	if err := pollMessage(t.Context(), p, &session, commit, ack); err == nil || writes != 1 || acks != 0 || p.Stored != 7 || p.Acknowledged != 6 {
		t.Fatalf("ACK failure was not recoverable: %+v %v", p, err)
	}
	f.cursor = 0
	f.deleteErr = scaleset.NotFoundError
	if err := pollMessage(t.Context(), p, &session, commit, ack); err != nil || acks != 1 || writes != 1 || f.cursor != 0 || p.Acknowledged != 7 {
		t.Fatalf("pending ACK re-polled or applied twice: %+v %v", p, err)
	}
	f.out = nil
	if err := pollMessage(t.Context(), p, &session, commit, ack); !errors.Is(err, ErrNoMessage) || acks != 1 || writes != 1 || f.cursor != 7 {
		t.Fatalf("empty poll changed cursor: %+v %v", p, err)
	}
}

func TestRunnerOpeningStatisticsSizeAnEmptyQueue(t *testing.T) {
	for _, tt := range []struct{ floor, assigned, want int }{{0, 1, 1}, {1, 0, 1}, {0, 5, 4}, {1, 20, 4}} {
		p := fixture(t)
		p.MinIdle, p.Stored, p.Acknowledged = tt.floor, 7, 7
		p.Assigned, p.Running = 2, 1 // the verified opening snapshot can also replace stale demand with zero
		api := &runnerSessionFake{}
		session, err := verifiedScaleSession(api, scaleset.RunnerScaleSetSession{
			SessionID: uuid.New(), MessageQueueURL: "https://queue.invalid", MessageQueueAccessToken: "fixture",
			Statistics:     &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: tt.assigned},
			RunnerScaleSet: &scaleset.RunnerScaleSet{ID: int(p.ScaleSetID), Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: tt.assigned + 7}},
		}, p.ScaleSetID, time.Now().Add(time.Hour), allowRunner, time.Time{})
		if err != nil || session.observeOpening(&p) != nil {
			t.Fatal("opening statistic was not accepted", err)
		}
		if err := pollMessage(t.Context(), p, session, nil, nil); !errors.Is(err, ErrNoMessage) || api.cursor != 7 || p.Stored != 7 || p.Acknowledged != 7 {
			t.Fatalf("empty receive disturbed the cursor: pool=%+v err=%v", p, err)
		}
		for live := 0; live <= tt.want; live++ {
			if _, err := p.Reserve("slot", live, p.Max, now); (err == nil) != (live < tt.want) {
				t.Fatalf("floor %d, assigned %d, live %d: reservation error %v", tt.floor, tt.assigned, live, err)
			}
		}
		session.opening.TotalRunningJobs = tt.assigned + 1
		if err := session.observeOpening(&p); !errors.Is(err, ErrInvalid) || p.Assigned != tt.assigned || p.Running != 0 {
			t.Fatal("invalid statistics changed demand", err)
		}
	}
}

type waitingRunnerSession struct{ runnerSessionFake }

func (f *waitingRunnerSession) GetMessage(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	<-ctx.Done()
	if f.out != nil {
		return f.out, nil // delivery won the race; processing still has the parent context
	}
	return nil, ctx.Err()
}

func TestRunnerShortReceiveDoesNotCancelWorkOrAck(t *testing.T) {
	p := fixture(t)
	api := &waitingRunnerSession{}
	session := &ScaleSession{sdk: api, set: p.ScaleSetID, fence: allowRunner, until: time.Now().Add(time.Hour), ReceiveTimeout: time.Millisecond}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := pollMessage(ctx, p, session, nil, nil); err != ErrNoMessage || ctx.Err() != nil || api.deleted != 0 {
		t.Fatalf("receive timeout interrupted work or acknowledged a message: %v", err)
	}
	canceled, stop := context.WithCancel(ctx)
	stop()
	if err := pollMessage(canceled, p, session, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatal("parent cancellation was swallowed", err)
	}
	api.out = &scaleset.RunnerScaleSetMessage{MessageID: 7, Statistics: &scaleset.RunnerScaleSetStatistic{}}
	if err := pollMessage(ctx, p, session, func(ctx context.Context, _ Pool, _ Message) error {
		return ctx.Err()
	}, func(ctx context.Context, _ Pool) error {
		return ctx.Err()
	}); err != nil || api.deleted != 7 {
		t.Fatal("received message not stored and acknowledged", err)
	}
}

// A closed site asks for no jobs and accepts none, also when it closes during the long poll. Its running jobs still end
// in the ledger and at GitHub, against the unchanged pool record.
func TestRunnerPollAfterSiteCloses(t *testing.T) {
	for name, tc := range map[string]struct {
		until    time.Duration
		capacity int
	}{"before the poll": {0, 0}, "during the poll": {time.Minute, 4}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := fixture(t)
				v := online(t, p, 9)
				base := scaleset.JobMessageBase{JobID: "job-A", WorkflowRunID: 44, RunnerRequestID: 5}
				f := &runnerSessionFake{setCapacity: -1, out: &scaleset.RunnerScaleSetMessage{
					MessageID: 7, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAvailableJobs: 1},
					JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: base}},
					JobStartedMessages:   []*scaleset.JobStarted{{JobMessageBase: base, RunnerID: 9, RunnerName: v.RunnerName}},
					JobCompletedMessages: []*scaleset.JobCompleted{{JobMessageBase: base, RunnerID: 9, RunnerName: v.RunnerName}},
				}}
				session := ScaleSession{sdk: f, set: p.ScaleSetID, until: time.Now().Add(tc.until), fence: func(context.Context) error {
					if f.setCapacity >= 0 { // the message is here, the site closes before it is answered
						time.Sleep(tc.until)
					}
					return nil
				}}
				acks, vms := 0, []VM{v}
				err := pollMessage(t.Context(), p, &session, func(_ context.Context, before Pool, m Message) error {
					if before != p {
						t.Errorf("pool snapshot changed: %+v", before)
					}
					return before.Apply(m, vms, now)
				}, func(context.Context, Pool) error { acks++; return nil })
				if err != nil || f.setCapacity != tc.capacity || len(f.acquired) != 0 || vms[0].State != Removing || f.deleted != 7 || acks != 1 {
					t.Fatalf("%v, fake %+v, VM %s, %d acknowledgments", err, f, vms[0].State, acks)
				}
				if j := vms[0].Job; j.Repository != "" || j.Result != "" || j.WaitSeconds != nil {
					t.Fatalf("an event without details is described as %+v", j)
				}
			})
		})
	}
}

type fakeScaleSetAPI struct {
	ref       *scaleset.RunnerReference
	set       *scaleset.RunnerScaleSet
	list      []scaleset.RunnerScaleSet
	removeErr error
	listErr   error
	readErr   error
	removed   int64
	deleted   int
	created   *scaleset.RunnerScaleSet
}

func (f *fakeScaleSetAPI) GetRunnerScaleSetByID(context.Context, int) (*scaleset.RunnerScaleSet, error) {
	return f.set, f.readErr
}
func (f *fakeScaleSetAPI) ListRunnerScaleSets(context.Context, int) ([]scaleset.RunnerScaleSet, error) {
	return f.list, f.listErr
}
func (f *fakeScaleSetAPI) CreateRunnerScaleSet(_ context.Context, in *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.created = in
	return f.set, nil
}
func (f *fakeScaleSetAPI) DeleteRunnerScaleSet(_ context.Context, id int) error {
	f.deleted = id
	return nil
}
func (f *fakeScaleSetAPI) GetRunner(context.Context, int) (*scaleset.RunnerReference, error) {
	return f.ref, nil
}
func (f *fakeScaleSetAPI) RemoveRunner(_ context.Context, id int64) error {
	f.removed = id
	return f.removeErr
}

func TestRunnerScaleSetDoesNotAdoptOrDeleteForeign(t *testing.T) {
	p := fixture(t)
	remote := &scaleset.RunnerScaleSet{ID: 42, Name: p.Name, RunnerGroupID: int(p.Binding.GroupID), Labels: []scaleset.Label{{Name: p.Name}}, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}, Statistics: &scaleset.RunnerScaleSetStatistic{}}
	f := &fakeScaleSetAPI{set: remote, list: []scaleset.RunnerScaleSet{*remote}}
	p.State, p.ScaleSetID = Paused, 0
	s := ScaleSet{sdk: f, pool: p}
	if _, err := s.Create(t.Context(), allowRunner); !errors.Is(err, ErrConflict) || f.created != nil {
		t.Fatalf("unowned same label was adopted or overwritten: %v", err)
	}
	f.list = nil
	if id, err := s.Create(t.Context(), allowRunner); err != nil || id != 42 || f.created.RunnerGroupID != 2 || len(f.created.Labels) != 1 {
		t.Fatalf("create did not use the proved group and label: %d %v", id, err)
	}
	s.pool.ScaleSetID = 42
	remote.RunnerGroupID++
	if err := s.Remove(t.Context(), allowRunner); !errors.Is(err, ErrConflict) || f.deleted != 0 {
		t.Fatalf("deleted another group's set: %v", err)
	}
	remote.RunnerGroupID--
	remote.Statistics.TotalRegisteredRunners = 1
	if err := s.Remove(t.Context(), allowRunner); !errors.Is(err, ErrConflict) || f.deleted != 0 {
		t.Fatalf("deleted a non-empty set: %v", err)
	}
	remote.Statistics.TotalRegisteredRunners = 0
	if err := s.Remove(t.Context(), allowRunner); err != nil || f.deleted != 42 {
		t.Fatalf("quiescent owned set was not removed: %v", err)
	}
}

// Only a "not found" together with a list that lacks the set proves that it was deleted.
func TestRunnerScaleSetGone(t *testing.T) {
	p := fixture(t)
	limited := &scaleset.RateLimitError{StatusCode: 404}
	for _, tc := range []struct {
		name          string
		read, listErr error
		list          []scaleset.RunnerScaleSet
		gone          bool
	}{
		{name: "deleted", read: scaleset.NotFoundError, list: []scaleset.RunnerScaleSet{{ID: 7, Name: "other"}}, gone: true},
		{name: "still listed", read: scaleset.NotFoundError, list: []scaleset.RunnerScaleSet{{ID: int(p.ScaleSetID), Name: "renamed"}}},
		{name: "list refused", read: scaleset.NotFoundError, listErr: scaleset.NotFoundError},
		{name: "list unreadable", read: scaleset.NotFoundError, list: []scaleset.RunnerScaleSet{{}}},
		{name: "rate limit", read: limited},
		{name: "outage", read: errors.New("unavailable")},
	} {
		s := ScaleSet{sdk: &fakeScaleSetAPI{readErr: tc.read, list: tc.list, listErr: tc.listErr}, pool: p}
		if _, err := s.Read(t.Context()); err == nil || errors.Is(err, ErrSetGone) != tc.gone {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestRunnerScaleSetIdleCleanupRequiresIdentityAndDeregistration(t *testing.T) {
	p := fixture(t)
	v := online(t, p, 22)
	p.State = Draining
	v.Placement.ServiceID = p.ServiceID
	f := &fakeScaleSetAPI{ref: &scaleset.RunnerReference{ID: 22, Name: v.RunnerName, RunnerScaleSetID: 999}}
	s := ScaleSet{sdk: f, pool: p}
	if err := s.RemoveIdle(t.Context(), v, allowRunner); !errors.Is(err, ErrConflict) || f.removed != 0 {
		t.Fatalf("deregistered foreign runner: %v", err)
	}
	f.ref.RunnerScaleSetID = int(p.ScaleSetID)
	f.removeErr = scaleset.JobStillRunningError
	if err := s.RemoveIdle(t.Context(), v, allowRunner); !errors.Is(err, scaleset.JobStillRunningError) || v.State != Idle {
		t.Fatalf("busy refusal did not reach caller: %v", err)
	}
	f.removed, f.removeErr = 0, nil
	if err := s.RemoveIdle(t.Context(), v, func(context.Context) error { return ErrBlocked }); !errors.Is(err, ErrBlocked) || f.removed != 0 {
		t.Fatalf("deregistered after fence refused: %v", err)
	}
}

func TestRunnerScaleSetUsesFreshMatchingBinding(t *testing.T) {
	p := fixture(t)
	p.Binding.CheckedAt = time.Now().Add(-time.Hour)
	p.Binding.GrantRevision = "grant"
	fresh := p.Binding
	fresh.CheckedAt = time.Now()
	sdk := new(scaleset.Client)
	for _, change := range []func(*Binding){
		func(b *Binding) { b.CheckedAt = p.Binding.CheckedAt },
		func(b *Binding) { b.CheckedAt = time.Now().Add(time.Minute) },
		func(b *Binding) { b.InstallationID++ },
		func(b *Binding) { b.GroupID++ },
		func(b *Binding) { b.ProjectID = "another-project" },
		func(b *Binding) { b.GrantRevision = "replacement" },
		func(b *Binding) { b.Organization = "another-org" },
		func(b *Binding) { b.Group = "another-group" },
		func(b *Binding) { b.PrivateOnly = false },
		func(b *Binding) { b.AdminVerified = false },
	} {
		bad := fresh
		change(&bad)
		if _, err := NewScaleSet(sdk, p, bad); !errors.Is(err, ErrBlocked) {
			t.Fatal("changed or expired binding accepted", bad)
		}
	}
	remote := &scaleset.RunnerScaleSet{ID: 42, Name: p.Name, RunnerGroupID: int(p.Binding.GroupID), Labels: []scaleset.Label{{Name: p.Name}}, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true}, Statistics: &scaleset.RunnerScaleSetStatistic{}}
	f := &fakeScaleSetAPI{set: remote}
	for _, state := range []string{Paused, Active, Draining} {
		p.State = state
		s, err := NewScaleSet(sdk, p, fresh)
		if err != nil || s.pool.Binding != fresh || s.pool.Binding == p.Binding {
			t.Fatalf("%s with old stored binding: %v", state, err)
		}
		s.sdk = f
		if _, err := s.Read(t.Context()); err != nil {
			t.Fatal(state, err)
		}
		switch state {
		case Paused:
			if err := s.Remove(t.Context(), allowRunner); err != nil || f.deleted != 42 {
				t.Fatal("quiescent set removal failed", err)
			}
			s.pool.ScaleSetID = 0
			if id, err := s.Create(t.Context(), allowRunner); err != nil || id != 42 {
				t.Fatal("resume setup failed", err)
			}
		case Active:
			session := ScaleSession{sdk: &runnerSessionFake{}, set: p.ScaleSetID, fence: allowRunner}
			if _, err := session.Poll(t.Context(), p.ScaleSetID, 0, 0); !errors.Is(err, ErrNoMessage) {
				t.Fatal("quiet poll failed", err)
			}
		case Draining:
			v := online(t, fixture(t), 22)
			v.Placement.ServiceID = p.ServiceID
			f.ref = &scaleset.RunnerReference{ID: 22, Name: v.RunnerName, RunnerScaleSetID: 42}
			if err := s.RemoveIdle(t.Context(), v, allowRunner); err != nil || f.removed != 22 {
				t.Fatal("drain failed", err)
			}
		}
	}
}

func TestRunnerScaleSetPendingCreateRecovery(t *testing.T) {
	p := fixture(t)
	p.State, p.Control, p.ScaleSetID, p.SetCreatePending = Paused, ResumePool, 0, true
	api := &fakeScaleSetAPI{list: []scaleset.RunnerScaleSet{{ID: 73, Name: strings.ToUpper(p.Name)}}}
	s := ScaleSet{sdk: api, pool: p}
	cleared := false
	clear := func(context.Context) error { cleared = true; return nil }
	var collision *scaleSetNameConflict
	if err := s.RecoverCreate(t.Context(), clear); !errors.As(err, &collision) || collision.id != 73 || cleared {
		t.Fatal("collision did not retain intent or report the set ID", err)
	}
	api.list = nil
	api.listErr = scaleset.NotFoundError
	if err := s.RecoverCreate(t.Context(), clear); err == nil || cleared {
		t.Fatal("list failure treated as absence", err)
	}
	api.listErr = nil
	if err := s.RecoverCreate(t.Context(), clear); err != nil || !cleared || api.created != nil || api.deleted != 0 {
		t.Fatal("empty list did not clear the intent without a provider write", err)
	}
}
