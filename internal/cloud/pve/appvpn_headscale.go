package pve

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"time"
)

// VPNRoutePolicy says whether the access rules of a self-hosted VPN let anybody reach a network.
type VPNRoutePolicy struct {
	CIDR  string `json:"cidr"`
	State string `json:"state"` // "ready", "no_rule" or "unknown"
}

var errVPNPolicy = errors.New("pve app: the access rules of the VPN could not be read")

// appVPNPolicy runs the app's own reader in the directory and with the environment that its apply script has: Docker
// Compose needs both.
const appVPNPolicy = appDirs + `cd $O/current/server
set -a
. $E/env
set +a
export VPN_DIR=/var/lib/proxcloud-vpn
exec timeout -k 2 12 ./vpn-policy status </dev/null 2>/dev/null`

// AppVPNPolicy reads the state of each network from the filter that the router received. The guest's answer counts only
// as a whole: known states, one for each network, at most 64.
func (s *Service) AppVPNPolicy(ctx context.Context, g AppGuest) ([]VPNRoutePolicy, error) {
	ctx, cancel := context.WithTimeout(ctx, min(appCallTimeout, 15*time.Second))
	defer cancel()
	out, err := (appShell{s, g}).must(ctx, "reading the access rules of the VPN", appVPNPolicy)
	if err != nil {
		return nil, err
	}
	var policy []VPNRoutePolicy
	if len(out) > 8<<10 || json.Unmarshal([]byte(out), &policy) != nil || len(policy) > 64 {
		return nil, errVPNPolicy
	}
	seen := map[string]bool{}
	for _, r := range policy {
		p, err := netip.ParsePrefix(r.CIDR)
		if err != nil || !p.Addr().Is4() || p.Masked().String() != r.CIDR || seen[r.CIDR] ||
			r.State != "ready" && r.State != "no_rule" && r.State != "unknown" {
			return nil, errVPNPolicy
		}
		seen[r.CIDR] = true
	}
	return policy, nil
}
