package project

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/coding"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type CodingChangeDetail struct {
	Turn       int              `json:"turn"`
	Digest     string           `json:"digest"`
	Base       string           `json:"base"`
	Patch      string           `json:"patch"`
	Files      []coding.File    `json:"files"`
	Warnings   []coding.Warning `json:"warnings"`
	CanPublish bool             `json:"canPublish"`
	Why        string           `json:"why"`
}

// Review and publication read the same sealed text, including when a failed turn kept an earlier change.
// Never return a parser error: even a file name is private.
func (h *Handler) codingPatch(ctx context.Context, t *coding.Task) (*coding.Patch, []byte, error) {
	if t.Change == nil {
		return nil, nil, httpx.NotFound("This task has no saved change yet")
	}
	raw, err := h.coding.store.Text(ctx, t.ProjectID, t.ID, t.Change.Turn, coding.TextPatch)
	if err == nil && bytes.HasPrefix(raw, []byte{0x1f, 0x8b}) {
		raw, err = coding.Unpack(raw)
	}
	invalid := httpx.NewError(500, 500, "The saved change could not be verified")
	if err != nil || coding.Digest(t.RepositoryID, t.ID, t.Change.Turn, t.Base, raw) != t.Change.Digest {
		return nil, nil, invalid
	}
	patch, err := coding.ParsePatch(raw)
	if err != nil {
		return nil, nil, invalid
	}
	return patch, raw, nil
}

func codingPublishBlock(p *Project, t *coding.Task, patch *coding.Patch) (string, error) {
	switch {
	case t.State == coding.Published || t.Pull != nil:
		return "published", conflict("This task is already published")
	case t.State != coding.Ready && t.State != coding.Failed && t.State != coding.Stopped:
		return "running", conflict("Wait for the turn to finish before publishing")
	case !p.IsEnabled():
		return "suspended", conflict("This project is suspended")
	case len(patch.Files()) == 0:
		return "empty", conflict("There are no changes to publish")
	case len(patch.Paths(".github/workflows")) != 0:
		return "workflow", conflict("The portal cannot publish workflow files. Download the patch instead")
	}
	return "", nil
}

func (h *Handler) codingTaskChange(w http.ResponseWriter, r *http.Request, _ *user.User, p *Project) error {
	t, err := h.coding.store.Task(r.Context(), p.ID, chi.URLParam(r, "task"))
	if err != nil {
		return codingTaskErr(err)
	}
	patch, raw, err := h.codingPatch(r.Context(), t)
	if err != nil {
		return err
	}
	why, _ := codingPublishBlock(p, t, patch)
	warnings := patch.Warnings()
	if warnings == nil {
		warnings = []coding.Warning{}
	}
	httpx.OK(w, CodingChangeDetail{t.Change.Turn, t.Change.Digest, t.Base, string(raw), patch.Files(), warnings, why == "", why})
	return nil
}

type CodingDraftRequest struct {
	Digest string `json:"digest"`
	Title  string `json:"title"`
}

func (h *Handler) codingTaskDraft(w http.ResponseWriter, r *http.Request, u *user.User, p *Project) error {
	var in CodingDraftRequest
	if err := codingDecode(w, r, &in); err != nil {
		return err
	}
	if strings.TrimSpace(in.Title) == "" || utf8.RuneCountInString(in.Title) > 200 || strings.ContainsFunc(in.Title, unicode.IsControl) || strings.ContainsAny(in.Title, "\u2028\u2029") {
		return httpx.BadRequest("title: one line of 1 to 200 characters, without control characters")
	}
	// Bound both the reconstructed files and sessions borrowed from the shared lock pool, including waiters.
	select {
	case h.coding.drafts <- struct{}{}:
		defer func() { <-h.coding.drafts }()
	default:
		return httpx.NewError(503, 503, "Other drafts are being published. Retry in a moment").WithRetryAfter(5)
	}
	id := chi.URLParam(r, "task")
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	defer cancel()
	var task *coding.Task
	locked := false
	err := h.cloud.DB().WithAdvisoryLockWait(ctx, "coding-draft:"+p.ID+":"+id, false, 5*time.Second, func(ctx context.Context) error {
		locked = true
		var err error
		task, err = h.publishCodingTask(ctx, u, p, id, in)
		return err
	})
	if !locked && errors.Is(err, context.DeadlineExceeded) {
		return codingTaskErr(coding.ErrPublishing)
	}
	if err != nil {
		return codingTaskErr(err)
	}
	return h.answerCodingTask(ctx, w, task)
}

