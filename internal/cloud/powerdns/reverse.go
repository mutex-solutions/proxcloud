package powerdns

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sync/errgroup"
)

var partLabel = regexp.MustCompile(`^[a-z0-9_/-]{1,63}$`)

// CleanReverseZone returns the rooted zone name. A part of a /24 needs a separate
// label, never the single octet that names an address in the parent zone.
func CleanReverseZone(name string, block netip.Prefix) (string, error) {
	if !block.Addr().Is4() || block.Bits() < 24 || block.Bits() > 31 || block != block.Masked() {
		return "", zonef("Enter an IPv4 block from /24 to /31, starting at its first address")
	}
	ip := block.Addr().As4()
	parent := fmt.Sprintf("%d.%d.%d.in-addr.arpa.", ip[2], ip[1], ip[0])
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		if block.Bits() == 24 {
			return parent, nil
		}
		return fmt.Sprintf("%d-%d.%s", ip[3], int(ip[3])+(1<<(32-block.Bits()))-1, parent), nil
	}
	name = strings.TrimSuffix(name, ".") + "."
	if block.Bits() == 24 {
		if name != parent {
			return "", zonef("Use %s for this block", parent)
		}
	} else {
		part, rest, _ := strings.Cut(name, ".")
		if rest != parent || !validPart(part) {
			return "", zonef("Use one label below %s that is not an address number", parent)
		}
	}
	return name, nil
}

func validPart(label string) bool {
	_, err := strconv.ParseUint(label, 10, 8)
	return err != nil && partLabel.MatchString(label)
}

// NameInZone returns the PTR owner without a final dot, or "" outside the block.
func NameInZone(zone string, block netip.Prefix, ip netip.Addr) string {
	zone, err := CleanReverseZone(zone, block)
	if err != nil || !block.Contains(ip) {
		return ""
	}
	return fmt.Sprintf("%d.%s", ip.As4()[3], strings.TrimSuffix(zone, "."))
}

