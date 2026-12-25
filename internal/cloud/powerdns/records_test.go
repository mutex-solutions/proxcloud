package powerdns

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestCanonical(t *testing.T) {
	long := strings.Repeat("a", 300)
	for _, tt := range []struct{ typ, content, want string }{
		{"A", " 192.0.2.1 ", "192.0.2.1"},
		{"AAAA", "2001:DB8:0:0::1", "2001:db8::1"},
		{"CNAME", "Shop.Example.org", "shop.example.org."},
		{"MX", "10  Mail.example.org.", "10 mail.example.org."},
		{"SRV", "0 1 993 Mail.example.org", "0 1 993 mail.example.org."},
		{"SRV", "0 0 0 .", "0 0 0 ."},
		{"CAA", `0 ISSUE letsencrypt.org`, `0 issue "letsencrypt.org"`},
		{"CAA", `0 issue "ca.example; account=1"`, `0 issue "ca.example; account=1"`},
		{"TXT", `"v=spf1 mx" " -all"`, "v=spf1 mx -all"},                                // what a server splits is one text
		{"TXT", `"` + long[:255] + `" "` + long[255:] + `"`, long},                      //
		{"TXT", `"say \"hi\" \\ \195\164"`, `say "hi" \ ä`},                             // escapes
		{"TXT", `v=spf1 mx`, "v=spf1 mx"},                                               // the text itself
		{"TXT", `"broken \9`, "broken 9"},                                               // no more than a wrong value, never a crash
		{"TXT", `"a\999b"`, "a999b"},                                                    //
		{"TXT", `"Case Stays"`, "Case Stays"},                                           //
		{"PTR", "mail.example.org", "mail.example.org."},                                //
		{"MX", "nonsense", "nonsense"},                                                  //
		{"A", "not an address", "not an address"},                                       //
		{"CAA", `128 iodef "mailto:x@example.org"`, `128 iodef "mailto:x@example.org"`}, //
	} {
		if got := Canonical(tt.typ, tt.content); got != tt.want {
			t.Errorf("%s %s: %q, want %q", tt.typ, tt.content, got, tt.want)
		}
		if got := Canonical(tt.typ, Content(tt.typ, tt.want)); got != tt.want {
			t.Errorf("%s: written and read again: %q, want %q", tt.typ, got, tt.want)
		}
	}
}

// A change of one value keeps every other record of the set as it was read.
func TestApplyKeepsWhatItIsNotAbout(t *testing.T) {
	live := []RRSet{{Name: "example.org.", Type: "TXT", TTL: 120, Records: []Record{
		{Content: `"one"`}, {Content: `"off"`, Disabled: true}, {Content: `"in " "two"`}}}}
	change := func(c Change) []RRSet {
		c.Name, c.Type = "example.org.", "TXT"
		return Apply(live, []Change{c})
	}
	for what, tt := range map[string]struct {
		c    Change
		want []Record
		ttl  int
	}{
		"add":                    {Change{TTL: 60, Add: []string{"new"}}, append(live[0].Records[:3:3], Record{Content: `"new"`}), 120},
		"add one that is there":  {Change{TTL: 60, Add: []string{"in two"}}, nil, 0},
		"remove a split one":     {Change{Remove: []string{"in two"}}, live[0].Records[:2], 120},
		"one that is off stays":  {Change{Remove: []string{"off"}}, nil, 0},
		"remove what is not":     {Change{Remove: []string{"none"}}, nil, 0},
		"remove all, off stays":  {Change{Remove: []string{"one", "in two"}}, live[0].Records[1:2], 120},
		"another set is not hit": {Change{Remove: []string{"One"}}, nil, 0},
	} {
		got := change(tt.c)
		if tt.want == nil {
			if len(got) != 0 {
				t.Errorf("%s: %+v, want no change", what, got)
			}
			continue
		}
		if len(got) != 1 || got[0].TTL != tt.ttl || !reflect.DeepEqual(got[0].Records, tt.want) {
			t.Errorf("%s: %+v, want %+v", what, got, tt.want)
		}
	}
	if got := Apply([]RRSet{{Name: "a.", Type: "A", TTL: 5, Records: []Record{{Content: "192.0.2.1"}}}}, []Change{
		{Name: "a.", Type: "A", Remove: []string{"192.0.2.1"}}, {Name: "a.", Type: "CNAME", TTL: 60, Add: []string{"b."}}}); len(got) != 2 ||
		len(got[0].Records) != 0 || got[1].TTL != 60 || got[1].Records[0].Content != "b." {
		t.Errorf("a swap: %+v", got)
	}
	// Several changes of one set are one: each goes on from what the one before left.
	if got := Apply(live, []Change{{Name: "example.org.", Type: "TXT", Remove: []string{"one"}}, {Name: "EXAMPLE.org.", Type: "TXT", Remove: []string{"in two"}, Add: []string{"new"}}}); len(got) != 1 ||
		!reflect.DeepEqual(got[0].Records, []Record{live[0].Records[1], {Content: `"new"`}}) || got[0].TTL != 120 {
		t.Errorf("two changes of one set: %+v", got)
	}
	if got := Apply(live, []Change{{Name: "example.org.", Type: "TXT", TTL: 60, Add: []string{"new"}}, {Name: "example.org.", Type: "TXT", Remove: []string{"new"}}}); len(got) != 0 {
		t.Errorf("there and back: %+v", got)
	}
}

// Who saves a list of records does not switch one on that was off.
func TestAnEditKeepsARecordSwitchedOff(t *testing.T) {
	s, ctx := fake(t), context.Background()
	if _, err := s.Create(ctx, "p1", "example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.patch(ctx, "example.org.", RRSet{Name: "example.org.", Type: "TXT", TTL: 60, Records: []Record{{Content: `"on"`}, {Content: `"off"`, Disabled: true}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRecord(ctx, "p1", "example.org.", "@", "TXT", 90, []string{"on", "off", "new"}, nil); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Records(ctx, "p1", "example.org.")
	if err != nil {
		t.Fatal(err)
	}
	set, _ := Find(rows, "example.org.", "TXT")
	if want := []Record{{Content: `"on"`}, {Content: `"off"`, Disabled: true}, {Content: `"new"`}}; set.TTL != 90 || !reflect.DeepEqual(set.Records, want) {
		t.Errorf("%+v, want %+v", set, want)
	}
	for _, c := range []Change{{Name: "example.org.", Type: "NS", Add: []string{"x."}}, {Name: "example.org.", Type: "SOA", Add: []string{"x"}}, {Name: "example.com.", Type: "A", Add: []string{"192.0.2.1"}}} {
		if err := s.Change(ctx, "p1", "example.org.", []Change{c}); err == nil {
			t.Errorf("written: %+v", c)
		}
	}
	if err := s.Change(ctx, "p2", "example.org.", []Change{{Name: "x.example.org.", Type: "A", Add: []string{"192.0.2.1"}}}); err == nil {
		t.Error("another project's zone was changed")
	}
}