var errChangeRead = conflict("The change is not the one you read. Reload it and review it again")

func (h *Handler) publishCodingTask(ctx context.Context, u *user.User, p *Project, id string, in CodingDraftRequest) (*coding.Task, error) {
	store := h.coding.store
	t, err := store.Task(ctx, p.ID, id)
	if err != nil {
		return nil, err
	}
	if t.Change == nil || in.Digest != t.Change.Digest || t.DraftDigest != "" && t.DraftDigest != in.Digest {
		return nil, errChangeRead
	}
	// Also of an intent that was released: GitHub can have its branch, which only the same commit finds again.
	if t.DraftTitle != "" && t.DraftTitle != in.Title {
		return nil, conflict("Retry the draft with the saved title: " + t.DraftTitle).WithDetails(map[string]string{"title": t.DraftTitle})
	}
	if p.IsEnabled() && t.State == coding.Published && t.Pull != nil && t.DraftDigest == in.Digest {
		return t, nil // the first answer was lost
	}
	patch, _, err := h.codingPatch(ctx, t)
	if err != nil {
		return nil, err
	}
	if _, err := codingPublishBlock(p, t, patch); err != nil {
		return nil, err
	}
	console, err := url.Parse(h.codingLinks.redirect)
	if err != nil || console.Hostname() == "" {
		return nil, httpx.NewError(503, 503, "Ask the operator to configure the console address")
	}
	now := time.Now().UTC().Truncate(time.Second)
	at := cmp.Or(t.CommitAt, t.DraftAt, now) // Older intents used DraftAt for both dates.
	// Check both grants before GitHub I/O and again under the project and registration
	// locks just before creating the ref. Immutable object preparation needs no intent.
	var source codingRepo
	authorize := func(claim bool) error {
		var current codingRepo
		err := h.cloud.DB().WithTx(ctx, func(ctx context.Context) error {
			var err error
			current, err = h.codingSource(ctx, p.ID, t.RepositoryID)
			if errors.Is(err, errCodingNoGrant) {
				return nil // commit any removal of a revoked grant
			}
			if err != nil {
				return err
			}
			p, err = h.svc.GetProjectByID(ctx, p.ID)
			if err != nil {
				return err
			}
			if err := h.codingDraftAllowed(ctx, u.Sub, p); err != nil || !claim {
				return err
			}
			if current.stamp != source.stamp {
				return conflict("The repository connection changed. Retry the draft")
			}
			if t.Publishing() {
				return nil
			}
			t, err = store.Change(ctx, p.ID, id, func(_ context.Context, row *coding.Task) error {
				if row.Turn != t.Turn || row.State != t.State || row.Change == nil || row.Change.Digest != in.Digest {
					return errChangeRead
				}
				row.DraftDigest, row.DraftTitle = in.Digest, in.Title
				row.DraftAt, row.CommitAt = now, at
				return nil
			})
			return err
		})
		if err != nil {
			return err
		}
		if current.client == nil {
			return h.codingDraftFailure(ctx, t, errCodingNoGrant)
		}
		source = current
		return nil
	}
	if err := authorize(false); err != nil {
		return nil, err
	}
	var claimErr error
	d := githubapp.Draft{Branch: "proxcloud/" + id, BaseBranch: t.Branch, BaseSHA: t.Base,
		AuthorName: "ProxCloud", AuthorEmail: "coding-tasks@" + console.Hostname(), At: at,
		Title: in.Title, Message: in.Title,
		BeforeRef: func() error { claimErr = authorize(true); return claimErr },
		Body:      fmt.Sprintf("Made with %s in ProxCloud coding task `%s`. Reviewed by the person who submitted this change.", t.Agent, id)}
	for _, f := range patch.Files() {
		d.Files = append(d.Files, githubapp.DraftFile{Path: f.Path, OldMode: f.OldMode, OldID: f.OldID, NewMode: f.NewMode, NewID: f.NewID,
			Apply: func(old []byte) ([]byte, error) { return patch.Apply(f.Path, old) }})
	}

	pull, err := source.client.OpenDraft(ctx, source.installation, source.repo, source.linkerID, d)
	if claimErr != nil {
		return nil, claimErr
	}
	if err != nil {
		return nil, h.codingDraftFailure(ctx, t, err)
	}
	// The audit row and the result commit together. On rollback the same draft finds its own branch and pull.
	return store.Change(ctx, p.ID, id, func(ctx context.Context, row *coding.Task) error {
		row.State = coding.Published
		row.Pull = &coding.PullInfo{Number: pull.Number, Branch: pull.Branch, URL: pull.URL, Commit: pull.Commit, BaseMoved: pull.BaseMoved}
		ev := newProjectEvent(u, p, "CODING_DRAFT_CREATE")
		ev.ResourceMetadata = map[string]any{"taskId": id, "repositoryId": t.RepositoryID, "number": pull.Number, "digest": t.DraftDigest}
		return h.audit.Log(ctx, ev)
	})
}

