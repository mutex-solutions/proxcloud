package apps

import (
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

// An app must both ask for a capability and have a grant here, by app name.
var capabilities = map[string][]string{}

func (m *Manifest) has(need string) bool {
	return slices.Contains(m.Needs, need) && slices.Contains(capabilities[m.Name], need)
}

func mailPolicy(value string) bool {
	// Check the text as the DNS engine sees it, including joined quoted strings.
	text := strings.ToLower(strings.TrimSpace(powerdns.Canonical("TXT", value)))
	for _, prefix := range []string{"v=spf1", "v=dmarc1", "v=dkim1", "v=stsv1", "v=tlsrptv1"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}
