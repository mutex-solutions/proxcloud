package githubapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ErrRunnerInstallationLost is returned only by the App-authenticated lookup
// of the original installation, not a later token, group or runner request.
var ErrRunnerInstallationLost = errors.New("GitHub runner installation suspended or removed")

type PublicRunnerGroupError struct{ GroupID int64 }

func (*PublicRunnerGroupError) Error() string {
	return "GitHub runner group allows public repositories"
}

const runnerPermission = "organization_self_hosted_runners"

var orgLogin = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)

func ValidOrganization(name string) bool { return orgLogin.MatchString(name) }

// RunnerOrganization is connection-time evidence; it contains no token. An
// installation visible through a repository grant alone is never evidence.
type RunnerOrganization struct {
	Organization                                 string
	OrganizationID, InstallationID, GitHubUserID int64
}

func (c *Client) ExchangeRunner(ctx context.Context, code, redirect, org string) (RunnerOrganization, error) {
	var proven RunnerOrganization
	if c.app.Purpose != Runners || !ValidOrganization(org) {
		return proven, ErrConfig
	}
	token, userID, err := c.exchangeUser(ctx, code, redirect)
	if err != nil {
		return proven, err
	}
	rows, err := pages[installationRow](ctx, c, token, "/user/installations", maxList)
	if err != nil {
		return proven, err
	}
	for _, row := range rows {
		if !strings.EqualFold(row.Account.Login, org) {
			continue
		}
		if proven.InstallationID != 0 || row.ID <= 0 || row.AppID != c.app.AppID || row.SuspendedAt != nil || row.Account.Type != "Organization" || row.Account.ID <= 0 || !ValidOrganization(row.Account.Login) {
			return RunnerOrganization{}, ErrInstallation
		}
		proven = RunnerOrganization{row.Account.Login, row.Account.ID, row.ID, userID}
	}
	if proven.InstallationID == 0 {
		return proven, ErrInstallation
	}
	// GitHub documents admin access for the authenticated user on this endpoint.
	// Do not substitute the App installation token, inspect membership with
	// additional permissions, or infer authority from repository access.
	var sample struct {
		Total   *int `json:"total_count"`
		Runners []json.RawMessage
	}
	_, err = c.do(ctx, request{url: api + "/orgs/" + proven.Organization + "/actions/runners?per_page=1", token: token}, &sample)
	if err != nil {
		return RunnerOrganization{}, err
	}
	if sample.Total == nil || *sample.Total < 0 || sample.Runners == nil || len(sample.Runners) != min(*sample.Total, 1) {
		return RunnerOrganization{}, ErrResponse
	}
	return proven, nil
}

type runnerGroup struct {
	ID              int64
	Name            string
	Inherited       *bool
	Public          *bool `json:"allows_public_repositories"`
	InheritedPublic *bool `json:"inherited_allows_public_repositories"`
}

func (g runnerGroup) private() bool {
	return g.Public != nil && !*g.Public && g.Inherited != nil && (!*g.Inherited || g.InheritedPublic != nil) && (g.InheritedPublic == nil || !*g.InheritedPublic)
}

// PrivateRunnerGroup looks up a name inside the bound installation. Resolve
// its immutable owner first, then mint only a short-lived runner-read token.
// Re-read the matching group's detail, including effective enterprise policy.
func (c *Client) PrivateRunnerGroup(ctx context.Context, org RunnerOrganization, name string) (int64, error) {
	return c.privateRunnerGroup(ctx, org, name, nil)
}

// A detail read can reuse this exact scoped read grant only after the owner
// and effective private policy are known. No token leaves this package.
func (c *Client) privateRunnerGroup(ctx context.Context, org RunnerOrganization, name string, detailRead func(int64, string) error) (int64, error) {
	if name == "" || len(name) > 100 {
		return 0, ErrConfig
	}
	token, err := c.runnerReadToken(ctx, org)
	if err != nil {
		return 0, err
	}
	path := "/orgs/" + org.Organization + "/actions/runner-groups"
	groups, err := pages[runnerGroup](ctx, c, token, path, maxList)
	if err != nil {
		return 0, err
	}
	var id int64
	seen := make(map[int64]bool, len(groups))
	for _, g := range groups {
		if g.ID <= 0 || g.Name == "" || seen[g.ID] {
			return 0, ErrIncomplete
		}
		seen[g.ID] = true
		if g.Name != name {
			continue
		}
		if id != 0 {
			return 0, ErrIncomplete
		}
		id = g.ID
	}
	if id == 0 {
		return 0, ErrInstallation
	}
	detail, err := c.runnerGroupByID(ctx, org, token, id)
	if err != nil {
		return 0, err
	}
	if detail.Name != name {
		return 0, ErrResponse
	}
	if detail.Public != nil && *detail.Public || detail.InheritedPublic != nil && *detail.InheritedPublic {
		return 0, &PublicRunnerGroupError{GroupID: id}
	}
	if !detail.private() {
		return 0, ErrResponse
	}
	if detailRead != nil {
		if err := detailRead(id, token); err != nil {
			return 0, err
		}
	}
	return id, nil
}

