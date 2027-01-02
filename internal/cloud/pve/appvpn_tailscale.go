package pve

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	VPNNeedsLogin    = "needs_login"
	VPNNeedsApproval = "needs_device_approval"
	VPNJoined        = "joined"
	VPNUnreachable   = "unreachable"
	VPNUnknown       = "unknown"
	VPNStopped       = "stopped"

	vpnLoginPrefix   = "https://login.tailscale.com/a/"
	vpnStatusCommand = `exec timeout -k 2 12 sh /opt/proxcloud-app/current/router/vpn-status 2>/dev/null`
	vpnSignInCommand = `exec timeout -k 2 50 sh /opt/proxcloud-app/current/router/sign-in "$@" 2>/dev/null`
)

var (
	vpnOverlay   = netip.MustParsePrefix("100.64.0.0/10")
	vpnNodeID    = regexp.MustCompile(`^[A-Za-z0-9]{1,64}$`)
	vpnLabel     = regexp.MustCompile(`^[A-Za-z0-9.@_+\-]{1,64}$`)
	vpnLoginCode = regexp.MustCompile(`^[A-Za-z0-9]{8,64}$`)

	ErrVPNIneligible  = errors.New("the router is not ready for this sign-in operation")
	ErrVPNNoLink      = errors.New("Tailscale returned no sign-in link")
	ErrVPNUnavailable = errors.New("the Tailscale router did not answer")
)

// VPNStatus contains only validated status fields, never the daemon's AuthURL or diagnostics.
type VPNStatus struct {
	State      string         `json:"state"`
	NodeID     string         `json:"nodeId,omitempty"`
	Machine    string         `json:"machine,omitempty"`
	Account    string         `json:"account,omitempty"`
	Address    string         `json:"address,omitempty"`
	AllowedIPs []netip.Prefix `json:"allowedIps"` // nil when approval cannot be determined
	Expiry     VPNExpiry      `json:"expiry"`
}

type VPNExpiry struct {
	State string     `json:"state"`
	At    *time.Time `json:"at,omitempty"`
}

func (s *Service) AppVPNStatus(ctx context.Context, g AppGuest) (VPNStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	exit, out, err := (appShell{s, g}).run(ctx, "reading VPN status", vpnStatusCommand)
	switch {
	case errors.Is(err, errAppGuestStopped):
		return VPNStatus{State: VPNStopped, Expiry: VPNExpiry{State: "unknown"}}, nil
	case errors.Is(err, ErrOtherVM), errors.Is(err, ErrNotInProject):
		return VPNStatus{}, ErrVPNIneligible
	case err != nil || exit != 0:
		return VPNStatus{}, ErrVPNUnavailable
	}
	return parseVPNStatus(out), nil
}

func parseVPNStatus(out string) VPNStatus {
	s := VPNStatus{State: VPNUnknown, Expiry: VPNExpiry{State: "unknown"}}
	var report struct {
		State, NodeID, Machine, Account, Address string
		SelfValid, ControlError                  bool
		Routes                                   []string
		KeyExpiry                                *string
	}
	if len(out) > 8<<10 || json.Unmarshal([]byte(out), &report) != nil {
		return s
	}
	switch report.State {
	case "NeedsLogin":
		s.State = VPNNeedsLogin
	case "NeedsMachineAuth":
		s.State = VPNNeedsApproval
	case "Stopped":
		s.State = VPNStopped
	case "Running":
		if report.SelfValid {
			s.State = VPNJoined
			s.AllowedIPs = vpnAllowedIPs(report.Routes)
			// Tailscale omits the zero expiry for a valid running Self.
			if report.KeyExpiry == nil {
				s.Expiry.State = "disabled"
			} else if at, err := time.Parse(time.RFC3339Nano, *report.KeyExpiry); err == nil && !at.IsZero() {
				at = at.UTC()
				s.Expiry = VPNExpiry{State: "enabled", At: &at}
			}
		}
	}
	if report.ControlError && (s.State == VPNJoined || s.State == VPNUnknown && report.State == "Starting") {
		s.State = VPNUnreachable
	}
	if report.SelfValid && (report.State == "Running" || s.State == VPNNeedsApproval) {
		if vpnLabel.MatchString(report.Account) {
			s.Account = report.Account
		}
		if vpnLabel.MatchString(report.Machine) {
			s.Machine = report.Machine
		}
		if ip, err := netip.ParseAddr(report.Address); err == nil && vpnOverlay.Contains(ip) {
			s.Address = ip.String()
		}
		if s.State == VPNJoined && vpnNodeID.MatchString(report.NodeID) {
			s.NodeID = report.NodeID
		}
	}
	return s
}

func vpnAllowedIPs(routes []string) []netip.Prefix {
	if routes == nil || len(routes) > 128 {
		return nil
	}
	ips := make([]netip.Prefix, 0, len(routes))
	for _, route := range routes {
		p, err := netip.ParsePrefix(route)
		if err != nil || p != p.Masked() {
			return nil
		}
		if p.Addr().Is4() {
			ips = append(ips, p)
		}
	}
	return ips
}

func ValidVPNSignIn(operationID, mode, expectedNodeID string) bool {
	id, err := uuid.Parse(operationID)
	if err != nil || id == uuid.Nil || id.String() != operationID {
		return false
	}
	switch mode {
	case "open", "renew", "without-rule":
		return expectedNodeID == ""
	case "other-account":
		return vpnNodeID.MatchString(expectedNodeID)
	}
	return false
}

// AppVPNSignIn is the only app guest call allowed to return the transient URL. The script checks the
// daemon state and operation under its own lock. Neither its output nor the provider's error is logged.
func (s *Service) AppVPNSignIn(ctx context.Context, g AppGuest, operationID, mode, expectedNodeID string) (string, error) {
	if !ValidVPNSignIn(operationID, mode, expectedNodeID) {
		return "", ErrVPNIneligible
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	exit, out, err := (appShell{s, g}).runFor(ctx, 55*time.Second, "starting VPN sign-in", vpnSignInCommand, operationID, mode, expectedNodeID)
	switch {
	case errors.Is(err, ErrOtherVM), errors.Is(err, ErrNotInProject), errors.Is(err, errAppGuestStopped):
		return "", ErrVPNIneligible
	case err != nil:
		return "", ErrVPNUnavailable
	}
	switch exit {
	case 2, 3, 5:
		return "", ErrVPNIneligible
	case 4:
		return "", ErrVPNNoLink
	case 0:
		if link := vpnSignInURL(out); link != "" {
			return link, nil
		}
	}
	return "", ErrVPNUnavailable
}

func vpnSignInURL(out string) string {
	code, ok := strings.CutPrefix(strings.TrimSuffix(out, "\n"), vpnLoginPrefix)
	if !ok || !vpnLoginCode.MatchString(code) {
		return ""
	}
	return vpnLoginPrefix + code
}
