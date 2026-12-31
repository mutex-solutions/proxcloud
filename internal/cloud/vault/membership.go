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
