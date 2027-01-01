package ironic

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"
)

// The errors of a write carry a status at most, never the engine's text or the
// request: driver_info holds the BMC password and the engine may quote it.
var (
	ErrExists  = errors.New("Ironic already holds a record with this identity")
	ErrRefused = errors.New("Ironic refused the request")
	// ErrUncertain: the write may have happened. Read the record back by its UUID.
	ErrUncertain = errors.New("Ironic did not confirm the request")
)

// NewDirect talks to the portal-side API of the site's engine. origin is an https origin; only caFile may sign its
// certificate. Proxy settings of the environment are not used and redirects are not followed.
func NewDirect(origin, caFile, username, passwordFile string) (*Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("url must be an https origin without a path")
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("caFile: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("caFile holds no PEM certificate")
	}
	secret, err := os.ReadFile(passwordFile)
	if err != nil {
		return nil, fmt.Errorf("passwordFile: %w", err)
	}
	password := strings.TrimRight(string(secret), "\r\n")
	if password == "" {
		return nil, errors.New("passwordFile is empty")
	}
	if username == "" || strings.Contains(username, ":") {
		return nil, errors.New("username must be set and hold no colon")
	}
	c := newClient(&http.Transport{
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		TLSHandshakeTimeout:    5 * time.Second,
		IdleConnTimeout:        time.Minute,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 16 << 10,
	})
	c.Timeout = 30 * time.Second // a write waits for the conductor
	return &Client{http: c, origin: "https://" + u.Host, user: username, password: password}, nil
}

// do sends one request with the pinned API version. A status is returned only with the whole, bounded answer of an
// engine that speaks that version. Its error holds no URL, body or credential.
func (c *Client) do(ctx context.Context, method, path string, in any) (int, []byte, error) {
	limit := int64(8 << 10)
	if in != nil {
		limit = 64 << 10 // a created node comes back whole
	}
	return c.send(ctx, method, path, in, limit)
}

func (c *Client) send(ctx context.Context, method, path string, in any, limit int64) (int, []byte, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return 0, nil, ErrUncertain
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if err != nil {
		return 0, nil, ErrUncertain
	}
	req.Header.Set(versionHeader, Version)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.user != "" {
		req.SetBasicAuth(c.user, c.password)
	}
	r, err := c.http.Do(req)
	if err != nil {
		return 0, nil, ErrUncertain
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return 0, nil, ErrUncertain
	}
	// A refusal in front of the API (basic auth) carries no version; it is still a refusal.
	if r.Header.Get(versionHeader) != Version && (r.StatusCode < 400 || r.StatusCode >= 500) {
		return 0, nil, ErrUncertain
	}
	return r.StatusCode, b, nil
}

// NodeSpec enrols one machine. The caller chooses UUID and saves it first: after ErrUncertain or ErrExists it reads
// that record back instead of making a second one.
type NodeSpec struct {
	UUID, MachineID    string
	BMC                string // https origin of the Redfish service
	SystemID           string // /redfish/v1/Systems/...
	Username, Password string
	RootDisk           string // serial of the disk an image is written to
	MAC                string
	Address            netip.Prefix // of the install agent on the service network
	Gateway            netip.Addr   // of the service network; invalid = no route
	OffOnly            bool         // inspect with OffOnly
}

// OffOnly is the inspect interface of our engine package for a server that is not proven to be the right one. It refuses
// one that is on, and never switches off or restarts it. An engine without it refuses the record.
const OffOnly = "proxcloud-off-only"

func (n NodeSpec) valid() bool {
	bmc, err := url.Parse(n.BMC)
	mac, macErr := net.ParseMAC(n.MAC)
	return err == nil && bmc.Scheme == "https" && bmc.Host != "" && bmc.User == nil && macErr == nil && len(mac) == 6 && ValidUUID(n.UUID) && n.MachineID != "" &&
		strings.HasPrefix(n.SystemID, "/") && n.Username != "" && n.Password != "" && n.RootDisk != "" && n.Address.IsValid() && n.Address.Addr().Is4()
}

