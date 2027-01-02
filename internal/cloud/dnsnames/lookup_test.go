package dnsnames

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// dnsServer answers from records, "name type" to values in the form of a zone file, over TCP. raw changes an answer before
// it is sent.
func dnsServer(t *testing.T, records map[string][]string, raw func(q dnsmessage.Question, m *dnsmessage.Message)) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				var size [2]byte
				if _, err := io.ReadFull(c, size[:]); err != nil {
					return
				}
				wire := make([]byte, binary.BigEndian.Uint16(size[:]))
				if _, err := io.ReadFull(c, wire); err != nil {
					return
				}
				var m dnsmessage.Message
				if m.Unpack(wire) != nil {
					return
				}
				q := m.Questions[0]
				m.Response = true
				at := strings.TrimSuffix(q.Name.String(), ".")
				for range 20 {
					alias := records[at+" CNAME"]
					for typ, code := range questions {
						if code != q.Type && typ != "CNAME" {
							continue
						}
						for _, v := range records[at+" "+typ] {
							m.Answers = append(m.Answers, resource(t, at, typ, v))
						}
					}
					if len(alias) == 0 || q.Type == dnsmessage.TypeCNAME {
						break
					}
					at = strings.TrimSuffix(alias[0], ".")
				}
				if len(m.Answers) > 40 {
					m.Answers = m.Answers[:40]
				}
				if raw != nil {
					raw(q, &m)
				}
				if wire, err = m.Pack(); err != nil {
					return
				}
				binary.BigEndian.PutUint16(size[:], uint16(len(wire)))
				_, _ = c.Write(append(size[:], wire...))
			}()
		}
	}()
	return l.Addr().String()
}

func resource(t *testing.T, name, typ, v string) dnsmessage.Resource {
	host := func(s string) dnsmessage.Name { return dnsmessage.MustNewName(s) }
	r := dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: host(name + "."), Type: questions[typ], Class: dnsmessage.ClassINET, TTL: 60}}
	f := strings.Fields(v)
	switch typ {
	case "A":
		r.Body = &dnsmessage.AResource{A: [4]byte(net.ParseIP(v).To4())}
	case "CNAME":
		r.Body = &dnsmessage.CNAMEResource{CNAME: host(v)}
	case "NS":
		r.Body = &dnsmessage.NSResource{NS: host(v)}
	case "PTR":
		r.Body = &dnsmessage.PTRResource{PTR: host(v)}
	case "SOA":
		r.Body = &dnsmessage.SOAResource{NS: host(v), MBox: host(v)}
	case "MX":
		r.Body = &dnsmessage.MXResource{Pref: 10, MX: host(f[1])}
	case "TXT":
		r.Body = &dnsmessage.TXTResource{TXT: strings.SplitAfter(v, "~")}
	case "CAA":
		r.Body = &dnsmessage.UnknownResource{Type: typeCAA, Data: append([]byte{0, 5}, "issue"+v...)}
	case "DS":
		r.Body = &dnsmessage.UnknownResource{Type: typeDS, Data: []byte{1, 2, 3}}
	default:
		t.Errorf("no resource of type %s", typ)
	}
	return r
}

