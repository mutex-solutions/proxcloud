package runners

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

// ErrNoMessage is an empty long poll, not statistics reporting zero demand.
var ErrNoMessage = errors.New("no runner scale-set message")

// ErrSetGone means that GitHub proved the pool's own scale set deleted.
var ErrSetGone = errors.New("runner scale set was deleted at GitHub")

// ScaleSet owns operations for one verified project binding only. The caller
// must serialize mutations under the pool's listener lease and recheck grants.
type ScaleSet struct {
	sdk  scaleSetAPI
	pool Pool
}

type scaleSetAPI interface {
	GetRunnerScaleSetByID(context.Context, int) (*scaleset.RunnerScaleSet, error)
	ListRunnerScaleSets(context.Context, int) ([]scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(context.Context, *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	DeleteRunnerScaleSet(context.Context, int) error
	GetRunner(context.Context, int) (*scaleset.RunnerReference, error)
	RemoveRunner(context.Context, int64) error
}

func NewScaleSet(sdk *scaleset.Client, pool Pool, fresh Binding) (ScaleSet, error) {
	if sdk == nil || pool.ID == "" || pool.Validate() != nil || !pool.Binding.refreshedBy(fresh, pool.ProjectID, pool.Config, time.Now()) || !validSDKID(fresh.GroupID) {
		return ScaleSet{}, ErrBlocked
	}
	// Update only the adapter's copy; fences still compare the original snapshot.
	pool.Binding = fresh
	return ScaleSet{sdk: sdk, pool: pool}, nil
}

func validSDKID(id int64) bool { return id > 0 && int64(int(id)) == id }

func (s ScaleSet) matches(set *scaleset.RunnerScaleSet, id int64) bool {
	return set != nil && set.ID > 0 && (id == 0 || int64(set.ID) == id) && set.Name == s.pool.Name && int64(set.RunnerGroupID) == s.pool.Binding.GroupID &&
		len(set.Labels) == 1 && set.Labels[0].Name == s.pool.Name && set.RunnerSetting.DisableUpdate
}

func (s ScaleSet) Read(ctx context.Context) (*scaleset.RunnerScaleSet, error) {
	if s.sdk == nil || !validSDKID(s.pool.ScaleSetID) {
		return nil, ErrBlocked
	}
	set, err := s.sdk.GetRunnerScaleSetByID(ctx, int(s.pool.ScaleSetID))
	if err != nil {
		return nil, s.gone(ctx, githubapp.RunnerSDKError(err))
	}
	if !s.matches(set, s.pool.ScaleSetID) {
		return nil, ErrConflict
	}
	return set, nil
}

// gone turns a "not found" of the pool's set into ErrSetGone when the list of its group, read with the same authority,
// lacks the set as well. Alone, a 404 can also mean that the set is hidden from the caller.
func (s ScaleSet) gone(ctx context.Context, cause error) error {
	if !errors.Is(cause, scaleset.NotFoundError) {
		return cause
	}
	sets, err := s.sdk.ListRunnerScaleSets(ctx, int(s.pool.Binding.GroupID))
	if err != nil {
		return githubapp.RunnerSDKError(err)
	}
	for _, set := range sets {
		if set.ID <= 0 || int64(set.ID) == s.pool.ScaleSetID {
			return cause
		}
	}
	return ErrSetGone
}

// scaleSetNameConflict carries only the ID returned by the scoped list.
type scaleSetNameConflict struct{ id int }

func (e *scaleSetNameConflict) Error() string { return "runner scale set name is already in use" }
func (e *scaleSetNameConflict) Unwrap() error { return ErrConflict }

func (s ScaleSet) verifyNameAvailable(ctx context.Context) error {
	sets, err := s.sdk.ListRunnerScaleSets(ctx, int(s.pool.Binding.GroupID))
	if err != nil {
		return githubapp.RunnerSDKError(err)
	}
	for _, set := range sets {
		if set.ID <= 0 || set.Name == "" {
			return ErrConflict
		}
		if strings.EqualFold(set.Name, s.pool.Name) {
			return &scaleSetNameConflict{id: set.ID}
		}
	}
	return ctx.Err()
}

// RecoverCreate permits clearing the pending intent only after a successful
// list shows no collision. The caller fences and clears in one transaction.
func (s ScaleSet) RecoverCreate(ctx context.Context, clear func(context.Context) error) error {
	if s.sdk == nil || clear == nil || s.pool.State != Paused || !s.pool.SetCreatePending || s.pool.ScaleSetID != 0 || s.pool.Stored != s.pool.Acknowledged {
		return ErrBlocked
	}
	if err := s.verifyNameAvailable(ctx); err != nil {
		return err
	}
	return clear(ctx)
}

// Create never adopts or overwrites an unrecorded set, even if the name and group match.
func (s ScaleSet) Create(ctx context.Context, fence func(context.Context) error) (int64, error) {
	if s.sdk == nil || fence == nil || s.pool.State != Paused || s.pool.SetCreatePending || s.pool.ScaleSetID != 0 || s.pool.Stored != s.pool.Acknowledged {
		return 0, ErrBlocked
	}
	if err := s.verifyNameAvailable(ctx); err != nil {
		return 0, err
	}
	if err := fence(ctx); err != nil {
		return 0, err
	}
	set, err := s.sdk.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name: s.pool.Name, RunnerGroupID: int(s.pool.Binding.GroupID),
		Labels: []scaleset.Label{{Name: s.pool.Name, Type: "System"}}, RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
	})
	if err != nil {
		return 0, githubapp.RunnerSDKError(err)
	}
	if !s.matches(set, 0) {
		return 0, ErrConflict
	}
	return int64(set.ID), nil
}

