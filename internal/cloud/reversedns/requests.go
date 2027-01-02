package reversedns

import (
	"context"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A new wish can still be waiting for its forward record while the previous
// holder's PTR needs removal. Use the same filter when marking requests sent.
func providerRequestFilter() pgdoc.M {
	return pgdoc.M{"$or": []pgdoc.M{
		{"state": pgdoc.M{"$in": []string{Asked, Removing}}},
		{"remove.0": pgdoc.M{"$exists": true}},
	}}
}

// MarkAsked cannot mark a newer wish, even if the address has changed hands.
func (s *Service) MarkAsked(ctx context.Context, id string, revision int64, at time.Time) (bool, error) {
	filter := providerRequestFilter()
	filter["_id"], filter["revision"] = id, revision
	return s.Names.SetFieldsOne(ctx, filter, pgdoc.M{"askedAt": at}, nil)
}

// ProviderRequests returns only the work left for the address provider. Read
// the last public answer, never ask DNS or PowerDNS while listing requests.
func (s *Service) ProviderRequests(ctx context.Context) ([]Name, error) {
	var rows []Name
	if err := s.Names.Find(ctx, providerRequestFilter(), &rows); err != nil {
		return nil, err
	}
	ctx = ReadZonesOnce(ctx)
	servers := map[string][]string{} // the name servers of a DNS provider, read once
	out := rows[:0]
	for _, n := range rows {
		ip, err := netip.ParseAddr(n.IP)
		if err != nil || !ip.Is4() {
			continue
		}
		if n.State != Asked {
			here, err := s.answeredHere(ctx, &n, ip, servers)
			if err != nil {
				return nil, err
			}
			if here {
				continue
			}
			n.Name = ""
		}
		if n.State == Removing {
			// Never add the wish or an unrelated name from Listed.
			n.drop(n.Published)
			n.drop(n.Observed...)
			if n.Pending != nil && !n.Pending.SentAt.IsZero() {
				n.drop(n.Pending.Name)
			}
		}
		n.Remove = cleanNS(n.Remove)
		n.Listed = cleanNS(n.Listed)
		n.NameServers = cleanNS(n.NameServers)
		if !dnsContact.MatchString(strings.ToLower(n.Contact)) {
			n.Contact = ""
		}
		if !dnsOwner.MatchString(n.Zone + ".") {
			n.Zone = ""
		}
		if !dnsOwner.MatchString(n.At + ".") {
			n.At = dnsnames.ReverseName(ip)
		}
		if n.Name != "" {
			n.Name, err = dnsnames.CleanHost(n.Name)
			if err != nil {
				continue
			}
			n.Remove = slices.DeleteFunc(n.Remove, func(name string) bool { return name == n.Name })
		}
		if n.Name != "" || len(n.Remove) != 0 {
			out = append(out, n)
		}
	}
	return out, nil
}

func (s *Service) answeredHere(ctx context.Context, n *Name, ip netip.Addr, servers map[string][]string) (bool, error) {
	z, err := s.zoneOf(ctx, n, ip)
	if err != nil || z == nil {
		return false, err
	}
	r := dnsnames.Reverse{Name: n.At, Zone: n.Zone, NameServers: n.NameServers, Pointers: n.Listed, Confirmed: n.ObservedAt != nil}
	if zones, ok := s.Writer.(*Zones); ok {
		// Zones.Here without its silence about a provider that cannot be read.
		ns, ok := servers[z.DNSServiceID]
		if !ok {
			ds, _, err := zones.Server(ctx, z.DNSServiceID)
			if err != nil {
				return false, powerdns.Failure{Op: "read reverse zone provider", ProviderID: z.DNSServiceID}
			}
			ns = ds.Nameservers
			servers[z.DNSServiceID] = ns
		}
		return here(*z, ip, r, ns), nil
	}
	return s.Writer.Here(z, ip, r), nil
}
