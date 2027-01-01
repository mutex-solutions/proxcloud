package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames/cftest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const cfTok = "tok"

func ten() *int { n := 10; return &n }

// atCloudflare is example.org in an account that somebody works in by hand.
func atCloudflare(t *testing.T) (*cftest.Server, CloudflareZone) {
	s := cftest.New(t)
	s.Tokens[cfTok] = cftest.Token{Zones: []string{"z1"}}
	s.Records["z1"] = []cftest.Record{
		{ID: "a1", Type: "A", Name: "www.example.org", Content: "192.0.2.9", TTL: 1, Proxied: true, Comment: "shop"},
		{ID: "m1", Type: "MX", Name: "example.org", Content: "mx.example.net", TTL: 300, Priority: ten()},
		{ID: "s1", Type: "SRV", Name: "_imaps._tcp.example.org", Content: "0 1 993 his.example.org", TTL: 300,
			Data: map[string]any{"priority": 0, "weight": 1, "port": 993, "target": "his.example.org"}, Comment: "his"},
		{ID: "c1", Type: "CAA", Name: "example.org", Content: `0 issue "ca.example"`, TTL: 1, Data: map[string]any{"flags": 0, "tag": "issue", "value": "ca.example"}},
		{ID: "t1", Type: "TXT", Name: "example.org", Content: `"one" "two"`, TTL: 120},
		{ID: "n1", Type: "NAPTR", Name: "example.org", Content: `10 20 "S" "SIP+D2U" "" x.example.org`, TTL: 1, Data: map[string]any{"flags": "S", "order": 10}},
	}
	return s, zoneOn(s, cfTok)
}

func zoneOn(s *cftest.Server, token string) CloudflareZone {
	return CloudflareZone{api: cloudflare{endpoint: s.URL, token: token}, id: "z1", name: "example.org."}
}

// change is what the engine does: it looks at the zone, decides and writes.
func (z CloudflareZone) change(ctx context.Context, changes ...powerdns.Change) error {
	live, err := z.Records(ctx)
	if err == nil {
		_, err = z.Change(ctx, live, changes)
	}
	return err
}

func same(t *testing.T, what, got string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got != strings.Join(want, "\n") {
		t.Errorf("%s:\n%s\nwant\n%s", what, got, strings.Join(want, "\n"))
	}
}

func swap(lines string, id string, with ...string) []string {
	out := slices.DeleteFunc(strings.Split(lines, "\n"), func(l string) bool { return strings.HasPrefix(l, id+" ") })
	return append(out, with...)
}

