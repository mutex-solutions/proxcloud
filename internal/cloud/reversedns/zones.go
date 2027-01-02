package reversedns

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// ZonesLock also guards changes to the provider references in dns_reverse_network.
const ZonesLock = "dns-reverse-zones"

const (
	Waiting    = "WAITING"
	Live       = "LIVE"
	zoneBudget = 25 * time.Second
)

// Zones serves reverse blocks using the site's DNS engine and PowerDNS providers.
type Zones struct {
	*Service
	Engine *dnsnames.Engine
	Load   func(context.Context, string) (*externalservice.ExternalService, error)
	Place  func(context.Context, Zone, *powerdns.Service) (dnsnames.Place, error)
	// OpenPowerDNS can supply a custom PowerDNS transport.
	OpenPowerDNS func(context.Context, string) (*powerdns.Service, string, error)
}

type ZoneInput struct {
	Block        string `json:"block"`
	Zone         string `json:"zone"`
	DNSServiceID string `json:"dnsServiceId"`
	ServiceID    string `json:"serviceId"`
	NetworkID    string `json:"networkId"`
}

type ZoneName struct {
	IP          string   `json:"ip"`
	Names       []string `json:"names"`
	ProjectID   string   `json:"projectId,omitempty"`
	ProjectName string   `json:"projectName,omitempty"`
}

type Incomplete struct {
	IP      string `json:"ip"`
	Message string `json:"message"`
}

type ZoneHolder struct {
	Zone        string   `json:"zone"`
	Contact     string   `json:"contact,omitempty"`
	NameServers []string `json:"nameServers"`
	Here        bool     `json:"here"`
}

type ZoneCheck struct {
	Holder     *ZoneHolder  `json:"holder,omitempty"`
	Names      []ZoneName   `json:"names"`
	Incomplete []Incomplete `json:"incomplete"`
	Text       string       `json:"text"`
	Lines      []string     `json:"lines"`
}

// ZoneView deliberately omits the stored comparison data.
type ZoneView struct {
	Zone
	Prior          struct{}   `json:"prior,omitzero"`
	Sources        struct{}   `json:"sources,omitzero"`
	DNSServiceName string     `json:"dnsServiceName,omitempty"`
	Text           string     `json:"text"`
	Lines          []string   `json:"lines"`
	Names          []ZoneName `json:"names"`
	Error          string     `json:"error,omitempty"`
}

func zoneConflict(message string) *httpx.HTTPError {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, message)
}

func incompleteError(list []Incomplete) error {
	return zoneConflict("Not every address of the block could be verified").WithDetails(map[string]any{"incomplete": list})
}

// EligibleIP applies the same public IPv4 rule to zone setup and customer requests.
func EligibleIP(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && externalservice.PublicAddress(ip)
}

func blockIPs(block netip.Prefix) []netip.Addr {
	if !block.Addr().Is4() || block.Bits() < 24 || block.Bits() > 31 {
		return nil
	}
	ips := make([]netip.Addr, 0, 1<<(32-block.Bits()))
	for ip := block.Addr(); block.Contains(ip); ip = ip.Next() {
		ips = append(ips, ip)
	}
	return ips
}

func (s *Zones) Server(ctx context.Context, id string) (*powerdns.Service, string, error) {
	if s.OpenPowerDNS != nil {
		return s.OpenPowerDNS(ctx, id)
	}
	es, err := s.Load(ctx, id)
	if err == nil && es.IsPowerDNS() {
		if ds, err := es.PowerDNSService(); err == nil {
			return ds, es.Name, nil
		}
	}
	return nil, "", powerdns.Failure{Op: "open reverse zone provider", ProviderID: id}
}

