package githubapp

import (
	"context"
	"fmt"
)

// RunnerStatus is returned only for a complete organization runner detail.
// The Actions scale-set SDK's RunnerReference has no online or busy fields.
type RunnerStatus struct {
	Online, Busy bool
}

// PrivateRunnerStatus supplements, never replaces, the scale-set membership
// check. In particular a 404 may mean invisible rather than absent.
func (c *Client) PrivateRunnerStatus(ctx context.Context, org RunnerOrganization, group string, groupID, id int64, name string) (RunnerStatus, error) {
	if groupID <= 0 || id <= 0 || name == "" || len(name) > 128 {
		return RunnerStatus{}, ErrConfig
	}
	var status RunnerStatus
	_, err := c.privateRunnerGroup(ctx, org, group, func(actual int64, token string) error {
		if actual != groupID {
			return ErrInstallation
		}
		var row struct {
			ID           int64
			Name, Status string
			Busy         *bool
		}
		path := fmt.Sprintf("%s/orgs/%s/actions/runners/%d", api, org.Organization, id)
		if _, err := c.do(ctx, request{url: path, token: token}, &row); err != nil {
			return err
		}
		if row.ID != id || row.Name != name || row.Busy == nil || (row.Status != "online" && row.Status != "offline") {
			return ErrResponse
		}
		status = RunnerStatus{Online: row.Status == "online", Busy: *row.Busy}
		return ctx.Err()
	})
	if err != nil {
		return RunnerStatus{}, err
	}
	return status, nil
}
