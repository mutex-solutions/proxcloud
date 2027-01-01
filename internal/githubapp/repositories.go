package githubapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const maxList = 1000

var (
	repoName = regexp.MustCompile(`^[a-zA-Z0-9-]{1,100}/[a-zA-Z0-9_.-]{1,100}$`)
	commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type Repository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
	MayPublish    bool   `json:"-"`
}

func (r Repository) valid() bool {
	return r.ID > 0 && repoName.MatchString(r.FullName) && !strings.HasSuffix(r.FullName, "/.") && !strings.HasSuffix(r.FullName, "/..")
}

type Installation struct {
	ID           int64        `json:"id"`
	Account      string       `json:"account"`
	Repositories []Repository `json:"repositories"`
}

type Selection struct {
	UserID        int64
	Installations []Installation
}

// Exchange discovers installations using only GitHub's user-scoped APIs. The
// redirect installation_id is not an input. No token leaves this method.
func (c *Client) Exchange(ctx context.Context, code, redirectURI string) (Selection, error) {
	if c.app.Purpose != Builds && c.app.Purpose != Agents {
		return Selection{}, ErrConfig
	}
	token, userID, err := c.exchangeUser(ctx, code, redirectURI)
	if err != nil {
		return Selection{}, err
	}
	return c.repositoryChoices(ctx, token, userID)
}

func (c *Client) exchangeUser(ctx context.Context, code, redirectURI string) (string, int64, error) {
	if !identifier.MatchString(code) || redirectURI == "" {
		return "", 0, ErrConfig
	}
	var oauth struct {
		Token string `json:"access_token"`
		Type  string `json:"token_type"`
		Error string
	}
	params := map[string]string{"client_id": c.app.ClientID, "client_secret": c.app.ClientSecret, "code": code, "redirect_uri": redirectURI}
	if _, err := c.do(ctx, request{url: "https://github.com/login/oauth/access_token", post: params, accept: "application/json"}, &oauth); err != nil {
		return "", 0, err
	}
	if oauth.Error != "" || oauth.Token == "" || !strings.EqualFold(oauth.Type, "bearer") {
		return "", 0, ErrResponse
	}
	var user struct{ ID int64 }
	if _, err := c.do(ctx, request{url: api + "/user", token: oauth.Token}, &user); err != nil {
		return "", 0, err
	}
	if user.ID <= 0 {
		return "", 0, ErrResponse
	}
	return oauth.Token, user.ID, nil
}

func (c *Client) repositoryChoices(ctx context.Context, token string, userID int64) (Selection, error) {
	installs, err := pages[installationRow](ctx, c, token, "/user/installations", maxList)
	if err != nil {
		return Selection{}, err
	}
	result := Selection{UserID: userID}
	seen := make(map[int64]bool)
	seenInstall := make(map[int64]bool)
	for _, ins := range installs {
		if ins.ID <= 0 || ins.AppID != c.app.AppID || ins.Account.Login == "" || seenInstall[ins.ID] {
			return Selection{}, ErrResponse
		}
		seenInstall[ins.ID] = true
		if ins.SuspendedAt != nil {
			continue
		}
		rows, err := pages[repositoryRow](ctx, c, token, fmt.Sprintf("/user/installations/%d/repositories", ins.ID), maxList-len(seen))
		if err != nil {
			return Selection{}, err
		}
		item := Installation{ID: ins.ID, Account: ins.Account.Login}
		for _, row := range rows {
			if !row.valid() || seen[row.ID] {
				return Selection{}, ErrIncomplete
			}
			seen[row.ID] = true
			row.MayPublish = c.app.Purpose == Agents && row.Permissions.Push
			item.Repositories = append(item.Repositories, row.Repository)
		}
		result.Installations = append(result.Installations, item)
	}
	return result, nil
}

type installationRow struct {
	ID      int64
	AppID   int64 `json:"app_id"`
	Account struct {
		Login, Type string
		ID          int64
	}
	SuspendedAt *time.Time `json:"suspended_at"`
}

type repositoryRow struct {
	Repository
	Permissions struct{ Push bool }
}