func (s *Zones) prepare(ctx context.Context, in ZoneInput) (Zone, []netip.Addr, *powerdns.Service, error) {
	block, _ := netip.ParsePrefix(in.Block)
	name, err := powerdns.CleanReverseZone(in.Zone, block)
	if err != nil {
		return Zone{}, nil, nil, httpx.BadRequest(strings.TrimPrefix(err.Error(), "zone: "))
	}
	ips := blockIPs(block)
	if slices.ContainsFunc(ips, func(ip netip.Addr) bool { return !EligibleIP(ip) }) {
		return Zone{}, nil, nil, httpx.BadRequest("Choose a globally public IPv4 block")
	}
	z := Zone{ID: fmt.Sprintf("%s-%d", block.Addr(), block.Bits()), Block: block.String(), Zone: name,
		ServiceID: in.ServiceID, NetworkID: in.NetworkID, DNSServiceID: in.DNSServiceID, State: Waiting, Total: len(ips)}
	if err := s.scope(ctx, z, ips); err != nil {
		return z, nil, nil, err
	}
	ds, _, err := s.Server(ctx, in.DNSServiceID)
	if err != nil || len(cleanNS(ds.Nameservers)) != len(ds.Nameservers) {
		return z, nil, nil, httpx.BadRequest("Choose a PowerDNS provider with valid name servers")
	}
	return z, ips, ds, nil
}

// ZoneOver is the zone that serves another public network of the provider and covers addresses pn hands out, nil when there is none.
// Addresses that was, the same network before a change, handed out already do not count. The writer goes by the network of a zone, so the
// names of these addresses would stay requests.
func ZoneOver(zones []Zone, serviceID string, pn, was externalservice.PVEPublicNetwork) *Zone {
	for i, z := range zones {
		block, err := netip.ParsePrefix(z.Block)
		if err == nil && z.ServiceID == serviceID && z.NetworkID != pn.ID && slices.ContainsFunc(blockIPs(block), func(ip netip.Addr) bool {
			return pn.Offers(ip.String()) && !was.Offers(ip.String())
		}) {
			return &zones[i]
		}
	}
	return nil
}

func (s *Zones) scope(ctx context.Context, z Zone, ips []netip.Addr) error {
	es, err := s.Load(ctx, z.ServiceID)
	if err != nil || !es.IsProxmox() {
		return httpx.BadRequest("Choose a Proxmox service and public network")
	}
	networks := es.PVENetworkConfig().PublicNetworks
	i := slices.IndexFunc(networks, func(n externalservice.PVEPublicNetwork) bool { return n.ID == z.NetworkID })
	if i < 0 {
		return httpx.BadRequest("Choose a public network on this service")
	}
	selected := networks[i]
	cidr, _ := netip.ParsePrefix(selected.CIDR)
	pool := selected.InternetPool()
	if len(pool) == 0 || !cidr.Contains(ips[0]) || !cidr.Contains(ips[len(ips)-1]) {
		return httpx.BadRequest("Choose a block within a globally public network")
	}
	var on []Network
	if err := s.Networks.Find(ctx, pgdoc.M{"serviceId": z.ServiceID, "on": true}, &on); err != nil {
		return err
	}
	enabled := func(id string) bool {
		return slices.ContainsFunc(on, func(n Network) bool { return n.NetworkID == id })
	}
	if !enabled(z.NetworkID) {
		return zoneConflict("Switch reverse names on for this public network first")
	}
	for _, peer := range networks {
		if peer.ID == z.NetworkID || !enabled(peer.ID) {
			continue
		}
		if peer.OverlapsPool(pool) {
			return zoneConflict("The enabled public networks have overlapping pools")
		}
		if slices.ContainsFunc(ips, func(ip netip.Addr) bool { return peer.Offers(ip.String()) }) {
			return zoneConflict("The block covers addresses offered by another enabled network")
		}
	}
	return nil
}

func (s *Zones) overlaps(ctx context.Context, z Zone) (same *Zone, err error) {
	var rows []Zone
	if err := s.Service.Zones.Find(ctx, pgdoc.M{}, &rows); err != nil {
		return nil, err
	}
	block, _ := netip.ParsePrefix(z.Block)
	for _, row := range rows {
		other, err := netip.ParsePrefix(row.Block)
		if err != nil {
			return nil, err
		}
		if row.ID == z.ID && row.Zone == z.Zone && row.ServiceID == z.ServiceID && row.NetworkID == z.NetworkID && row.DNSServiceID == z.DNSServiceID {
			same = &row
		} else if block.Overlaps(other) || row.Zone == z.Zone {
			return nil, zoneConflict("This block or DNS zone overlaps another reverse zone")
		}
	}
	return same, nil
}