func TestProvesCNAME(t *testing.T) {
	const name, target = "api.example.org", "xfd-123.edge.example.net."
	records := map[string][]string{name + " CNAME": {target}}
	right := dnsServer(t, records, nil)
	negative := dnsServer(t, nil, nil)
	old := dnsServer(t, map[string][]string{name + " CNAME": {"xfd-456.edge.example.net."}}, nil)
	reply := func(change func(*dnsmessage.Message)) string {
		return dnsServer(t, records, func(_ dnsmessage.Question, m *dnsmessage.Message) { change(m) })
	}
	failed := reply(func(m *dnsmessage.Message) { m.RCode = dnsmessage.RCodeServerFailure })
	nx := reply(func(m *dnsmessage.Message) { m.RCode = dnsmessage.RCodeNameError })
	check := func(want, unknown bool, servers ...string) {
		t.Helper()
		e := &Engine{Resolvers: func(_ context.Context, project string) ([]string, error) {
			if project != "p" {
				t.Fatalf("asked for another project's resolvers: %s", project)
			}
			return servers, nil
		}}
		got, err := e.ProvesCNAME(t.Context(), "p", name+".", "XFD-123.edge.example.net")
		if got != want || (err != nil) != unknown || err != nil && err != errNoAnswer {
			t.Fatalf("got %v, %v; want proof=%v unknown=%v", got, err, want, unknown)
		}
	}
	check(true, false, right)
	check(true, false, failed, right)
	check(false, true, failed, reply(func(m *dnsmessage.Message) { m.ID++ }))
	check(false, false, negative)
	check(false, false, right, negative)
	check(false, false, nx, right)
	check(false, false, right, old)
	check(false, false, reply(func(m *dnsmessage.Message) { m.Answers[0].Header.Name = dnsmessage.MustNewName("other.example.org.") }))
	check(false, false, reply(func(m *dnsmessage.Message) { m.Answers[0].Header.Class = dnsmessage.ClassCHAOS }))
	check(false, false, reply(func(m *dnsmessage.Message) { m.Answers = append(m.Answers, m.Answers[0]) }))
	check(false, false, reply(func(m *dnsmessage.Message) {
		m.Answers = append(m.Answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Class: dnsmessage.ClassINET, Name: dnsmessage.MustNewName("example.org.")},
			Body:   &dnsmessage.UnknownResource{Type: 39, Data: []byte{0}},
		})
	}))
	check(false, false, reply(func(m *dnsmessage.Message) {
		m.Answers = append(m.Answers, resource(t, name, "CNAME", "other.example.org."))
	}))
	check(false, false, reply(func(m *dnsmessage.Message) {
		m.Answers = []dnsmessage.Resource{resource(t, name, "CNAME", "other.example.org."), resource(t, "other.example.org", "CNAME", target)}
	}))
	check(false, false, reply(func(m *dnsmessage.Message) { m.Answers = []dnsmessage.Resource{resource(t, name, "A", "192.0.2.1")} }))

	l, err := net.Listen("tcp", "127.0.0.1:0") // a resolver that never replies
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	servers := []string{l.Addr().String()}
	e := &Engine{Resolvers: func(context.Context, string) ([]string, error) { return servers, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if ok, err := e.ProvesCNAME(ctx, "p", name, target); ok || err != errNoAnswer {
		t.Fatalf("timeout counted as an answer: %v %v", ok, err)
	}
	servers = append(servers, right)
	ctx, stop := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer stop()
	if ok, err := e.ProvesCNAME(ctx, "p", name, target); !ok || err != nil {
		t.Fatalf("timeout hid a conclusive reply: %v %v", ok, err)
	}
}

func TestLookup(t *testing.T) {
	r := dnsServer(t, map[string][]string{
		"example.org SOA": {"ns1.example.net."}, "example.org NS": {"b.ns.cloudflare.com.", "A.ns.cloudflare.com."}, "example.org DS": {"x"},
		"example.org A": {"192.0.2.1"}, "www.example.org CNAME": {"shop.example.net."}, "shop.example.net A": {"192.0.2.7"},
		"example.net SOA": {"ns1.example.net."}, "example.net NS": {"ns1.example.net."},
		"2.0.192.in-addr.arpa SOA": {"ns.provider.example."}, "2.0.192.in-addr.arpa NS": {"ns.provider.example."},
		"5.2.0.192.in-addr.arpa PTR": {"mail.example.org."},
		// Nonsense a hostile server can send.
		"bad.example SOA": {"ns.bad.example."}, "bad.example NS": {"<script>.example.", "ok.bad.example."},
	}, nil)
	for name, want := range map[string]Hosted{
		"Example.org.":           {Name: "example.org", Zone: "example.org", NameServers: []string{"a.ns.cloudflare.com", "b.ns.cloudflare.com"}, Provider: "cloudflare", Signed: true, Addresses: []string{"192.0.2.1"}},
		"www.example.org":        {Name: "www.example.org", Zone: "example.org", NameServers: []string{"a.ns.cloudflare.com", "b.ns.cloudflare.com"}, Provider: "cloudflare", Signed: true, Alias: "shop.example.net", Addresses: []string{"192.0.2.7"}},
		"shop.example.net":       {Name: "shop.example.net", Zone: "example.net", NameServers: []string{"ns1.example.net"}, Addresses: []string{"192.0.2.7"}},
		"5.2.0.192.in-addr.arpa": {Name: "5.2.0.192.in-addr.arpa", Zone: "2.0.192.in-addr.arpa", NameServers: []string{"ns.provider.example"}, Pointer: []string{"mail.example.org."}},
		"nobody.example":         {Name: "nobody.example", NameServers: []string{}},
		"db.lan.example.net":     {Name: "db.lan.example.net", Zone: "example.net", NameServers: []string{"ns1.example.net"}}, // only the operator's network has it
		"bad.example":            {Name: "bad.example", Zone: "bad.example", NameServers: []string{"ok.bad.example"}},
	} {
		// The first resolver does not answer: the second counts.
		got, err := Lookup(t.Context(), []string{"127.0.0.1:1", r}, name)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v %v\nwant %+v", name, got, err, want)
		}
	}
	if _, err := Lookup(t.Context(), []string{"127.0.0.1:1"}, "example.org"); err == nil {
		t.Error("no resolver answered, and that was an answer")
	}
	for _, name := range []string{"", "org", "192.0.2.1:53/x", "a b.org"} {
		if _, err := Lookup(t.Context(), []string{r}, name); err == nil {
			t.Errorf("looked up %q", name)
		}
	}
}

