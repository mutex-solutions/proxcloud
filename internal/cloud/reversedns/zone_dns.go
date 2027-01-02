package reversedns

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

var (
	dnsHost       = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+$`)
	dnsOwner      = regexp.MustCompile(`^([a-z0-9_/-]{1,63}\.)+$`)
	dnsContact    = regexp.MustCompile(`^[a-z0-9_.+-]+@([a-z0-9-]+\.)+[a-z0-9-]+$`)
	errDelegation = errors.New("The parent delegation could not be verified")
)

// ZoneSource locates a prior PTR on its original authoritative servers.
type ZoneSource struct {
	Name        string   `json:"name"`
	Zone        string   `json:"zone"`
	NameServers []string `json:"nameServers"`
	Contact     string   `json:"contact,omitempty"`
	Pointers    []string `json:"pointers"`
}

func cleanNS(names []string) []string {
	var out []string
	for _, n := range names {
		n = powerdns.NormalizeZone(n)
		if len(n) <= 254 && dnsHost.MatchString(n) {
			out = append(out, strings.TrimSuffix(n, "."))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func apexNS(z *powerdns.Zone) []string {
	set, _ := powerdns.Find(z.RRSets, z.Name, "NS")
	var names []string
	for _, r := range set.Records {
		if !r.Disabled {
			names = append(names, r.Content)
		}
	}
	return cleanNS(names)
}

func eachIP(ctx context.Context, ips []netip.Addr, f func(int, netip.Addr)) {
	var wg sync.WaitGroup
	free := make(chan struct{}, rowsAtOnce)
	for i, ip := range ips {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case free <- struct{}{}:
		}
		wg.Go(func() { defer func() { <-free }(); f(i, ip) })
	}
	wg.Wait()
}

func (s *Zones) inventory(ctx context.Context, z Zone, ips []netip.Addr, ds *powerdns.Service) (map[string]dnsnames.Reverse, []Incomplete) {
	ctx, cancel := context.WithTimeout(ctx, zoneBudget)
	defer cancel()
	resolvers, _ := s.Resolvers(ctx, z.DNSServiceID)
	answers := make([]dnsnames.Reverse, len(ips))
	if len(resolvers) != 0 {
		eachIP(ctx, ips, func(i int, ip netip.Addr) {
			if r, err := s.Look(ctx, resolvers, ip); err == nil && confirmed(r) {
				answers[i] = r
			}
		})
	}
	type group struct {
		zone      string
		ns        []string
		entries   []string
		addresses []string
	}
	groups := map[string]*group{}
	out := make(map[string]dnsnames.Reverse, len(ips))
	incomplete := []Incomplete{}
	for i, ip := range ips {
		r := answers[i]
		if !r.Confirmed {
			incomplete = append(incomplete, Incomplete{ip.String(), "No clear PTR answer from the DNS"})
			continue
		}
		ns := cleanNS(r.NameServers)
		key := r.Zone + " " + strings.Join(ns, " ")
		g := groups[key]
		if g == nil {
			g = &group{zone: r.Zone, ns: ns}
			groups[key] = g
		}
		g.entries = append(g.entries, strings.Join(append([]string{r.Name}, r.Pointers...), " "))
		g.addresses = append(g.addresses, ip.String())
		out[ip.String()] = r
	}
	for _, g := range groups {
		authority := powerdns.Service{ProviderID: ds.ProviderID, Nameservers: g.ns, DNSPort: ds.DNSPort}
		if authority.AuthoritativeCheck(ctx, g.zone, g.entries) != nil {
			for _, ip := range g.addresses {
				delete(out, ip)
				incomplete = append(incomplete, Incomplete{ip, "The authoritative name servers did not confirm this PTR set"})
			}
		}
	}
	slices.SortFunc(incomplete, func(a, b Incomplete) int { return strings.Compare(a.IP, b.IP) })
	return out, incomplete
}

func confirmed(r dnsnames.Reverse) bool {
	return r.Confirmed && r.Zone != "" && len(r.NameServers) != 0 && len(cleanNS(r.NameServers)) == len(r.NameServers) &&
		dnsOwner.MatchString(powerdns.NormalizeZone(r.Zone)) && dnsOwner.MatchString(powerdns.NormalizeZone(r.Name)) &&
		!slices.ContainsFunc(r.Pointers, func(p string) bool { return !dnsOwner.MatchString(powerdns.NormalizeZone(p)) })
}

func pointersOf(inv map[string]dnsnames.Reverse) map[string][]string {
	out := make(map[string][]string, len(inv))
	for ip, r := range inv {
		out[ip] = r.Pointers
	}
	return out
}

func sourcesOf(inv map[string]dnsnames.Reverse) map[string]ZoneSource {
	out := make(map[string]ZoneSource, len(inv))
	for ip, r := range inv {
		out[ip] = ZoneSource{r.Name, r.Zone, cleanNS(r.NameServers), r.Contact, r.Pointers}
	}
	return out
}

func firstHolder(sources map[string]ZoneSource) *ZoneHolder {
	var first string
	for ip := range sources {
		if first == "" || ip < first {
			first = ip
		}
	}
	if first == "" {
		return nil
	}
	s := sources[first]
	return &ZoneHolder{Zone: s.Zone, NameServers: s.NameServers, Contact: s.Contact}
}

func delegationText(z Zone, names []string, holder *ZoneHolder) ([]string, string) {
	block, _ := netip.ParsePrefix(z.Block)
	var lines []string
	for _, ns := range cleanNS(names) {
		owner := powerdns.NormalizeZone(z.Zone)
		if block.Bits() > 24 {
			owner, _, _ = strings.Cut(owner, ".")
		}
		lines = append(lines, owner+" NS "+powerdns.NormalizeZone(ns))
	}
	if len(lines) > 0 && block.Bits() > 24 {
		for _, ip := range blockIPs(block) {
			lines = append(lines, fmt.Sprintf("%d CNAME %s.", ip.As4()[3], powerdns.NameInZone(z.Zone, block, ip)))
		}
	}
	var text strings.Builder
	if holder != nil && dnsContact.MatchString(strings.ToLower(holder.Contact)) {
		fmt.Fprintf(&text, "To: %s\n\n", holder.Contact)
	}
	fmt.Fprintf(&text, "Hello,\n\nPlease delegate reverse DNS for %s using these records in the parent zone:\n\n%s\n", z.Block, strings.Join(lines, "\n"))
	text.WriteString("If you hold the address block yourself, request the delegation at your address registry. For part of a /24, ask the holder of the /24 to install the NS and CNAME records.\n")
	return lines, text.String()
}

// here needs no agreement about the pointers: a Reverse without a confirmed set still says where it stands, or has no Zone.
func here(z Zone, ip netip.Addr, r dnsnames.Reverse, ns []string) bool {
	block, _ := netip.ParsePrefix(z.Block)
	return strings.EqualFold(powerdns.NormalizeZone(r.Zone), z.Zone) && r.Name == powerdns.NameInZone(z.Zone, block, ip) &&
		slices.ContainsFunc(cleanNS(r.NameServers), func(n string) bool { return slices.Contains(cleanNS(ns), n) })
}

// Here goes by the delegation alone. A name server that has not taken over the last change yet does not make the zone
// somebody else's.
func (s *Zones) Here(z *Zone, ip netip.Addr, r dnsnames.Reverse) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ds, _, err := s.Server(ctx, z.DNSServiceID)
	return err == nil && here(*z, ip, r, ds.Nameservers)
}

func atOwner(rr dnsmessage.Resource, owner string) bool {
	return rr.Header.Class == dnsmessage.ClassINET && strings.EqualFold(rr.Header.Name.String(), owner)
}

func nsAt(rrs []dnsmessage.Resource, owner string) []string {
	var names []string
	for _, rr := range rrs {
		if n, ok := rr.Body.(*dnsmessage.NSResource); ok && atOwner(rr, owner) {
			names = append(names, n.NS.String())
		}
	}
	return names
}

func hasSOA(rrs []dnsmessage.Resource, owner string) bool {
	return slices.ContainsFunc(rrs, func(rr dnsmessage.Resource) bool { return rr.Header.Type == dnsmessage.TypeSOA && atOwner(rr, owner) })
}

func negative(m dnsmessage.Message, authority string) bool {
	return m.Authoritative && len(m.Answers) == 0 && hasSOA(m.Authorities, authority)
}

type parentPath struct{ zone, endpoint string }

// Discover each resolver's closest enclosing authority, then ask every parent NS
// directly. A cached NS answer for the child is not evidence of a delegation.
func parentPaths(ctx context.Context, ds *powerdns.Service, resolvers []string, zone string) ([]parentPath, error) {
	var paths []parentPath
	if len(resolvers) == 0 {
		return nil, errDelegation
	}
	for _, resolver := range resolvers {
		_, parent, _ := strings.Cut(zone, ".")
		for {
			if parent == "" {
				parent = "."
			}
			m, err := powerdns.QueryFull(ctx, resolver, parent, dnsmessage.TypeSOA, true)
			if err != nil {
				return nil, errDelegation
			}
			if hasSOA(m.Answers, parent) {
				break
			}
			if parent == "." {
				return nil, errDelegation
			}
			_, parent, _ = strings.Cut(parent, ".")
		}
		m, err := powerdns.QueryFull(ctx, resolver, parent, dnsmessage.TypeNS, true)
		if err != nil {
			return nil, errDelegation
		}
		ns := nsAt(m.Answers, parent)
		clean := cleanNS(ns)
		if len(clean) == 0 || len(ns) != len(clean) {
			return nil, errDelegation
		}
		for _, n := range clean {
			p := parentPath{parent, ds.AuthorityEndpoint(n)}
			if !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	return paths, nil
}

type delegation struct {
	pointsHere, ready, ds bool
	count                 int
	ns                    []string
}

func delegationOf(ctx context.Context, z Zone, ds *powerdns.Service, resolvers, ours []string, ips []netip.Addr) (delegation, error) {
	ctx, cancel := context.WithTimeout(ctx, zoneBudget)
	defer cancel()
	paths, err := parentPaths(ctx, ds, resolvers, z.Zone)
	if err != nil {
		return delegation{}, err
	}
	d := delegation{ready: len(ours) > 0, ns: ours}
	for _, path := range paths {
		m, err := powerdns.QueryFull(ctx, path.endpoint, z.Zone, dnsmessage.TypeNS, false)
		if err != nil {
			return d, errDelegation
		}
		ns := nsAt(m.Authorities, z.Zone)
		if path.zone == z.Zone || len(m.Answers) != 0 || len(ns) == 0 && !negative(m, path.zone) {
			return d, errDelegation
		}
		clean := cleanNS(ns)
		if len(clean) != len(ns) {
			return d, errDelegation
		}
		d.pointsHere = d.pointsHere || slices.ContainsFunc(clean, func(n string) bool { return slices.Contains(ours, n) })
		d.ready = d.ready && slices.Equal(clean, ours)
		m, err = powerdns.QueryFull(ctx, path.endpoint, z.Zone, dnsmessage.Type(43), false) // DS belongs to the parent.
		if err != nil || !m.Authoritative {
			return d, errDelegation
		}
		if slices.ContainsFunc(m.Answers, func(rr dnsmessage.Resource) bool { return rr.Header.Type == dnsmessage.Type(43) && atOwner(rr, z.Zone) }) {
			d.ds = true
		} else if !negative(m, path.zone) {
			return d, errDelegation
		}
	}
	block, _ := netip.ParsePrefix(z.Block)
	if block.Bits() == 24 {
		if d.ready {
			d.count = len(ips)
		}
		return d, nil
	}
	ok := make([]bool, len(ips))
	complete := make([]bool, len(ips))
	eachIP(ctx, ips, func(i int, ip netip.Addr) {
		owner := dnsnames.ReverseName(ip) + "."
		target := powerdns.NameInZone(z.Zone, block, ip) + "."
		matches := true
		for _, path := range paths {
			m, err := powerdns.QueryFull(ctx, path.endpoint, owner, dnsmessage.TypeCNAME, false)
			if err != nil || !m.Authoritative {
				return
			}
			if len(m.Answers) == 1 && atOwner(m.Answers[0], owner) {
				if c, ok := m.Answers[0].Body.(*dnsmessage.CNAMEResource); ok {
					matches = matches && strings.EqualFold(c.CNAME.String(), target)
					continue
				}
			}
			if !negative(m, path.zone) {
				return
			}
			matches = false
		}
		complete[i], ok[i] = true, matches
	})
	for i := range ips {
		if !complete[i] {
			return d, errDelegation
		}
		if d.ready && ok[i] {
			d.count++
		}
	}
	d.ready = d.ready && d.count == len(ips)
	return d, nil
}

// previousPTR asks the previous authorities once delegation and the public path
// have moved. answered is false when none of them serves the source zone any
// more: a retired server cannot authorize a removal. Those that do must agree.
func previousPTR(ctx context.Context, ds *powerdns.Service, src ZoneSource, target string, ours []string) (names []string, answered bool, err error) {
	source := powerdns.NormalizeZone(src.Name)
	for _, ns := range src.NameServers {
		m, err := powerdns.QueryFull(ctx, ds.AuthorityEndpoint(ns), source, dnsmessage.TypePTR, false)
		if err != nil {
			if _, noReply := errors.AsType[powerdns.Failure](err); noReply || errors.Is(err, powerdns.ErrResolverUnavailable) ||
				m.RCode == dnsmessage.RCodeRefused || m.RCode == dnsmessage.RCodeServerFailure {
				continue
			}
			return nil, false, errDelegation
		}
		if !m.Authoritative {
			continue
		}
		if len(m.Answers) == 1 && atOwner(m.Answers[0], source) {
			if c, ok := m.Answers[0].Body.(*dnsmessage.CNAMEResource); ok && strings.EqualFold(c.CNAME.String(), target) {
				continue
			}
		}
		if ns := cleanNS(nsAt(m.Authorities, target[strings.IndexByte(target, '.')+1:])); len(m.Answers) == 0 && len(ns) > 0 && slices.Equal(ns, ours) {
			continue
		}
		if len(m.Answers) == 0 && !negative(m, powerdns.NormalizeZone(src.Zone)) {
			continue // the source zone is gone, and only its parent answers
		}
		var got []string
		for _, rr := range m.Answers {
			v, ok := rr.Body.(*dnsmessage.PTRResource)
			if !ok || !atOwner(rr, source) || !dnsOwner.MatchString(strings.ToLower(v.PTR.String())) {
				return nil, false, errDelegation
			}
			got = append(got, strings.TrimSuffix(strings.ToLower(v.PTR.String()), "."))
		}
		slices.Sort(got)
		got = slices.Compact(got)
		if answered && !slices.Equal(got, names) {
			return nil, false, errDelegation
		}
		names, answered = got, true
	}
	return names, answered, nil
}
