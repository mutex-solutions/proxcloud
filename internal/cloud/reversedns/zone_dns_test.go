package reversedns

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

// The name servers of the zone are not asked: one that lags behind a write does not make the zone the provider's.
func TestHereGoesByTheDelegation(t *testing.T) {
	zones := &Zones{OpenPowerDNS: func(context.Context, string) (*powerdns.Service, string, error) {
		return &powerdns.Service{Nameservers: []string{"ns1.site.invalid.", "ns2.site.invalid."}}, "DNS", nil
	}}
	z := &Zone{Block: "192.0.2.0/24", Zone: "2.0.192.in-addr.arpa."}
	answer := dnsnames.Reverse{Name: "7.2.0.192.in-addr.arpa", Zone: "2.0.192.in-addr.arpa", NameServers: []string{"ns1.site.invalid", "ns2.site.invalid"}, Confirmed: true}
	if !zones.Here(z, netip.MustParseAddr("192.0.2.7"), answer) {
		t.Error("the delegated zone is not ours")
	}
	answer.NameServers = []string{"ns.provider.invalid"}
	if zones.Here(z, netip.MustParseAddr("192.0.2.7"), answer) {
		t.Error("the provider's zone is ours")
	}
}

func TestParentDelegation(t *testing.T) {
	const parent = "2.0.192.in-addr.arpa."
	const child = "0/31." + parent
	z := Zone{Block: "192.0.2.0/31", Zone: child}
	ips := blockIPs(netip.MustParsePrefix(z.Block))
	for _, tc := range []struct {
		name                            string
		other, ds, missingAlias, broken bool
		wantCount                       int
	}{
		{name: "delegated", wantCount: 2},
		{name: "ds owned by the parent", ds: true, wantCount: 2},
		{name: "one missing alias", missingAlias: true, wantCount: 1},
		{name: "moved", other: true},
		{name: "unverified", broken: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			_, port, _ := net.SplitHostPort(l.Addr().String())
			remote := &dns.Server{Listener: l, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
				a := q.Question[0]
				m := new(dns.Msg).SetReply(q)
				m.Authoritative = true
				h := dns.RR_Header{Name: a.Name, Rrtype: a.Qtype, Class: dns.ClassINET}
				soa := &dns.SOA{Hdr: dns.RR_Header{Name: parent, Rrtype: dns.TypeSOA, Class: dns.ClassINET}, Ns: "127.0.0.1.", Mbox: "dns.example.org.", Serial: 1}
				switch {
				case a.Name == parent && a.Qtype == dns.TypeSOA:
					m.Answer = []dns.RR{soa}
				case a.Name == parent && a.Qtype == dns.TypeNS:
					m.Answer = []dns.RR{&dns.NS{Hdr: h, Ns: "127.0.0.1."}}
				case a.Name == child && a.Qtype == dns.TypeNS:
					if q.RecursionDesired {
						t.Error("used a recursive child NS answer")
					}
					m.Authoritative = false
					ns := "127.0.0.1."
					if tc.other {
						ns = "ns.other.example.org."
					}
					if tc.broken {
						m.Rcode = dns.RcodeServerFailure
					} else {
						m.Ns = []dns.RR{&dns.NS{Hdr: h, Ns: ns}}
					}
				case a.Name == child && a.Qtype == dns.TypeDS && tc.ds:
					m.Answer = []dns.RR{&dns.DS{Hdr: h, KeyTag: 1, Algorithm: 8, DigestType: 2, Digest: strings.Repeat("11", 32)}}
				case a.Qtype == dns.TypeCNAME && !(tc.missingAlias && strings.HasPrefix(a.Name, "1.")):
					label, _, _ := strings.Cut(a.Name, ".")
					m.Answer = []dns.RR{&dns.CNAME{Hdr: h, Target: label + "." + child}}
				default:
					m.Ns = []dns.RR{soa}
				}
				_ = w.WriteMsg(m)
			})}
			go remote.ActivateAndServe()
			t.Cleanup(func() { _ = remote.Shutdown() })
			d, err := delegationOf(t.Context(), z, &powerdns.Service{DNSPort: port}, []string{l.Addr().String()}, []string{"127.0.0.1"}, ips)
			if errors.Is(err, errDelegation) != tc.broken || d.count != tc.wantCount || (d.ready && err == nil) != (tc.wantCount == 2) || d.ds != tc.ds || d.pointsHere != (!tc.other && !tc.broken) {
				t.Fatalf("delegation: %+v, %v", d, err)
			}
		})
	}
}

func TestAdoptOnlyMatchingPTRInventory(t *testing.T) {
	z := Zone{Block: "192.0.2.0/31", Zone: "0-1.2.0.192.in-addr.arpa."}
	ips := blockIPs(netip.MustParsePrefix(z.Block))
	sets := []powerdns.RRSet{ptrSet("0."+z.Zone, []string{"node.example.org", "mail.example.org"})}
	got, refused := adoption(z, ips, sets, map[string][]string{"192.0.2.0": {"node.example.org"}})
	if len(refused) != 0 || !slices.Equal(got["192.0.2.0"], []string{"mail.example.org", "node.example.org"}) {
		t.Fatalf("superset: %v, %v", got, refused)
	}
	if _, refused = adoption(z, ips, sets, map[string][]string{"192.0.2.0": {"different.example.org"}}); len(refused) != 1 {
		t.Fatalf("conflict: %v", refused)
	}
}
