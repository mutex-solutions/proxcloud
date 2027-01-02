package project

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

const codingMetadata = "proxcloud-coding"

var (
	errCodingDeletePending = errors.New("coding sandbox deletion pending")
	errCodingStop          = errors.New("coding turn stopped before dispatch")
	errCodingExec          = errors.New("coding sandbox command failed")
	errCodingScheduled     = errors.New("deletion of the coding task's project is scheduled")
)

type codingRun struct {
	runner  *CodingRunner
	h       *Handler
	jobs    *durablejobs.Store
	job     *durablejobs.Job
	task    *coding.Task
	project *Project
	began   time.Time // of this start
}

func (r *codingRun) change(ctx context.Context, fn func(context.Context, *coding.Task) error) error {
	var saved *coding.Task
	err := r.jobs.Checkpoint(ctx, r.job, func(ctx context.Context) error {
		var err error
		saved, err = r.h.coding.store.Change(ctx, r.task.ProjectID, r.task.ID, func(ctx context.Context, t *coding.Task) error {
			if t.Turn != r.task.Turn {
				return errCodingTurnChanged
			}
			return fn(ctx, t)
		})
		return err
	})
	if err == nil {
		r.task = saved
	}
	return err
}

// access reads the project and the person anew, including for follow-up messages sent by another person.
func (r *codingRun) access(ctx context.Context) (*user.User, string, error) {
	p, err := r.h.svc.repo.FindByID(ctx, r.task.ProjectID)
	if err == nil && p != nil && p.Status == StatusScheduledForDeletion {
		if r.task.Unfinished() && !r.task.Dispatched && !r.task.StopAsked {
			err = errCodingScheduled // no agent starts now, but the deletion can be cancelled: RunOnce keeps the job
		} else {
			// The sandbox of a started agent does not wait for a cancel: its result is saved meanwhile, under the checks of
			// the status that a cancel brings back.
			p.Status = StatusAfterCancel(p.StatusBeforeDeletion)
		}
	}
	if err != nil || codingTornDown(p) {
		r.project = nil
		return nil, "", err
	}
	r.project = p
	if !r.h.offersCoding(p.ID) {
		return nil, "coding_disabled", nil
	}
	if !p.IsEnabled() {
		return nil, "suspended", nil
	}
	if err := r.h.sandboxBillingGate(ctx, p); err != nil {
		var forbidden sandboxForbidden
		if errors.As(err, &forbidden) {
			return nil, "suspended", nil
		}
		return nil, "", err
	}
	person, err := r.h.users.Live(ctx, r.task.StartedBy)
	if err != nil {
		return nil, "", err
	}
	if person == nil {
		return nil, "permission_lost", nil
	}
	allowed, err := r.h.policy.HasProjectPermission(ctx, person.Sub, p, rbac.ProjectCloudResourceManage)
	if err != nil {
		return nil, "", err
	}
	if !allowed {
		return nil, "permission_lost", nil
	}
	return person, "", nil
}

// current repeats the checks of a start with what holds now, since a start can take many minutes. When one fails it ends the
// turn and ok is false.
func (r *codingRun) current(ctx, setup context.Context) (source codingRepo, ok bool, err error) {
	_, reason, err := r.access(setup)
	if err != nil {
		return source, false, err
	}
	if r.project == nil {
		return source, false, r.jobs.Complete(ctx, r.job, nil)
	}
	if reason != "" {
		return source, false, r.finish(ctx, coding.Stopped, reason, nil)
	}
	if source, err = r.h.codingSource(setup, r.project.ID, r.task.RepositoryID); err != nil {
		return source, false, r.sourceError(ctx, err)
	}
	return source, true, nil
}

