package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// Reverse describes the terminal owner of an address's PTR set. Names omit the root dot.
type Reverse struct {
	Name        string
	Pointers    []string
	Zone        string
	NameServers []string
	Contact     string
	Confirmed   bool // a complete set, or a definite negative answer
}

func ReverseName(ip netip.Addr) string {
	if !ip.Is4() {
		return ""
	}
	a := ip.As4()
	return fmt.Sprintf("%d.%d.%d.%d.in-addr.arpa", a[3], a[2], a[1], a[0])
}

// CleanHost accepts host names, not the wildcard and service labels allowed in a zone editor.
func CleanHost(name string) (string, error) {
	host, err := cleanName(name)
	_, ipErr := netip.ParseAddr(host)
	if err != nil || ipErr == nil || strings.ContainsAny(host, "*_") || strings.HasSuffix(host, ".arpa") {
		return "", httpx.BadRequest("Enter a host name, such as mail.example.org")
	}
	return host, nil
}

func queryFull(ctx context.Context, resolver, name string, typ dnsmessage.Type) (dnsmessage.Message, error) {
	return powerdns.QueryFull(ctx, resolver, name+".", typ, true)
}

var (
	errIncomplete = errors.New("incomplete DNS answer")
	reverseAlias  = regexp.MustCompile(`^([a-z0-9_/-]{1,63}\.)+in-addr\.arpa\.$`)
	mailbox       = regexp.MustCompile(`^([a-zA-Z0-9_+-]+(?:\\\.[a-zA-Z0-9_+-]+)*)\.(.+)\.$`)
)

// terminal follows the chain in the reply first. A CNAME alone is not evidence
// that the target has no record: ask for it on the same resolver.
func terminal(ctx context.Context, resolver, name string, typ dnsmessage.Type) (string, []string, error) {
	seen := map[string]bool{}
	for {
		m, err := queryFull(ctx, resolver, name, typ)
		if err != nil {
			if len(seen) == 0 && errors.Is(err, powerdns.ErrResolverUnavailable) {
				return "", nil, errNoAnswer
			}
			return "", nil, errIncomplete
		}
		asked := name
		for {
			found, next, err := recordsAt(m.Answers, name, typ)
			if err != nil {
				return "", nil, err
			}
			if next != "" {
				if len(found) != 0 || len(seen) == maxAliases || seen[name] {
					return "", nil, errIncomplete
				}
				seen[name] = true
				name = strings.TrimSuffix(next, ".")
				continue
			}
			if len(found) > 0 {
				if m.RCode != dnsmessage.RCodeSuccess {
					return "", nil, errIncomplete
				}
				slices.Sort(found)
				return name, slices.Compact(found), nil
			}
			if name != asked {
				break
			}
			if len(m.Answers) == 0 && (m.RCode == dnsmessage.RCodeNameError || typ == dnsmessage.TypeA || negativeSOA(m, name)) {
				return name, nil, nil
			}
			return "", nil, errIncomplete
		}
	}
}

func recordsAt(answers []dnsmessage.Resource, name string, typ dnsmessage.Type) (found []string, next string, err error) {
	for _, rr := range answers {
		if rr.Header.Class != dnsmessage.ClassINET || !strings.EqualFold(rr.Header.Name.String(), name+".") {
			continue
		}
		if c, ok := rr.Body.(*dnsmessage.CNAMEResource); ok {
			target := strings.ToLower(c.CNAME.String())
			if next != "" && next != target || !hostName.MatchString(target) && !reverseAlias.MatchString(target) {
				return nil, "", errIncomplete
			}
			next = target
		} else if rr.Header.Type == typ {
			switch r := rr.Body.(type) {
			case *dnsmessage.PTRResource:
				ptr := strings.ToLower(r.PTR.String())
				if !hostName.MatchString(ptr) { // never copy only part of a set
					return nil, "", errIncomplete
				}
				found = append(found, strings.TrimSuffix(ptr, "."))
			case *dnsmessage.AResource:
				found = append(found, netip.AddrFrom4(r.A).String())
			}
		}
	}
	return found, next, nil
}

