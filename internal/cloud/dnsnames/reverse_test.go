package dnsnames

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func TestCleanHost(t *testing.T) {
	for in, want := range map[string]string{"  Mail.Example.ORG. ": "mail.example.org", "BÜCHER.de": "xn--bcher-kva.de"} {
		if got, err := CleanHost(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	for _, name := range []string{"", "local", "192.0.2.1", "::1", "*.example.org", "a_b.example.org", "example.ARPA.", "a..org", "mail.org..", "bad/host.org", strings.Repeat("a.", 127) + "org"} {
		if _, err := CleanHost(name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

const reverseZone = "2.0.192.in-addr.arpa"
const reverseOwner = "130." + reverseZone

func TestLookupReverse(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.130")
	if ReverseName(ip) != reverseOwner || ReverseName(netip.MustParseAddr("2001:db8::1")) != "" {
		t.Fatal("reverse owner")
	}
	for _, tc := range []struct{ zone, via string }{
		{reverseZone, ""}, {"128-159." + reverseZone, ""}, {"128/27." + reverseZone, "hop.example.net"}, {"other.example.org", ""},
	} {
		at := "130." + tc.zone
		records := map[string][]string{
			at + " PTR":      {"TWO.example.org.", "one.example.org."},
			tc.zone + " SOA": {`first\.last.example.org.`},
			tc.zone + " NS":  {"b.example.org.", "<bad>.example.org.", "A.example.org."},
		}
		if tc.via != "" {
			records[reverseOwner+" CNAME"] = []string{tc.via + "."}
			records[tc.via+" CNAME"] = []string{at + "."}
		} else if at != reverseOwner {
			records[reverseOwner+" CNAME"] = []string{at + "."}
		}
		full := dnsServer(t, records, nil)
		split := dnsServer(t, records, func(q dnsmessage.Question, m *dnsmessage.Message) {
			if q.Type == dnsmessage.TypePTR && m.Answers[0].Header.Type == dnsmessage.TypeCNAME {
				m.Answers = m.Answers[:1] // the next owner needs a new question
			} else {
				slices.Reverse(m.Answers)
			}
		})
		r, err := LookupReverse(t.Context(), []string{"127.0.0.1:1", split, full}, ip)
		if err != nil || !r.Confirmed || r.Name != at || r.Zone != tc.zone || r.Contact != "first.last@example.org" ||
			!slices.Equal(r.Pointers, []string{"one.example.org", "two.example.org"}) || !slices.Equal(r.NameServers, []string{"a.example.org", "b.example.org"}) {
			t.Errorf("%s: %+v %v", tc.zone, r, err)
		}
	}
}

func TestReverseNeedsDefiniteAnswer(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.130")
	resolver := func(change func(*dnsmessage.Message)) string {
		return dnsServer(t, map[string][]string{reverseZone + " SOA": {"<bad>.example.org."}}, func(q dnsmessage.Question, m *dnsmessage.Message) {
			if q.Type == dnsmessage.TypePTR {
				change(m)
			}
		})
	}
	nx := resolver(func(m *dnsmessage.Message) { m.RCode = dnsmessage.RCodeNameError })
	nodata := resolver(func(m *dnsmessage.Message) {
		m.Authorities = []dnsmessage.Resource{resource(t, reverseZone, "SOA", "ns.example.org.")}
	})
	if r, err := LookupReverse(t.Context(), []string{nx, nodata}, ip); err != nil || !r.Confirmed || len(r.Pointers) != 0 || r.Contact != "" {
		t.Fatalf("confirmed negative: %+v %v", r, err)
	}
	positive := dnsServer(t, map[string][]string{reverseOwner + " PTR": {"mail.example.org."}}, nil)
	other := dnsServer(t, map[string][]string{reverseOwner + " PTR": {"other.example.org."}}, nil)
	if r, err := LookupReverse(t.Context(), []string{positive, other}, ip); err == nil || r.Confirmed {
		t.Errorf("different PTR sets: %+v %v", r, err)
	}
	// Where the records stand is known all the same, unless a resolver differs in that too.
	zone := func(ns, ptr string) string {
		return dnsServer(t, map[string][]string{reverseOwner + " PTR": {ptr}, reverseZone + " SOA": {"ops.example.org."}, reverseZone + " NS": {ns}}, nil)
	}
	was, is, away := zone("ns.example.org.", "old.example.org."), zone("ns.example.org.", "new.example.org."), zone("ns.example.net.", "new.example.org.")
	if r, err := LookupReverse(t.Context(), []string{was, is}, ip); err == nil || r.Confirmed || r.Pointers != nil || r.Name != reverseOwner || r.Zone != reverseZone || !slices.Equal(r.NameServers, []string{"ns.example.org"}) {
		t.Errorf("different PTR sets in one zone: %+v %v", r, err)
	}
	if r, err := LookupReverse(t.Context(), []string{was, is, away}, ip); err == nil || r.Zone != "" {
		t.Errorf("different name servers: %+v %v", r, err)
	}
	for why, other := range map[string]string{
		"empty":     resolver(func(*dnsmessage.Message) {}),
		"servfail":  resolver(func(m *dnsmessage.Message) { m.RCode = dnsmessage.RCodeServerFailure }),
		"refused":   resolver(func(m *dnsmessage.Message) { m.RCode = dnsmessage.RCodeRefused }),
		"truncated": resolver(func(m *dnsmessage.Message) { m.Truncated = true }),
		"wrong soa": resolver(func(m *dnsmessage.Message) {
			m.Authorities = []dnsmessage.Resource{resource(t, "other.example.org", "SOA", "ns.example.org.")}
		}),
		"bad pointer": dnsServer(t, map[string][]string{reverseOwner + " PTR": {"mail.example.org.", "<bad>.example.org."}}, nil),
		"bad alias":   dnsServer(t, map[string][]string{reverseOwner + " CNAME": {"128/27.example.org."}, "128/27.example.org PTR": {"mail.example.org."}}, nil),
		"loop":        dnsServer(t, map[string][]string{reverseOwner + " CNAME": {reverseOwner + "."}}, nil),
	} {
		for _, resolvers := range [][]string{{other}, {nx, other}} {
			if r, err := LookupReverse(t.Context(), resolvers, ip); err == nil || r.Confirmed {
				t.Errorf("%s: %+v %v", why, r, err)
			}
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if r, err := LookupReverse(ctx, []string{l.Addr().String()}, ip); err == nil || r.Confirmed {
		t.Errorf("timeout: %+v %v", r, err)
	}
}

func TestPointsAt(t *testing.T) {
	ip := netip.MustParseAddr("192.0.2.130")
	const host = "mail.example.org"
	chain := func(hops int) string {
		records := map[string][]string{}
		at := host
		for i := range hops {
			next := fmt.Sprintf("alias%d.example.org", i)
			records[at+" CNAME"] = []string{next + "."}
			at = next
		}
		records[at+" A"] = []string{"192.0.2.7", ip.String()}
		return dnsServer(t, records, func(_ dnsmessage.Question, m *dnsmessage.Message) {
			if m.Answers[0].Header.Type == dnsmessage.TypeCNAME {
				m.Answers = m.Answers[:1]
			}
		})
	}
	right := chain(maxAliases)
	wrong := dnsServer(t, map[string][]string{host + " A": {"192.0.2.7"}}, nil)
	const dead = "127.0.0.1:1"
	for _, tc := range []struct {
		resolvers []string
		ok, fails bool
	}{
		{[]string{dead, right}, true, false}, {[]string{right, wrong}, false, false},
		{[]string{dead}, false, true}, {[]string{chain(maxAliases + 1)}, false, true},
	} {
		if got, err := PointsAt(t.Context(), tc.resolvers, host, ip); got != tc.ok || (err != nil) != tc.fails {
			t.Errorf("PointsAt: %t %v, want %t, error=%t", got, err, tc.ok, tc.fails)
		}
	}
}