func TestResolve(t *testing.T) {
	first := dnsServer(t, map[string][]string{
		"mx.example.org CNAME": {"actual.example.org."}, "actual.example.org A": {"192.0.2.1"},
		"example.org MX": {"10 MX.Example.Org."},
	}, func(q dnsmessage.Question, m *dnsmessage.Message) {
		if q.Name.String() == "mx.example.org." {
			m.Answers = m.Answers[:1] // resolver did not follow the alias
		}
	})
	second := dnsServer(t, map[string][]string{
		"mx.example.org A": {"192.0.2.1", "192.0.2.2"}, "example.org MX": {"10 mx.example.org."},
	}, nil)
	negative := dnsServer(t, nil, func(_ dnsmessage.Question, m *dnsmessage.Message) { m.RCode = dnsmessage.RCodeNameError })
	unavailable := dnsServer(t, nil, func(_ dnsmessage.Question, m *dnsmessage.Message) { m.RCode = dnsmessage.RCodeServerFailure })
	for _, tt := range []struct {
		resolvers []string
		name, typ string
		want      []string
	}{
		{[]string{first, negative}, "MX.Example.ORG.", "A", []string{"192.0.2.1"}},
		{[]string{first, unavailable, second}, "mx.example.org", "A", []string{"192.0.2.1", "192.0.2.2"}},
		{[]string{first, second}, "example.org", "MX", []string{"10 mx.example.org."}},
		{[]string{unavailable, negative}, "fresh.example.org", "A", nil},
	} {
		got, err := Resolve(t.Context(), tt.resolvers, tt.name, tt.typ)
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s %s = %v, %v; want %v", tt.name, tt.typ, got, err, tt.want)
		}
	}
	if _, err := Resolve(t.Context(), []string{unavailable}, "example.org", "MX"); err != errNoAnswer {
		t.Fatalf("no resolver answered: %v", err)
	}
}

