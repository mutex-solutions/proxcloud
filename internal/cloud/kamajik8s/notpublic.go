package kamajik8s

import (
	"net/netip"
	"slices"

	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

// NotPublic is the IPv4 list the portal's own outgoing calls refuse, with the operator's ranges, sorted and each once.
func NotPublic(blocked []string) []any {
	all := safeurl.Special4()
	for _, b := range blocked {
		p, err := netip.ParsePrefix(b)
		if err != nil {
			a, err := netip.ParseAddr(b)
			if err != nil {
				continue // a save of the provider refuses it
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		// The API server refuses an exception as wide as the block itself.
		if p.Addr().Is4() && p.Bits() > 0 {
			all = append(all, p.Masked())
		}
	}
	slices.SortFunc(all, netip.Prefix.Compare)
	out := make([]any, 0, len(all))
	for _, p := range slices.Compact(all) {
		out = append(out, p.String())
	}
	return out
}