// CreateReverse seeds all PTR sets in the create itself. An already owned zone
// is read in full, never reseeded: the caller compares it with the inventory.
func (s *Service) CreateReverse(ctx context.Context, projectID, zone string, sets []RRSet) (*Zone, bool, error) {
	zone = NormalizeZone(zone)
	labels := strings.Split(strings.TrimSuffix(zone, ".in-addr.arpa."), ".")
	if len(labels) == 4 && validPart(labels[0]) {
		labels = labels[1:]
	}
	if !strings.HasSuffix(zone, ".in-addr.arpa.") || len(labels) != 3 {
		return nil, false, zonef("Enter a reverse zone for an IPv4 block")
	}
	if ip, err := netip.ParseAddr(labels[2] + "." + labels[1] + "." + labels[0] + ".0"); err != nil || !ip.Is4() {
		return nil, false, zonef("Enter a reverse zone for an IPv4 block")
	}
	all, err := s.All(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, z := range all {
		if NormalizeZone(z.Name) != zone {
			continue
		}
		switch z.Account {
		case accountPrefix + projectID:
			live, err := s.get(ctx, projectID, zone)
			return live, false, err
		case "":
			return nil, false, zonef("To assign this zone, run pdnsutil set-account %s %s%s", zone, accountPrefix, projectID)
		}
	}
	if err := s.overlap(all, projectID, zone); err != nil {
		return nil, false, err
	}
	seed := make([]RRSet, len(sets))
	for i, set := range sets {
		owner := NormalizeZone(set.Name)
		octet, parent, _ := strings.Cut(owner, ".")
		if _, err := strconv.ParseUint(octet, 10, 8); err != nil || parent != zone || set.Type != "PTR" || len(set.Records) == 0 {
			return nil, false, zonef("Supply PTR records below the reverse zone")
		}
		seed[i] = RRSet{Name: owner, Type: "PTR", TTL: 300, Records: slices.Clone(set.Records)}
		for j, r := range set.Records {
			seed[i].Records[j].Content = Canonical("PTR", r.Content)
		}
	}
	z, err := s.postZone(ctx, projectID, zone, seed, nil)
	return z, err == nil, err
}

// ReverseZone reads an explicitly assigned zone. An absent zone is nil; a foreign
// zone is an error, not an empty inventory.
func (s *Service) ReverseZone(ctx context.Context, owner, zone string) (*Zone, error) {
	zone = NormalizeZone(zone)
	var z Zone
	err := s.do(ctx, "GET", zonePath(zone), nil, &z)
	if apiError(err) == 404 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if NormalizeZone(z.Name) != zone {
		return nil, Failure{Op: "read reverse zone", ProviderID: s.ProviderID}
	}
	if z.Account == "" {
		return nil, zonef("To assign this zone, run pdnsutil set-account %s %s%s", zone, accountPrefix, owner)
	}
	if z.Account != accountPrefix+owner {
		return nil, zonef("The reverse zone belongs to another account")
	}
	return &z, nil
}

// EditReverse applies full PTR sets decided from a fresh, account-checked read.
// The caller holds the DNS engine's zone lock.
func (s *Service) EditReverse(ctx context.Context, owner, zone string, edit func([]RRSet) ([]RRSet, error)) error {
	z, err := s.get(ctx, owner, zone)
	if err != nil {
		return err
	}
	sets, err := edit(z.RRSets)
	if err != nil || len(sets) == 0 {
		return err
	}
	for _, set := range sets {
		if set.Type != "PTR" || CheckWritable(z.Name, set.Name, set.Type) != nil {
			return zonef("Supply PTR records below the reverse zone")
		}
	}
	return s.patch(ctx, z.Name, sets...)
}

// AuthorityEndpoint is the TCP endpoint for a name server, without a search suffix.
func (s *Service) AuthorityEndpoint(ns string) string {
	endpoint := strings.TrimSuffix(ns, ".")
	if _, _, err := net.SplitHostPort(endpoint); err == nil {
		return endpoint
	}
	if _, err := netip.ParseAddr(endpoint); err != nil {
		endpoint += "."
	}
	return net.JoinHostPort(endpoint, cmp.Or(s.DNSPort, "53"))
}

// AuthoritativeCheck asks every name server directly, including before a zone
// exists on PowerDNS. Each entry is "owner [target ...]" (space separated);
// the owner alone means that a confirmed negative answer is expected.
func (s *Service) AuthoritativeCheck(ctx context.Context, zone string, names []string) error {
	zone = NormalizeZone(zone)
	failure := Failure{Op: "authoritative check", ProviderID: s.ProviderID}
	if len(s.Nameservers) == 0 {
		return failure
	}
	var serial uint32
	for i, ns := range s.Nameservers {
		endpoint := s.AuthorityEndpoint(ns)
		current, err := soaSerial(ctx, endpoint, zone)
		if err != nil || i > 0 && current != serial {
			return failure
		}
		serial = current
		g, ask := errgroup.WithContext(ctx)
		g.SetLimit(16)
		for _, entry := range names {
			g.Go(func() error {
				fields := strings.Fields(entry)
				if len(fields) == 0 {
					return failure
				}
				owner := NormalizeZone(fields[0])
				if owner != zone && !strings.HasSuffix(owner, "."+zone) {
					return failure
				}
				m, err := QueryFull(ask, endpoint, owner, dnsmessage.TypePTR, false)
				if err != nil || !m.Authoritative || !matchesPTR(m, zone, current, owner, fields[1:]) {
					return failure
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return err
		}
		if after, err := soaSerial(ctx, endpoint, zone); err != nil || after != current {
			return failure
		}
	}
	return nil
}

func matchesPTR(m dnsmessage.Message, zone string, serial uint32, owner string, want []string) bool {
	if len(m.Answers) == 0 {
		if len(want) != 0 {
			return false
		}
		for _, rr := range m.Authorities {
			if soa, ok := rr.Body.(*dnsmessage.SOAResource); ok {
				return rr.Header.Class == dnsmessage.ClassINET && strings.EqualFold(rr.Header.Name.String(), zone) && soa.Serial == serial
			}
		}
		return m.RCode == dnsmessage.RCodeNameError
	}
	var got []string
	for _, rr := range m.Answers {
		ptr, ok := rr.Body.(*dnsmessage.PTRResource)
		if !ok || rr.Header.Class != dnsmessage.ClassINET || !strings.EqualFold(rr.Header.Name.String(), owner) {
			return false
		}
		got = append(got, strings.ToLower(ptr.PTR.String()))
	}
	for i := range want {
		want[i] = NormalizeZone(want[i])
	}
	slices.Sort(got)
	slices.Sort(want)
	return m.RCode == dnsmessage.RCodeSuccess && slices.Equal(slices.Compact(got), slices.Compact(want))
}
