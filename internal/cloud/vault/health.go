package vault

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
)

var clusterUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// VerifyActive is an unauthenticated sys/health read over the pinned private
// mTLS transport. A missing boolean is not false; a standby, changed cluster
// or different server version must never receive the snapshot credential.
func (c *Client) VerifyActive(ctx context.Context, clusterID string) error {
	if c == nil || c.http == nil || !clusterUUID.MatchString(clusterID) {
		return ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.origin+"sys/health", nil)
	if err != nil {
		return ErrInvalid
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ErrUnavailable
	}
	var h struct {
		Initialized, Sealed, Standby *bool
		Version                      string
		ClusterID                    string `json:"cluster_id"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil || len(b) > 8192 || json.Unmarshal(b, &h) != nil || h.Initialized == nil || !*h.Initialized || h.Sealed == nil || *h.Sealed || h.Standby == nil || *h.Standby || h.Version != "2.7.4" || h.ClusterID != clusterID {
		return ErrIdentity
	}
	return nil
}