// properties and networkData are written whole: a leftover hint such as skip_block_devices must not survive.
func (n NodeSpec) properties() map[string]any {
	return map[string]any{"capabilities": "boot_mode:uefi", "cpu_arch": "x86_64", "root_device": map[string]any{"serial": n.RootDisk}}
}

func (n NodeSpec) networkData() map[string]any {
	routes := []any{}
	if n.Gateway.IsValid() {
		routes = append(routes, map[string]any{"network": "0.0.0.0", "netmask": "0.0.0.0", "gateway": n.Gateway.String()})
	}
	return map[string]any{
		"links": []any{map[string]any{"id": "port0", "type": "phy", "ethernet_mac_address": strings.ToLower(n.MAC)}},
		"networks": []any{map[string]any{"id": "net0", "type": "ipv4", "link": "port0", "network_id": "net0", "ip_address": n.Address.Addr().String(),
			"netmask": net.IP(net.CIDRMask(n.Address.Bits(), 32)).String(), "routes": routes}},
		"services": []any{},
	}
}

// CreateNode records the machine with the drivers the packaged engine enables. deploy_forces_oob_reboot lets a
// deploy end with the machine off and recorded off. The engine starts nothing on this call.
func (c *Client) CreateNode(ctx context.Context, n NodeSpec) error {
	if !n.valid() {
		return fmt.Errorf("%w: incomplete node", ErrRefused)
	}
	inspect := "agent"
	if n.OffOnly {
		inspect = OffOnly
	}
	return c.create(ctx, "/v1/nodes", n.UUID, map[string]any{
		"uuid": n.UUID, "name": "metal-" + n.MachineID, "driver": "redfish",
		"driver_info": map[string]any{
			"redfish_address": n.BMC, "redfish_system_id": n.SystemID,
			"redfish_username": n.Username, "redfish_password": n.Password,
			"deploy_forces_oob_reboot": true,
		},
		"boot_interface": "redfish-virtual-media", "deploy_interface": "direct", "inspect_interface": inspect,
		"management_interface": "redfish", "power_interface": "redfish", "network_interface": "noop",
		"properties": n.properties(), "network_data": n.networkData(),
	})
}

// CreatePort records the machine's one data card on its node. The caller chooses id as for a node.
func (c *Client) CreatePort(ctx context.Context, id, node, mac string) error {
	hw, err := net.ParseMAC(mac)
	if err != nil || !ValidUUID(id) || !ValidUUID(node) {
		return fmt.Errorf("%w: incomplete port", ErrRefused)
	}
	return c.create(ctx, "/v1/ports", id, map[string]any{"uuid": id, "node_uuid": node, "address": hw.String()})
}

func (c *Client) create(ctx context.Context, path, id string, in any) error {
	b, err := c.write(ctx, http.MethodPost, path, in, http.StatusCreated)
	if err != nil {
		return err
	}
	var made struct {
		UUID string `json:"uuid"`
	}
	if json.Unmarshal(b, &made) != nil || made.UUID != id {
		return ErrUncertain
	}
	return nil
}

// write reports success only on the one status that the call answers with. A 202 says accepted, not done.
func (c *Client) write(ctx context.Context, method, path string, in any, want int) ([]byte, error) {
	if c.user == "" {
		return nil, fmt.Errorf("%w: the gateway is read-only", ErrRefused)
	}
	status, b, err := c.do(ctx, method, path, in)
	switch {
	case err != nil:
		return nil, err
	case status == want:
		return b, nil
	case status == http.StatusConflict && method == http.MethodPost:
		return nil, ErrExists
	case status >= 400 && status < 500:
		return nil, fmt.Errorf("%w: status %d", ErrRefused, status)
	}
	return nil, ErrUncertain
}