func (r *codingRun) step(ctx context.Context) error {
	person, reason, err := r.access(ctx)
	if err != nil {
		return err
	}
	if r.project == nil {
		return r.jobs.Complete(ctx, r.job, nil)
	}
	if !r.task.Unfinished() {
		return r.cleanup(ctx)
	}
	if reason != "" {
		return r.finish(ctx, coding.Stopped, reason, nil)
	}
	if !r.task.Dispatched {
		if r.task.StopAsked {
			return r.finish(ctx, coding.Stopped, "", nil)
		}
		return r.start(ctx, person)
	}
	es, err := r.h.esSvc.Get(ctx, r.task.ServiceID)
	if errors.Is(err, externalservice.ErrNotFound) || err == nil && !es.IsSandbox() {
		return r.ended(ctx)
	}
	if err != nil || r.h.sandboxFor == nil {
		return r.pollFailed(ctx)
	}
	if _, off := es.SandboxOffSince(); off {
		return r.ended(ctx)
	}
	ss, err := r.h.sandboxFor(es)
	if err != nil {
		return r.pollFailed(ctx)
	}
	return r.look(ctx, ss)
}

func (r *codingRun) start(ctx context.Context, person *user.User) error {
	r.began = time.Now()
	if r.task.SandboxID != "" {
		if err := r.jobs.Checkpoint(ctx, r.job, nil); err != nil {
			return err
		}
		if err := r.h.deleteCodingSandbox(ctx, r.project, r.task); err != nil {
			return r.retryStart(ctx, "sandbox_failed")
		}
		if err := r.change(ctx, func(_ context.Context, t *coding.Task) error { t.SandboxID = ""; return nil }); err != nil {
			return err
		}
	}
	if !r.runner.startSlot() {
		return r.jobs.Defer(ctx, r.job, codingLookInterval, "waiting_to_start")
	}
	defer r.runner.starting.Add(-1)
	if err := r.change(ctx, func(_ context.Context, t *coding.Task) error {
		if t.StopAsked {
			return errCodingStop
		}
		t.State = coding.Starting
		return nil
	}); errors.Is(err, errCodingStop) {
		return r.finish(ctx, coding.Stopped, "", nil)
	} else if err != nil {
		return err
	}

	prepare, cancelPrepare := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelPrepare()
	kind, key, err := r.h.coding.store.OpenKey(prepare, r.project.ID, r.task.KeyID)
	if errors.Is(err, coding.ErrNotFound) {
		return r.finish(ctx, coding.Failed, "key_gone", nil)
	}
	if err != nil {
		return r.retryStart(ctx, "sandbox_failed")
	}
	es, err := r.h.esSvc.Get(prepare, r.task.ServiceID)
	agent, known := coding.AgentByID(r.task.Agent)
	if !known || !r.project.HasService(r.task.ServiceID) || errors.Is(err, externalservice.ErrNotFound) {
		return r.finish(ctx, coding.Failed, "template_gone", nil)
	}
	if err != nil {
		return r.retryStart(ctx, "sandbox_failed")
	}
	if !codingLive(es) || !codingHasAgent(es, agent) || requireOffer(es, "sandbox") != nil {
		return r.finish(ctx, coding.Failed, "template_gone", nil)
	}
	if err := r.h.sandboxUsageGate(prepare, r.project, es); err != nil {
		return r.startError(ctx, err)
	}
	if r.h.sandboxFor == nil {
		return r.retryStart(ctx, "sandbox_failed")
	}
	ss, err := r.h.sandboxFor(es)
	if err != nil {
		return r.retryStart(ctx, "sandbox_failed")
	}
	c, err := r.h.callerOn(prepare, person, r.project, es, ss)
	if err != nil {
		return r.retryStart(ctx, "sandbox_failed")
	}
	cfg := ss.Config()
	if _, ok := cfg.Templates[agent.Template]; !ok {
		return r.finish(ctx, coding.Failed, "template_gone", nil)
	}
	minutes := min(r.task.Minutes, (cfg.Limits.MaxTimeoutSeconds-300)/60)
	if minutes < 1 {
		return r.finish(ctx, coding.Failed, "sandbox_failed", nil)
	}

	source, err := r.h.codingSource(prepare, r.project.ID, r.task.RepositoryID)
	if err != nil {
		return r.sourceError(ctx, err)
	}
	access, err := source.client.Open(prepare, source.installation, source.repo)
	if err != nil {
		return r.sourceError(ctx, err)
	}
	base := r.task.Base
	if base == "" {
		base, err = access.BranchHead(prepare, r.task.Branch)
		if err != nil {
			return r.sourceError(ctx, err)
		}
		if err := r.change(prepare, func(_ context.Context, t *coding.Task) error {
			t.Base = base
			return nil
		}); err != nil {
			return err
		}
	}
	prompt, err := r.prompt(prepare)
	if err != nil {
		return r.retryStart(ctx, "sandbox_failed")
	}
	argv, stdin, err := (coding.Start{Agent: r.task.Agent, KeyKind: kind, Model: r.task.Model, Minutes: minutes}).Command(key, prompt)
	if err != nil {
		return r.finish(ctx, coding.Failed, "key_gone", nil)
	}
	cancelPrepare()

	// A single create gets the provider's startup budget, regardless of the retry window.
	startup, cancelStartup := context.WithTimeout(ctx, cfg.Startup.Duration()+time.Minute)
	defer cancelStartup()
	quota := es.SandboxProjectQuota(r.project.Quota)
	public := false
	spec := sandbox.Spec{
		ProjectID: r.project.ID, Name: "coding-" + r.task.ID[:min(len(r.task.ID), 8)], Template: agent.Template,
		CPU: min(codingCPU, cfg.Limits.MaxCPU), MemoryGiB: min(codingMemoryGiB, cfg.Limits.MaxMemoryGiB),
		TimeoutSeconds: minutes*60 + 300, AllowPublicTraffic: &public, Quota: &quota,
		Metadata: map[string]string{codingMetadata: codingSandboxMarker(r.task)},
		BeforeCreate: func(id string) error {
			return r.change(startup, func(_ context.Context, t *coding.Task) error {
				if t.StopAsked {
					return errCodingStop
				}
				t.SandboxID, t.RunMinutes, t.Base = id, minutes, base
				return nil
			})
		},
	}
	if err := spec.Validate(cfg); err != nil {
		return r.finish(ctx, coding.Failed, "sandbox_failed", nil)
	}
	row, err := r.h.createSandboxResource(startup, r.project, es, ss, &spec)
	if err != nil {
		return r.startError(ctx, err)
	}
	if err := r.jobs.Checkpoint(ctx, r.job, nil); err != nil {
		return err
	}
	if err := r.h.waitRuntimeCreateReady(startup, c, row, &spec); err != nil {
		if ctx.Err() == nil && r.jobs.Checkpoint(ctx, r.job, nil) == nil {
			r.h.cleanupFailedStartup(ctx, c, row)
		}
		return r.startError(ctx, err)
	}
	cancelStartup()

	// The sandbox runtime clock is already ticking. Leave part of its 300-second margin for saving.
	setup, cancelSetup := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelSetup()
	install, script := coding.Install()
	if err := r.setupExec(setup, ss, install, script); err != nil {
		return r.startError(ctx, err)
	}
	// The wait for the sandbox can outlive the grant. Fetch only with what the project may read now.
	source, ok, err := r.current(ctx, setup)
	if err != nil || !ok {
		return err
	}
	access, err = source.client.Open(setup, source.installation, source.repo)
	if err != nil {
		return r.sourceError(ctx, err)
	}
	if err := access.WithGitRead(setup, func(ctx context.Context, token string) error {
		clone, input := coding.Clone(source.repo.FullName, base, token)
		return r.setupExec(ctx, ss, clone, input)
	}); err != nil {
		return r.sourceError(ctx, err)
	}
	if change := r.task.Change; change != nil {
		packed, err := r.h.coding.store.Text(setup, r.project.ID, r.task.ID, change.Turn, coding.TextPatch)
		if err != nil {
			return r.retryStart(ctx, "sandbox_failed")
		}
		raw, err := coding.Unpack(packed)
		if err != nil {
			return r.finish(ctx, coding.Failed, "patch_conflict", nil)
		}
		apply, input, err := coding.ApplyPatch(raw)
		if err != nil {
			return r.finish(ctx, coding.Failed, "patch_conflict", nil)
		}
		if err := r.setupExec(setup, ss, apply, input); errors.Is(err, errCodingExec) {
			return r.finish(ctx, coding.Failed, "patch_conflict", nil)
		} else if err != nil {
			return r.startError(ctx, err)
		}
	}
	// Setup may have taken minutes. Don't send the key on the strength of an old permission check.
	if _, ok, err := r.current(ctx, setup); err != nil || !ok {
		return err
	}
	if _, err := r.h.coding.store.KeyKind(setup, r.project.ID, r.task.KeyID); errors.Is(err, coding.ErrNotFound) {
		return r.finish(ctx, coding.Failed, "key_gone", nil)
	} else if err != nil {
		return err
	}
	// The project's row decides between this start and a deletion that is being scheduled, as at the admission of a turn.
	if err := r.h.codingLocked(setup, r.project.ID, func(ctx context.Context, p *Project) error {
		if p.Status == StatusScheduledForDeletion {
			return errCodingScheduled
		}
		if err := refuseNewUsage(p); err != nil {
			return err // the next step ends the turn
		}
		return r.change(ctx, func(_ context.Context, t *coding.Task) error {
			if t.StopAsked {
				return errCodingStop
			}
			deadline := time.Now().UTC().Add(time.Duration(t.TurnMinutes()) * time.Minute)
			t.State, t.Dispatched, t.Deadline = coding.Working, true, &deadline
			return nil
		})
	}); errors.Is(err, errCodingStop) {
		return r.finish(ctx, coding.Stopped, "", nil)
	} else if err != nil {
		return err
	}
	// An uncertain start is followed only by a look, never by another start.
	_, _ = r.exec(ctx, ss, argv, stdin, codingLookInterval)
	return r.jobs.Defer(ctx, r.job, codingLookInterval, "working")
}

