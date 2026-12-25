package dnsnames

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

func rrset(name, typ string, contents ...string) powerdns.RRSet {
	s := powerdns.RRSet{Name: name, Type: typ, TTL: 600}
	for _, c := range contents {
		off := strings.HasPrefix(c, "off:")
		s.Records = append(s.Records, powerdns.Record{Content: strings.TrimPrefix(c, "off:"), Disabled: off})
	}
	return s
}

// dump is a zone in one line per set: "type ttl values", an x before one that is off.
func dump(sets []powerdns.RRSet) string {
	var out []string
	for _, s := range sets {
		var v []string
		for _, r := range s.Records {
			c := powerdns.Canonical(s.Type, r.Content)
			if r.Disabled {
				c = "x" + c
			}
			v = append(v, c)
		}
		slices.Sort(v)
		out = append(out, fmt.Sprintf("%s %s %d %s", strings.TrimSuffix(s.Name, "."), s.Type, s.TTL, strings.Join(v, "|")))
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func row(owner, fqdn, typ string, want ...string) *Name {
	n := &Name{Zone: "z", ProjectID: "p1", Owner: owner, FQDN: fqdn, Type: typ, Want: want, TTL: 300}
	if len(want) > 0 {
		n.Kind = kindOf(typ, want[0])
	}
	if n.ID = n.key(""); !n.single() {
		n.ID = n.key("p1/" + owner)
	}
	return n
}

func (n *Name) with(f func(*Name)) *Name { f(n); return n }

func wrote(v ...string) func(*Name) {
	return func(n *Name) {
		for _, x := range v {
			n.Values = append(n.Values, Value{Text: x})
		}
	}
}

func TestWhatMayBeWritten(t *testing.T) {
	const apex, www = "example.org.", "www.example.org."
	agree := func(v ...string) func(*Name) { return func(n *Name) { n.Replace = v } }
	release := func(n *Name) { n.Want = nil }
	for _, tt := range []struct {
		what   string
		live   []powerdns.RRSet
		n      *Name
		others []*Name
		state  string
		after  string // the name's sets afterwards; "" = as before
		found  bool
	}{
		// One owner.
		{"a free name", nil, row("app/1", "www.example.org", "A", "192.0.2.1"), nil, Ready, "www.example.org A 300 192.0.2.1", false},
		{"another address", []powerdns.RRSet{rrset(www, "A", "192.0.2.9")}, row("app/1", "www.example.org", "A", "192.0.2.1"), nil, Conflict, "", false},
		{"agreed", []powerdns.RRSet{rrset(www, "A", "192.0.2.9")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(agree("192.0.2.9")), nil, Ready, "www.example.org A 300 192.0.2.1", false},
		{"agreed to something else", []powerdns.RRSet{rrset(www, "A", "192.0.2.9", "192.0.2.8")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(agree("192.0.2.9")), nil, Conflict, "", false},
		{"the same address", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.1"), nil, Ready, "", true},
		{"one of two is wanted", []powerdns.RRSet{rrset(www, "A", "192.0.2.1", "192.0.2.2")}, row("app/1", "www.example.org", "A", "192.0.2.1"), nil, Conflict, "", false},
		{"ours changes", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.2").with(wrote("192.0.2.1")), nil, Ready, "www.example.org A 300 192.0.2.2", false},
		{"changed by hand", []powerdns.RRSet{rrset(www, "A", "192.0.2.7")}, row("app/1", "www.example.org", "A", "192.0.2.2").with(wrote("192.0.2.1")), nil, Conflict, "", false},
		{"one of ours taken out by hand", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.1", "192.0.2.2").with(wrote("192.0.2.1", "192.0.2.2")), nil, Conflict, "", false},
		{"all of ours taken out", nil, row("app/1", "www.example.org", "A", "192.0.2.1", "192.0.2.2").with(wrote("192.0.2.1", "192.0.2.2")), nil, Ready, "www.example.org A 300 192.0.2.1|192.0.2.2", false},
		{"the set that was being written", []powerdns.RRSet{rrset(www, "A", "192.0.2.3")}, row("app/1", "www.example.org", "A", "192.0.2.4").with(wrote("192.0.2.1")).with(func(n *Name) { n.Writing = []string{"192.0.2.3"} }), nil, Ready, "www.example.org A 300 192.0.2.4", false},
		{"a found one is not ours to change", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.2").with(func(n *Name) { n.Values = []Value{{"192.0.2.1", true}} }), nil, Conflict, "", false},
		{"one that is off stays off", []powerdns.RRSet{rrset(www, "A", "off:192.0.2.9")}, row("app/1", "www.example.org", "A", "192.0.2.1"), nil, Ready, "www.example.org A 600 192.0.2.1|x192.0.2.9", false},
		{"the wanted one is off", []powerdns.RRSet{rrset(www, "A", "off:192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.1"), nil, Conflict, "", false},
		{"another owner", nil, row("app/2", "www.example.org", "A", "192.0.2.2").with(func(n *Name) { n.ID = "second" }), []*Name{row("app/1", "www.example.org", "A", "192.0.2.1")}, Conflict, "", false},
		{"mail goes elsewhere", []powerdns.RRSet{rrset(apex, "MX", "10 old.example.net.")}, row("app/1", "example.org", "MX", "10 mail.example.org."), nil, Conflict, "", false},
		{"mail, agreed in another spelling", []powerdns.RRSet{rrset(apex, "MX", "10 old.example.net.")}, row("app/1", "example.org", "MX", "10 mail.example.org.").with(agree("10 OLD.example.net")), nil, Ready, "example.org MX 300 10 mail.example.org.", false},
		{"below a delegation", []powerdns.RRSet{rrset("example.org.", "NS", "ns1.example.net."), rrset(www, "NS", "ns9.example.net.")}, row("app/1", "a.www.example.org", "A", "192.0.2.1"), nil, Conflict, "", false},

		// CNAME stands alone.
		{"a CNAME in the way of an address", []powerdns.RRSet{rrset(www, "CNAME", "old.example.net.")}, row("app/1", "www.example.org", "A", "192.0.2.1"), nil, Conflict, "", false},
		{"a CNAME gives way", []powerdns.RRSet{rrset(www, "CNAME", "old.example.net.")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(agree("old.example.net")), nil, Ready, "www.example.org A 300 192.0.2.1", false},
		{"addresses give way to a CNAME", []powerdns.RRSet{rrset(www, "A", "192.0.2.1"), rrset(www, "AAAA", "2001:db8::1")}, row("app/1", "www.example.org", "CNAME", "new.example.net.").with(agree("192.0.2.1", "2001:db8::1")), nil, Ready, "www.example.org CNAME 300 new.example.net.", false},
		{"only one of the addresses was seen", []powerdns.RRSet{rrset(www, "A", "192.0.2.1"), rrset(www, "AAAA", "2001:db8::1")}, row("app/1", "www.example.org", "CNAME", "new.example.net.").with(agree("192.0.2.1")), nil, Conflict, "", false},
		{"a text never gives way to a CNAME", []powerdns.RRSet{rrset(www, "TXT", `"x"`)}, row("app/1", "www.example.org", "CNAME", "new.example.net.").with(agree("x")), nil, Conflict, "", false},
		{"a CNAME never gives way to a text", []powerdns.RRSet{rrset(www, "CNAME", "old.example.net.")}, row("app/1", "www.example.org", "TXT", "x").with(agree("old.example.net.")), nil, Conflict, "", false},
		{"another owner's address", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/2", "www.example.org", "CNAME", "new.example.net.").with(agree("192.0.2.1")), []*Name{row("app/1", "www.example.org", "A", "192.0.2.1").with(wrote("192.0.2.1"))}, Conflict, "", false},
		{"a CNAME at the top", nil, row("app/1", "example.org", "CNAME", "new.example.net."), nil, Conflict, "", false},

		// Shared.
		{"a text beside others", []powerdns.RRSet{rrset(apex, "TXT", `"his"`, `off:"dark"`)}, row("app/1", "example.org", "TXT", "ours"), nil, Ready, "example.org TXT 600 his|ours|xdark", false},
		{"a text that is there", []powerdns.RRSet{rrset(apex, "TXT", `"ou" "rs"`)}, row("app/1", "example.org", "TXT", "ours"), nil, Ready, "", true},
		{"a text another owner put there", []powerdns.RRSet{rrset(apex, "TXT", `"ours"`)}, row("app/2", "example.org", "TXT", "ours"), []*Name{row("app/1", "example.org", "TXT", "ours").with(wrote("ours"))}, Ready, "", false},
		{"an SRV beside another", []powerdns.RRSet{rrset("_imaps._tcp.example.org.", "SRV", "0 1 993 his.example.org.")}, row("app/1", "_imaps._tcp.example.org", "SRV", "0 1 993 ours.example.org."), nil, Ready, "_imaps._tcp.example.org SRV 600 0 1 993 his.example.org.|0 1 993 ours.example.org.", false},
		{"a CAA beside another", []powerdns.RRSet{rrset(apex, "CAA", `0 issue "a.example"`)}, row("app/1", "example.org", "CAA", `0 issue "b.example"`), nil, Ready, `example.org CAA 600 0 issue "a.example"|0 issue "b.example"`, false},
		{"a value less", []powerdns.RRSet{rrset(apex, "TXT", `"a"`, `"b"`, `"his"`)}, row("app/1", "example.org", "TXT", "a").with(wrote("a", "b")), nil, Ready, "example.org TXT 600 a|his", false},

		// Texts of which there may be one.
		{"a DMARC record is there", []powerdns.RRSet{rrset("_dmarc.example.org.", "TXT", `"v=DMARC1; p=reject"`)}, row("app/1", "_dmarc.example.org", "TXT", "v=DMARC1; p=none"), nil, Conflict, "", false},
		{"and agreed", []powerdns.RRSet{rrset("_dmarc.example.org.", "TXT", `"v=DMARC1; p=reject"`, `"other"`)}, row("app/1", "_dmarc.example.org", "TXT", "v=DMARC1; p=none").with(agree("v=DMARC1; p=reject")), nil, Ready, "_dmarc.example.org TXT 600 other|v=DMARC1; p=none", false},
		{"agreed to a text with another mailbox", []powerdns.RRSet{rrset("_dmarc.example.org.", "TXT", `"v=DMARC1; rua=mailto:Reports@example.org"`)}, row("app/1", "_dmarc.example.org", "TXT", "v=DMARC1; p=none").with(agree("v=DMARC1; rua=mailto:reports@example.org")), nil, Conflict, "", false},
		{"agreed to a text with other spaces", []powerdns.RRSet{rrset("_dmarc.example.org.", "TXT", `"v=DMARC1;  p=reject"`)}, row("app/1", "_dmarc.example.org", "TXT", "v=DMARC1; p=none").with(agree("v=DMARC1; p=reject")), nil, Conflict, "", false},
		{"the first SPF line", []powerdns.RRSet{rrset(apex, "TXT", `"his"`)}, row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.1 ~all"), nil, Ready, "example.org TXT 600 his|v=spf1 ip4:192.0.2.1 ~all", false},
		{"a second SPF line", []powerdns.RRSet{rrset(apex, "TXT", `"v=spf1 include:news.example -all"`)}, row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.1 ~all"), nil, Conflict, "", false},
		{"merged when agreed", []powerdns.RRSet{rrset(apex, "TXT", `"v=spf1 include:news.example -all"`, `"his"`)}, row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.1 ~all").with(agree("v=spf1 include:news.example -all")), nil, Ready, "example.org TXT 600 his|v=spf1 include:news.example ip4:192.0.2.1 -all", false},
		{"he merged it himself", []powerdns.RRSet{rrset(apex, "TXT", `"v=spf1 ip4:192.0.2.1 include:news.example -all"`)}, row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.1 ~all"), nil, Ready, "", true},
		{"two SPF lines", []powerdns.RRSet{rrset(apex, "TXT", `"v=spf1 -all"`, `"v=spf1 mx -all"`)}, row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.1 ~all").with(agree("v=spf1 -all", "v=spf1 mx -all")), nil, Conflict, "", false},
		{"our part of a line changes", []powerdns.RRSet{rrset(apex, "TXT", `"v=spf1 mx ip4:192.0.2.1 redirect=_spf.example"`)}, row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.2 ~all").with(func(n *Name) { n.Added = []string{"ip4:192.0.2.1"} }), nil, Ready, "example.org TXT 600 v=spf1 mx ip4:192.0.2.2 redirect=_spf.example", false},

		// Release.
		{"release", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(wrote("192.0.2.1")).with(release), nil, Ready, " ", false},
		{"release after a change by hand", []powerdns.RRSet{rrset(www, "A", "192.0.2.7")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(wrote("192.0.2.1")).with(release), nil, Ready, "", false},
		{"release after somebody added one", []powerdns.RRSet{rrset(www, "A", "192.0.2.1", "192.0.2.7")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(wrote("192.0.2.1")).with(release), nil, Ready, "", false},
		{"release after one of two was taken out", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(wrote("192.0.2.1", "192.0.2.2")).with(release), nil, Ready, "", false},
		{"release of what was there before", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(func(n *Name) { n.Values = []Value{{"192.0.2.1", true}} }).with(release), nil, Ready, "", false},
		{"release of a write without an answer", []powerdns.RRSet{rrset(www, "A", "192.0.2.1")}, row("app/1", "www.example.org", "A", "192.0.2.1").with(func(n *Name) { n.Writing = n.Want }).with(release), nil, Ready, " ", false},
		{"release of a text two want", []powerdns.RRSet{rrset(apex, "TXT", `"ours"`)}, row("app/1", "example.org", "TXT", "ours").with(wrote("ours")).with(release), []*Name{row("app/2", "example.org", "TXT", "ours").with(wrote("ours"))}, Ready, "", false},
		{"release of a split text", []powerdns.RRSet{rrset(apex, "TXT", `"ou" "rs"`, `"his"`, `off:"dark"`)}, row("app/1", "example.org", "TXT", "ours").with(wrote("ours")).with(release), nil, Ready, "example.org TXT 600 his|xdark", false},
		{"release of our part of an SPF line, edited since", []powerdns.RRSet{rrset(apex, "TXT", `"v=spf1 include:more.example include:news.example ip4:192.0.2.1 -all"`)}, row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.1 ~all").with(func(n *Name) { n.Added = []string{"ip4:192.0.2.1"} }).with(release), nil, Ready, "example.org TXT 600 v=spf1 include:more.example include:news.example -all", false},
	} {
		v := judge(apex, tt.live, tt.n, append(tt.others, tt.n))
		if v.state != tt.state || v.state == Conflict && (v.message == "" || len(v.changes) > 0) {
			t.Errorf("%s: %+v, want %s", tt.what, v, tt.state)
			continue
		}
		want := tt.after
		if want == "" {
			want = dump(tt.live)
		}
		if got := dump(after(tt.live, v.changes)); got != strings.TrimSpace(want) {
			t.Errorf("%s:\n got %s\nwant %s", tt.what, got, want)
		}
		if tt.state == Ready && len(tt.n.Want) > 0 && v.values[0].Found != tt.found {
			t.Errorf("%s: values %+v, want found %t", tt.what, v.values, tt.found)
		}
	}
}

func TestWants(t *testing.T) {
	recs, err := records([]Want{
		{FQDN: "Example.org.", Type: "txt", Values: []string{"v=spf1 mx -all", "token=1", `"token=2"`}},
		{FQDN: "example.org", Type: "TXT", Values: []string{"token=1"}},
		{FQDN: "bücher.example.org", Type: "A", Values: []string{"192.0.2.1"}},
		{FQDN: "*.example.org", Type: "CNAME", Values: []string{"Shop.example.org"}},
		{FQDN: "_dmarc.example.org", Type: "TXT", Values: []string{"v=DMARC1;p=none"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range recs {
		got = append(got, fmt.Sprintf("%s %s [%s] %q %d", r.FQDN, r.Type, r.Kind, r.Want, r.TTL))
	}
	if want := []string{
		`example.org TXT [v=spf1] ["v=spf1 mx -all"] 300`, `example.org TXT [] ["token=1" "token=2"] 300`,
		`xn--bcher-kva.example.org A [] ["192.0.2.1"] 300`, `*.example.org CNAME [] ["shop.example.org."] 300`,
		`_dmarc.example.org TXT [v=dmarc1] ["v=DMARC1;p=none"] 300`,
	}; !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	for _, w := range []Want{
		{"example.org", "NS", []string{"ns1.example.net."}, 0, nil}, {"example.org", "SOA", []string{"x"}, 0, nil},
		{"example.org", "A", nil, 0, nil}, {"example.org", "A", []string{"2001:db8::1"}, 0, nil}, {"example.org", "AAAA", []string{"192.0.2.1"}, 0, nil},
		{"example.org", "A", []string{"192.0.2.1; x"}, 0, nil}, {"example.org", "MX", []string{"mail.example.org"}, 0, nil},
		{"example.org", "MX", []string{"70000 mail.example.org"}, 0, nil}, {"example.org", "SRV", []string{"0 1 mail.example.org"}, 0, nil},
		{"example.org", "TXT", []string{"two\nlines"}, 0, nil}, {"example.org", "TXT", []string{""}, 0, nil},
		{"example.org", "CNAME", []string{"a.example.net", "b.example.net"}, 0, nil}, {"example.org", "TXT", []string{"v=spf1 mx", "v=spf1 a"}, 0, nil},
		{"org", "A", []string{"192.0.2.1"}, 0, nil}, {"a..org", "A", []string{"192.0.2.1"}, 0, nil}, {"a.*.org", "A", []string{"192.0.2.1"}, 0, nil},
		{"exam/ple.org", "A", []string{"192.0.2.1"}, 0, nil}, {strings.Repeat("a.", 130) + "org", "A", []string{"192.0.2.1"}, 0, nil},
	} {
		if _, err := records([]Want{w}); err == nil {
			t.Errorf("accepted %+v", w)
		}
	}
}

// The customer saves or deletes one name and type; what the portal wrote there stays.
func TestACustomersEditKeepsThePortalsValues(t *testing.T) {
	const apex = "example.org."
	spfRow := func(added ...string) *Name {
		return row("app/1", "example.org", "TXT", "v=spf1 ip4:192.0.2.1 ~all").with(func(n *Name) {
			n.Added = added
			n.Values = []Value{{Text: "v=spf1 mx ip4:192.0.2.1 -all"}}
		})
	}
	for _, tt := range []struct {
		what     string
		was, set powerdns.RRSet
		rows     []*Name
		want     string // the set; "409" when refused
		kept     int
		after    func(n *Name) bool // the changed row
	}{
		{"nothing of ours", rrset(apex, "TXT", `"a"`), rrset(apex, "TXT", `"b"`), []*Name{row("app/1", "www.example.org", "TXT", "a").with(wrote("a"))}, "example.org TXT 600 b", 0, nil},
		{"an old list", rrset(apex, "TXT", `"his"`, `"ou" "rs"`), rrset(apex, "TXT", `"new"`), []*Name{row("cert/1", "example.org", "TXT", "ours").with(wrote("ours"))}, "example.org TXT 600 new|ours", 1, nil},
		{"the whole list", rrset(apex, "TXT", `"his"`, `"ours"`), rrset(apex, "TXT", `"his"`, `"ours"`), []*Name{row("cert/1", "example.org", "TXT", "ours").with(wrote("ours"))}, "example.org TXT 600 his|ours", 0, nil},
		{"delete", rrset(apex, "TXT", `"his"`, `"ours"`), rrset(apex, "TXT"), []*Name{row("cert/1", "example.org", "TXT", "ours").with(wrote("ours"))}, "example.org TXT 600 ours", 1, nil},
		{"delete, only ours", rrset(apex, "TXT", `"ours"`), rrset(apex, "TXT"), []*Name{row("cert/1", "example.org", "TXT", "ours").with(wrote("ours"))}, "409", 0, nil},
		{"another TTL, with a list that lacks ours", rrset(apex, "TXT", `"his"`, `"ours"`), rrset(apex, "TXT", `"his"`), []*Name{row("cert/1", "example.org", "TXT", "ours").with(wrote("ours"))}, "example.org TXT 600 his|ours", 1, nil},
		{"his own, which an app needs too", rrset(apex, "TXT", `"his"`), rrset(apex, "TXT", `"new"`), []*Name{row("app/1", "example.org", "TXT", "his").with(func(n *Name) { n.Values = []Value{{"his", true}} })}, "example.org TXT 600 his|new", 1,
			func(n *Name) bool { return !n.Values[0].Found }},
		{"a mail host with an owner", rrset(apex, "MX", "10 ours.example.org."), rrset(apex, "MX", "10 his.example.org."), []*Name{row("app/1", "example.org", "MX", "10 ours.example.org.").with(wrote("10 ours.example.org."))}, "409", 0, nil},
		{"and its delete", rrset(apex, "MX", "10 ours.example.org."), rrset(apex, "MX"), []*Name{row("app/1", "example.org", "MX", "10 ours.example.org.").with(wrote("10 ours.example.org."))}, "409", 0, nil},
		{"a record an app only waits for", rrset(apex, "MX", "10 his.example.org."), rrset(apex, "MX", "10 new.example.org."), []*Name{row("app/1", "example.org", "MX", "10 ours.example.org.")}, "example.org MX 600 10 new.example.org.", 0, nil},
		{"a new sender in the merged SPF line", rrset(apex, "TXT", `"v=spf1 mx ip4:192.0.2.1 -all"`), rrset(apex, "TXT", `"v=spf1 mx include:news.example -all"`), []*Name{spfRow("ip4:192.0.2.1")}, "example.org TXT 600 v=spf1 mx include:news.example ip4:192.0.2.1 -all", 1,
			func(n *Name) bool { return slices.Equal(n.Added, []string{"ip4:192.0.2.1"}) }},
		{"his SPF line in place of ours", rrset(apex, "TXT", `"v=spf1 mx ip4:192.0.2.1 -all"`), rrset(apex, "TXT", `"v=spf1 ip4:192.0.2.1 a -all"`), []*Name{spfRow()}, "example.org TXT 600 v=spf1 ip4:192.0.2.1 a -all", 0,
			func(n *Name) bool { return slices.Equal(n.Added, []string{"ip4:192.0.2.1"}) && !n.Values[0].Found }},
		{"his SPF line while ours is being released", rrset(apex, "TXT", `"v=spf1 mx ip4:192.0.2.1 -all"`), rrset(apex, "TXT", `"v=spf1 ip4:192.0.2.1 a -all"`), []*Name{spfRow().with(func(n *Name) { n.Want = nil })}, "example.org TXT 600 v=spf1 ip4:192.0.2.1 a -all", 0,
			func(n *Name) bool { return slices.Equal(n.Added, []string{"ip4:192.0.2.1"}) && !n.Values[0].Found }},
		{"an address of which half was taken out", rrset(apex, "A", "192.0.2.1"), rrset(apex, "A", "192.0.2.7"), []*Name{row("app/1", "example.org", "A", "192.0.2.1", "192.0.2.2").with(wrote("192.0.2.1", "192.0.2.2"))}, "example.org A 600 192.0.2.7", 0, nil},
		{"two SPF lines", rrset(apex, "TXT", `"v=spf1 mx ip4:192.0.2.1 -all"`), rrset(apex, "TXT", `"v=spf1 mx -all"`, `"v=spf1 a -all"`), []*Name{spfRow("ip4:192.0.2.1")}, "409", 0, nil},
	} {
		set, kept, changed, err := merge("p1", tt.was, tt.set, tt.rows)
		got := dump([]powerdns.RRSet{set})
		if err != nil {
			got = "409"
		}
		if got != tt.want || len(kept) != tt.kept || (tt.after != nil) != (len(changed) == 1) {
			t.Errorf("%s: %s kept %q changed %d err %v, want %s", tt.what, got, kept, len(changed), err, tt.want)
		} else if tt.after != nil && !tt.after(changed[0]) {
			t.Errorf("%s: the row is %+v", tt.what, changed[0])
		}
	}
}