// Check previews the full public inventory without seeding names or writing PowerDNS.
func (s *Zones) Check(ctx context.Context, in ZoneInput) (ZoneCheck, error) {
	z, ips, ds, err := s.prepare(ctx, in)
	if err != nil {
		return ZoneCheck{}, err
	}
	if _, err := s.overlaps(ctx, z); err != nil {
		return ZoneCheck{}, err
	}
	inv, incomplete := s.inventory(ctx, z, ips, ds)
	held, err := s.holders(ctx, z)
	if err != nil {
		return ZoneCheck{}, err
	}
	var holder *ZoneHolder
	for _, ip := range ips {
		if r := inv[ip.String()]; r.Zone != "" {
			holder = &ZoneHolder{r.Zone, r.Contact, cleanNS(r.NameServers), here(z, ip, r, ds.Nameservers)}
			break
		}
	}
	lines, text := delegationText(z, ds.Nameservers, holder)
	return ZoneCheck{Holder: holder, Names: zoneNames(ips, held, pointersOf(inv)), Incomplete: incomplete, Lines: lines, Text: text}, nil
}

func (s *Zones) Create(ctx context.Context, in ZoneInput) (out ZoneView, err error) {
	err = s.Service.Zones.DB().WithAdvisoryLockWait(ctx, ZonesLock, false, 5*time.Second, func(ctx context.Context) error {
		z, ips, ds, err := s.prepare(ctx, in)
		if err != nil {
			return err
		}
		same, err := s.overlaps(ctx, z)
		if err != nil {
			return err
		}
		if same != nil && same.CopiedAt != nil {
			out, err = s.View(ctx, *same)
			return err
		}
		inv, incomplete := s.inventory(ctx, z, ips, ds)
		if len(incomplete) != 0 {
			return incompleteError(incomplete)
		}
		live, err := ds.ReverseZone(ctx, dnsnames.Site, z.Zone)
		if err != nil {
			return err
		}
		z.Prior, z.Sources = pointersOf(inv), sourcesOf(inv)
		if same != nil {
			z.CreatedAt = same.CreatedAt
		}
		if live != nil {
			// A repeat after POST can rely on the exact seed saved before that POST.
			want := z.Prior
			if same != nil && same.Prior != nil {
				want, z.Sources = same.Prior, same.Sources
			}
			z.Prior, incomplete = adoption(z, ips, live.RRSets, want)
			if len(incomplete) != 0 {
				return incompleteError(incomplete)
			}
		}
		held, err := s.holders(ctx, z)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if z.CreatedAt == nil {
			z.CreatedAt = &now
		}
		if err := s.Service.Zones.Upsert(ctx, z.ID, &z); err != nil {
			return err
		}
		block, _ := netip.ParsePrefix(z.Block)
		var seed []powerdns.RRSet
		for _, ip := range ips {
			if names := z.Prior[ip.String()]; len(names) > 0 {
				seed = append(seed, ptrSet(powerdns.NameInZone(z.Zone, block, ip), names))
			}
		}
		live, made, err := ds.CreateReverse(ctx, dnsnames.Site, z.Zone, seed)
		if err != nil {
			return err
		}
		if !made {
			z.Prior, incomplete = adoption(z, ips, live.RRSets, z.Prior)
			if len(incomplete) != 0 {
				return incompleteError(incomplete)
			}
		}
		for _, n := range zoneNames(ips, held, z.Prior) {
			if n.ProjectID != "" {
				if err := s.Keep(ctx, held[n.IP], n.Names[0]); err != nil && !errors.Is(err, ErrNotHeld) {
					return err
				}
			}
		}
		z.CopiedAt = &now
		if _, err := s.Service.Zones.Replace(ctx, z.ID, &z); err != nil {
			return err
		}
		out, err = s.View(ctx, z)
		return err
	})
	return out, err
}

func adoption(z Zone, ips []netip.Addr, sets []powerdns.RRSet, want map[string][]string) (map[string][]string, []Incomplete) {
	block, _ := netip.ParsePrefix(z.Block)
	result := make(map[string][]string, len(ips))
	var incomplete []Incomplete
	for _, ip := range ips {
		set, _ := powerdns.Find(sets, powerdns.NormalizeZone(powerdns.NameInZone(z.Zone, block, ip)), "PTR")
		got := ptrValues(set)
		if slices.ContainsFunc(want[ip.String()], func(v string) bool { return !slices.Contains(got, v) }) {
			incomplete = append(incomplete, Incomplete{ip.String(), "The existing reverse zone has a conflicting PTR set"})
		}
		result[ip.String()] = got
	}
	return result, incomplete
}

