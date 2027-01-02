package githubapp

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

var (
	ErrNoPush      = errors.New("GitHub linker cannot push to the repository")
	ErrBranchGone  = errors.New("GitHub branch is missing")
	ErrBranchTaken = errors.New("GitHub branch is already in use")
	ErrBaseDiffers = errors.New("change does not match the GitHub commit")
	ErrNotAllowed  = errors.New("GitHub refused the write")
	// ErrNoBranchMade is an ErrNotAllowed after which the new branch is known not to exist.
	ErrNoBranchMade = fmt.Errorf("%w: no branch was made", ErrNotAllowed)
	// errNoCommit is an ErrBranchGone that does not prove that the branch is missing.
	errNoCommit = fmt.Errorf("%w: GitHub named no commit for it", ErrBranchGone)
	errNoDrafts = errors.New("GitHub repository does not support drafts")
)

// DraftFile describes both sides of a reviewed change. A missing side has
// empty mode. A mode-only change omits both IDs and keeps the base blob.
// A deletion may omit Apply; otherwise it must verify the old file and return nil.
type DraftFile struct {
	Path, OldMode, OldID, NewMode, NewID string
	Apply                                func(old []byte) ([]byte, error)
}

type Draft struct {
	Branch, BaseBranch, BaseSHA string
	Title, Body, Message        string
	AuthorName, AuthorEmail     string
	At                          time.Time
	Files                       []DraftFile
	BeforeRef                   func() error // after preparing immutable objects, before attempting to create the branch
}

type DraftResult struct {
	Commit, Branch, URL string
	Number              int
	BaseMoved           bool
}

// OpenDraft writes immutable objects before creating a new ref. Repeat with
// the same draft after a lost response: neither the parent nor the date is
// taken from the current branch or clock.
func (c *Client) OpenDraft(ctx context.Context, installation int64, repo Repository, linkerID int64, d Draft) (DraftResult, error) {
	if c.app.Purpose != Agents || !validBranch(d.Branch) || !validBranch(d.BaseBranch) || d.Branch == d.BaseBranch ||
		!commitID.MatchString(d.BaseSHA) || d.At.IsZero() || len(d.Files) == 0 || len(d.Files) > 200 {
		return DraftResult{}, ErrConfig
	}
	read, err := c.Open(ctx, installation, repo)
	if err != nil {
		return DraftResult{}, err
	}
	if err := read.checkLinker(ctx, linkerID); err != nil {
		return DraftResult{}, err
	}
	head, err := read.BranchHead(ctx, d.BaseBranch)
	if err != nil {
		return DraftResult{}, err
	}
	change, err := read.checkTree(ctx, d)
	// Only the fixed base is known to be too large. An oversized reply to a write leaves its outcome unknown.
	if errors.Is(err, errOversized) {
		return DraftResult{}, ErrIncomplete
	}
	if err != nil {
		return DraftResult{}, err
	}
	write, err := c.repositoryAccess(ctx, installation, repo, Agents)
	if err != nil {
		return DraftResult{}, err
	}
	commit, err := write.createCommit(ctx, d, change)
	if err != nil {
		return DraftResult{}, err
	}
	if d.BeforeRef != nil {
		if err := d.BeforeRef(); err != nil {
			return DraftResult{}, err
		}
	}
	var ref gitRef
	name := "refs/heads/" + d.Branch
	err = write.post(ctx, "/git/refs", map[string]string{"ref": name, "sha": commit}, &ref)
	retry := isStatus(err, 422)
	if retry {
		got, err := read.BranchHead(ctx, d.Branch)
		if errors.Is(err, errNoCommit) {
			return DraftResult{}, ErrResponse // the branch can be there from an earlier try
		}
		if errors.Is(err, ErrBranchGone) {
			return DraftResult{}, ErrNoBranchMade
		}
		if err != nil {
			return DraftResult{}, err
		}
		if got != commit {
			return DraftResult{}, ErrBranchTaken
		}
	} else if err != nil {
		return DraftResult{}, err
	} else if ref.Ref != name || ref.Object.Type != "commit" || ref.Object.SHA != commit {
		return DraftResult{}, ErrResponse
	}

	number, err := write.openPull(ctx, d, commit, retry)
	if err != nil {
		return DraftResult{}, err
	}
	page := &url.URL{Scheme: "https", Host: "github.com", Path: "/" + repo.FullName}
	if number == 0 {
		page.Path += "/compare/" + d.BaseBranch + "..." + d.Branch
	} else {
		page.Path += fmt.Sprintf("/pull/%d", number)
	}
	return DraftResult{Commit: commit, Branch: d.Branch, URL: page.String(), Number: number, BaseMoved: head != d.BaseSHA}, nil
}

