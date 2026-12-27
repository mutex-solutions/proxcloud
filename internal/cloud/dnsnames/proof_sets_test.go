package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames/cftest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// A provider that replaces all TXT values at proofName. Only guarded writes
// reject a stale read. All three providers use the same zone id.
type testSet struct {
	mu                     sync.Mutex
	values, pending        []string
	guarded, lose, discard bool
	delay, refuse          bool
	edits, calls           int
	onRead                 func()
}

func (d *testSet) Zones(context.Context) ([]Zone, error) {
	ns := "set.example.org"
	if d.guarded {
		ns = "Guarded.Example.Org."
	}
	return []Zone{{ZoneID: "z1", Name: "example.org", NameServers: []string{ns}}}, nil
}

func (d *testSet) hasTXT(_ context.Context, _, _, v string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Contains(d.values, v), nil
}

func (d *testSet) AddTXT(_ context.Context, zone, name, v string) (string, error) {
	_, err := d.update(zone, name, v, true)
	return "", err
}

func (d *testSet) RemoveTXT(_ context.Context, zone, name, v, _ string) (bool, error) {
	return d.update(zone, name, v, false)
}

func (d *testSet) update(zone, name, v string, add bool) (bool, error) {
	if zone != "z1" || name != proofName {
		return false, errors.New("wrong zone or name")
	}
	d.mu.Lock()
	read := slices.Clone(d.values)
	d.calls++
	d.mu.Unlock()
	if d.onRead != nil {
		d.onRead()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.edits > 0 {
		d.edits--
		d.values = append(d.values, fmt.Sprint("edit", d.calls))
	}
	if d.refuse {
		return false, &refusal{status: 400}
	}
	if d.guarded && !slices.Equal(read, d.values) {
		return false, errSetChanged
	}
	i := slices.Index(read, v)
	if (i >= 0) == add || d.discard {
		return false, nil
	}
	if add {
		read = append(read, v)
	} else {
		read = slices.Delete(read, i, i+1)
	}
	if d.delay {
		d.pending = read
		return false, ErrUnavailable
	}
	d.values = read
	if d.lose {
		return false, ErrUnavailable
	}
	return true, nil
}

func proofProviders(t *testing.T) (*Credentials, *cftest.Server, *testSet, *testSet) {
	t.Helper()
	keys, err := textcrypt.NewBlobKeys("v1", map[string]string{"v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	s := NewCredentials(pgFixture(t).C("dnsCredential"), keys)
	if err := s.Store.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	cf := cftest.New(t)
	s.Endpoint = cf.URL
	key := strings.Repeat("test-", 8)
	cf.Tokens[key] = cftest.Token{Zones: []string{"z1"}}
	original := Providers
	t.Cleanup(func() { Providers = original })
	// A test-only provider with record ids reuses the Cloudflare protocol.
	values := original[0]
	values.ID, values.Name = "values", "Test values"
	Providers = append(slices.Clone(original), values)
	guarded, set := &testSet{guarded: true}, &testSet{}
	for _, d := range []*testSet{guarded, set} {
		writes := "set"
		if d.guarded {
			writes = "guarded-set"
		}
		Providers = append(Providers, Provider{ID: writes, Writes: writes, Fields: Providers[0].Fields,
			Wait: 2 * time.Minute, Poll: 4 * time.Second, open: func(map[string]string, string) (Driver, error) { return d, nil }})
	}
	for _, id := range []string{"values", "guarded-set", "set"} {
		in := credentialInput{name: id, provider: id, fields: map[string]string{"token": key}}
		if _, err := s.create(t.Context(), "owner", "sub", in, func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	return s, cf, guarded, set
}

func TestTokenProofUsesPublicServersAndOriginalWriter(t *testing.T) {
	ctx := t.Context()
	s, cf, guarded, set := proofProviders(t)
	for _, tc := range []struct{ ns, provider string }{
		{"", ""}, {"other.example.org.", ""}, {"set.example.org. guarded.example.org.", ""},
		{"ada.ns.example.com.", "values"}, {"guarded.example.org.", "guarded-set"}, {"set.example.org.", "set"},
	} {
		addr := dnsServer(t, map[string][]string{"example.org NS": strings.Fields(tc.ns)}, nil)
		e := &Engine{Resolvers: func(context.Context, string) ([]string, error) { return []string{addr}, nil }}
		doors := map[string]Door{proofName: {}}
		if err := s.LookTokens(ctx, "owner", e, doors, AtZones); err != nil {
			t.Fatal(err)
		}
		d := doors[proofName]
		c, z, err := s.For(ctx, "owner", proofName, d)
		if err != nil || z == nil || (c == nil) != (tc.provider == "") || c != nil && c.Provider != tc.provider {
			t.Fatalf("wrong writer for %q, want %q: %v", tc.ns, tc.provider, err)
		}
		if c == nil {
			continue
		}
		by, wait, poll, err := c.Writer(z)
		p := providerByID(tc.provider)
		if err != nil || wait != p.Wait || poll != p.Poll || ProofSettlement(by) != arrives {
			t.Fatalf("%s: %v %v %v", by, wait, poll, err)
		}
		if err := s.AddTXT(ctx, "owner", by, proofName, "mine"); err != nil {
			t.Fatal(err)
		}
		if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil {
			t.Fatal(err)
		}
	}
	// A failed question at the challenge name can hide a delegation. The
	// parent's answer alone must not authorize a write at another provider.
	addr := dnsServer(t, map[string][]string{"example.org NS": {"set.example.org."}}, func(q dnsmessage.Question, m *dnsmessage.Message) {
		if q.Name.String() == proofName+"." {
			m.RCode = dnsmessage.RCodeServerFailure
		}
	})
	e := &Engine{Resolvers: func(context.Context, string) ([]string, error) { return []string{addr}, nil }}
	doors := map[string]Door{proofName: {}}
	if err := s.LookTokens(ctx, "owner", e, doors, AtZones); err != nil {
		t.Fatal(err)
	}
	if c, _, err := s.For(ctx, "owner", proofName, doors[proofName]); err != nil || c != nil {
		t.Fatalf("used a parent after a failed lookup: writer=%t, error=%v", c != nil, err)
	}
	if len(guarded.values)+len(set.values) != 0 || guarded.calls != 2 || set.calls != 2 || cf.Dump("z1") != "" {
		t.Fatalf("each removal must use just its own writer: %d %d %s", guarded.calls, set.calls, cf.Dump("z1"))
	}
	// An absent value ends the search only in the recorded physical zone.
	// A token that disappeared needs the old fallback search.
	rows, err := s.rows(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	set.values = []string{"foreign", "mine"}
	by, _, _, err := rows[0].Writer(&rows[0].Zones[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil || set.calls != 2 || guarded.calls != 2 {
		t.Fatalf("known writer searched another provider: %v", err)
	}
	if err := s.RemoveTXT(ctx, "owner", "gone", proofName, "mine"); err != nil || !slices.Equal(set.values, []string{"foreign"}) || guarded.calls != 3 {
		t.Fatalf("cleanup skipped a provider sharing the zone id: %v %v", set.values, err)
	}
}

func TestProofDelegation(t *testing.T) {
	ctx := t.Context()
	s := NewCredentials(pgFixture(t).C("dnsCredential"), nil)
	const child = "shop.example.org"
	const name = challenge + "www." + child
	parent := Zone{Name: "example.org", ZoneID: "z1", Active: true, NameServers: []string{"ns.example.org"}}
	legacy := Zone{Name: child, ZoneID: "legacy", Active: true, Editable: true}
	current := Zone{Name: child, ZoneID: "current", Active: true, NameServers: []string{"new.ns.cloudflare.com"}}
	delegated := Zone{Name: child, ZoneID: "child", NameServers: []string{"Child.Example.Org."}}
	for _, tc := range []struct {
		what              string
		cloudflare, other []Zone
		servers           map[string][]string
		want              string
	}{
		{"custom servers", []Zone{parent}, nil, map[string][]string{"example.org NS": {"custom.example.org."}}, "z1"},
		{"new assignment", []Zone{parent}, nil, map[string][]string{"example.org NS": {"new.ns.cloudflare.com."}}, "z1"},
		{"old row", []Zone{legacy}, nil, map[string][]string{}, "legacy"},
		{"cached assignment does not beat proved row", []Zone{legacy, current}, nil, map[string][]string{child + " NS": {"new.ns.cloudflare.com."}}, "legacy"},
		{"cached negative for active child", []Zone{parent, legacy}, nil, map[string][]string{"example.org NS": {"ns.example.org."}}, "legacy"},
		{"parent at another provider", []Zone{legacy}, []Zone{parent}, map[string][]string{"example.org NS": {"ns.example.org."}}, "z1"},
		{"delegated child", []Zone{parent}, []Zone{delegated}, map[string][]string{"example.org NS": {"ns.example.org."}, child + " NS": {"child.example.org."}}, "child"},
		{"delegated to Cloudflare", []Zone{current}, []Zone{delegated}, map[string][]string{child + " NS": {"new.ns.cloudflare.com."}}, "current"},
		{"second active zone on one token", []Zone{legacy}, []Zone{legacy, current}, map[string][]string{child + " NS": {"new.ns.cloudflare.com."}}, "current"},
		{"delegated elsewhere", nil, []Zone{parent}, map[string][]string{"example.org NS": {"ns.example.org."}, child + " NS": {"other.example.org."}}, ""},
		{"delegated challenge", nil, []Zone{parent}, map[string][]string{"example.org NS": {"ns.example.org."}, name + " NS": {"ns.example.org."}}, ""},
		{"alias target is not the zone", nil, []Zone{delegated}, map[string][]string{name + " CNAME": {"alias.example.org."}, "alias.example.org NS": {"elsewhere.example.org."}, child + " NS": {"child.example.org."}}, "child"},
		{"no matching provider", []Zone{parent}, []Zone{delegated}, map[string][]string{child + " NS": {"other.example.org."}}, ""},
		{"two matching providers", []Zone{current}, []Zone{delegated}, map[string][]string{child + " NS": {"child.example.org.", "new.ns.cloudflare.com."}}, ""},
		{"no answer", []Zone{parent}, []Zone{delegated}, map[string][]string{}, ""},
		{"lookup failed", []Zone{parent}, []Zone{delegated}, nil, ""},
		{"lookup failed without Cloudflare", nil, []Zone{delegated}, nil, ""},
	} {
		t.Run(tc.what, func(t *testing.T) {
			for i, z := range tc.cloudflare {
				row := Credential{ProjectID: tc.what, Provider: "cloudflare", Zones: []Zone{z}}
				if err := s.Store.Upsert(ctx, fmt.Sprint(tc.what, i), row); err != nil {
					t.Fatal(err)
				}
			}
			if len(tc.other) > 0 {
				row := Credential{ProjectID: tc.what, Provider: "set", Zones: tc.other}
				if err := s.Store.Upsert(ctx, tc.what, row); err != nil {
					t.Fatal(err)
				}
			}
			addr := dnsServer(t, tc.servers, nil)
			e := &Engine{Resolvers: func(context.Context, string) ([]string, error) {
				if len(tc.other) == 0 {
					t.Error("looked up name servers with only Cloudflare tokens")
				}
				if tc.servers == nil {
					return nil, errNoAnswer
				}
				return []string{addr}, nil
			}}
			look := AtZones
			if len(tc.servers[name+" CNAME"]) > 0 {
				// A cached zone check follows the alias. Token selection must not.
				e.Lately, look = time.Minute, AtLately
				q := question{name, "NS"}
				answers, err := e.public(ctx, tc.what, []question{q}, true)
				if err != nil || !slices.Equal(slices.Concat(answers[q]...), []string{"elsewhere.example.org"}) {
					t.Fatalf("zone check lost the alias target: %v %v", answers, err)
				}
			}
			doors := map[string]Door{name: {}}
			if err := s.LookTokens(ctx, tc.what, e, doors, look); err != nil {
				t.Fatal(err)
			}
			d := doors[name]
			c, z, err := s.For(ctx, tc.what, name, d)
			if err != nil || z == nil || (c == nil) != (tc.want == "") || c != nil && z.ZoneID != tc.want {
				t.Fatalf("got zone %+v, writer=%t, error=%v; want %q", z, c != nil, err, tc.want)
			}
			if tc.what == "delegated child" {
				if backup, _, err := s.For(ctx, tc.what, name, d, c.ID); err != nil || backup != nil {
					t.Errorf("removing the only child token would leave no writer: backup=%t err=%v", backup != nil, err)
				}
			}
			if c != nil && c.Provider == "cloudflare" && len(tc.other) > 0 {
				if by, wait, _, err := c.Writer(z); err != nil || by != c.ID+"/"+HostedKey(z.ZoneID) || wait != 90*time.Second || ProofSettlement(by) != arrives {
					t.Errorf("mixed writer: %q, wait %v, settlement %v, %v", by, wait, ProofSettlement(by), err)
				}
			}
		})
	}
}

// The connected zone can be either side of a delegation. Only the exact
// public zone counts, even when the same server is listed for both.
func TestProofConnectedZoneScope(t *testing.T) {
	ctx := t.Context()
	s := NewCredentials(pgFixture(t).C("dnsCredential"), nil)
	const parent, child = "example.org", "shop.example.org"
	const name = challenge + child
	addr := dnsServer(t, map[string][]string{parent + " NS": {"ns.example.org."}}, nil)
	e := &Engine{Resolvers: func(context.Context, string) ([]string, error) { return []string{addr}, nil }}
	for _, tc := range []struct{ connected, other string }{{parent, child}, {child, parent}} {
		for provider, zone := range map[string]string{"cloudflare": tc.connected, "other": tc.other} {
			z := Zone{ZoneID: "z", Name: zone, Active: true, NameServers: []string{"ns.example.org"}}
			c := Credential{ProjectID: "p", Provider: provider, Zones: []Zone{z}}
			if err := s.Store.Upsert(ctx, provider, c); err != nil {
				t.Fatal(err)
			}
		}
		doors := map[string]Door{name: {Way: ByZone, Place: HostedKey("z"), Zone: tc.connected, Token: "cloudflare"}}
		if err := s.LookTokens(ctx, "p", e, doors, AtZones); err != nil {
			t.Fatal(err)
		}
		c, z, err := s.For(ctx, "p", name, doors[name])
		if err != nil || doors[name].TokenZone != parent {
			t.Fatalf("connected %s: public zone %q, err=%v", tc.connected, doors[name].TokenZone, err)
		}
		if tc.connected == parent && (c != nil || z != nil) {
			t.Error("expected the names engine for the connected parent")
		}
		if tc.other == parent && (c == nil || c.Provider != "other") {
			t.Error("the connected zone hid the only matching provider")
		}
	}
}

func TestProofCloudflareKeepsLongestZoneOfAToken(t *testing.T) {
	ctx := t.Context()
	s, cf, _, _ := proofProviders(t)
	const name = challenge + "shop.example.org"
	cf.Set(func(f *cftest.Server) {
		f.Zones = append(f.Zones, cftest.Zone{ID: "z2", Name: "shop.example.org", Status: "pending"})
		f.Tokens[strings.Repeat("test-", 8)] = cftest.Token{Zones: []string{"z1", "z2"}}
	})
	_, err := s.Create(ctx, "project", "sub", "both", "cloudflare", strings.Repeat("test-", 8), func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	d := Door{TokenZone: "example.org", TokenServers: "ada.ns.example.com"}
	c, z, err := s.For(ctx, "project", name, d)
	if err != nil || c == nil || z.ZoneID != "z2" {
		t.Fatalf("longest zone: %+v %v", z, err)
	}
	by, _, _, err := c.Writer(z)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTXT(ctx, "project", by, name, "mine"); err != nil || cf.Dump("z1") != "" || cf.Dump("z2") == "" {
		t.Fatalf("wrong write: %v %s %s", err, cf.Dump("z1"), cf.Dump("z2"))
	}
	if err := s.RemoveTXT(ctx, "project", by, name, "mine"); err != nil || cf.Dump("z2") != "" {
		t.Fatalf("proof left in the child zone: %v %s", err, cf.Dump("z2"))
	}
}

// An ordinary Cloudflare order keeps just the credential id. The replacement
// may open a new physical zone between choosing the writer and adding the TXT.
func TestProofCloudflareReplacement(t *testing.T) {
	ctx := t.Context()
	s, cf, _, _ := proofProviders(t)
	allowed := func(context.Context) error { return nil }
	if _, err := s.Create(ctx, "project", "sub", "main", "cloudflare", strings.Repeat("test-", 8), allowed); err != nil {
		t.Fatal(err)
	}
	c, z, err := s.For(ctx, "project", proofName, Door{})
	if err != nil || c == nil || z.ZoneID != "z1" {
		t.Fatalf("initial choice: %+v %v", z, err)
	}
	by, _, _, err := c.Writer(z)
	if err != nil {
		t.Fatal(err)
	}
	next := strings.Repeat("next-", 8)
	cf.Set(func(f *cftest.Server) {
		f.Zones = append(f.Zones, cftest.Zone{ID: "z2", Name: "example.org", Status: "active"})
		f.Tokens[next] = cftest.Token{Zones: []string{"z2"}}
	})
	if _, err := s.Update(ctx, "project", c.ID, "", next, allowed); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTXT(ctx, "project", by, proofName, "mine"); err != nil || cf.Dump("z1") != "" || !strings.Contains(cf.Dump("z2"), "mine") {
		t.Fatalf("replacement: %v %s %s", err, cf.Dump("z1"), cf.Dump("z2"))
	}
	if err := s.RemoveTXT(ctx, "project", by, proofName, "mine"); err != nil || cf.Dump("z2") != "" {
		t.Fatalf("cleanup: %v %s", err, cf.Dump("z2"))
	}
}

func TestProofCloudflareChoice(t *testing.T) {
	ctx := t.Context()
	s := NewCredentials(pgFixture(t).C("dnsCredential"), nil)
	const parent, child = "example.org", "shop.example.org"
	for i, row := range []Credential{
		{ID: "parent", Zones: []Zone{{Name: parent, ZoneID: "parent", Active: true, Editable: true, NameServers: []string{"parent.example.org"}}}},
		{ID: "pending", Zones: []Zone{{Name: child, ZoneID: "pending", Editable: true, NameServers: []string{"pending.example.org"}}}},
		{ID: "active", Zones: []Zone{{Name: child, ZoneID: "z", Active: true, NameServers: []string{"ns.example.org"}}}},
		{ID: "proved", Zones: []Zone{{Name: child, ZoneID: "z", Active: true, Editable: true}}},
		{ID: "refused", Problem: "refused", Zones: []Zone{{Name: "www." + child, Active: true}}},
		{ID: "former", Zones: []Zone{{Name: child, ZoneID: "old", Active: true, NameServers: []string{"old.example.org"}}}},
	} {
		now := time.Unix(int64(i+1), 0)
		row.Provider, row.ProjectID, row.CreatedAt = "cloudflare", "project", &now
		if err := s.Store.Upsert(ctx, row.ID, row); err != nil {
			t.Fatal(err)
		}
	}
	const name = challenge + "www." + child
	rows, err := s.rows(ctx, "project")
	if err != nil {
		t.Fatal(err)
	}
	// The original CertificateDNS.token and Credentials.For, over the same
	// rows and with the unchanged reaching and zoneOf ranking.
	original := func(door Door, without ...string) (*Credential, *Zone) {
		connected := strings.HasPrefix(door.Place, HostedKey(""))
		if door.Ending != "" || door.Way == ByAlias || connected && !door.OfToken {
			return nil, nil
		}
		without = append(without, door.Token)
		c, z := reaching(slices.DeleteFunc(slices.Clone(rows), func(c Credential) bool { return slices.Contains(without, c.ID) }), name)
		if c == nil || !z.Active && door.Unserved != "" || door.Way != "" && !(z.Active && len(z.Name) >= len(door.Zone)) {
			return nil, nil
		}
		return c, z
	}
	id := func(c *Credential, z *Zone) string {
		if c == nil {
			return ""
		}
		return c.ID + "/" + z.ZoneID
	}
	for _, tc := range []struct {
		what          string
		door          Door
		without, want string
	}{
		{"longest active proved", Door{}, "", "proved"},
		{"same physical zone", Door{TokenZone: child, TokenServers: "ns.example.org"}, "", "proved"},
		{"cached negative for proved child", Door{TokenZone: parent, TokenServers: "parent.example.org"}, "", "proved"},
		{"cached negative for active child", Door{TokenZone: parent, TokenServers: "parent.example.org"}, "proved", "active"},
		{"pending match beside active old row", Door{TokenZone: child, TokenServers: "pending.example.org"}, "active", "proved"},
		{"active parent with pending child", Door{Token: "proved", TokenZone: parent, TokenServers: "parent.example.org"}, "active former", "pending"},
		{"only parent", Door{}, "active former proved pending", "parent"},
		{"all excluded", Door{}, "active former proved pending parent", ""},
		{"only former assignment", Door{}, "active proved pending", "former"},
		{"first active wins tie", Door{}, "proved", "active"},
		{"stale positive", Door{TokenZone: child, TokenServers: "old.example.org"}, "", "proved"},
		{"connected parent", Door{Way: ByZone, Zone: parent, Place: HostedKey("parent"), Token: "parent"}, "", ""},
		{"removed delegation", Door{Way: ByZone, Zone: parent, Place: HostedKey("parent"), Token: "parent", TokenZone: parent, TokenServers: "parent.example.org"}, "", ""},
		{"connected parent with child NS", Door{Way: ByZone, Zone: parent, Place: HostedKey("parent"), Token: "parent", TokenZone: child, TokenServers: "ns.example.org"}, "", ""},
		{"connected parent, child pending", Door{Way: ByZone, Zone: parent, Place: HostedKey("parent"), Token: "proved"}, "active former", ""},
		{"custom assignment", Door{TokenZone: child, TokenServers: "custom.example.org"}, "", "proved"},
		{"active beats pending", Door{Token: "proved"}, "", "active"},
		{"pending still covers", Door{Token: "proved"}, "active former", "pending"},
		{"pending beside local", Door{Way: ByZone, Zone: child, Token: "proved"}, "active former", ""},
		{"pending beside unserved", Door{Unserved: child, Token: "proved"}, "active former", ""},
		{"active beside unserved", Door{Unserved: child}, "", "proved"},
		{"local parent", Door{Way: ByZone, Zone: parent}, "", "proved"},
		{"local child", Door{Way: ByZone, Zone: "www." + child}, "", ""},
		{"connected", Door{Way: ByZone, Zone: child, Place: HostedKey("z")}, "", ""},
		{"failed connection", Door{Way: ByZone, Zone: child, Place: HostedKey("z"), Token: "proved", OfToken: true}, "", "active"},
		{"alias", Door{Way: ByAlias}, "", ""},
		{"site", Door{Ending: child}, "", ""},
	} {
		d := tc.door
		without := strings.Fields(tc.without)
		old, zone := original(d, without...)
		c, z, err := s.For(ctx, "project", name, d, without...)
		if err != nil || (c == nil) != (tc.want == "") || c != nil && c.ID != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.what, id(c, z), err, tc.want)
		}
		if c != nil {
			if by, _, _, err := c.Writer(z); err != nil || by != c.ID {
				t.Errorf("%s: writer %q, %v; want token id %q", tc.what, by, err, c.ID)
			}
		}
		if id(c, z) != id(old, zone) || (z == nil) != (zone == nil) {
			t.Errorf("%s: original %q, got %q", tc.what, id(old, zone), id(c, z))
		}
	}
}

func TestProofSetConflictsAndLostAnswers(t *testing.T) {
	ctx := t.Context()
	s, _, guarded, set := proofProviders(t)
	rows, err := s.rows(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	by, _, _, err := rows[1].Writer(&rows[1].Zones[0])
	if err != nil {
		t.Fatal(err)
	}
	guarded.edits = 1
	if err := s.AddTXT(ctx, "owner", by, proofName, "mine"); err != nil || !slices.Equal(guarded.values, []string{"edit1", "mine"}) {
		t.Fatalf("hand edit on add: %v %v", guarded.values, err)
	}
	guarded.edits = 1
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil || !slices.Equal(guarded.values, []string{"edit1", "edit3"}) {
		t.Fatalf("hand edit on remove: %v %v", guarded.values, err)
	}
	guarded.edits = 10
	if err := s.AddTXT(ctx, "owner", by, proofName, "mine"); !errors.Is(err, ErrUnavailable) || guarded.calls != 8 {
		t.Fatalf("conflict limit: %d %v", guarded.calls, err)
	}
	guarded.edits, guarded.lose = 0, true
	if err := s.AddTXT(ctx, "owner", by, proofName, "mine"); !errors.Is(err, ErrUnavailable) || guarded.calls != 9 {
		t.Fatalf("lost reply: %d %v", guarded.calls, err)
	}
	guarded.lose = false
	expireGuardedChange(t, s, by, guarded)
	if err := NewCredentials(s.Store, s.Keys).RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil || slices.Contains(guarded.values, "mine") {
		t.Fatalf("restart: %v", err)
	}
	set.discard = true
	if err := s.AddTXT(ctx, "owner", rows[2].ID, proofName, "mine"); !errors.Is(err, ErrUnavailable) || set.calls != 1 {
		t.Fatalf("missing readback: %d %v", set.calls, err)
	}
	set.discard = false
	if err := s.AddTXT(ctx, "owner", rows[2].ID, proofName, "other"); !errors.Is(err, ErrUnavailable) || set.calls != 1 {
		t.Fatalf("wrote after a missing readback: %d %v", set.calls, err)
	}
	// A request the provider dropped must not block the set forever.
	changes := s.Store.DB().C("dnsTXTChange")
	if _, err := changes.SetByID(ctx, "dns-txt:set/z1/"+proofName, pgdoc.M{"until": time.Now().Add(-arrives)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTXT(ctx, "owner", rows[2].ID, proofName, "other"); err != nil || !slices.Equal(set.values, []string{"other"}) {
		t.Fatalf("expired change still blocks the set: %v %v", err, set.values)
	}
	if n, err := changes.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("markers after a confirmed write: %d %v", n, err)
	}
	set.refuse = true
	var no *refusal
	if err := s.AddTXT(ctx, "owner", rows[2].ID, proofName, "refused"); !errors.As(err, &no) {
		t.Fatalf("expected refusal: %v", err)
	}
	if n, err := changes.Count(ctx, pgdoc.M{}); err != nil || n != 0 {
		t.Fatalf("markers after a refusal: %d %v", n, err)
	}
}

func TestProofGuardedCleanupBackup(t *testing.T) {
	ctx := t.Context()
	s, _, guarded, set := proofProviders(t)
	in := credentialInput{name: "backup", provider: "guarded-set", fields: map[string]string{"token": strings.Repeat("test-", 8)}}
	writer, err := s.create(ctx, "owner", "sub", in, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	by, _, _, err := writer.Writer(&writer.Zones[0])
	if err != nil {
		t.Fatal(err)
	}
	guarded.values, guarded.delay = []string{"foreign", "mine"}, true
	set.values = []string{"mine"} // same zone id, different provider
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); !errors.Is(err, ErrUnavailable) || guarded.calls != 1 {
		t.Fatalf("lost reply: %d attempts, %v", guarded.calls, err)
	}
	expireGuardedChange(t, s, by, guarded)
	guarded.values, guarded.pending, guarded.delay = guarded.pending, nil, false
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil || !slices.Equal(guarded.values, []string{"foreign"}) {
		t.Fatalf("cleanup after settlement: %v %v", guarded.values, err)
	}
	guarded.values = append(guarded.values, "mine")
	guarded.calls = 0
	guarded.onRead = func() { guarded.refuse = guarded.calls == 1 }
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil || guarded.calls != 2 || !slices.Equal(guarded.values, []string{"foreign"}) {
		t.Fatalf("backup after refusal: %d attempts, %v %v", guarded.calls, guarded.values, err)
	}
	// A key that cannot be opened has sent nothing either.
	if _, err := s.Store.SetByID(ctx, writer.ID, pgdoc.M{"sealed": ""}, nil); err != nil {
		t.Fatal(err)
	}
	guarded.values = append(guarded.values, "mine")
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil || guarded.calls != 3 || !slices.Equal(guarded.values, []string{"foreign"}) {
		t.Fatalf("backup after unreadable key: %d attempts, %v %v", guarded.calls, guarded.values, err)
	}
	if set.calls != 0 || !slices.Equal(set.values, []string{"mine"}) {
		t.Fatalf("cleanup crossed providers: %d attempts, %v", set.calls, set.values)
	}
}

// A timed-out replacement may still land after the next writer acquired the
// lock. Another replica must not build a new set from that older snapshot.
func TestProofSetLateWrite(t *testing.T) {
	ctx := t.Context()
	s, _, _, set := proofProviders(t)
	rows, err := s.rows(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	by, _, _, err := rows[2].Writer(&rows[2].Zones[0])
	if err != nil {
		t.Fatal(err)
	}
	other := NewCredentials(s.Store, s.Keys)
	other.Endpoint = s.Endpoint
	if err := s.Store.DB().WithTx(ctx, func(tc context.Context) error {
		return s.AddTXT(tc, "owner", by, proofName, "inside")
	}); !errors.Is(err, pgdoc.ErrInheritedTransaction) || set.calls != 0 {
		t.Fatalf("set write inside a transaction: %v", err)
	}
	for _, add := range []bool{true, false} {
		var start time.Time
		if err := s.Store.DB().Pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&start); err != nil {
			t.Fatal(err)
		}
		set.delay, set.values = true, []string{"foreign"}
		if add {
			err = s.AddTXT(ctx, "owner", by, proofName, "first")
		} else {
			set.values = append(set.values, "first")
			err = s.RemoveTXT(ctx, "owner", by, proofName, "first")
		}
		if !errors.Is(err, ErrUnavailable) || set.pending == nil {
			t.Fatalf("expected a lost reply: %v", err)
		}
		// Advance past the old deadline without sleeping. A driver that spent
		// most of its minute reading the set can still land the change now.
		const key = "dns-txt:set/z1/" + proofName
		changes := s.Store.DB().C("dnsTXTChange")
		var marker struct{ Until time.Time }
		if ok, err := changes.Get(ctx, key, &marker); err != nil || !ok {
			t.Fatalf("missing pending change: %v", err)
		}
		if window := marker.Until.Sub(start); window < checkLimit+arrives {
			t.Errorf("pending change expires after %v, before the latest send settles", window)
		}
		if _, err := changes.SetByID(ctx, key, pgdoc.M{"until": marker.Until.Add(-arrives - checkLimit/2)}, nil); err != nil {
			t.Fatal(err)
		}
		set.delay = false
		calls := set.calls
		if err := other.AddTXT(ctx, "owner", by, proofName, "second"); !errors.Is(err, ErrUnavailable) || set.calls != calls {
			t.Fatalf("second order changed an unsettled set: %v %v", err, set.values)
		}
		// A hand edit can produce the expected membership while the request
		// is still in flight. It is not a receipt for our replacement.
		set.values = append(slices.Clone(set.pending), "manual")
		if err := other.AddTXT(ctx, "owner", by, proofName, "second"); !errors.Is(err, ErrUnavailable) || set.calls != calls {
			t.Fatalf("hand edit unlocked a pending write (add=%t): %v %v", add, err, set.values)
		}
		set.values, set.pending = set.pending, nil // the first request finally lands
		if _, err := changes.SetByID(ctx, key, pgdoc.M{"until": start}, nil); err != nil {
			t.Fatal(err)
		}
		if err := other.AddTXT(ctx, "owner", by, proofName, "second"); err != nil || !slices.Contains(set.values, "second") || slices.Contains(set.values, "first") != add {
			t.Fatalf("second order after settlement: %v %v", err, set.values)
		}
		for _, v := range []string{"first", "second"} {
			if err := s.RemoveTXT(ctx, "owner", by, proofName, v); err != nil {
				t.Fatal(err)
			}
		}
		if !slices.Equal(set.values, []string{"foreign"}) {
			t.Fatalf("cleanup left %v", set.values)
		}
	}
}

func TestProofSetWritersTakeTurns(t *testing.T) {
	ctx := t.Context()
	s, _, _, set := proofProviders(t)
	rows, err := s.rows(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	by, _, _, err := rows[2].Writer(&rows[2].Zones[0])
	if err != nil {
		t.Fatal(err)
	}
	set.onRead = func() { time.Sleep(2 * time.Millisecond) }
	other := NewCredentials(s.Store, s.Keys)
	for _, control := range []bool{true, false} {
		lost := 0
		for range 20 {
			set.values = []string{"foreign"}
			for _, add := range []bool{true, false} {
				var wg sync.WaitGroup
				for v, writer := range map[string]*Credentials{"name": s, "wildcard": other} {
					wg.Go(func() {
						var err error
						switch {
						case control:
							_, err = set.update("z1", proofName, v, add)
						case add:
							err = writer.AddTXT(ctx, "owner", by, proofName, v)
						default:
							err = writer.RemoveTXT(ctx, "owner", by, proofName, v)
						}
						if err != nil {
							t.Error(err)
						}
					})
				}
				wg.Wait()
				slices.Sort(set.values)
				want := []string{"foreign"}
				if add {
					want = append(want, "name", "wildcard")
				}
				if !slices.Equal(want, set.values) {
					lost++
				}
			}
		}
		if (lost != 0) != control {
			t.Fatalf("control=%t: %d lost updates", control, lost)
		}
		t.Logf("control=%t: %d lost updates", control, lost)
	}
	// A probe and its sweep use the same lock as an order.
	set.onRead = func() {
		if acquired, err := s.Store.DB().WithAdvisoryLock(ctx, "dns-txt:set/z1/"+proofName, true, func() error { return nil }); acquired || err != nil {
			t.Errorf("probe without shared lock: %v", err)
		}
	}
	set.lose = true
	if _, _, err := s.Check(ctx, "owner", rows[2].ID, "example.org"); err == nil {
		t.Fatal("probe reply was lost")
	}
	set.lose = false
	s.Sweep(ctx)
	if len(set.values) != 2 {
		t.Fatalf("sweep did not wait for settlement: %v", set.values)
	}
	if _, err := s.Store.DB().C("dnsTXTChange").SetByID(ctx, "dns-txt:set/z1/"+proofName, pgdoc.M{"until": time.Now().Add(-arrives)}, nil); err != nil {
		t.Fatal(err)
	}
	s.Sweep(ctx)
	if !slices.Equal(set.values, []string{"foreign"}) {
		t.Fatalf("after sweep: %v", set.values)
	}
}

// A replacement keeps the credential id. Its new zone must neither receive a
// late write nor provide the definitive "absent" answer for the old zone.
func TestProofTokenReplacedDuringOrder(t *testing.T) {
	ctx := t.Context()
	s, cf, _, _ := proofProviders(t)
	rows, err := s.rows(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	c := rows[0]
	by, _, _, err := c.Writer(&c.Zones[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddTXT(ctx, "owner", by, proofName, "mine"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTXT(ctx, "owner", c.ID, proofName, "legacy"); err != nil {
		t.Fatal(err)
	}
	next := strings.Repeat("next-", 8)
	cf.Set(func(f *cftest.Server) {
		f.Zones = append(f.Zones, cftest.Zone{ID: "z2", Name: "example.org", Status: "active"})
		f.Tokens[next] = cftest.Token{Zones: []string{"z2"}}
	})
	allowed := func(context.Context) error { return nil }
	if _, err := s.update(ctx, "owner", c.ID, credentialInput{fields: map[string]string{"token": next}}, allowed); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTXT(ctx, "owner", by, proofName, "late"); err == nil || cf.Dump("z2") != "" {
		t.Fatalf("late write to a replacement: %v", err)
	}
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err == nil || cf.Dump("z1") == "" {
		t.Fatal("the order forgot its inaccessible zone")
	}
	backup := credentialInput{name: "backup", provider: c.Provider, fields: map[string]string{"token": strings.Repeat("test-", 8)}}
	if _, err := s.create(ctx, "owner", "sub", backup, allowed); err != nil {
		t.Fatal(err)
	}
	// The same text at the new zone does not prove the old zone is clean.
	for _, value := range []string{"legacy", "mine"} {
		if err := s.AddTXT(ctx, "owner", c.ID, proofName, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RemoveTXT(ctx, "owner", c.ID, proofName, "legacy"); err != nil || strings.Contains(cf.Dump("z1")+cf.Dump("z2"), "legacy") {
		t.Errorf("old order left its proof after replacement: %v %s %s", err, cf.Dump("z1"), cf.Dump("z2"))
	}
	if err := s.RemoveTXT(ctx, "owner", by, proofName, "mine"); err != nil || cf.Dump("z1") != "" || !strings.Contains(cf.Dump("z2"), "mine") {
		t.Fatalf("backup must clean only the recorded zone: %v %s %s", err, cf.Dump("z1"), cf.Dump("z2"))
	}
}

func TestProofCloudflareOnlyForThisName(t *testing.T) {
	ctx := t.Context()
	s := NewCredentials(pgFixture(t).C("dnsCredential"), nil)
	for _, c := range []Credential{
		{ID: "cf", Provider: "cloudflare", Zones: []Zone{{Name: "example.org", ZoneID: "z1", Active: true}}},
		{ID: "second", Provider: "cloudflare", Zones: []Zone{{Name: "shop.example.org", ZoneID: "z2", Active: true}}},
		{ID: "other", Provider: "set", Zones: []Zone{{Name: "example.net"}}},
		{ID: "bad", Provider: "set", Problem: "refused", Zones: []Zone{{Name: "example.org"}}},
	} {
		c.ProjectID = "project"
		if err := s.Store.Upsert(ctx, c.ID, c); err != nil {
			t.Fatal(err)
		}
	}
	e := &Engine{Resolvers: func(context.Context, string) ([]string, error) {
		t.Error("looked up a delegation for a Cloudflare-only name")
		return nil, errNoAnswer
	}}
	doors := map[string]Door{
		proofName:                      {},
		challenge + "shop.example.org": {Way: ByZone, Place: HostedKey("z1"), Zone: "example.org", Token: "cf"},
	}
	if err := s.LookTokens(ctx, "project", e, doors, AtZones); err != nil {
		t.Fatal(err)
	}
	if c, _, err := s.For(ctx, "project", proofName, doors[proofName]); err != nil || c == nil || c.ID != "cf" {
		t.Fatalf("wrong writer with unrelated tokens: %v", err)
	}
}

// Neither seeing a timed-out add nor failing to see a pending deletion is a
// receipt. A fresh worker must not remove again, even through a backup token.
func expireGuardedChange(t *testing.T, s *Credentials, by string, guarded *testSet) {
	t.Helper()
	ctx := t.Context()
	changes := s.Store.DB().C("dnsTXTChange")
	const key = "dns-txt:guarded-set/z1/" + proofName
	var marker struct{ Until time.Time }
	if ok, err := changes.Get(ctx, key, &marker); err != nil || !ok || time.Until(marker.Until) < checkLimit+arrives-5*time.Second {
		t.Fatalf("missing or short guarded marker: %+v %v", marker, err)
	}
	if _, err := changes.SetByID(ctx, key, pgdoc.M{"until": marker.Until.Add(-arrives - checkLimit/2)}, nil); err != nil {
		t.Fatal(err)
	}
	calls := guarded.calls
	other := NewCredentials(s.Store, s.Keys)
	if err := other.RemoveTXT(ctx, "owner", by, proofName, "mine"); !errors.Is(err, ErrTXTSettling) || guarded.calls != calls {
		t.Fatalf("cleanup during settlement: %d calls, %v", guarded.calls, err)
	}
	if _, err := changes.SetByID(ctx, key, pgdoc.M{"until": time.Now().Add(-arrives)}, nil); err != nil {
		t.Fatal(err)
	}
}
