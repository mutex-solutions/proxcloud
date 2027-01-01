package powerdns

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/miekg/dns"
	"golang.org/x/net/dns/dnsmessage"
)

func TestReverseZoneNames(t *testing.T) {
	const parent = "2.0.192.in-addr.arpa."
	for _, tc := range []struct{ block, name, want string }{
		{"192.0.2.0/24", "", parent}, {"192.0.2.0/24", "2.0.192.IN-ADDR.ARPA", parent},
		{"192.0.2.128/25", "", "128-255." + parent}, {"192.0.2.128/27", "", "128-159." + parent},
		{"192.0.2.128/27", "128/27." + parent, "128/27." + parent}, {"192.0.2.130/31", "", "130-131." + parent},
		{"192.0.2.0/23", "", ""}, {"192.0.2.130/32", "", ""}, {"192.0.2.130/27", "", ""}, {"2001:db8::/24", "", ""},
		{"192.0.2.0/24", "part." + parent, ""}, {"192.0.2.128/27", parent, ""}, {"192.0.2.128/27", "128." + parent, ""},
		{"192.0.2.128/27", "a.b." + parent, ""}, {"192.0.2.128/27", "part.3.0.192.in-addr.arpa.", ""},
		{"192.0.2.128/27", "part?x." + parent, ""}, {"192.0.2.128/27", strings.Repeat("a", 64) + "." + parent, ""},
	} {
		block := netip.MustParsePrefix(tc.block)
		got, err := CleanReverseZone(tc.name, block)
		if got != tc.want || (tc.want == "") != errors.Is(err, ErrZone) {
			t.Errorf("%s %q: %q, %v; want %q", block, tc.name, got, err, tc.want)
		}
		want := ""
		if tc.want != "" {
			want = "130." + strings.TrimSuffix(tc.want, ".")
		}
		if owner := NameInZone(tc.name, block, netip.MustParseAddr("192.0.2.130")); owner != want {
			t.Errorf("%s %q owner %q, want %q", block, tc.name, owner, want)
		}
	}
	if NameInZone(parent, netip.MustParsePrefix("192.0.2.0/24"), netip.MustParseAddr("192.0.3.5")) != "" {
		t.Error("accepted an address outside the block")
	}
}

func TestReverseCreateRejectsForeignSeeds(t *testing.T) {
	s := fake(t)
	const zone = "2.0.192.in-addr.arpa."
	for _, owner := range []string{"130.3.0.192.in-addr.arpa.", "*." + zone, "256." + zone} {
		set := RRSet{Name: owner, Type: "PTR", Records: []Record{{Content: "mail.example.org."}}}
		if _, made, err := s.CreateReverse(t.Context(), "site", zone, []RRSet{set}); made || !errors.Is(err, ErrZone) {
			t.Errorf("seed %s: made=%t %v", owner, made, err)
		}
	}
	for _, name := range []string{"example.org", "2.0.::ffff:192.in-addr.arpa.", "130." + zone} {
		if _, made, err := s.CreateReverse(t.Context(), "site", name, nil); made || !errors.Is(err, ErrZone) {
			t.Errorf("zone %s: made=%t %v", name, made, err)
		}
	}
}

func TestCustomerZoneCreateBody(t *testing.T) {
	s := (&api{zones: "[]"}).service(t, "ns1.example.net")
	const want = `{"account":"proxcloud:p1","kind":"Native","name":"example.org.","nameservers":["ns1.example.net."],"rrsets":[{"name":"example.org.","type":"SOA","ttl":3600,"records":[{"content":"ns1.example.net. hostmaster.example.org. 0 10800 3600 604800 3600","disabled":false}]}]}`
	s.HTTP.Transport = transport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			b, _ := r.GetBody()
			defer b.Close()
			if got, err := io.ReadAll(b); err != nil || string(got) != want {
				t.Errorf("create body: %s, %v", got, err)
			}
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	if _, err := s.Create(t.Context(), "p1", "example.org"); err != nil {
		t.Fatal(err)
	}
}

func TestFailureNeverKeepsProviderText(t *testing.T) {
	const secret = "S3CRET-XYZ"
	s := fake(t)
	s.ProviderID = "dns"
	for _, code := range []int{0, 200, 409, 422, 502} {
		s.HTTP.Transport = transport(func(*http.Request) (*http.Response, error) {
			if code == 0 {
				return nil, errors.New(secret)
			}
			return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(`{"error":"` + secret + `"}`))}, nil
		})
		_, err := s.All(t.Context())
		want := Failure{Op: "GET", ProviderID: "dns", Status: code}
		switch code {
		case 0:
			want.Reason = "the connection failed"
		case 200:
			want.Reason = "the answer is not from the PowerDNS API"
		}
		if err != want || strings.Contains(err.Error(), secret) || errors.Unwrap(err) != nil || s.SafeError(err) != want {
			t.Errorf("HTTP %d: expected only the operation, status, provider and a fixed reason, got %v", code, err)
		}
		if code == 409 || code == 422 {
			set := RRSet{Name: "www.example.org.", Type: "A", Records: []Record{{Content: "192.0.2.1"}}}
			if err := s.patch(t.Context(), "example.org.", set); !errors.Is(err, ErrZone) || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "www.example.org. (A)") {
				t.Errorf("HTTP %d: expected a local refusal that names the record, got %v", code, err)
			}
		}
	}
}

func TestAuthoritativeCheck(t *testing.T) {
	const zone = "2.0.192.in-addr.arpa."
	server := func(serial uint32, target string) string {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := &dns.Server{Listener: l, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
			if q.RecursionDesired {
				t.Error("asked for recursion")
			}
			m := new(dns.Msg).SetReply(q)
			m.Authoritative = true
			h := dns.RR_Header{Name: q.Question[0].Name, Rrtype: q.Question[0].Qtype, Class: dns.ClassINET}
			if h.Rrtype == dns.TypeSOA {
				m.Answer = []dns.RR{&dns.SOA{Hdr: h, Ns: "ns.example.org.", Mbox: `first\.last.example.org.`, Serial: serial}}
			} else if target != "" {
				m.Answer = []dns.RR{&dns.PTR{Hdr: h, Ptr: target}}
			}
			_ = w.WriteMsg(m)
		})}
		go srv.ActivateAndServe()
		t.Cleanup(func() { _ = srv.Shutdown() })
		return l.Addr().String()
	}
	good := server(9, "mail.example.org.")
	m, err := QueryFull(t.Context(), good, zone, dnsmessage.TypeSOA, false)
	if err != nil || m.Answers[0].Body.(*dnsmessage.SOAResource).MBox.String() != `first\.last.example.org.` {
		t.Fatalf("escaped SOA mailbox: %v", err)
	}
	for _, tc := range []struct {
		ns string
		ok bool
	}{
		{server(9, "MAIL.example.org."), true}, {server(8, "mail.example.org."), false},
		{server(9, "other.example.org."), false}, {server(9, ""), false}, {"127.0.0.1:1", false},
	} {
		s := &Service{Nameservers: []string{good, tc.ns}}
		if err := s.AuthoritativeCheck(t.Context(), zone, []string{"5." + zone + " mail.example.org"}); (err == nil) != tc.ok {
			t.Errorf("authoritative agreement: got %v, want ok=%t", err, tc.ok)
		}
	}
}