func (r *codingRun) prompt(ctx context.Context) (string, error) {
	store, t := r.h.coding.store, r.task
	if t.Turn == 1 {
		text, err := store.Text(ctx, t.ProjectID, t.ID, t.Turn, coding.TextMessage)
		return string(text), err
	}
	messages, err := store.Messages(ctx, t.ProjectID, t.ID)
	if err != nil {
		return "", err
	}
	var first, last, summary string
	var earlier []string
	for _, msg := range messages {
		switch {
		case msg.From == "agent":
			summary = msg.Text
		case msg.Turn == 1:
			first = msg.Text
		case msg.Turn == t.Turn:
			last = msg.Text
		default:
			earlier = append(earlier, msg.Text)
		}
	}
	return coding.Prompt(first, earlier, summary, last), nil
}

func (r *codingRun) sourceError(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, githubapp.ErrBranchGone):
		return r.finish(ctx, coding.Failed, "branch_gone", nil)
	case errors.Is(err, errCodingNoGrant), errors.Is(err, githubapp.ErrRepository), errors.Is(err, githubapp.ErrInstallation), errors.Is(err, githubapp.ErrConfig):
		// A project whose deletion was scheduled since the last look shows no connection either, but that can be cancelled.
		if _, _, err := r.access(ctx); err != nil {
			return err
		}
		if r.project == nil {
			return r.jobs.Complete(ctx, r.job, nil)
		}
		return r.finish(ctx, coding.Failed, "repository_gone", nil)
	default:
		return r.startError(ctx, err)
	}
}