func (h *Handler) codingDraftAllowed(ctx context.Context, sub string, p *Project) error {
	live, err := h.users.Live(ctx, sub)
	if err != nil {
		return httpx.AccessUnchecked(err)
	}
	if live == nil {
		return user.ErrDeleted
	}
	if err := h.policy.RequireProjectPermission(ctx, sub, p, rbac.ProjectCloudResourceManage); err != nil {
		return err
	}
	return refuseNewUsage(p)
}

// codingDraftFailure releases the task when a refusal comes long after the intent. Title and commit date stay with the change, unless
// GitHub said that there is no branch: the refusal alone says nothing about an earlier write whose answer was lost.
func (h *Handler) codingDraftFailure(ctx context.Context, t *coding.Task, cause error) error {
	answer, refused := codingDraftError(cause, t.ID)
	if !refused || !t.Publishing() || time.Since(t.DraftAt) <= 15*time.Minute {
		return answer
	}
	_, err := h.coding.store.Change(ctx, t.ProjectID, t.ID, func(_ context.Context, row *coding.Task) error {
		row.CommitAt = cmp.Or(row.CommitAt, row.DraftAt)
		row.DraftDigest, row.DraftAt = "", time.Time{}
		if errors.Is(cause, githubapp.ErrNoBranchMade) {
			row.DraftTitle, row.CommitAt = "", time.Time{}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return answer
}

// A taken branch or an uncertain result must never release the intent, even after a long wait.
func codingDraftError(err error, taskID string) (answer error, refused bool) {
	var status *githubapp.StatusError
	switch {
	case errors.As(err, &status) && (status.RetryAfter > 0 || status.Status == 429):
		seconds := int((status.RetryAfter + time.Second - 1) / time.Second)
		if seconds == 0 {
			seconds = 60
		}
		return httpx.NewError(503, 503, "GitHub asks you to wait. Retry the same draft later").WithRetryAfter(seconds), false
	case errors.Is(err, errCodingNoGrant), errors.Is(err, githubapp.ErrInstallation), errors.Is(err, githubapp.ErrRepository):
		return conflict("This repository is no longer connected. Connect it again"), true
	case errors.Is(err, githubapp.ErrIncomplete):
		return conflict("A file or the repository is too large to publish here. Download the patch instead"), true
	case errors.Is(err, githubapp.ErrNoPush):
		return conflict("The person who connected GitHub cannot push to this repository. Reconnect with write access"), true
	case errors.Is(err, githubapp.ErrBranchGone):
		return conflict("The base branch is gone. Restore it or start a new task"), true
	case errors.Is(err, githubapp.ErrBranchTaken):
		return conflict("The branch name is taken. Check proxcloud/" + taskID + " on GitHub. Delete it only if you own it and no longer need it, then retry"), false
	case errors.Is(err, githubapp.ErrBaseDiffers):
		return conflict("The change does not match the repository at the saved commit. Start a new task"), true
	case errors.Is(err, githubapp.ErrNotAllowed), status != nil && status.Status == 422:
		return conflict("GitHub refused this write. Check repository rules and app permissions"), true
	}
	return httpx.NewError(503, 503, "Publication could not be confirmed. Retry with the same title and digest"), false
}