func (s *Zones) holders(ctx context.Context, z Zone) (map[string]Address, error) {
	rows, err := s.Addresses(ctx)
	return holdersOf(rows, z), err
}

func holdersOf(rows []Address, z Zone) map[string]Address {
	held := map[string]Address{}
	for _, a := range rows {
		if a.ServiceID == z.ServiceID && a.NetworkID == z.NetworkID {
			held[a.IP] = a
		}
	}
	return held
}

func zoneNames(ips []netip.Addr, held map[string]Address, sets map[string][]string) []ZoneName {
	out := []ZoneName{}
	for _, ip := range ips {
		key := ip.String()
		if names := sets[key]; len(names) > 0 {
			out = append(out, ZoneName{IP: key, Names: names, ProjectID: held[key].ProjectID})
		}
	}
	return out
}

func (s *Zones) View(ctx context.Context, z Zone) (ZoneView, error) {
	return s.view(ctx, z, func() ([]Address, error) { return s.Addresses(ctx) })
}

// Views is View of each zone, with the addresses read once.
func (s *Zones) Views(ctx context.Context, zones []Zone) ([]ZoneView, error) {
	addresses := sync.OnceValues(func() ([]Address, error) { return s.Addresses(ctx) })
	out := make([]ZoneView, 0, len(zones))
	for _, z := range zones {
		view, err := s.view(ctx, z, addresses)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *Zones) view(ctx context.Context, z Zone, addresses func() ([]Address, error)) (ZoneView, error) {
	out := ZoneView{Zone: z, Names: []ZoneName{}}
	ds, name, err := s.Server(ctx, z.DNSServiceID)
	out.DNSServiceName = name
	if err != nil {
		out.Error = msgServer
		return out, nil
	}
	live, err := ds.ReverseZone(ctx, dnsnames.Site, z.Zone)
	if err != nil || live == nil || z.CopiedAt == nil {
		out.Error = "The reverse zone is unavailable or its setup is incomplete"
		return out, nil
	}
	out.Lines, out.Text = delegationText(z, apexNS(live), firstHolder(z.Sources))
	block, _ := netip.ParsePrefix(z.Block)
	ips := blockIPs(block)
	rows, err := addresses()
	if err != nil {
		return out, err
	}
	values, _ := adoption(z, ips, live.RRSets, nil)
	out.Names = zoneNames(ips, holdersOf(rows, z), values)
	return out, nil
}

func ptrSet(owner string, names []string) powerdns.RRSet {
	set := powerdns.RRSet{Name: powerdns.NormalizeZone(owner), Type: "PTR", TTL: TTL, Records: []powerdns.Record{}}
	for _, name := range names {
		set.Records = append(set.Records, powerdns.Record{Content: powerdns.Canonical("PTR", name)})
	}
	return set
}

func ptrValues(set powerdns.RRSet) []string {
	var names []string
	for _, r := range set.Records {
		if !r.Disabled {
			names = append(names, strings.TrimSuffix(powerdns.Canonical("PTR", r.Content), "."))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// DifferentPTR is used when the old API cannot be read. It returns an address
// whose published customer name a replacement does not serve, "" when there is
// none. Operators may change the PTRs at all other addresses.
func (s *Service) DifferentPTR(ctx context.Context, z Zone, sets []powerdns.RRSet) (string, error) {
	block, err := netip.ParsePrefix(z.Block)
	if err != nil {
		return "", err
	}
	var rows []Name
	if err := s.Names.Find(ctx, pgdoc.M{"serviceId": z.ServiceID, "networkId": z.NetworkID}, &rows); err != nil {
		return "", err
	}
	for _, n := range rows {
		ip, err := netip.ParseAddr(n.IP)
		if err != nil || !block.Contains(ip) || n.Published == "" {
			continue
		}
		want := []string{n.Published}
		if n.Kept {
			want = unionNames(z.Prior[n.IP], want)
		}
		set, _ := powerdns.Find(sets, powerdns.NormalizeZone(powerdns.NameInZone(z.Zone, block, ip)), "PTR")
		if got := ptrValues(set); !slices.Equal(got, want) || len(set.Records) != len(got) {
			return n.IP, nil
		}
	}
	return "", nil
}

func (s *Zones) Zone(ctx context.Context, serviceID string, ip netip.Addr) (*Zone, error) {
	z, err := s.AddressZone(ctx, serviceID, ip)
	if errors.Is(err, ErrAmbiguous) || z != nil && z.CopiedAt == nil {
		return nil, nil
	}
	return z, err
}

func (s *Zones) Set(ctx context.Context, z *Zone, ip netip.Addr, name, from string, still func(context.Context, int) (bool, error)) (ttl int, err error) {
	block, _ := netip.ParsePrefix(z.Block)
	owner := powerdns.NameInZone(z.Zone, block, ip)
	if owner == "" {
		return 0, powerdns.Failure{Op: "find reverse record", ProviderID: z.DNSServiceID}
	}
	err = s.Service.Zones.DB().WithAdvisoryLockWait(ctx, ZonesLock, true, 5*time.Second, func(ctx context.Context) error {
		return s.edit(ctx, *z, func(ctx context.Context, p dnsnames.PowerDNS) error {
			err := p.Service.EditReverse(ctx, dnsnames.Site, p.Zone, func(sets []powerdns.RRSet) ([]powerdns.RRSet, error) {
				was, _ := powerdns.Find(sets, powerdns.NormalizeZone(owner), "PTR")
				got := ptrValues(was)
				ttl = was.TTL
				var next []powerdns.RRSet
				switch {
				case name == "" && !slices.Contains(got, from), name != "" && slices.Equal(got, []string{name}):
					if name == "" {
						ttl = 0
					}
				case len(got) == 0 || slices.Equal(got, []string{from}) && len(was.Records) == 1:
					var want []string
					if name != "" {
						want = []string{name}
					}
					next = []powerdns.RRSet{ptrSet(owner, want)}
				default:
					return nil, ErrOther
				}
				removedTTL := 0
				if len(next) > 0 && len(got) > 0 {
					removedTTL = ttl
				}
				ok, err := still(ctx, removedTTL)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, ErrChanged
				}
				if len(next) > 0 && name != "" {
					ttl = TTL
				}
				return next, nil
			})
			if err != nil || from == "" || from == name {
				return err
			}
			// Remember edits to copied names before releasing the zone lock so
			// the previous provider's unchanged names aren't re-imported.
			current, err := s.get(ctx, z.ID)
			if err != nil {
				return err
			}
			key := ip.String()
			before := current.Prior[key]
			i := slices.Index(before, from)
			if i < 0 {
				return nil // customer-only names are tracked in dns_ptr
			}
			if name == "" {
				current.Prior[key] = slices.Delete(before, i, i+1)
			} else {
				current.Prior[key] = []string{name}
			}
			_, err = s.Service.Zones.SetByID(ctx, z.ID, pgdoc.M{"prior": current.Prior}, nil)
			return err
		})
	})
	if err != nil && !errors.Is(err, ErrOther) && !errors.Is(err, ErrChanged) && !errors.Is(err, powerdns.ErrZone) {
		if f, ok := errors.AsType[powerdns.Failure](err); ok {
			return ttl, f
		}
		return ttl, powerdns.Failure{Op: "edit reverse record", ProviderID: z.DNSServiceID}
	}
	return ttl, err
}

func (s *Zones) edit(ctx context.Context, z Zone, fn func(context.Context, dnsnames.PowerDNS) error) error {
	ds, _, err := s.Server(ctx, z.DNSServiceID)
	if err != nil {
		return err
	}
	place, err := s.Place(ctx, z, ds)
	if err != nil {
		return err
	}
	_, err = s.Engine.Edit(ctx, place, dnsnames.Site, func(ctx context.Context, backend dnsnames.Backend, _ powerdns.Merge) error {
		p, ok := backend.(dnsnames.PowerDNS)
		if !ok {
			return powerdns.Failure{Op: "open reverse zone", ProviderID: z.DNSServiceID}
		}
		return fn(ctx, p)
	})
	return err
}