func (r *codingRun) startError(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, durablejobs.ErrLeaseLost) {
		return err
	}
	if errors.Is(err, errCodingStop) {
		return r.finish(ctx, coding.Stopped, "", nil)
	}
	var forbidden sandboxForbidden
	if errors.As(err, &forbidden) {
		return r.finish(ctx, coding.Stopped, "suspended", nil)
	}
	if status, _, _ := sandboxHTTPError(err); status == http.StatusTooManyRequests {
		return r.finish(ctx, coding.Failed, "quota", nil)
	}
	if errors.Is(err, sandbox.ErrNoCapacity) {
		return r.finish(ctx, coding.Failed, "no_room", nil)
	}
	return r.retryStart(ctx, "sandbox_failed")
}

// retryStart tries again for five minutes of starts. The time a turn waits for a worker does not count.
func (r *codingRun) retryStart(ctx context.Context, reason string) error {
	spent := r.task.StartSeconds + int((time.Since(r.began) + codingLookInterval).Seconds())
	if spent > 5*60 {
		return r.finish(ctx, coding.Failed, reason, nil)
	}
	if err := r.change(ctx, func(_ context.Context, t *coding.Task) error { t.StartSeconds = spent; return nil }); err != nil {
		return err
	}
	return r.jobs.Defer(ctx, r.job, codingLookInterval, reason)
}