func negativeSOA(m dnsmessage.Message, name string) bool {
	for _, rr := range m.Authorities {
		if rr.Header.Class == dnsmessage.ClassINET && rr.Header.Type == dnsmessage.TypeSOA {
			zone := strings.ToLower(rr.Header.Name.String())
			if zone == "." || strings.HasSuffix("."+name+".", "."+zone) {
				return true
			}
		}
	}
	return false
}

// LookupReverse requires agreement from all answering resolvers, including on
// where the records stand. An incomplete reply must never confirm a removal.
// When they differ in the pointers alone, the error comes with where the records
// stand, which is not in doubt.
func LookupReverse(ctx context.Context, resolvers []string, ip netip.Addr) (Reverse, error) {
	name := ReverseName(ip)
	if name == "" {
		return Reverse{}, httpx.BadRequest("Enter an IPv4 address")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var out Reverse
	split := false
	for _, resolver := range resolvers {
		at, pointers, err := terminal(ctx, resolver, name, dnsmessage.TypePTR)
		if errors.Is(err, errNoAnswer) {
			continue
		}
		if err != nil {
			return Reverse{}, err
		}
		r := Reverse{Name: at, Pointers: pointers}
		if err := r.authority(ctx, resolver); err != nil {
			return Reverse{}, errIncomplete
		}
		if out.Confirmed && (out.Name != r.Name || out.Zone != r.Zone || !slices.Equal(out.NameServers, r.NameServers)) {
			return Reverse{}, errIncomplete
		}
		split = split || out.Confirmed && !slices.Equal(out.Pointers, r.Pointers)
		r.Confirmed = true
		out = r
	}
	if !out.Confirmed {
		return Reverse{}, errNoAnswer
	}
	if split {
		return Reverse{Name: out.Name, Zone: out.Zone, NameServers: out.NameServers, Contact: out.Contact}, errIncomplete
	}
	return out, nil
}

func (r *Reverse) authority(ctx context.Context, resolver string) error {
	for zone, i := r.Name, 0; strings.Contains(zone, ".") && i < maxLabels; i++ {
		m, err := queryFull(ctx, resolver, zone, dnsmessage.TypeSOA)
		if err != nil {
			return err
		}
		for _, rr := range m.Answers {
			soa, ok := rr.Body.(*dnsmessage.SOAResource)
			if !ok || rr.Header.Class != dnsmessage.ClassINET || !strings.EqualFold(rr.Header.Name.String(), zone+".") {
				continue
			}
			r.Zone = zone
			if parts := mailbox.FindStringSubmatch(soa.MBox.String()); parts != nil && recordName.MatchString(strings.ToLower(parts[2])) && !strings.ContainsAny(parts[2], "*_") {
				r.Contact = strings.ReplaceAll(parts[1], `\.`, ".") + "@" + strings.ToLower(parts[2])
			}
			ns, err := queryFull(ctx, resolver, zone, dnsmessage.TypeNS)
			if err != nil {
				return err
			}
			for _, a := range ns.Answers {
				if a.Header.Type == dnsmessage.TypeNS && a.Header.Class == dnsmessage.ClassINET && strings.EqualFold(a.Header.Name.String(), zone+".") {
					if v, ok := value("NS", a.Body); ok {
						r.NameServers = append(r.NameServers, v)
					}
				}
			}
			slices.Sort(r.NameServers)
			r.NameServers = slices.Compact(r.NameServers)
			return nil
		}
		_, zone, _ = strings.Cut(zone, ".")
	}
	return nil
}

// PointsAt checks only for membership: the host may have more than one address.
func PointsAt(ctx context.Context, resolvers []string, host string, ip netip.Addr) (bool, error) {
	host, err := CleanHost(host)
	if err != nil {
		return false, err
	}
	if !ip.Is4() {
		return false, httpx.BadRequest("Enter an IPv4 address")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	answered := false
	for _, resolver := range resolvers {
		_, addresses, err := terminal(ctx, resolver, host, dnsmessage.TypeA)
		if errors.Is(err, errNoAnswer) {
			continue
		}
		if err != nil || !slices.Contains(addresses, ip.String()) {
			return false, err
		}
		answered = true
	}
	if !answered {
		return false, errNoAnswer
	}
	return true, nil
}