// Bound both the number of pages and the combined selection. A moving count
// or a prematurely short page must never narrow an existing link silently.
func pages[T any](ctx context.Context, c *Client, token, path string, limit int) ([]T, error) {
	var all []T
	total := -1
	for page := 1; ; page++ {
		var response struct {
			Total         *int `json:"total_count"`
			Installations []T
			Repositories  []T
			Groups        []T `json:"runner_groups"`
		}
		h, err := c.do(ctx, request{url: api + path + fmt.Sprintf("?per_page=100&page=%d", page), token: token}, &response)
		if err != nil {
			return nil, err
		}
		rows := response.Repositories
		if path == "/user/installations" {
			rows = response.Installations
		} else if strings.HasSuffix(path, "/actions/runner-groups") {
			rows = response.Groups
		}
		if rows == nil || response.Total == nil || *response.Total > limit || *response.Total < 0 || (total != -1 && total != *response.Total) {
			return nil, ErrIncomplete
		}
		total = *response.Total
		if len(rows) != min(total-len(all), 100) {
			return nil, ErrIncomplete
		}
		all = append(all, rows...)
		if len(all) == total {
			if hasNext(h) {
				return nil, ErrIncomplete
			}
			return all, nil
		}
	}
}

func hasNext(h http.Header) bool {
	return strings.Contains(strings.Join(h.Values("Link"), ","), `rel="next"`)
}

// Access binds a single short-lived read token to one checked repository. A
// caller cannot substitute a different owner/name or use a token with another
// client. This path never requests write permission, even for an agents App.
type Access struct{ *repositoryAccess }

type repositoryAccess struct {
	client  *Client
	repo    Repository
	token   string
	expires time.Time
}

func (c *Client) Open(ctx context.Context, installationID int64, repo Repository) (*Access, error) {
	a, err := c.repositoryAccess(ctx, installationID, repo, Builds)
	if err != nil {
		return nil, err
	}
	return &Access{a}, nil
}

func (c *Client) repositoryAccess(ctx context.Context, installationID int64, repo Repository, scope Purpose) (*repositoryAccess, error) {
	if (c.app.Purpose != Builds && c.app.Purpose != Agents) || installationID <= 0 || !repo.valid() {
		return nil, ErrConfig
	}
	permissions := map[string]string{"contents": "read"}
	if scope == Agents && c.app.Purpose == Agents {
		permissions = map[string]string{"contents": "write", "pull_requests": "write"}
	} else if scope != Builds {
		return nil, ErrConfig
	}
	jwt, err := c.jwt()
	if err != nil {
		return nil, err
	}
	var grant struct {
		Token        string
		Expires      time.Time `json:"expires_at"`
		Permissions  map[string]string
		Repositories []Repository
	}
	params := map[string]any{"repository_ids": []int64{repo.ID}, "permissions": permissions}
	_, err = c.do(ctx, request{url: fmt.Sprintf("%s/app/installations/%d/access_tokens", api, installationID), token: jwt, post: params, status: 201}, &grant)
	if err != nil {
		var status *StatusError
		if scope == Agents {
			return nil, writeError(err)
		}
		if errors.As(err, &status) {
			if status.Status == 404 {
				return nil, ErrInstallation
			}
			if status.Status == 422 {
				// The permission and the one ID are fixed: what GitHub refuses is a repository outside the installation.
				return nil, ErrRepository
			}
			if status.Status == 403 && status.RetryAfter == 0 {
				// 403 by itself can be a transient rate limit. Confirm suspension
				// before asking the caller to invalidate a lasting grant.
				var ins installationRow
				_, check := c.do(ctx, request{url: fmt.Sprintf("%s/app/installations/%d", api, installationID), token: jwt}, &ins)
				if check == nil && ins.ID == installationID && ins.AppID == c.app.AppID && ins.SuspendedAt != nil {
					return nil, ErrInstallation
				}
			}
		}
		return nil, err
	}
	if grant.Token == "" || checkPermissions(scope, grant.Permissions) != nil {
		return nil, ErrResponse
	}
	if !grant.Expires.After(c.now()) {
		return nil, ErrExpired
	}
	if len(grant.Repositories) != 1 || grant.Repositories[0].ID != repo.ID || grant.Repositories[0].FullName != repo.FullName {
		return nil, ErrRepository
	}
	return &repositoryAccess{client: c, repo: repo, token: grant.Token, expires: grant.Expires}, nil
}