// Remove deletes only the exact ledger-owned set and requires an empty
// provider-side registration/assignment view as well as a quiescent ledger.
// Treat a bare 404 as uncertainty about scope/visibility, not proof of deletion: see ErrSetGone.
func (s ScaleSet) Remove(ctx context.Context, fence func(context.Context) error) error {
	if fence == nil || s.pool.State != Paused || s.pool.Stored != s.pool.Acknowledged {
		return ErrBlocked
	}
	set, err := s.Read(ctx)
	if err != nil {
		return err
	}
	n := set.Statistics
	if n == nil || n.TotalAvailableJobs != 0 || n.TotalAcquiredJobs != 0 || n.TotalRegisteredRunners != 0 || n.TotalAssignedJobs != 0 || n.TotalRunningJobs != 0 || n.TotalBusyRunners != 0 || n.TotalIdleRunners != 0 {
		return ErrConflict
	}
	if err := fence(ctx); err != nil {
		return err
	}
	return githubapp.RunnerSDKError(s.sdk.DeleteRunnerScaleSet(ctx, set.ID))
}

// RemoveIdle is called from an IDLE ledger snapshot only. A stale snapshot
// cannot stop an actual job: GitHub's successful deregistration is required
// before the caller checkpoints removal. An API refusal leaves the VM alone.
func (s ScaleSet) RemoveIdle(ctx context.Context, v VM, fence func(context.Context) error) error {
	if s.sdk == nil || fence == nil || s.pool.State != Draining || !validSDKID(s.pool.ScaleSetID) || v.State != Idle || v.PoolID != s.pool.ID || v.Placement.ServiceID != s.pool.ServiceID || v.RunnerName == "" || !validSDKID(v.RunnerID) {
		return ErrConflict
	}
	ref, err := s.sdk.GetRunner(ctx, int(v.RunnerID))
	if err != nil {
		return githubapp.RunnerSDKError(err)
	}
	if ref == nil || int64(ref.ID) != v.RunnerID || ref.Name != v.RunnerName || int64(ref.RunnerScaleSetID) != s.pool.ScaleSetID {
		return ErrConflict
	}
	if err := fence(ctx); err != nil {
		return err
	}
	return githubapp.RunnerSDKError(s.sdk.RemoveRunner(ctx, v.RunnerID))
}

type sdkSession interface {
	GetMessage(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error)
	DeleteMessage(context.Context, int) error
	AcquireJobs(context.Context, []int64) ([]int64, error)
}

