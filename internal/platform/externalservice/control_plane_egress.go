package externalservice

import (
	"cmp"
	"context"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// lookupHost resolves the sign-in issuer; a test replaces it.
var lookupHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
}

// ControlPlaneEgress is what this site adds to the fence of its hosted control planes (kamaji.Service.EgressSite): the
// blocked ranges of every Proxmox provider, and the portal's customer sign-in where its address is private or in one of
// those ranges, because a cluster may take the same sign-in. An issuer that does not resolve now is left out until the next
// sync: an API server keeps the keys it has read.
func (s *Service) ControlPlaneEgress(ctx context.Context) (kamaji.EgressSite, error) {
	var site kamaji.EgressSite
	var err error
	if site.Blocked, err = s.BlockedRanges(ctx); err != nil {
		return site, err
	}
	site.SignIn = signInAddresses(ctx, s.SignInIssuer, site.Blocked)
	return site, nil
}

// BlockedRanges are the blocked ranges of every Proxmox provider: what the operator keeps customers from beside the
// addresses that are not public.
func (s *Service) BlockedRanges(ctx context.Context) ([]string, error) {
	rows, err := s.repo.find(ctx, pgdoc.M{"type": TypeCloud, "config.provider": "proxmox"})
	if err != nil {
		return nil, err
	}
	var out []string
	for i := range rows {
		out = append(out, rows[i].PVENetworkConfig().BlockedCIDRs...)
	}
	return out, nil
}

func signInAddresses(ctx context.Context, issuer string, blocked []string) []netip.AddrPort {
	u, err := url.Parse(issuer)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	port, err := strconv.ParseUint(cmp.Or(u.Port(), "443"), 10, 16)
	if err != nil || u.Scheme != "https" { // an API server takes an https issuer only
		return nil
	}
	ips, err := lookupHost(ctx, u.Hostname())
	if err != nil {
		slog.WarnContext(ctx, "the sign-in issuer does not resolve: clusters that use it at a private address wait for the next sync", "host", u.Hostname(), "err", err)
		return nil
	}
	var out []netip.AddrPort
	for _, ip := range ips {
		ip = ip.Unmap()
		in := func(cidr string) bool { p, err := netip.ParsePrefix(cidr); return err == nil && p.Contains(ip) }
		// Never this machine or a link-local address, whatever the name says. A public address needs no rule.
		if ip.Is4() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() && !ip.IsMulticast() &&
			(ip.IsPrivate() || sharedAddressSpace.Contains(ip) || slices.ContainsFunc(blocked, in)) {
			out = append(out, netip.AddrPortFrom(ip, uint16(port)))
		}
	}
	slices.SortFunc(out, netip.AddrPort.Compare)
	return out
}