func (c *Client) runnerReadToken(ctx context.Context, org RunnerOrganization) (string, error) {
	if c == nil || c.app.Purpose != Runners || org.InstallationID <= 0 || org.OrganizationID <= 0 || org.GitHubUserID <= 0 || !ValidOrganization(org.Organization) {
		return "", ErrConfig
	}
	jwt, err := c.jwt()
	if err != nil {
		return "", err
	}
	base := fmt.Sprintf("%s/app/installations/%d", api, org.InstallationID)
	var ins installationRow
	headers, err := c.do(ctx, request{url: base, token: jwt}, &ins)
	if err != nil {
		var status *StatusError
		if errors.As(err, &status) && status.Status == http.StatusNotFound && headers.Get("Retry-After") == "" && headers.Get("X-RateLimit-Remaining") != "0" {
			return "", ErrRunnerInstallationLost
		}
		return "", err
	}
	if ins.ID != org.InstallationID || ins.AppID != c.app.AppID || ins.Account.Type != "Organization" || ins.Account.ID != org.OrganizationID || !strings.EqualFold(ins.Account.Login, org.Organization) {
		return "", ErrResponse
	}
	if ins.SuspendedAt != nil {
		return "", ErrRunnerInstallationLost
	}
	var grant struct {
		Token       string
		Expires     time.Time `json:"expires_at"`
		Permissions map[string]string
	}
	scope := map[string]any{"permissions": map[string]string{runnerPermission: "read"}}
	if _, err = c.do(ctx, request{url: base + "/access_tokens", token: jwt, post: scope, status: 201}, &grant); err != nil {
		return "", err
	}
	if grant.Permissions["metadata"] == "read" {
		delete(grant.Permissions, "metadata")
	}
	if grant.Token == "" || !grant.Expires.After(c.now()) || len(grant.Permissions) != 1 || grant.Permissions[runnerPermission] != "read" {
		return "", ErrResponse
	}
	return grant.Token, nil
}

func (c *Client) runnerGroupByID(ctx context.Context, org RunnerOrganization, token string, id int64) (runnerGroup, error) {
	var group runnerGroup
	path := fmt.Sprintf("%s/orgs/%s/actions/runner-groups/%d", api, org.Organization, id)
	if _, err := c.do(ctx, request{url: path, token: token}, &group); err != nil {
		return group, err
	}
	if id <= 0 || group.ID != id || group.Name == "" {
		return group, ErrResponse
	}
	return group, nil
}

// Removal needs the bound installation and group, not a private policy verdict.
func (c *Client) runnerRemovalToken(ctx context.Context, org RunnerOrganization, group int64) (string, error) {
	if group <= 0 {
		return "", ErrConfig
	}
	token, err := c.runnerReadToken(ctx, org)
	if err != nil {
		return "", err
	}
	if _, err := c.runnerGroupByID(ctx, org, token, group); err != nil {
		return "", err
	}
	return token, nil
}

// RunnerInstallationGone reports that the registered App has no such installation any more: it was uninstalled, or another
// App took the registration's place. A suspension, a refused key, a timeout or a rate limit is not that proof.
func (c *Client) RunnerInstallationGone(ctx context.Context, installation int64) (bool, error) {
	if c == nil || c.app.Purpose != Runners || installation <= 0 {
		return false, ErrConfig
	}
	jwt, err := c.jwt()
	if err != nil {
		return false, err
	}
	_, err = c.do(ctx, request{url: fmt.Sprintf("%s/app/installations/%d", api, installation), token: jwt}, nil)
	var status *StatusError
	if !errors.As(err, &status) || status.Status != http.StatusNotFound || status.RetryAfter > 0 {
		return false, err
	}
	if err := c.Check(ctx); err != nil { // GitHub hides what a caller may not see behind a 404 as well
		return false, err
	}
	return true, nil
}