type ScaleSession struct {
	sdk     sdkSession
	set     int64
	opening *scaleset.RunnerScaleSetStatistic
	fence   func(context.Context) error
	clock   jobClockLookup
	until   time.Time // Admission.OpenUntil

	// ReceiveTimeout bounds only the wait for a message, not processing or ACK.
	ReceiveTimeout time.Duration
}

func OpenScaleSession(ctx context.Context, sdk *scaleset.Client, set int64, owner string, until time.Time, fence func(context.Context) error) (*ScaleSession, func(context.Context) error, error) {
	if sdk == nil || fence == nil || !validSDKID(set) || owner == "" {
		return nil, nil, ErrBlocked
	}
	s, err := sdk.MessageSessionClient(ctx, int(set), owner)
	if err != nil {
		return nil, nil, githubapp.RunnerSDKError(err)
	}
	closeSession := func(ctx context.Context) error { return githubapp.RunnerSDKError(s.Close(ctx)) }
	verified, err := verifiedScaleSession(s, s.Session(), set, until, fence)
	return verified, closeSession, err
}

func verifiedScaleSession(s sdkSession, session scaleset.RunnerScaleSetSession, set int64, until time.Time, fence func(context.Context) error) (*ScaleSession, error) {
	if session.SessionID == uuid.Nil || session.RunnerScaleSet == nil || int64(session.RunnerScaleSet.ID) != set || session.MessageQueueAccessToken == "" || session.MessageQueueURL == "" {
		return nil, ErrConflict
	}
	opening := session.Statistics // what the SDK's own listener starts from; the copy inside the set only when it is missing
	if opening == nil {
		opening = session.RunnerScaleSet.Statistics
	}
	// Deliberately no production jobClockLookup: the approved runner App has
	// no Actions job evidence access and its SDK exposes assignment, not start.
	return &ScaleSession{sdk: s, set: set, opening: opening, fence: fence, until: until}, nil
}

func (s *ScaleSession) observeOpening(p *Pool) error {
	if s.set != p.ScaleSetID {
		return ErrConflict
	}
	if n := s.opening; n != nil {
		if !validDemand(n.TotalAssignedJobs, n.TotalRunningJobs) {
			return ErrInvalid
		}
		p.Assigned, p.Running = n.TotalAssignedJobs, n.TotalRunningJobs
	}
	return nil
}

func (s *ScaleSession) Poll(ctx context.Context, set, cursor int64, capacity int) (Message, error) {
	if set != s.set || !validSDKID(set) || cursor < 0 || int64(int(cursor)) != cursor || capacity < 0 || capacity > 1000 {
		return Message{}, ErrConflict
	}
	if err := s.fence(ctx); err != nil {
		return Message{}, err
	}
	if !time.Now().Before(s.until) {
		capacity = 0
	}
	receive := ctx
	if s.ReceiveTimeout > 0 {
		var cancel context.CancelFunc
		receive, cancel = context.WithTimeout(ctx, s.ReceiveTimeout)
		defer cancel()
	}
	m, err := s.sdk.GetMessage(receive, int(cursor), capacity)
	if err != nil {
		if ctx.Err() == nil && receive.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) {
			return Message{}, ErrNoMessage
		}
		return Message{}, githubapp.RunnerSDKError(err)
	}
	if m == nil {
		return Message{}, ErrNoMessage
	}
	out, err := scaleMessage(set, cursor, m)
	if err != nil {
		return Message{}, err
	}
	// A clock outage must not block cleanup or acknowledgements. The fetch is
	// outside SQL and cannot affect lifecycle. Limit one terminal read per
	// authenticated job delivery, with an independent short total deadline.
	if s.clock != nil && len(out.endClocks) > 0 {
		clockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		seen := make(map[JobClockRequest]bool, len(out.endClocks))
		for i := range out.endClocks {
			d := &out.endClocks[i]
			if clockCtx.Err() != nil {
				break
			}
			if billableClockResult(d.result) && d.request.Org != "" && clockLabel.MatchString(d.request.Repository) {
				if seen[d.request] {
					continue
				}
				seen[d.request] = true
				if proof, err := s.clock.TerminalJobClock(clockCtx, d.request); err == nil {
					d.proof = proof
				}
			}
		}
	}
	if capacity > 0 && len(m.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(m.JobAvailableMessages))
		seen := make(map[int64]bool, len(m.JobAvailableMessages))
		for _, event := range m.JobAvailableMessages {
			if event == nil || event.RunnerRequestID <= 0 {
				return Message{}, ErrInvalid
			}
			if !seen[event.RunnerRequestID] {
				seen[event.RunnerRequestID] = true
				ids = append(ids, event.RunnerRequestID)
			}
		}
		// Ignore event URLs: the SDK calls the current session's typed route.
		if err := s.fence(ctx); err != nil {
			return Message{}, err
		}
		// The site may have closed during the long poll or the fence.
		if !time.Now().Before(s.until) {
			return out, nil
		}
		if _, err := s.sdk.AcquireJobs(ctx, ids); err != nil {
			return Message{}, githubapp.RunnerSDKError(err)
		}
	}
	return out, nil
}

