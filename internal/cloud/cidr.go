package cloud

import (
	"fmt"
	"net/netip"
	"reflect"
	"slices"
)

// StrictCIDRs is the rule for a list of CIDRs that ends in a built-in Kubernetes field (a Service's
// loadBalancerSourceRanges). From Kubernetes 1.36 the API server refuses there a new or changed value with a leading
// zero, an IPv4-mapped IPv6 address or bits set beyond the prefix length, and keeps accepting a value the object
// already holds (StrictIPCIDRValidation, KEP-4858). So an entry that is in stored passes as it is and every other
// entry must be canonical. The error names the first entry that is not, with the form to write where there is one.
func StrictCIDRs(list, stored []string) error {
	for _, c := range list {
		if slices.Contains(stored, c) {
			continue
		}
		p, err := netip.ParsePrefix(c) // refuses a leading zero in an octet or in the prefix length, and a zone
		switch {
		case err != nil:
			return fmt.Errorf("%q is not a CIDR such as 203.0.113.0/24 (one address is 203.0.113.7/32)", c)
		case p.Addr().Is4In6():
			return fmt.Errorf("%q is an IPv4-mapped IPv6 CIDR: write the IPv4 network", c)
		case p != p.Masked():
			return fmt.Errorf("%s has host bits set: use %s", c, p.Masked())
		}
	}
	return nil
}

// CanonicalCIDR is c without its host bits (192.168.0.5/24 is 192.168.0.0/24, the network Kubernetes read it as before
// 1.36), and c itself when it is not a CIDR.
func CanonicalCIDR(c string) string {
	if p, err := netip.ParsePrefix(c); err == nil {
		return p.Masked().String()
	}
	return c
}

// ClientAllowedCIDRs is the customer's own list. Legacy Applications have only the list the chart reads.
// SetAllowedCIDRs writes a list at key that starts with the customer's entries in their order. Another writer, such as an
// older portal after going back, changes only that list: it is then the customer's, and the stored one is out of date.
func ClientAllowedCIDRs(network map[string]any, key string) []any {
	cidrs, _ := network[key].([]any)
	if own, _ := network["clientAllowedCidrs"].([]any); len(own) > 0 && len(own) <= len(cidrs) && reflect.DeepEqual(own, cidrs[:len(own)]) {
		return own
	}
	return cidrs
}

// SetAllowedCIDRs keeps the two lists together. The chart reads only the effective list at key.
func SetAllowedCIDRs(network map[string]any, key string, client []any, platform []string) {
	effective := slices.Clone(client)
	if len(client) > 0 {
		for _, c := range platform {
			if !slices.Contains(effective, any(c)) {
				effective = append(effective, c)
			}
		}
	}
	network["clientAllowedCidrs"], network[key] = client, effective
}

// PlatformAccess is read-only in the project service catalog and on a managed database or cluster.
func PlatformAccess(cidrs []string) map[string]any {
	if cidrs == nil {
		cidrs = []string{}
	}
	return map[string]any{"cidrs": cidrs, "reason": "Configured for updates and checks. Changes may take time to apply."}
}

// ConfiguredPlatformAccess reports the Application's maintenance entries, not a newer setting still waiting for sync.
func ConfiguredPlatformAccess(client []any, stored any) map[string]any {
	var platform []string
	effective, _ := stored.([]any)
	// SetAllowedCIDRs appends to the complete client list, in order. A legacy list has no suffix.
	if len(client) != 0 && len(effective) > len(client) {
		for _, entry := range effective[len(client):] {
			if c, ok := entry.(string); ok {
				platform = append(platform, c)
			}
		}
	}
	return PlatformAccess(platform)
}