func (a *Access) checkLinker(ctx context.Context, id int64) error {
	if id <= 0 {
		return ErrNoPush
	}
	var user struct {
		ID    int64
		Login string
	}
	_, err := a.client.do(ctx, request{url: fmt.Sprintf("%s/user/%d", api, id), token: a.token}, &user)
	if err == nil {
		if user.ID != id || !identifier.MatchString(user.Login) {
			return ErrNoPush
		}
		var allowed bool
		allowed, err = a.canPush(ctx, user.Login, id)
		if err == nil && !allowed {
			return ErrNoPush
		}
	}
	if isStatus(err, 404) || isStatus(err, 403) {
		return ErrNoPush
	}
	return err
}

// Rate limits also use 403. Leave the wait with the caller.
func isStatus(err error, code int) bool {
	var status *StatusError
	return errors.As(err, &status) && status.Status == code && status.RetryAfter == 0
}

func writeError(err error) error {
	if isStatus(err, 403) || isStatus(err, 404) {
		return ErrNotAllowed
	}
	return err
}

func (a *repositoryAccess) post(ctx context.Context, path string, body, out any) error {
	_, err := a.do(ctx, path, request{post: body, status: 201}, out)
	return writeError(err)
}

type draftPull struct {
	Title               string `json:"title"`
	Body                string `json:"body"`
	Head                string `json:"head"`
	Base                string `json:"base"`
	Draft               bool   `json:"draft"`
	MaintainerCanModify bool   `json:"maintainer_can_modify"`
}

type pull struct {
	Number     int
	Draft      bool
	Head, Base struct {
		Ref, SHA string
		Repo     struct{ ID int64 }
	}
}

func (p pull) matches(repo Repository, d Draft, commit string) bool {
	return p.Number > 0 && p.Head.Ref == d.Branch && p.Head.SHA == commit && p.Head.Repo.ID == repo.ID &&
		p.Base.Ref == d.BaseBranch && p.Base.Repo.ID == repo.ID
}

func (a *repositoryAccess) openPull(ctx context.Context, d Draft, commit string, retry bool) (int, error) {
	// GitHub can accept a second pull after the first one was closed.
	if retry {
		if number, err := a.findPull(ctx, d, commit); err != nil || number != 0 {
			return number, err
		}
	}
	body := draftPull{Title: d.Title, Body: d.Body, Head: d.Branch, Base: d.BaseBranch, Draft: true}
	var created pull
	err := a.post(ctx, "/pulls", body, &created)
	if isStatus(err, 422) || errors.Is(err, errNoDrafts) {
		number, check := a.findPull(ctx, d, commit)
		if check != nil || number != 0 || errors.Is(err, errNoDrafts) {
			return number, check
		}
	}
	if err != nil {
		return 0, err
	}
	if !created.Draft || !created.matches(a.repo, d, commit) {
		return 0, ErrResponse
	}
	return created.Number, nil
}

func (a *repositoryAccess) findPull(ctx context.Context, d Draft, commit string) (int, error) {
	owner, _, _ := strings.Cut(a.repo.FullName, "/")
	q := url.Values{"head": {owner + ":" + d.Branch}, "base": {d.BaseBranch}, "state": {"all"}, "per_page": {"2"}}
	var pulls []pull
	h, err := a.do(ctx, "/pulls?"+q.Encode(), request{}, &pulls)
	if err != nil {
		return 0, err
	}
	if pulls == nil || hasNext(h) || len(pulls) > 1 {
		return 0, ErrResponse
	}
	if len(pulls) == 0 {
		return 0, nil
	}
	if !pulls[0].matches(a.repo, d, commit) {
		return 0, ErrBranchTaken
	}
	return pulls[0].Number, nil
}