func (s *ScaleSession) Delete(ctx context.Context, set, id int64) error {
	if set != s.set || !validSDKID(id) {
		return ErrConflict
	}
	if err := s.fence(ctx); err != nil {
		return err
	}
	err := s.sdk.DeleteMessage(ctx, int(id))
	if errors.Is(err, scaleset.NotFoundError) {
		return nil // this authenticated queue no longer has the exact stored ID
	}
	return githubapp.RunnerSDKError(err)
}

func scaleMessage(set, cursor int64, m *scaleset.RunnerScaleSetMessage) (Message, error) {
	stats := m.Statistics
	if int64(m.MessageID) <= cursor || stats == nil || !validDemand(stats.TotalAssignedJobs, stats.TotalRunningJobs) {
		return Message{}, ErrInvalid
	}
	out := Message{ScaleSetID: set, ID: int64(m.MessageID), Assigned: stats.TotalAssignedJobs, Running: stats.TotalRunningJobs, RunnerIDs: map[string]int64{}}
	clockOf := func(b scaleset.JobMessageBase, runner int, name, result string) clockDelivery {
		return clockDelivery{request: JobClockRequest{Set: set, Delivery: out.ID, Runner: int64(runner), Run: b.WorkflowRunID, Request: b.RunnerRequestID,
			RunnerName: name, Org: b.OwnerName, Repository: b.RepositoryName, JobID: b.JobID}, result: result, queued: b.QueueTime}
	}
	identity := func(name string, id int, run int64, job string) bool {
		if name == "" || len(name) > 128 || id <= 0 || run <= 0 || job == "" || len(job) > 256 || out.RunnerIDs[name] != 0 && out.RunnerIDs[name] != int64(id) {
			return false
		}
		out.RunnerIDs[name] = int64(id)
		return true
	}
	for _, e := range m.JobStartedMessages {
		if e == nil || !identity(e.RunnerName, e.RunnerID, e.WorkflowRunID, e.JobID) {
			return Message{}, ErrInvalid
		}
		out.Started = append(out.Started, Event{RunnerName: e.RunnerName, RunID: e.WorkflowRunID, JobID: e.JobID, At: e.RunnerAssignTime})
		out.startClocks = append(out.startClocks, clockOf(e.JobMessageBase, e.RunnerID, e.RunnerName, ""))
	}
	for _, e := range m.JobCompletedMessages {
		if e == nil {
			return Message{}, ErrInvalid
		}
		if e.RunnerName == "" && e.RunnerID == 0 {
			continue // assignment canceled/requeued without a runner; statistics only
		}
		if !identity(e.RunnerName, e.RunnerID, e.WorkflowRunID, e.JobID) {
			return Message{}, ErrInvalid
		}
		out.Completed = append(out.Completed, Event{RunnerName: e.RunnerName, RunID: e.WorkflowRunID, JobID: e.JobID, At: e.FinishTime})
		out.endClocks = append(out.endClocks, clockOf(e.JobMessageBase, e.RunnerID, e.RunnerName, e.Result))
	}
	// Queue fields describe lifecycle; only an independently proved terminal
	// execution interval can be recorded for billing.
	return out, nil
}
