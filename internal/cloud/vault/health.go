package vault

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
)

// ServerVersion is the OpenBao version of the pinned image, the only one accepted.
const ServerVersion = "2.7.4"

var clusterUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ActiveCluster is an unauthenticated sys/health read over the pinned private
// mTLS transport. It returns the cluster ID of an active, unsealed voter of the
// pinned version. A missing boolean is not false. ErrUnavailable means that no
// voter is active yet; ErrIdentity that something else answered.
func (c *Client) ActiveCluster(ctx context.Context) (string, error) {
	if c == nil || c.http == nil {
		return "", ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+"sys/health", nil)
	if err != nil {
		return "", ErrInvalid
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", ErrUnavailable
	}
	var h struct {
		Initialized, Sealed, Standby *bool
		Version                      string
		ClusterID                    string `json:"cluster_id"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil || len(b) > 8192 || json.Unmarshal(b, &h) != nil || h.Initialized == nil || !*h.Initialized || h.Sealed == nil || *h.Sealed || h.Standby == nil || *h.Standby || h.Version != ServerVersion || !clusterUUID.MatchString(h.ClusterID) {
		return "", ErrIdentity
	}
	return h.ClusterID, nil
}

// VerifyActive is ActiveCluster for a recorded cluster. A standby, changed
// cluster or different server version must never receive a credential.
func (c *Client) VerifyActive(ctx context.Context, clusterID string) error {
	if !clusterUUID.MatchString(clusterID) {
		return ErrInvalid
	}
	active, err := c.ActiveCluster(ctx)
	if err == nil && active != clusterID {
		return ErrIdentity
	}
	return err
}
