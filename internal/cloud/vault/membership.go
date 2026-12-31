package vault

import (
	"context"
	"net/http"
)

// RaftServer is one member in the Raft configuration. The configuration names
// a member that is down too, so it is no proof of health.
type RaftServer struct {
	NodeID        string `json:"node_id"`
	Leader, Voter bool
}

// RaftServers reads the configuration from the active voter with an evidence token.
func (c *Client) RaftServers(ctx context.Context, token string) ([]RaftServer, error) {
	var r struct {
		Data struct {
			Config struct{ Servers []RaftServer }
		}
	}
	if err := c.call(ctx, http.MethodGet, "sys/storage/raft/configuration", "", token, nil, &r); err != nil {
		return nil, err
	}
	return r.Data.Config.Servers, nil
}

// RaftHealth reads from the active voter which members it has heard from in the
// last seconds and that follow its log closely, by node ID. ErrUnavailable
// also means that it has not looked yet, as after a change of the active voter.
func (c *Client) RaftHealth(ctx context.Context, token string) (map[string]bool, error) {
	var r struct {
		Data struct {
			Servers map[string]struct{ Healthy bool }
		}
	}
	if err := c.call(ctx, http.MethodGet, "sys/storage/raft/autopilot/state", "", token, nil, &r); err != nil {
		return nil, err
	}
	if len(r.Data.Servers) == 0 {
		return nil, ErrUnavailable
	}
	healthy := map[string]bool{}
	for id, s := range r.Data.Servers {
		healthy[id] = s.Healthy
	}
	return healthy, nil
}

// StepDown asks the active voter to give up its role to another one. The answer
// does not say that another one took it.
func (c *Client) StepDown(ctx context.Context, token string) error {
	return c.call(ctx, http.MethodPost, "sys/step-down", "", token, nil, nil)
}