// WithGitRead lends the single-repository read token only for the fetch.
func (a *Access) WithGitRead(ctx context.Context, fn func(ctx context.Context, token string) error) error {
	if fn == nil {
		return ErrConfig
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.expires.Before(a.client.now().Add(15 * time.Minute)) {
		return ErrExpired
	}
	err := fn(ctx, a.token)
	if err != nil && strings.Contains(err.Error(), a.token) {
		return ErrUnavailable
	}
	return err
}

func (a *repositoryAccess) do(ctx context.Context, path string, q request, out any) (http.Header, error) {
	if !a.expires.After(a.client.now()) {
		return nil, ErrExpired
	}
	q.url, q.token = api+"/repos/"+a.repo.FullName+path, a.token
	h, err := a.client.do(ctx, q, out)
	var status *StatusError
	if errors.As(err, &status) {
		switch status.Status {
		case 401:
			return nil, ErrExpired
		case 301, 307, 308:
			return nil, ErrRepository
		}
	}
	return h, err
}

func (a *Access) Branches(ctx context.Context) ([]string, error) {
	var names []string
	for page := 1; page <= maxList/100; page++ {
		var rows []struct{ Name string }
		h, err := a.do(ctx, fmt.Sprintf("/branches?per_page=100&page=%d", page), request{}, &rows)
		if err != nil {
			return nil, err
		}
		if rows == nil || len(rows) > 100 {
			return nil, ErrResponse
		}
		for _, row := range rows {
			if !validBranch(row.Name) {
				return nil, ErrResponse
			}
			names = append(names, row.Name)
		}
		if !hasNext(h) {
			return names, nil
		}
	}
	return nil, ErrIncomplete
}

func validBranch(name string) bool {
	return name != "" && name != "." && !strings.Contains(name, "..") && !strings.ContainsAny(name, "\x00\r\n") && len(name) <= 1024
}

type gitRef struct {
	Ref    string
	Object struct{ Type, SHA string }
}

// BranchHead resolves only an exact branch, never a tag or a commit expression.
func (a *Access) BranchHead(ctx context.Context, branch string) (string, error) {
	if !validBranch(branch) {
		return "", ErrConfig
	}
	var ref gitRef
	_, err := a.do(ctx, "/git/ref/heads/"+url.PathEscape(branch), request{}, &ref)
	if isStatus(err, 404) {
		return "", ErrBranchGone
	}
	if isStatus(err, 409) {
		return "", errNoCommit
	}
	if err != nil {
		return "", err
	}
	if ref.Ref != "refs/heads/"+branch || ref.Object.Type != "commit" {
		return "", errNoCommit
	}
	if !commitID.MatchString(ref.Object.SHA) {
		return "", ErrResponse
	}
	return ref.Object.SHA, nil
}

// Head returns an empty SHA on 304, preserving the validator for the next poll.
func (a *Access) Head(ctx context.Context, branch, etag string) (sha, nextETag string, err error) {
	if !validBranch(branch) {
		return "", "", ErrConfig
	}
	h, err := a.do(ctx, "/commits/"+url.PathEscape(branch), request{accept: "application/vnd.github.sha", etag: etag}, &sha)
	if err != nil {
		var status *StatusError
		if etag != "" && errors.As(err, &status) && status.Status == 304 {
			return "", etag, nil
		}
		return "", "", err
	}
	sha = strings.TrimSpace(sha)
	if !commitID.MatchString(sha) {
		return "", "", ErrResponse
	}
	return sha, h.Get("ETag"), nil
}

// Archive returns the one-commit download URL without following GitHub's 302.
// Treat the returned URL as a temporary credential, not a diagnostic string.
func (a *Access) Archive(ctx context.Context, commit string) (string, error) {
	if !commitID.MatchString(commit) {
		return "", ErrConfig
	}
	h, err := a.do(ctx, "/tarball/"+commit, request{status: 302}, nil)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(h.Get("Location"))
	if err != nil || u.Scheme != "https" || u.Host != "codeload.github.com" || u.User != nil || u.Fragment != "" || u.Path == "" {
		return "", ErrResponse
	}
	return u.String(), nil
}

// CanPush checks the collaborator's current base role, not a browser flag.
func (a *Access) CanPush(ctx context.Context, login string) (bool, error) {
	return a.canPush(ctx, login, 0)
}

func (a *Access) canPush(ctx context.Context, login string, id int64) (bool, error) {
	if !identifier.MatchString(login) {
		return false, ErrConfig
	}
	var result struct {
		Permission string
		User       *struct{ ID int64 }
	}
	if _, err := a.do(ctx, "/collaborators/"+login+"/permission", request{}, &result); err != nil {
		return false, err
	}
	// The login can change hands between the lookup by ID and this request.
	if id != 0 && result.User != nil && result.User.ID != id {
		return false, nil
	}
	return result.Permission == "write" || result.Permission == "admin", nil
}