func (r *codingRun) exec(ctx context.Context, ss *sandbox.Service, argv []string, stdin []byte, timeout time.Duration) (*kamajik8s.ExecResult, error) {
	if err := r.jobs.Checkpoint(ctx, r.job, nil); err != nil {
		return nil, err
	}
	return ss.Exec(ctx, r.task.ProjectID, r.task.SandboxID, argv, stdin, timeout)
}

func (r *codingRun) setupExec(ctx context.Context, ss *sandbox.Service, argv []string, stdin []byte) error {
	res, err := r.exec(ctx, ss, argv, stdin, 90*time.Second)
	if err == nil && (res == nil || res.ExitCode != 0) {
		return errCodingExec
	}
	return err
}

func (r *codingRun) ended(ctx context.Context) error {
	if r.task.StopAsked {
		return r.finish(ctx, coding.Stopped, "", nil)
	}
	return r.finish(ctx, coding.Failed, "sandbox_ended", nil)
}

func (r *codingRun) pollFailed(ctx context.Context) error {
	if r.task.PollFailedAt == nil {
		if err := r.change(ctx, func(_ context.Context, t *coding.Task) error {
			now := time.Now().UTC()
			t.PollFailedAt = &now
			return nil
		}); err != nil {
			return err
		}
	}
	if time.Since(*r.task.PollFailedAt) >= 10*time.Minute {
		return r.finish(ctx, coding.Failed, "sandbox_failed", nil)
	}
	return r.jobs.Defer(ctx, r.job, codingLookInterval, "poll_unavailable")
}

func (r *codingRun) look(ctx context.Context, ss *sandbox.Service) error {
	res, err := r.exec(ctx, ss, coding.Poll(), nil, 5*time.Second)
	if errors.Is(err, sandbox.ErrNotFound) {
		return r.ended(ctx)
	}
	status, exitCode := codingPollResult(res, err)
	deadline := r.task.Deadline
	expired := deadline != nil && !time.Now().Before(*deadline)
	if r.task.State != coding.Saving {
		switch {
		case !r.task.StopAsked && status == "none" && deadline != nil && time.Since(deadline.Add(-time.Duration(r.task.TurnMinutes())*time.Minute)) >= time.Minute:
			return r.finish(ctx, coding.Failed, "start_lost", nil)
		case r.task.StopAsked || expired || status == "exit":
			if err := r.change(ctx, func(_ context.Context, t *coding.Task) error {
				t.State, t.PollFailedAt = coding.Saving, nil
				if expired && status != "exit" || status == "exit" && (exitCode == 124 || exitCode == 137 && expired) {
					t.Reason = "time_limit"
				}
				return nil
			}); err != nil {
				return err
			}
		case status == "":
			return r.pollFailed(ctx)
		default:
			if r.task.PollFailedAt != nil {
				if err := r.change(ctx, func(_ context.Context, t *coding.Task) error { t.PollFailedAt = nil; return nil }); err != nil {
					return err
				}
			}
			return r.jobs.Defer(ctx, r.job, codingLookInterval, "working")
		}
	}
	if status != "exit" {
		if !r.task.StopAsked && r.task.Reason != "time_limit" {
			return r.pollFailed(ctx)
		}
		remaining := 45*time.Second - time.Since(r.task.UpdatedAt)
		if remaining > 0 {
			if _, err := r.exec(ctx, ss, coding.Stop(), nil, min(remaining, 5*time.Second)); errors.Is(err, sandbox.ErrNotFound) {
				return r.ended(ctx)
			}
			return r.jobs.Defer(ctx, r.job, min(remaining, codingLookInterval), "stopping")
		}
	}
	return r.save(ctx, ss, exitCode)
}

