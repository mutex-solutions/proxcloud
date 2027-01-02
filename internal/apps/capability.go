package apps

import (
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

// VPNNetworks lets an app carry traffic between a VPN and networks of the project.
const VPNNetworks = "vpn-networks"

// An app must both ask for a capability and have a grant here, by app name.
var capabilities = map[string][]string{"mail": {"mail"}, "vpn-tailscale": {VPNNetworks}, "vpn-headscale": {VPNNetworks}}

// VPN goes by the name alone: the rules for a VPN's server also hold when its bundle cannot be read.
func VPN(name string) bool { return slices.Contains(capabilities[name], VPNNetworks) }

// Granted are the capabilities an app of this name can have, also when its bundle cannot be read.
func Granted(name string) []string { return capabilities[name] }

func (m *Manifest) has(need string) bool {
	return slices.Contains(m.Needs, need) && slices.Contains(capabilities[m.Name], need)
}

func mailPolicy(value string) string {
	// Check the text as the DNS engine sees it, including joined quoted strings.
	text := strings.ToLower(strings.TrimSpace(powerdns.Canonical("TXT", value)))
	for _, prefix := range []string{"v=spf1", "v=dmarc1", "v=dkim1", "v=stsv1", "v=tlsrptv1"} {
		if strings.HasPrefix(text, prefix) {
			return prefix
		}
	}
	return ""
}