// Each value is a record of its own: a change adds and deletes records by id and leaves the others, whatever they are.
func TestCloudflareRecordsOneByOne(t *testing.T) {
	s, z := atCloudflare(t)
	ctx, before := t.Context(), s.Dump("z1")
	sets, err := z.Records(ctx)
	if err != nil {
		t.Fatal(err)
	}
	same(t, "the sets", dump(sets), "_imaps._tcp.example.org SRV 300 0 1 993 his.example.org.", "example.org CAA 1 0 issue \"ca.example\"", "example.org MX 300 10 mx.example.net.",
		`example.org NAPTR 1 10 20 "S" "SIP+D2U" "" x.example.org`, "example.org TXT 120 onetwo", "www.example.org A 1 192.0.2.9")
	if www, _ := powerdns.Find(sets, "www.example.org.", "A"); !www.Records[0].Proxied {
		t.Error("a proxied record is not marked")
	}

	long := strings.Repeat("k", 300) + `"\`
	add := []powerdns.Change{
		{Name: "_imaps._tcp.example.org.", Type: "SRV", TTL: 300, Add: []string{"0 1 993 ours.example.org."}},
		{Name: "example.org.", Type: "CAA", TTL: 300, Add: []string{`0 issuewild "ca2.example"`}},
		{Name: "example.org.", Type: "TXT", TTL: 300, Add: []string{long}},
		{Name: "sub.example.org.", Type: "MX", TTL: 300, Add: []string{"5 mail.example.org."}},
		{Name: "alias.example.org.", Type: "CNAME", TTL: 60, Add: []string{"host.example.net."}},
		{Name: "v6.example.org.", Type: "AAAA", TTL: 60, Add: []string{"2001:db8::1"}},
	}
	if err := z.change(ctx, add...); err != nil {
		t.Fatal(err)
	}
	same(t, "after adding", s.Dump("z1"), append(strings.Split(before, "\n"), "new1 _imaps._tcp.example.org SRV 300 0 1 993 ours.example.org", `new2 example.org CAA 1 0 issuewild "ca2.example"`,
		`new3 example.org TXT 120 "`+strings.Repeat("k", 300)+`\"\\"`, "new4 sub.example.org MX 300 mail.example.org", "new5 alias.example.org CNAME 60 host.example.net", "new6 v6.example.org AAAA 60 2001:db8::1")...)
	sets, _ = z.Records(ctx)
	for i, c := range add { // read back as they were asked for
		if set, _ := powerdns.Find(sets, c.Name, c.Type); !slices.Contains(values(set), c.Add[0]) {
			t.Errorf("%s %s: %q", c.Name, c.Type, values(set))
		}
		add[i].Remove, add[i].Add = c.Add, nil
	}
	if err := z.change(ctx, add...); err != nil {
		t.Fatal(err)
	}
	same(t, "after taking out", s.Dump("z1"), before)
	if n := len(slices.DeleteFunc(s.Calls, func(c string) bool { return !strings.HasPrefix(c, "POST") && !strings.HasPrefix(c, "DELETE") })); n != 2 {
		t.Errorf("%d writes, want one for each change", n)
	}

	// Records of one name and type can have different TTLs there. One value more leaves them.
	s.Set(func(s *cftest.Server) {
		s.Records["z1"] = append(s.Records["z1"], cftest.Record{ID: "t2", Type: "TXT", Name: "example.org", Content: `"slow"`, TTL: 3600})
	})
	two := s.Dump("z1")
	more := powerdns.Change{Name: "example.org.", Type: "TXT", TTL: 60, Add: []string{"more"}}
	if err := z.change(ctx, more); err != nil {
		t.Fatal(err)
	}
	same(t, "beside two TTLs", s.Dump("z1"), append(strings.Split(two, "\n"), `new7 example.org TXT 120 "more"`)...)
	if err := z.change(ctx, powerdns.Change{Name: more.Name, Type: "TXT", Remove: more.Add}); err != nil {
		t.Fatal(err)
	}
	same(t, "and without it", s.Dump("z1"), two)

	// Changed by hand between the read and the delete: the value is not the one to take out.
	s.Set(func(s *cftest.Server) { s.Records["z1"][0].Content = "192.0.2.77" })
	changed := s.Dump("z1")
	if err := z.change(ctx, powerdns.Change{Name: "www.example.org.", Type: "A", Remove: []string{"192.0.2.9"}}); err != nil {
		t.Fatal(err)
	}
	same(t, "a value changed by hand", s.Dump("z1"), changed)

	// One of several changes is refused: none is done, and it is a clear no.
	err = z.change(ctx, powerdns.Change{Name: "example.org.", Type: "TXT", Remove: []string{"onetwo"}}, powerdns.Change{Name: "www.example.org.", Type: "CNAME", TTL: 60, Add: []string{"x.example.net."}})
	if !errors.Is(err, powerdns.ErrZone) || !strings.Contains(err.Error(), "81054") || strings.Contains(err.Error(), "raw text") {
		t.Errorf("a refused change: %v", err)
	}
	same(t, "after a refused change", s.Dump("z1"), changed)

	// Deleted by somebody between the look before the write and the write.
	s.Set(func(s *cftest.Server) {
		s.OnBatch = func(s *cftest.Server) {
			s.Records["z1"] = slices.DeleteFunc(slices.Clone(s.Records["z1"]), func(r cftest.Record) bool { return r.ID == "t1" })
		}
	})
	if err := z.change(ctx, powerdns.Change{Name: "example.org.", Type: "TXT", Remove: []string{"onetwo"}}); !errors.Is(err, errChanged) {
		t.Errorf("a record that went meanwhile: %v", err)
	}
}

// The customer's editor: values that stay keep their record, with its comment and whether it is proxied.
func TestCloudflareEditor(t *testing.T) {
	s, z := atCloudflare(t)
	ctx, before := t.Context(), s.Dump("z1")
	if err := z.SetRecord(ctx, "www", "A", 0, []string{"192.0.2.9", "192.0.2.10"}, nil); err != nil {
		t.Fatal(err)
	}
	same(t, "one address more", s.Dump("z1"), append(strings.Split(before, "\n"), "new1 www.example.org A 1 192.0.2.10 proxied")...)
	if err := z.SetRecord(ctx, "@", "MX", 600, []string{"10 mx.example.net."}, nil); err != nil {
		t.Fatal(err)
	}
	if err := z.DeleteRecord(ctx, "www.example.org", "A", nil); err != nil {
		t.Fatal(err)
	}
	same(t, "another TTL, and no address", s.Dump("z1"), swap(strings.Join(swap(before, "a1"), "\n"), "m1", "m1 example.org MX 600 mx.example.net")...)
	for what, err := range map[string]error{
		"NS at the top":    z.SetRecord(ctx, "@", "NS", 60, []string{"ns.example.net."}, nil),
		"another domain":   z.SetRecord(ctx, "www.example.net.", "A", 60, []string{"192.0.2.1"}, nil),
		"a type of theirs": z.DeleteRecord(ctx, "@", "NAPTR", nil),
	} {
		if !errors.Is(err, powerdns.ErrZone) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if err := z.SetRecord(ctx, "x", "A", 60, []string{"no address"}, nil); err == nil {
		t.Error("an A record without an address")
	}
	if err := z.SetRecord(ctx, "sub", "NS", 60, []string{"ns.example.net."}, nil); err != nil {
		t.Errorf("a subdomain handed on: %v", err)
	}
}

func TestCloudflareEditorTXTBackslashes(t *testing.T) {
	_, z := atCloudflare(t)
	for input, want := range map[string]string{
		`path=C:\Data\Reports`: `path=C:\Data\Reports`,
		`ends\`:                `ends\`,
		`v=DKIM1\; k=rsa`:      `v=DKIM1\; k=rsa`,
		`"v=DKIM1\; k=rsa"`:    `v=DKIM1; k=rsa`,
	} {
		if err := z.SetRecord(t.Context(), "text", "TXT", 60, []string{input}, nil); err != nil {
			t.Fatal(err)
		}
		sets, err := z.Records(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		txt, _ := powerdns.Find(sets, "text.example.org.", "TXT")
		if got := values(txt); !slices.Equal(got, []string{want}) {
			t.Errorf("SetRecord(%q) stored %q, want %q", input, got, want)
		}
	}
}

func TestCloudflareEditorNullMX(t *testing.T) {
	s, z := atCloudflare(t)
	before := s.Dump("z1")
	for _, input := range [][]string{{"10 ."}, {"0 .", "10 mx.example.net."}} {
		if err := z.SetRecord(t.Context(), "@", "MX", 60, input, nil); !errors.Is(err, powerdns.ErrZone) {
			t.Errorf("SetRecord(%q) = %v, want a refusal", input, err)
		}
		if got := s.Dump("z1"); got != before {
			t.Fatal("refused edit changed the zone")
		}
	}
	if err := z.SetRecord(t.Context(), "@", "MX", 60, []string{"00 ."}, nil); err != nil {
		t.Fatal(err)
	}
	sets, err := z.Records(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	mx, _ := powerdns.Find(sets, "example.org.", "MX")
	if got := values(mx); !slices.Equal(got, []string{"0 ."}) {
		t.Errorf("MX = %q, want [\"0 .\"]", got)
	}
}

// What the portal may conclude from an answer: a refused token, an outage and a zone that was disconnected are three things.
func TestCloudflareAnswers(t *testing.T) {
	s, z := atCloudflare(t)
	s.Tokens["read"] = cftest.Token{Zones: []string{"z1"}, ReadOnly: true}
	ctx := t.Context()
	if err := zoneOn(s, "read").change(ctx, powerdns.Change{Name: "x.example.org.", Type: "A", TTL: 60, Add: []string{"192.0.2.1"}}); !errors.Is(err, ErrToken) {
		t.Errorf("a token that may only read: %v", err)
	}
	if _, err := zoneOn(s, "gone").Records(ctx); !errors.Is(err, ErrToken) || errors.Is(err, powerdns.ErrZone) {
		t.Errorf("a withdrawn token: %v", err)
	}
	s.Set(func(s *cftest.Server) { s.Short = true })
	if _, err := z.Records(ctx); !errors.Is(err, ErrUnavailable) {
		t.Errorf("a list that is not whole: %v", err)
	}
	s.Set(func(s *cftest.Server) { s.Short, s.Down = false, true })
	if _, err := z.Records(ctx); !errors.Is(err, ErrUnavailable) || errors.Is(err, ErrToken) {
		t.Errorf("Cloudflare down: %v", err)
	}
	// Only what Cloudflare itself says of the token or the zone means that the token does not open it.
	for _, tt := range []struct {
		fault cftest.Fault
		lost  bool
	}{{cftest.Fault{Status: 403, Code: 9109}, true}, {cftest.Fault{Status: 401, Code: 10000}, true}, {cftest.Fault{Status: 404, Code: 7003}, true}, {cftest.Fault{Status: 400, Code: 7003}, true},
		{cftest.Fault{Status: 400, Code: 9999}, false}, {cftest.Fault{Status: 403}, false}, {cftest.Fault{Status: 404}, false}} {
		s.Set(func(s *cftest.Server) { s.Down, s.Fault = false, &tt.fault })
		if _, err := z.Records(ctx); errors.Is(err, ErrToken) != tt.lost || err == nil {
			t.Errorf("%+v: %v", tt.fault, err)
		}
	}
	// Something on the way refuses the write: that is no clear no of Cloudflare's.
	lists := 0
	s.Set(func(s *cftest.Server) {
		s.Fault = nil
		s.OnList = func(s *cftest.Server) {
			if lists++; lists == 2 { // the one right before the write
				s.Fault = &cftest.Fault{Status: 403}
			}
		}
	})
	if err := z.change(ctx, powerdns.Change{Name: "x.example.org.", Type: "A", TTL: 60, Add: []string{"192.0.2.1"}}); !errors.Is(err, ErrUnavailable) || errors.Is(err, powerdns.ErrZone) {
		t.Errorf("a write that something on the way refuses: %v", err)
	}
}

// sharedZone is one zone at Cloudflare that p1, p2 and the site opened, each with a token of his own. The site gives out the names at apps.example.org.
func sharedZone(t *testing.T) (*world, *cftest.Server) {
	s, _ := atCloudflare(t)
	s.Tokens["p1"], s.Tokens["p2"], s.Tokens[Site] = s.Tokens[cfTok], s.Tokens[cfTok], s.Tokens[cfTok]
	w := newWorld(t)
	w.Places = func(_ context.Context, project string) ([]Place, error) {
		p := Place{Key: "cloudflare/z1", Name: "example.org.", Backend: zoneOn(s, project), Reserved: []string{"apps.example.org"}}
		if project == Site {
			p.Reserved = nil
		}
		return []Place{p}, nil
	}
	return w, s
}

func (w *world) as(project, owner string, wants ...Want) []Item {
	w.t.Helper()
	items, err := w.Ensure(w.t.Context(), project, owner, wants)
	if err != nil {
		w.t.Fatal(err)
	}
	return items
}

func TestTwoProjectsAndTheSiteInOneZone(t *testing.T) {
	w, s := sharedZone(t)
	ctx := t.Context()
	before := s.Dump("z1")
	srv := func(v string) Want { return Want{FQDN: "_imaps._tcp.example.org", Type: "SRV", Values: []string{v}} }
	if got := states(w.as("p1", "app/1", Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}, srv("0 1 993 one.example.org."))); got != "READY READY" {
		t.Fatalf("p1: %s", got)
	}
	// A name has one owner over all projects, and the other one is not told who it is. Values that can stand side by side do.
	items := w.as("p2", "app/2", Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.2"}, TTL: 60}, srv("0 1 993 two.example.org."))
	if states(items) != "CONFLICT READY" || !strings.Contains(items[0].Message, "Another project") || strings.Contains(items[0].Message, "app/1") {
		t.Errorf("p2: %+v", items)
	}
	both := append(strings.Split(before, "\n"), "new1 new.example.org A 60 192.0.2.1", "new2 _imaps._tcp.example.org SRV 300 0 1 993 one.example.org", "new3 _imaps._tcp.example.org SRV 300 0 1 993 two.example.org")
	same(t, "both projects", s.Dump("z1"), both...)

	place := func(project string) Place { p, _ := w.Places(ctx, project); return p[0] }
	edit := func(project, name, typ string, contents ...string) error {
		p := place(project)
		_, err := w.Edit(ctx, p, project, func(ctx context.Context, b Backend, m powerdns.Merge) error {
			if len(contents) == 0 {
				return b.(Editor).DeleteRecord(ctx, name, typ, m)
			}
			return b.(Editor).SetRecord(ctx, name, typ, 60, contents, m)
		})
		return err
	}
	if err := edit("p2", "new", "A", "192.0.2.3"); err == nil || strings.Contains(err.Error(), "app/1") || !strings.Contains(err.Error(), "Another project") {
		t.Errorf("p2 edits a record of p1: %v", err)
	}
	sets, _ := place("p2").Backend.Records(ctx)
	marked, err := w.Mark(ctx, place("p2"), "p2", sets)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range marked {
		for _, x := range m.Managed {
			seen[m.Name+" "+x.Owner+" "+x.Values[0]] = true
			if x.Owner == "app/1" || x.Owner == otherProject && x.NameID != "" {
				t.Errorf("p2 sees whose record it is: %+v", x)
			}
		}
	}
	if !seen["new.example.org. another project 192.0.2.1"] || !seen["_imaps._tcp.example.org. app/2 0 1 993 two.example.org."] || len(seen) != 3 {
		t.Errorf("marks: %v", seen)
	}

	// Below the site's ending, and at it, only the site writes: no record, no text for a certificate, no edit, and no NS record above.
	for _, name := range []string{"apps.example.org", "x.apps.example.org", "_acme-challenge.y.apps.example.org"} {
		items := w.as("p1", "app/3", Want{FQDN: name, Type: "TXT", Values: []string{"v"}})
		if items[0].State != Conflict || !strings.Contains(items[0].Message, "belong to this cloud") || items[0].Replace != nil {
			t.Errorf("%s: %+v", name, items[0])
		}
		if it, err := w.AddTXT(ctx, "p1", "cert/1", name, "v"); err != nil || it.State != Conflict {
			t.Errorf("%s: %+v %v", name, it, err)
		}
		for _, contents := range [][]string{{"192.0.2.1"}, nil} {
			if err := edit("p1", name+".", "A", contents...); err == nil || !strings.Contains(err.Error(), "belong to this cloud") {
				t.Errorf("%s edited: %v", name, err)
			}
		}
	}
	w.Release(ctx, "p1", "app/3")
	same(t, "nothing was written there", s.Dump("z1"), both...)
	if err := edit("p1", "myapps", "A", "192.0.2.1"); err != nil {
		t.Errorf("a name that only looks like it: %v", err)
	}
	if err := edit("p1", "myapps", "A"); err != nil {
		t.Error(err)
	}
	if got := states(w.as(Site, "server/1", Want{FQDN: "x.apps.example.org", Type: "A", Values: []string{"192.0.2.5"}, TTL: 60})); got != Ready {
		t.Errorf("the site: %s", got)
	}

	// Each release takes out its own values only.
	for _, o := range [][2]string{{Site, "server/1"}, {"p1", "app/1"}} {
		if err := w.Release(ctx, o[0], o[1]); err != nil {
			t.Fatal(err)
		}
	}
	w.sweep(time.Hour) // p2 waited for the name
	same(t, "p2 alone", s.Dump("z1"), append(strings.Split(before, "\n"), "new3 _imaps._tcp.example.org SRV 300 0 1 993 two.example.org", "new6 new.example.org A 60 192.0.2.2")...)
}

// An NS record above the site's names would hand all of them to servers of the project.
func TestNoNameServersAboveTheSitesNames(t *testing.T) {
	p := Place{Reserved: []string{"apps.cloud.example.org"}}
	for _, c := range []struct {
		name, typ string
		refused   bool
	}{{"cloud.example.org", "NS", true}, {"cloud.example.org", "A", false}, {"apps.cloud.example.org", "NS", true}, {"other.example.org", "NS", false}, {"a.apps.cloud.example.org", "A", true}} {
		if err := p.reserved(c.name, c.typ); (err != nil) != c.refused {
			t.Errorf("%s %s: %v", c.name, c.typ, err)
		}
	}
}

// A record that stood behind Cloudflare's proxy comes back behind it.
func TestPutBackAProxiedRecord(t *testing.T) {
	w, s := sharedZone(t)
	before := s.Dump("z1")
	if got := states(w.as("p1", "app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60, Replace: []string{"192.0.2.9"}})); got != Ready {
		t.Fatalf("replace: %s", got)
	}
	same(t, "replaced", s.Dump("z1"), swap(before, "a1", "new1 www.example.org A 60 192.0.2.1")...)
	// Somebody turns the proxy on for the portal's record: the same value, and no TTL of ours to set. It stays as it is.
	s.Set(func(s *cftest.Server) {
		i := slices.IndexFunc(s.Records["z1"], func(r cftest.Record) bool { return r.ID == "new1" })
		s.Records["z1"][i].Proxied, s.Records["z1"][i].TTL = true, 1
	})
	w.sweep(2 * time.Hour)
	same(t, "proxied by hand", s.Dump("z1"), swap(before, "a1", "new1 www.example.org A 1 192.0.2.1 proxied")...)
	// The name became the site's since: nothing is written there for the project, what stood before neither.
	places := w.Places
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		p, err := places(ctx, project)
		p[0].Reserved = []string{"www.example.org"}
		return p, err
	}
	if _, err := w.PutBack(t.Context(), "p1", w.rows()[0].ID); err == nil || !strings.Contains(err.Error(), "belong to this cloud") {
		t.Errorf("put back at a name of the site: %v", err)
	}
	w.Places = places
	if _, err := w.PutBack(t.Context(), "p1", w.rows()[0].ID); err != nil {
		t.Fatal(err)
	}
	same(t, "put back", s.Dump("z1"), swap(before, "a1", "new2 www.example.org A 1 192.0.2.9 proxied")...)
}

// A lost answer to a write: the record is known as the portal's when it stands.
func TestCloudflareLosesTheAnswer(t *testing.T) {
	w, s := sharedZone(t)
	before := s.Dump("z1")
	s.Set(func(s *cftest.Server) { s.Lose = true })
	want := Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}
	if got := states(w.as("p1", "app/1", want)); got != Failed {
		t.Errorf("a lost answer: %s", got)
	}
	s.Set(func(s *cftest.Server) { s.Lose = false })
	if got := states(w.as("p1", "app/1", want)); got != Ready {
		t.Errorf("asked again: %s", got)
	}
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	same(t, "released", s.Dump("z1"), before)
}

// Disconnecting takes out what the portal wrote for this project. The zone, what others have in it and what was changed by hand stay.
func TestDisconnectAZoneAtCloudflare(t *testing.T) {
	w, s := sharedZone(t)
	ctx, before := t.Context(), s.Dump("z1")
	place := func() Place { p, _ := w.Places(ctx, "p1"); return p[0] }
	wants := []Want{{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}, {FQDN: "example.org", Type: "TXT", Values: []string{"token"}}, {FQDN: "hand.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}}
	w.as("p1", "app/1", wants...)
	w.as("p2", "app/2", Want{FQDN: "example.org", Type: "TXT", Values: []string{"token"}})
	s.Set(func(s *cftest.Server) {
		i := slices.IndexFunc(s.Records["z1"], func(r cftest.Record) bool { return r.Name == "hand.example.org" })
		s.Records["z1"][i].Content = "192.0.2.66"
	})
	gone := 0
	leave := func(context.Context) error { gone++; return nil }

	// Cloudflare is down: nothing is given up, so a second try finds everything.
	s.Set(func(s *cftest.Server) { s.Down = true })
	if err := w.Disconnect(ctx, place(), "p1", nil, leave); err == nil || gone != 0 || len(w.rows()) != 4 {
		t.Errorf("while Cloudflare is down: %v, %d, %d rows", err, gone, len(w.rows()))
	}
	s.Set(func(s *cftest.Server) { s.Down = false })
	if err := w.Disconnect(ctx, place(), "p1", nil, leave); err != nil || gone != 1 {
		t.Fatalf("disconnect: %v, %d", err, gone)
	}
	same(t, "disconnected", s.Dump("z1"), append(strings.Split(before, "\n"), `new3 example.org TXT 120 "token"`, "new2 hand.example.org A 60 192.0.2.66")...)
	for _, n := range w.rows() {
		if n.ProjectID == "p1" && !strings.HasPrefix(n.Zone, elsewhere) {
			t.Errorf("a row of p1 is left in the zone: %+v", n)
		}
	}

	// A token that does not work: the project gets out all the same, and the record stays at Cloudflare.
	w.as("p2", "app/2", Want{FQDN: "two.example.org", Type: "A", Values: []string{"192.0.2.2"}, TTL: 60}, Want{FQDN: "example.org", Type: "TXT", Values: []string{"token"}})
	left := s.Dump("z1")
	s.Set(func(s *cftest.Server) { delete(s.Tokens, "p2") })
	if got := w.as("p2", "app/2", Want{FQDN: "two.example.org", Type: "A", Values: []string{"192.0.2.3"}, TTL: 60}); got[0].State != Failed || !strings.Contains(got[0].Message, "Enter a new token") {
		t.Errorf("with a withdrawn token: %+v", got)
	}
	p2, _ := w.Places(ctx, "p2")
	if err := w.Disconnect(ctx, p2[0], "p2", nil, leave); err != nil || gone != 2 {
		t.Errorf("disconnect without a token: %v", err)
	}
	same(t, "with a withdrawn token", s.Dump("z1"), left)
	var rows []*Name
	if err := w.Store.Find(ctx, pgdoc.M{"zone": "cloudflare/z1"}, &rows); err != nil || len(rows) != 0 {
		t.Errorf("%d rows are left in the zone, %v", len(rows), err)
	}

	// The same when the token still reads and Cloudflare refuses it at the write.
	w, s = sharedZone(t)
	w.as("p1", "app/1", wants[0])
	left = s.Dump("z1")
	s.Set(func(s *cftest.Server) { s.Tokens["p1"] = cftest.Token{Zones: []string{"z1"}, ReadOnly: true} })
	if err := w.Disconnect(ctx, place(), "p1", nil, leave); err != nil || gone != 3 || !strings.HasPrefix(w.rows()[0].Zone, elsewhere) {
		t.Errorf("disconnect with a token that may only read: %v, %+v", err, w.rows()[0])
	}
	same(t, "with a token that may only read", s.Dump("z1"), left)
}

// again takes a record out and puts the same value there as another record, as another program does that looks after the name.
func again(s *cftest.Server, name, typ string) {
	s.Set(func(s *cftest.Server) {
		recs := slices.Clone(s.Records["z1"])
		for i := range recs {
			if recs[i].Name == name && recs[i].Type == typ && strings.HasPrefix(recs[i].ID, "new") {
				recs[i].ID, recs[i].Comment = "his-"+recs[i].ID, "of another program"
			}
		}
		s.Records["z1"] = recs
	})
}

// A value that somebody deleted and put there again is his record, although it reads the same: no release and no disconnect takes it.
func TestTheSameValueInAnotherRecordIsHis(t *testing.T) {
	wants := []Want{{FQDN: "_imaps._tcp.example.org", Type: "SRV", Values: []string{"0 1 993 ours.example.org."}}, {FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60},
		{FQDN: "example.org", Type: "TXT", Values: []string{"token", "v=spf1 ip4:192.0.2.1 ~all"}}}
	for _, how := range []string{"release", "disconnect", "a value less"} {
		for _, looked := range []bool{false, true} {
			w, s := sharedZone(t)
			ctx := t.Context()
			before := s.Dump("z1")
			finish := func() {
				t.Helper()
				var err error
				switch p, _ := w.Places(ctx, "p1"); how {
				case "release":
					err = w.Release(ctx, "p1", "app/1")
				case "disconnect":
					err = w.Disconnect(ctx, p[0], "p1", nil, nil)
				default:
					w.as("p1", "app/1", Want{FQDN: "example.org", Type: "TXT", Values: []string{"another"}})
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if got := states(w.as("p1", "app/1", wants...)); got != "READY READY READY READY" {
				t.Fatal(got)
			}
			for _, r := range [][2]string{{"_imaps._tcp.example.org", "SRV"}, {"new.example.org", "A"}, {"example.org", "TXT"}} {
				again(s, r[0], r[1])
			}
			his := s.Dump("z1")
			if looked { // between, and the portal still wants the values: they stand
				w.sweep(2 * time.Hour)
				for _, n := range w.rows() {
					if n.State != Ready {
						t.Errorf("%s: %s %s %s", how, n.Type, n.State, n.Message)
					}
				}
			}
			finish()
			got := strings.Join(slices.DeleteFunc(strings.Split(s.Dump("z1"), "\n"), func(l string) bool { return strings.Contains(l, `"another"`) }), "\n")
			same(t, fmt.Sprintf("%s, looked %t", how, looked), got, strings.Split(his, "\n")...)
			if how == "a value less" {
				continue
			}
			// The control: what the portal wrote goes.
			w, s = sharedZone(t)
			w.as("p1", "app/1", wants...)
			finish()
			same(t, how+", nothing changed by hand", s.Dump("z1"), strings.Split(before, "\n")...)
		}
	}
}

// Nor does another value that is wanted there take its place without his consent.
func TestHisRecordIsNotReplacedUnasked(t *testing.T) {
	w, s := sharedZone(t)
	a := func(v string, replace ...string) Want {
		return Want{FQDN: "new.example.org", Type: "A", Values: []string{v}, TTL: 60, Replace: replace}
	}
	w.as("p1", "app/1", a("192.0.2.1"))
	again(s, "new.example.org", "A")
	his := s.Dump("z1")
	if items := w.as("p1", "app/1", a("192.0.2.2")); items[0].State != Conflict || !slices.Equal(items[0].Replace, []string{"192.0.2.1"}) {
		t.Errorf("%+v", items[0])
	}
	same(t, "not agreed", s.Dump("z1"), strings.Split(his, "\n")...)
	if got := states(w.as("p1", "app/1", a("192.0.2.2", "192.0.2.1"))); got != Ready || !strings.Contains(s.Dump("z1"), "new.example.org A 60 192.0.2.2") {
		t.Errorf("agreed: %s\n%s", got, s.Dump("z1"))
	}
}

// Two owners want one value. When it is written again for one of them, the other still knows the record, and the last one takes it out.
func TestTwoOwnersOfOneRecord(t *testing.T) {
	w, s := sharedZone(t)
	ctx, before := t.Context(), s.Dump("z1")
	token := Want{FQDN: "example.org", Type: "TXT", Values: []string{"token"}}
	w.as("p1", "app/1", token)
	w.as("p2", "app/2", token)
	s.Set(func(s *cftest.Server) {
		s.Records["z1"] = slices.DeleteFunc(slices.Clone(s.Records["z1"]), func(r cftest.Record) bool { return r.Content == `"token"` })
	})
	if got := states(w.as("p1", "app/1", token)); got != Ready || !strings.Contains(s.Dump("z1"), "new2 ") {
		t.Fatalf("written again: %s\n%s", got, s.Dump("z1"))
	}
	for _, o := range [][2]string{{"p1", "app/1"}, {"p2", "app/2"}} {
		if err := w.Release(ctx, o[0], o[1]); err != nil {
			t.Fatal(err)
		}
	}
	same(t, "after the last owner", s.Dump("z1"), before)
}

// His part of an SPF line, edited by hand in the same record, stays his, and the portal's part stays the portal's.
func TestAnSPFLineEditedAtCloudflare(t *testing.T) {
	w, s := sharedZone(t)
	line := func(content string) {
		s.Set(func(s *cftest.Server) {
			i := slices.IndexFunc(s.Records["z1"], func(r cftest.Record) bool { return strings.Contains(r.Content, "v=spf1") })
			if i < 0 {
				s.Records["z1"] = append(s.Records["z1"], cftest.Record{ID: "spf", Type: "TXT", Name: "example.org", TTL: 120})
				i = len(s.Records["z1"]) - 1
			}
			s.Records["z1"][i].Content = content
		})
	}
	line(`"v=spf1 mx -all"`)
	if got := states(w.as("p1", "app/1", Want{FQDN: "example.org", Type: "TXT", Values: []string{"v=spf1 ip4:192.0.2.1 ~all"}, Replace: []string{"v=spf1 mx -all"}})); got != Ready {
		t.Fatal(got)
	}
	line(`"v=spf1 mx include:news.example ip4:192.0.2.1 -all"`)
	w.sweep(2 * time.Hour)
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	if got := s.Dump("z1"); !strings.Contains(got, `"v=spf1 mx include:news.example -all"`) || strings.Count(got, "v=spf1") != 1 {
		t.Errorf("released:\n%s", got)
	}

	// A line that he deleted and wrote again is all his, also when it reads the same.
	if got := states(w.as("p1", "app/1", Want{FQDN: "example.org", Type: "TXT", Values: []string{"v=spf1 ip4:192.0.2.1 ~all"}, Replace: []string{"v=spf1 mx include:news.example -all"}})); got != Ready {
		t.Fatal(got)
	}
	again(s, "example.org", "TXT")
	his := s.Dump("z1")
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	same(t, "a line of his", s.Dump("z1"), strings.Split(his, "\n")...)
}

// What was decided about a name is not written when it changed between the look and the write: neither for the portal nor for an editor.
func TestANameThatChangesBeforeTheWrite(t *testing.T) {
	// byHand changes the record id at the second list of records from now: the one right before the write.
	byHand := func(s *cftest.Server, id string, change func(*cftest.Record)) {
		n := 0
		s.Set(func(s *cftest.Server) {
			s.OnList = func(s *cftest.Server) {
				if n++; n == 2 {
					i := slices.IndexFunc(s.Records["z1"], func(r cftest.Record) bool { return r.ID == id })
					s.Records["z1"] = slices.Clone(s.Records["z1"])
					change(&s.Records["z1"][i])
				}
			}
		})
	}
	mail := Want{FQDN: "example.org", Type: "MX", Values: []string{"10 ours.example.org."}, Replace: []string{"10 mx.example.net."}}

	w, s := sharedZone(t)
	before := s.Dump("z1")
	byHand(s, "m1", func(r *cftest.Record) { r.Content = "third.example.net" })
	items := w.as("p1", "app/1", mail)
	third := swap(before, "m1", "m1 example.org MX 300 third.example.net")
	same(t, "agreed to another mail host", s.Dump("z1"), third...)
	if items[0].State != Failed || !strings.Contains(items[0].Message, "at the same moment") {
		t.Errorf("%+v", items[0])
	}
	w.sweep(time.Minute)
	same(t, "and after the sweep", s.Dump("z1"), third...)
	if got := w.rows()[0]; got.State != Conflict || !slices.Equal(got.There, []string{"10 third.example.net."}) || len(got.Values)+len(got.Writing) != 0 {
		t.Errorf("the row: %+v", got)
	}
	// The control: nobody changes it.
	w, s = sharedZone(t)
	if got := states(w.as("p1", "app/1", mail)); got != Ready {
		t.Errorf("the control: %s", got)
	}

	for what, c := range map[string]struct {
		id     string
		change func(*cftest.Record)
		edit   func(CloudflareZone) error
	}{
		"a delete, the value changed": {"a1", func(r *cftest.Record) { r.Content = "192.0.2.77" }, func(z CloudflareZone) error { return z.DeleteRecord(t.Context(), "www", "A", nil) }},
		"a delete, put there again":   {"a1", func(r *cftest.Record) { r.ID = "a2" }, func(z CloudflareZone) error { return z.DeleteRecord(t.Context(), "www", "A", nil) }},
		"another list": {"m1", func(r *cftest.Record) { r.Content = "third.example.net" }, func(z CloudflareZone) error {
			return z.SetRecord(t.Context(), "@", "MX", 60, []string{"5 mail.example.org."}, nil)
		}},
	} {
		s, z := atCloudflare(t)
		var now string
		byHand(s, c.id, func(r *cftest.Record) { c.change(r) })
		err := c.edit(z)
		if now = s.Dump("z1"); !errors.Is(err, errChanged) || strings.Contains(now, "new") || strings.Count(now, "\n") != 5 {
			t.Errorf("%s: %v\n%s", what, err, now)
		}
	}
}

// The sweep reads what is due and then does it. A name that went on to another project meanwhile is that one's.
func TestTheSweepLeavesWhatWentToAnotherProject(t *testing.T) {
	a := Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}
	b := Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.2"}, TTL: 60}
	for _, disconnected := range []bool{true, false} {
		w, s := sharedZone(t)
		ctx := t.Context()
		w.as("p1", "app/1", a)
		places, passing, gone := w.Places, false, false
		w.Places = func(ctx context.Context, project string) ([]Place, error) {
			if project == "p1" && passing { // the sweep has its list of what is due, and asks for the zones of p1
				passing = false
				if disconnected {
					p, _ := places(ctx, "p1")
					if err := w.Disconnect(ctx, p[0], "p1", nil, func(context.Context) error { gone = true; return nil }); err != nil {
						t.Error(err)
					}
				} else if err := w.Release(ctx, "p1", "app/1"); err != nil {
					t.Error(err)
				}
				if got := states(w.as("p2", "app/2", b)); got != Ready {
					t.Errorf("p2: %s", got)
				}
				s.Set(func(s *cftest.Server) { delete(s.Tokens, "p1") }) // whoever goes on with the row for p1 makes an error of it
			}
			if project == "p1" && gone {
				return nil, nil
			}
			return places(ctx, project)
		}
		for _, n := range w.rows() {
			if _, err := w.Store.SetByID(ctx, n.ID, pgdoc.M{"checkedAt": time.Now().Add(-2 * time.Hour)}, nil); err != nil {
				t.Fatal(err)
			}
		}
		passing = true
		w.Sweep(ctx, InInternet)
		if passing {
			t.Fatal("the hook did not run")
		}
		for _, n := range w.rows() {
			if n.ProjectID == "p1" && (!disconnected || !slices.Equal(n.Want, a.Values)) {
				t.Errorf("disconnected %t: p1 has %+v", disconnected, n)
			}
		}
		if rows, _ := w.rowsOf(ctx, "p2", "app/2"); len(rows) != 1 || rows[0].State != Ready || rows[0].Zone != "cloudflare/z1" || !strings.Contains(s.Dump("z1"), "new.example.org A 60 192.0.2.2") {
			t.Errorf("disconnected %t: p2 has %d rows\n%s", disconnected, len(rows), s.Dump("z1"))
		}
	}
}

// The same when the project got a zone further down meanwhile and the sweep gives its names to that one.
func TestAMoveLeavesWhatWentToAnotherProject(t *testing.T) {
	w, s := sharedZone(t)
	at := func(v string) Want { return Want{FQDN: "x.deep.example.org", Type: "A", Values: []string{v}, TTL: 60} }
	w.as("p1", "app/1", at("192.0.2.1"))
	s.Set(func(s *cftest.Server) {
		s.Zones = append(s.Zones, cftest.Zone{ID: "z2", Name: "deep.example.org", Status: "active"})
		s.Tokens["p1"] = cftest.Token{Zones: []string{"z1", "z2"}}
	})
	deep := zoneOn(s, "p1")
	deep.id, deep.name = "z2", "deep.example.org."
	places, passing := w.Places, true
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		if project == "p1" && passing { // the sweep has its list of what is due
			passing = false
			if err := w.Release(ctx, "p1", "app/1"); err != nil {
				t.Error(err)
			}
			w.as("p2", "app/2", at("192.0.2.2"))
		}
		p, err := places(ctx, project)
		if project == "p1" {
			p = append(p, Place{Key: "cloudflare/z2", Name: deep.name, Backend: deep})
		}
		return p, err
	}
	w.sweep(2 * time.Hour)
	if rows := w.rows(); passing || len(rows) != 1 || rows[0].ProjectID != "p2" || rows[0].Old || rows[0].State != Ready || s.Dump("z2") != "" {
		t.Errorf("the hook waits: %t, %d rows, the first %+v, in the zone further down %q", passing, len(rows), rows[0], s.Dump("z2"))
	}
}

// And when somebody puts back what stood there before: the row is looked up before the wait for the zone.
func TestPutBackLeavesWhatWentToAnotherProject(t *testing.T) {
	w, s := sharedZone(t)
	id := w.as("p1", "app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60, Replace: []string{"192.0.2.9"}})[0].ID
	places, asked, now := w.Places, 0, s.Dump("z1")
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		if asked++; asked == 2 { // it has the lock, and looks the zone up again
			if _, err := w.Store.SetByID(ctx, id, pgdoc.M{"projectId": "p2", "owner": "app/2"}, nil); err != nil {
				t.Error(err)
			}
		}
		return places(ctx, project)
	}
	if _, err := w.PutBack(t.Context(), "p1", id); err == nil || !strings.Contains(err.Error(), "DNS name not found") || asked != 2 {
		t.Errorf("%v, asked %d times", err, asked)
	}
	same(t, "the record of the other project", s.Dump("z1"), now)
}

// A project that asked for a name of the site and was refused holds nothing: the site gets it. One that had it before keeps it.
func TestARefusedNameIsFreeForTheSite(t *testing.T) {
	w, s := sharedZone(t)
	a := func(v string) Want {
		return Want{FQDN: "x.apps.example.org", Type: "A", Values: []string{v}, TTL: 60}
	}
	if got := states(w.as("p1", "app/1", a("192.0.2.1"))); got != Conflict {
		t.Fatal(got)
	}
	for range 3 { // the row waits, and never has the id that says whose the record is
		if n := w.rows()[0]; n.ID == n.key("") {
			t.Fatal("the project holds the name")
		}
		w.sweep(time.Hour)
	}
	if items := w.as(Site, "server/1", a("192.0.2.5")); items[0].State != Ready {
		t.Errorf("the site: %+v", items[0])
	}
	if !strings.Contains(s.Dump("z1"), "x.apps.example.org A 60 192.0.2.5") {
		t.Error(s.Dump("z1"))
	}

	// What a project had there before the site took the ending stays, until it is released.
	w, s = sharedZone(t)
	places, reserved := w.Places, false
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		p, err := places(ctx, project)
		if !reserved {
			p[0].Reserved = nil
		}
		return p, err
	}
	w.as("p1", "app/1", a("192.0.2.1"))
	reserved = true
	s.Set(func(s *cftest.Server) { s.Down = true }) // that a zone cannot be read does not say that nothing stands there
	w.sweep(2 * time.Hour)
	s.Set(func(s *cftest.Server) { s.Down = false })
	w.sweep(2 * time.Hour)
	if items := w.as(Site, "server/1", a("192.0.2.5")); items[0].State != Conflict || !strings.Contains(s.Dump("z1"), "x.apps.example.org A 60 192.0.2.1") {
		t.Errorf("a name that a project had before: %+v\n%s", items[0], s.Dump("z1"))
	}
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	w.sweep(time.Hour)
	if !strings.Contains(s.Dump("z1"), "x.apps.example.org A 60 192.0.2.5") {
		t.Errorf("after its release:\n%s", s.Dump("z1"))
	}
}

// A project asked for a name before the site took the ending, and nothing of it stands there. The name is free for the site, and what the
// site writes there is not taken for the project's, not with the same value either.
func TestANameOfWhichNothingStandsIsFreeForTheSite(t *testing.T) {
	const name = "x.apps.example.org"
	a := Want{FQDN: name, Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}
	for what, first := range map[string]func(*cftest.Server){
		"another record stood there": func(s *cftest.Server) {
			s.Records["z1"] = append(slices.Clone(s.Records["z1"]), cftest.Record{ID: "hand", Type: "A", Name: name, Content: "192.0.2.50", TTL: 60})
		},
		"Cloudflare did not let it look": func(s *cftest.Server) { s.Fault = &cftest.Fault{Status: 400, Code: 9999} },
		"a write that never got there":   func(s *cftest.Server) { s.OnBatch = func(*cftest.Server) { panic(http.ErrAbortHandler) } },
		"its token was withdrawn":        func(s *cftest.Server) { delete(s.Tokens, "p1") },
		"somebody took its record out":   func(*cftest.Server) {},
	} {
		for _, alias := range []bool{false, true} { // it wants an alias there by now, and the address is an old one
			w, s := sharedZone(t)
			places, reserved := w.Places, false
			w.Places = func(ctx context.Context, project string) ([]Place, error) {
				p, err := places(ctx, project)
				if !reserved {
					p[0].Reserved = nil
				}
				return p, err
			}
			s.Set(first)
			w.as("p1", "app/1", a)
			if alias {
				w.as("p1", "app/1", Want{FQDN: name, Type: "CNAME", Values: []string{"host.example.net."}})
			}
			reserved = true
			s.Set(func(s *cftest.Server) {
				s.Fault, s.OnBatch = nil, nil
				s.Records["z1"] = slices.DeleteFunc(slices.Clone(s.Records["z1"]), func(r cftest.Record) bool { return r.Name == name })
			})
			w.sweep(2 * time.Hour)
			if items := w.as(Site, "server/1", a); items[0].State != Ready {
				t.Errorf("%s, alias %t: the site: %+v", what, alias, items[0])
			}
			w.sweep(2 * time.Hour)
			if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(s.Dump("z1"), name+" A 60 192.0.2.1") {
				t.Errorf("%s, alias %t: the project took the site's record out:\n%s", what, alias, s.Dump("z1"))
			}
		}
	}
}

// Work that waited for a zone goes by the names the site has when it gets its turn. And who changes them waits for the work that runs.
func TestTheSiteTakesNamesWhileWorkWaits(t *testing.T) {
	w, s := sharedZone(t)
	ctx, before := t.Context(), s.Dump("z1")
	places, reserved := w.Places, atomic.Bool{}
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		p, err := places(ctx, project)
		if !reserved.Load() {
			p[0].Reserved = nil
		}
		return p, err
	}
	p, _ := w.Places(ctx, "p1")
	free := w.held("dns-zone:cloudflare/z1")
	errs := make(chan error, 2)
	go func() {
		_, err := w.Edit(ctx, p[0], "p1", func(ctx context.Context, b Backend, m powerdns.Merge) error {
			return b.(Editor).SetRecord(ctx, "x.apps", "A", 60, []string{"192.0.2.1"}, m)
		})
		errs <- err
	}()
	go func() {
		items, err := w.Ensure(ctx, "p1", "app/1", []Want{{FQDN: "y.apps.example.org", Type: "A", Values: []string{"192.0.2.1"}}})
		if err == nil && items[0].State == Conflict {
			err = errors.New(items[0].Message)
		}
		errs <- err
	}()
	time.Sleep(300 * time.Millisecond) // both have looked up the zone and wait for it
	reserved.Store(true)
	free()
	for range 2 {
		if err := <-errs; err == nil || !strings.Contains(err.Error(), "belong to this cloud") {
			t.Errorf("written with the names from before the wait: %v", err)
		}
	}
	same(t, "nothing written", s.Dump("z1"), before)

	change := func(ctx context.Context) error {
		return w.Store.DB().WithTx(ctx, func(tc context.Context) error { return w.Store.DB().LockXact(tc, SiteNames) })
	}
	if err := w.lock(ctx, "p1", nil, []string{"dns-zone:a"}, func(ctx context.Context) error {
		if err := w.lock(ctx, "p1", nil, []string{"dns-zone:b"}, func(context.Context) error { return nil }); err != nil {
			t.Errorf("work in two zones at a time: %v", err)
		}
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if err := change(short); err == nil {
			t.Error("the names of the site changed while a zone was worked on")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := change(ctx); err != nil {
		t.Errorf("when nothing runs: %v", err)
	}
}

// A second disconnect that comes late finds another connection of the same domain, and leaves it and its names alone.
func TestALateDisconnectTouchesNothing(t *testing.T) {
	w, s := sharedZone(t)
	ctx := t.Context()
	places, row := w.Places, "first"
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		p, err := places(ctx, project)
		if p[0].Row = row; row == "" {
			return nil, err
		}
		return p, err
	}
	a := Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}
	w.as("p1", "app/1", a)
	old, _ := w.Places(ctx, "p1")
	if err := w.Disconnect(ctx, old[0], "p1", nil, func(context.Context) error { row = ""; return nil }); err != nil {
		t.Fatal(err)
	}
	row = "second"
	w.as("p1", "app/1", a)
	now, rows := s.Dump("z1"), w.rows()
	if err := w.Disconnect(ctx, old[0], "p1", nil, func(context.Context) error { t.Error("the new connection went"); return nil }); !errors.Is(err, ErrNoZone) {
		t.Errorf("the late one: %v", err)
	}
	if after := w.rows(); len(rows) != 1 || len(after) != 1 || after[0].Zone != "cloudflare/z1" || len(after[0].Values) != 1 || after[0].Values[0].Found {
		t.Errorf("the names: %+v", after[0])
	}
	same(t, "the zone", s.Dump("z1"), now)
	if err := w.Release(ctx, "p1", "app/1"); err != nil || strings.Contains(s.Dump("z1"), "new.example.org") {
		t.Errorf("the record is not known as the portal's any more: %v\n%s", err, s.Dump("z1"))
	}
}

// A project connects a domain while work of its names goes on that began without it. That work looks at the zones again under the lock.
func TestADomainIsConnectedWhileWorkWaits(t *testing.T) {
	w, s := sharedZone(t)
	ctx, before := t.Context(), s.Dump("z1")
	places, late := w.Places, false
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		if late { // the first look is from before the connect
			late = false
			return nil, nil
		}
		return places(ctx, project)
	}
	a := Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}

	// A list of records does not go into the new zone while another replica works there.
	free := w.held("dns-zone:cloudflare/z1")
	w.wait, late = 300*time.Millisecond, true
	if items, err := w.Ensure(ctx, "p1", "app/1", []Want{a}); err == nil || !strings.Contains(err.Error(), busyZone) || s.Dump("z1") != before {
		t.Errorf("written without the lock of the zone: %+v %v\n%s", items, err, s.Dump("z1"))
	}
	free()
	w.wait = waitForZone
	if got := states(w.as("p1", "app/1", a)); got != Ready {
		t.Fatal(got)
	}

	// The sweep takes no name out of the zone, and what the portal wrote there stays known as its own.
	late = true
	w.sweep(2 * time.Hour)
	if n := w.rows()[0]; late || n.Zone != "cloudflare/z1" || n.State != Ready {
		t.Errorf("after the sweep: %+v", n)
	}
	if err := w.Release(ctx, "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	same(t, "released", s.Dump("z1"), before)
}

// Only a token that Cloudflare refuses, or that is gone, ends a disconnect without the records taken out. Everything else is tried again,
// also when the project has no record of the portal there, and also half way.
func TestADisconnectThatHasToWait(t *testing.T) {
	for what, c := range map[string]struct {
		fault func(*world, *cftest.Server) (undo func())
		names int
		want  string
	}{
		"Cloudflare is down, no names": {func(_ *world, s *cftest.Server) func() {
			s.Set(func(s *cftest.Server) { s.Down = true })
			return func() { s.Set(func(s *cftest.Server) { s.Down = false }) }
		}, 0, ""},
		"an error that says nothing of the token": {func(_ *world, s *cftest.Server) func() {
			s.Set(func(s *cftest.Server) { s.Fault = &cftest.Fault{Status: 400, Code: 9999} })
			return func() { s.Set(func(s *cftest.Server) { s.Fault = nil }) }
		}, 2, ""},
		"a token this replica cannot read": {func(w *world, _ *cftest.Server) func() {
			places := w.Places
			w.Places = func(ctx context.Context, project string) ([]Place, error) {
				p, err := places(ctx, project)
				p[0].Backend, p[0].Err = nil, httpx.NewError(503, 503, "This token cannot be read")
				return p, err
			}
			return func() { w.Places = places }
		}, 2, "This token cannot be read"},
		"down after the first record": {func(_ *world, s *cftest.Server) func() {
			s.Set(func(s *cftest.Server) { s.OnBatch = func(s *cftest.Server) { s.Down = true } })
			return func() { s.Set(func(s *cftest.Server) { s.Down, s.OnBatch = false, nil }) }
		}, 2, ""},
		"somebody changes the second record at that moment": {func(_ *world, s *cftest.Server) func() {
			set := func(s *cftest.Server, v string) {
				s.Records["z1"] = slices.Clone(s.Records["z1"])
				for i, r := range s.Records["z1"] {
					if strings.HasPrefix(r.ID, "new") {
						s.Records["z1"][i].Content = v
					}
				}
			}
			lists := 0
			s.Set(func(s *cftest.Server) {
				s.OnList = func(s *cftest.Server) {
					if lists++; lists == 3 { // the zone, the first name, the second name
						set(s, "192.0.2.77")
					}
				}
			})
			return func() { s.Set(func(s *cftest.Server) { s.OnList = nil; set(s, "192.0.2.1") }) }
		}, 2, "The domain is still connected. Try again"},
	} {
		w, s := sharedZone(t)
		ctx, before := t.Context(), s.Dump("z1")
		wants := []Want{{FQDN: "a.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}, {FQDN: "b.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60}}
		w.as("p1", "app/1", wants[:c.names]...)
		p, _ := w.Places(ctx, "p1")
		gone := 0
		leave := func(context.Context) error { gone++; return nil }
		undo := c.fault(w, s)
		if err := w.Disconnect(ctx, p[0], "p1", nil, leave); err == nil || !strings.Contains(err.Error(), c.want) || gone != 0 {
			t.Errorf("%s: %v, gone %d", what, err, gone)
		}
		undo()
		if err := w.Disconnect(ctx, p[0], "p1", nil, leave); err != nil || gone != 1 {
			t.Errorf("%s, then: %v, gone %d", what, err, gone)
		}
		same(t, what, s.Dump("z1"), before)
	}
}

// Cloudflare keeps two spellings of one text as two records. A release takes out the portal's.
func TestOneTextInTwoRecords(t *testing.T) {
	w, s := sharedZone(t)
	before := strings.Split(s.Dump("z1"), "\n")
	w.as("p1", "app/1", Want{FQDN: "example.org", Type: "TXT", Values: []string{"token"}})
	s.Set(func(s *cftest.Server) {
		s.Records["z1"] = slices.Insert(slices.Clone(s.Records["z1"]), 0, cftest.Record{ID: "his", Type: "TXT", Name: "example.org", Content: `"tok" "en"`, TTL: 120})
	})
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	same(t, "released", s.Dump("z1"), append(before, `his example.org TXT 120 "tok" "en"`)...)
}

// Somebody deletes a record of the portal, Cloudflare refuses the portal's new one, and then he adds the same value himself: it is his.
func TestARefusedWriteForgetsNoRecord(t *testing.T) {
	w, s := sharedZone(t)
	w.as("p1", "app/1", Want{FQDN: "new.example.org", Type: "A", Values: []string{"192.0.2.1"}, TTL: 60})
	mine := s.Records["z1"][len(s.Records["z1"])-1]
	lists := 0
	s.Set(func(s *cftest.Server) {
		s.Records["z1"] = slices.Clone(s.Records["z1"][:len(s.Records["z1"])-1])
		s.OnList = func(s *cftest.Server) {
			if lists++; lists == 2 { // the one right before the write
				s.Fault = &cftest.Fault{Status: 400, Code: 9999}
			}
		}
	})
	w.sweep(2 * time.Hour)
	if got := w.rows()[0]; got.State != Conflict || !strings.Contains(got.Message, "refuses this record") {
		t.Fatalf("%+v", got)
	}
	mine.ID = "his"
	s.Set(func(s *cftest.Server) { s.Fault, s.OnList = nil, nil; s.Records["z1"] = append(s.Records["z1"], mine) })
	now := s.Dump("z1")
	w.sweep(2 * time.Hour)
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	same(t, "his record", s.Dump("z1"), strings.Split(now, "\n")...)
}

// A write that did not happen, or of which nobody knows, takes away nothing of what is known about the records that stand.
func TestAFailedWriteForgetsNoRecord(t *testing.T) {
	w, s := sharedZone(t)
	a := func(v string) Want {
		return Want{FQDN: "new.example.org", Type: "A", Values: []string{v}, TTL: 60}
	}
	w.as("p1", "app/1", a("192.0.2.1"))
	before := s.Dump("z1")
	s.Set(func(s *cftest.Server) {
		s.OnBatch = func(s *cftest.Server) { panic(http.ErrAbortHandler) } // the request never gets there
	})
	if got := states(w.as("p1", "app/1", a("192.0.2.2"))); got != Failed {
		t.Fatal(got)
	}
	same(t, "nothing happened", s.Dump("z1"), strings.Split(before, "\n")...)
	s.Set(func(s *cftest.Server) { s.OnBatch = nil })
	again(s, "new.example.org", "A")
	his := s.Dump("z1")
	w.sweep(time.Minute)
	if got := w.rows()[0]; got.State != Conflict {
		t.Errorf("%+v", got)
	}
	same(t, "his record", s.Dump("z1"), strings.Split(his, "\n")...)
}

// A change that Cloudflare refuses for its rate limit is not on its way: nobody has to wait until it can no longer arrive.
func TestAThrottledChangeIsNotOnItsWay(t *testing.T) {
	w, s := sharedZone(t)
	before, lists := s.Dump("z1"), 0
	s.Set(func(s *cftest.Server) {
		s.OnList = func(s *cftest.Server) {
			if lists++; lists == 2 { // the look right before the write
				s.Fault = &cftest.Fault{Status: http.StatusTooManyRequests, Code: 10000}
			}
		}
	})
	if got := states(w.as("p1", "app/1", Want{FQDN: "new.example.org", Type: "TXT", Values: []string{"token"}, TTL: 60})); got != string(Failed) || lists != 2 {
		t.Fatalf("%s after %d lists", got, lists)
	}
	s.Set(func(s *cftest.Server) { s.Fault, s.OnList = nil, nil })
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	if rows := w.rows(); len(rows) != 0 {
		t.Errorf("still waits: %+v", rows[0])
	}
	same(t, "after a throttled change", s.Dump("z1"), before)
}