func codingPollResult(res *kamajik8s.ExecResult, err error) (string, int) {
	if err != nil || res == nil || res.ExitCode != 0 || res.Truncated {
		return "", -1
	}
	status := strings.TrimSuffix(res.Stdout, "\n")
	if status == "running" || status == "none" {
		return status, -1
	}
	if code, ok := strings.CutPrefix(status, "exit "); ok {
		if n, err := strconv.Atoi(code); err == nil && n >= 0 && n <= 255 {
			return "exit", n
		}
	}
	return "", -1
}

func (r *codingRun) save(ctx context.Context, ss *sandbox.Service, exitCode int) error {
	_, key, err := r.h.coding.store.OpenKey(ctx, r.task.ProjectID, r.task.KeyID)
	if errors.Is(err, coding.ErrNotFound) {
		// Without the key we cannot scrub any of this turn's output.
		return r.finish(ctx, coding.Failed, "key_gone", nil)
	}
	if err != nil {
		return err
	}
	diff, err := r.exec(ctx, ss, coding.Diff(r.task.Base), nil, 30*time.Second)
	if errors.Is(err, sandbox.ErrNotFound) {
		return r.ended(ctx)
	}
	if err != nil || diff == nil {
		return r.pollFailed(ctx)
	}
	packed, change, refusal := codingChange(r.task, diff, key)
	events, err := r.exec(ctx, ss, coding.Events(), nil, 5*time.Second)
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return r.pollFailed(ctx)
	}
	var result coding.Result
	if events != nil && events.ExitCode == 0 && !events.Truncated {
		result = coding.ReadEvents(r.task.Agent, []byte(events.Stdout), key)
	}
	stderr, err := r.exec(ctx, ss, coding.Errors(), nil, 5*time.Second)
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return r.pollFailed(ctx)
	}
	var tail string
	if stderr != nil && stderr.ExitCode == 0 {
		tail = coding.Redact(stderr.Stdout, key)
		tail = strings.ToValidUTF8(tail[max(0, len(tail)-(2<<10)):], "")
	}
	state, reason := coding.Failed, "agent_failed"
	switch {
	case refusal != "":
		reason = refusal
	case r.task.Reason == "time_limit":
		reason = "time_limit"
	case exitCode == 0 && result.Done:
		state, reason = coding.Ready, ""
	}
	return r.finish(ctx, state, reason, func(ctx context.Context, t *coding.Task) error {
		store := r.h.coding.store
		if change != nil {
			if err := store.PutText(ctx, t.ProjectID, t.ID, t.Turn, coding.TextPatch, packed); err != nil {
				return err
			}
			// The kept title and dates are of the old change.
			t.Change, t.DraftTitle, t.DraftAt, t.CommitAt = change, "", time.Time{}, time.Time{}
		}
		for _, text := range []struct{ kind, value string }{{coding.TextAnswer, result.Text}, {coding.TextError, tail}} {
			if text.value != "" {
				if err := store.PutText(ctx, t.ProjectID, t.ID, t.Turn, text.kind, []byte(text.value)); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func codingChange(t *coding.Task, res *kamajik8s.ExecResult, key string) ([]byte, *coding.ChangeInfo, string) {
	if res.ExitCode == 3 || res.Truncated || len(res.Stdout) > base64.StdEncoding.EncodedLen(coding.MaxPacked) {
		return nil, nil, coding.CodeTooLarge
	}
	if res.ExitCode != 0 {
		return nil, nil, coding.CodeFormat
	}
	packed, err := base64.StdEncoding.Strict().DecodeString(res.Stdout)
	if err != nil {
		return nil, nil, coding.CodeFormat
	}
	raw, err := coding.Unpack(packed)
	if err != nil {
		return nil, nil, codingPatchCode(err)
	}
	patch, err := coding.ParsePatch(raw)
	if err != nil {
		return nil, nil, codingPatchCode(err)
	}
	if coding.Contains(raw, key) {
		return nil, nil, "secret"
	}
	// Store only the checked patch, not untrusted gzip headers or member boundaries.
	packed, err = coding.Pack(raw)
	if err != nil {
		return nil, nil, coding.CodeFormat
	}
	if len(packed) > coding.MaxPacked {
		return nil, nil, coding.CodeTooLarge
	}
	files := patch.Files()
	info := &coding.ChangeInfo{Turn: t.Turn, Digest: coding.Digest(t.RepositoryID, t.ID, t.Turn, t.Base, raw), Files: len(files)}
	for _, f := range files {
		info.Added += f.Added
		info.Deleted += f.Deleted
	}
	return packed, info, ""
}

func codingPatchCode(err error) string {
	var bad *coding.PatchError
	if errors.As(err, &bad) {
		return bad.Code
	}
	return coding.CodeFormat
}

func (r *codingRun) finish(ctx context.Context, state, reason string, save func(context.Context, *coding.Task) error) error {
	if err := r.change(ctx, func(ctx context.Context, t *coding.Task) error {
		if t.StopAsked && state != coding.Stopped {
			state = coding.Stopped
			if reason == "agent_failed" || reason == "time_limit" {
				reason = ""
			}
		}
		t.State, t.Reason, t.PollFailedAt = state, reason, nil
		if save != nil {
			return save(ctx, t)
		}
		return nil
	}); err != nil {
		return err
	}
	return r.cleanup(ctx)
}

func (r *codingRun) cleanup(ctx context.Context) error {
	if r.task.SandboxID == "" {
		return r.jobs.Complete(ctx, r.job, nil)
	}
	if err := r.jobs.Checkpoint(ctx, r.job, nil); err != nil {
		return err
	}
	if err := r.h.deleteCodingSandbox(ctx, r.project, r.task); err != nil {
		return r.jobs.Defer(ctx, r.job, codingLookInterval, "cleanup_pending")
	}
	return r.jobs.Complete(ctx, r.job, func(ctx context.Context) error {
		_, err := r.h.coding.store.Change(ctx, r.task.ProjectID, r.task.ID, func(_ context.Context, t *coding.Task) error {
			if t.Turn != r.task.Turn || t.SandboxID != r.task.SandboxID {
				return errCodingTurnChanged
			}
			t.SandboxID = ""
			return nil
		})
		return err
	})
}

func codingSandboxMarker(t *coding.Task) string { return t.ID + "-" + strconv.Itoa(t.Turn) }

func codingSandboxMatches(data map[string]any, task *coding.Task) bool {
	want := codingSandboxMarker(task)
	switch metadata := data["metadata"].(type) {
	case map[string]string:
		return metadata[codingMetadata] == want
	case map[string]any:
		return metadata[codingMetadata] == want
	default:
		return false
	}
}

// Only the ID allocated and checkpointed before creation is ours. A customer can supply identical metadata.
func (h *Handler) deleteCodingSandbox(ctx context.Context, p *Project, t *coding.Task) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	es, err := h.esSvc.Get(ctx, t.ServiceID)
	if err != nil {
		return err
	}
	if !es.IsSandbox() || h.sandboxFor == nil {
		return errCodingDeletePending
	}
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, t.SandboxID)
	if err != nil {
		return err
	}
	if row != nil && (row.ProjectID != p.ID || row.Type != cloud.TypeSandbox || !codingSandboxMatches(row.Data, t)) {
		return nil // never end a foreign billing row or sandbox
	}
	if since, off := es.SandboxOffSince(); off {
		if row != nil {
			_, err = sandbox.EndRowsOff(ctx, h.cloud, []cloud.CloudResource{*row}, since, time.Now().UTC())
		}
		return err
	}
	ss, err := h.sandboxFor(es)
	if err != nil {
		return err
	}
	live, err := ss.GetSandbox(ctx, p.ID, t.SandboxID)
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	if err == nil && !codingSandboxMatches(live, t) {
		return nil
	}
	if row != nil {
		err = h.sandboxDelete(ctx, es, p, row)
	} else if live != nil {
		// A process died after cluster create but before inserting the billing row.
		err = ss.DeleteSandbox(ctx, p.ID, t.SandboxID)
	}
	if err != nil && !errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	if exists, err := ss.Exists(ctx, p.ID, t.SandboxID); err != nil {
		return err
	} else if exists {
		return errCodingDeletePending
	}
	return nil
}