// What a resolver sends beside the question counts for nothing, and an alias that goes round ends.
func TestHostileAnswers(t *testing.T) {
	r := dnsServer(t, map[string][]string{
		"loop.example.org CNAME": {"loop2.example.org."}, "loop2.example.org CNAME": {"loop.example.org."},
		"free.example.org A": nil,
	}, func(q dnsmessage.Question, m *dnsmessage.Message) {
		if strings.HasPrefix(q.Name.String(), "free.") {
			m.Answers = append(m.Answers, resource(t, "other.example.org", "A", "192.0.2.1"))
			odd := resource(t, "free.example.org", "A", "192.0.2.1")
			odd.Header.Class = dnsmessage.ClassCHAOS
			m.Answers = append(m.Answers, odd)
		}
		if strings.HasPrefix(q.Name.String(), "wrongid.") {
			m.ID++
		}
		if strings.HasPrefix(q.Name.String(), "short.") {
			m.Answers = append(m.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: q.Name, Type: typeCAA, Class: dnsmessage.ClassINET},
				Body: &dnsmessage.UnknownResource{Type: typeCAA, Data: []byte{0, 200, 'x'}}})
		}
	})
	if found, _, err := ask(t.Context(), r, "free.example.org", "A"); err != nil || len(found) != 0 {
		t.Errorf("records of another name or class: %q %v", found, err)
	}
	if found, _, err := ask(t.Context(), r, "short.example.org", "CAA"); err != nil || len(found) != 0 {
		t.Errorf("a cut off CAA record: %q %v", found, err)
	}
	for _, name := range []string{"loop.example.org", "wrongid.example.org"} {
		if found, _, err := ask(t.Context(), r, name, "A"); err == nil {
			t.Errorf("%s: %q, want an error", name, found)
		}
	}
}

// A record that lies elsewhere stands when every resolver that answers shows it.
func TestAPublicRecordIsRight(t *testing.T) {
	right := dnsServer(t, map[string][]string{
		"www.example.org CNAME": {"shop.example.net."}, "shop.example.net A": {"192.0.2.1"}, "example.org MX": {"10 mail.example.org."},
		"example.org TXT": {"v=spf1 include:news.example ~ip4:192.0.2.1 -all", "his", "ou~rs"}, "example.org CAA": {"letsencrypt.org"},
	}, nil)
	old := dnsServer(t, map[string][]string{"www.example.org A": {"192.0.2.9"}}, nil)
	const dead = "127.0.0.1:1"
	for _, tt := range []struct {
		n               *Name
		resolvers       []string
		right, answered bool
	}{
		{row("a", "www.example.org", "A", "192.0.2.1"), []string{right}, true, true},
		{row("a", "www.example.org", "A", "192.0.2.1"), []string{right, dead}, true, true},
		{row("a", "www.example.org", "A", "192.0.2.1"), []string{right, old}, false, true},
		{row("a", "www.example.org", "A", "192.0.2.2"), []string{right}, false, true},
		{row("a", "www.example.org", "A", "192.0.2.1"), []string{dead}, false, false},
		{row("a", "example.org", "MX", "10 mail.example.org."), []string{right}, true, true},
		{row("a", "example.org", "TXT", "ou~rs"), []string{right}, true, true},
		{row("a", "example.org", "TXT", "none"), []string{right}, false, true},
		{row("a", "example.org", "CAA", `0 issue "letsencrypt.org"`), []string{right}, true, true},
		{row("a", "example.org", "TXT", "v=spf1 -all"), []string{right}, true, true},
		{row("a", "example.org", "TXT", "v=spf1 ip4:192.0.2.5 -all"), []string{right}, false, true},
	} {
		ok, answered, _ := shows(context.Background(), tt.resolvers, tt.n)
		if ok != tt.right || answered != tt.answered {
			t.Errorf("%s %s %q: right %t, answered %t", tt.n.FQDN, tt.n.Type, tt.n.Want, ok, answered)
		}
	}
}

// A resolver that takes the question and never answers costs its time once, not once for each question.
func TestAResolverThatHangs(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0") // nobody accepts
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	r := dnsServer(t, map[string][]string{"example.org SOA": {"ns1.example.net."}, "example.org NS": {"ns1.example.net."}, "a.b.example.org A": {"192.0.2.1"}}, nil)
	start := time.Now()
	got, err := Lookup(t.Context(), []string{l.Addr().String(), r}, "a.b.example.org")
	if err != nil || got.Zone != "example.org" || len(got.Addresses) != 1 {
		t.Errorf("after %s: %+v %v", time.Since(start), got, err)
	}
}
