// Package ironic reads the upstream Bare Metal API through a site-specific
// local gateway. It has no conductor, BMC, agent or mutating API methods.
package ironic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	Version       = "1.93"
	versionHeader = "X-OpenStack-Ironic-API-Version"
	fields        = "uuid,name,provision_state,power_state,target_provision_state,target_power_state,maintenance"
)

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func ValidUUID(s string) bool {
	return uuid.MatchString(s) && s != "00000000-0000-0000-0000-000000000000"
}

var ErrRead = errors.New("Ironic node observation unavailable")

type Client struct{ http *http.Client }

// NewGateway accepts a filesystem socket, never an address from a request.
// The gateway owns TLS and authentication to exactly one site's portal API.
func NewGateway(socket string) (*Client, error) {
	if !filepath.IsAbs(socket) || filepath.Clean(socket) != socket || socket == string(os.PathSeparator) {
		return nil, errors.New("Ironic gateway needs an absolute socket path")
	}
	t := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10, IdleConnTimeout: 90 * time.Second}
	return &Client{newClient(t)}, nil
}

func newClient(t http.RoundTripper) *http.Client {
	return &http.Client{Transport: t, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// Node is an engine record, NOT independent evidence of power or inventory.
type Node struct {
	UUID, Name, Provision, Power string
	Maintenance, Pending         bool
}

func (c *Client) Node(ctx context.Context, id string) (Node, error) {
	n, _, err := c.read(ctx, id, false)
	return n, err
}

// AssignedNode also requests the official instance_uuid. A JSON null means
// unassigned; an omitted or malformed assignment is not evidence of release.
func (c *Client) AssignedNode(ctx context.Context, id string) (Node, string, error) {
	return c.read(ctx, id, true)
}

func (c *Client) read(ctx context.Context, id string, assigned bool) (Node, string, error) {
	if !ValidUUID(id) {
		return Node{}, "", ErrRead
	}
	selected := fields
	if assigned {
		selected += ",instance_uuid"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://ironic-gateway/v1/nodes/"+id+"?fields="+selected, nil)
	if err != nil {
		return Node{}, "", ErrRead
	}
	req.Header.Set(versionHeader, Version)
	req.Header.Set("Accept", "application/json")
	r, err := c.http.Do(req)
	if err != nil {
		return Node{}, "", ErrRead
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK || r.Header.Get(versionHeader) != Version {
		return Node{}, "", ErrRead
	}
	const maxBody = 8 << 10
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(b) > maxBody {
		return Node{}, "", ErrRead
	}
	var wire struct {
		UUID            string          `json:"uuid"`
		Name            string          `json:"name"`
		Instance        json.RawMessage `json:"instance_uuid"`
		Provision       string          `json:"provision_state"`
		Power           string          `json:"power_state"`
		TargetPower     json.RawMessage `json:"target_power_state"`
		TargetProvision json.RawMessage `json:"target_provision_state"`
		Maintenance     *bool           `json:"maintenance"`
	}
	if json.Unmarshal(b, &wire) != nil || !ValidUUID(wire.UUID) || wire.Name == "" || wire.Maintenance == nil || wire.Provision == "" || wire.Power == "" || wire.TargetPower == nil || wire.TargetProvision == nil {
		return Node{}, "", ErrRead
	}
	var instance string
	if assigned && string(wire.Instance) != "null" && (json.Unmarshal(wire.Instance, &instance) != nil || !ValidUUID(instance)) {
		return Node{}, "", ErrRead
	}
	return Node{UUID: wire.UUID, Name: wire.Name, Provision: wire.Provision, Power: wire.Power, Maintenance: *wire.Maintenance, Pending: string(wire.TargetPower) != "null" || string(wire.TargetProvision) != "null"}, instance, nil
}
