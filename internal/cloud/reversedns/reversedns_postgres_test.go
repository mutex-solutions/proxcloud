package reversedns

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// The names on a real PostgreSQL (TEMPLATEUPDATES_TEST_POSTGRES, which the unit test job of CI sets), with a DNS in memory.

const (
	theIP  = "192.0.2.7"
	theID  = "svc/" + theIP
	secret = "S3CRET-XYZ"
)

var errLost = fmt.Errorf("%s: %w", secret, powerdns.Failure{Op: "PATCH", Status: 500, ProviderID: "dns"})

type site struct {
	*testing.T
	*Service
	db *pgdoc.DB

	mu        sync.Mutex
	held      []Address
	heldErr   error
	forward   map[string]bool // names that point at every address
	noForward error
	public    []string
	unclear   bool // the resolvers give no definite answer
	asked     int  // questions to the DNS
	looked    []string
	holding   bool // what Hold was called for and Lift was not
	lifted    []string
	liftErr   error
}

func newSite(t *testing.T) *site {
	t.Helper()
	dsn := os.Getenv("TEMPLATEUPDATES_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set TEMPLATEUPDATES_TEST_POSTGRES to a disposable loopback PostgreSQL DSN")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatal("TEMPLATEUPDATES_TEST_POSTGRES must be an explicit loopback PostgreSQL URL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "reversedns_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := pgdoc.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close(ctx)
		_, _ = admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		admin.Close()
	})
	s := &site{T: t, Service: New(db), db: db, forward: map[string]bool{}}
	s.must(s.EnsureTables(ctx))
	s.Addresses = func(context.Context) ([]Address, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return slices.Clone(s.held), s.heldErr
	}
	s.Held = func(_ context.Context, a Address) (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return slices.ContainsFunc(s.held, func(h Address) bool {
			return (&Name{ProjectID: h.ProjectID, NetworkID: h.NetworkID, AllocatedAt: h.AllocatedAt}).HeldBy(a) && h.IP == a.IP
		}), s.heldErr
	}
	s.Resolvers = func(context.Context, string) ([]string, error) { return []string{"resolver"}, nil }
	s.Points = func(_ context.Context, _ []string, host string, _ netip.Addr) (bool, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asked++
		return s.forward[host], s.noForward
	}
	s.Look = func(_ context.Context, _ []string, ip netip.Addr) (dnsnames.Reverse, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.asked++
		s.looked = append(s.looked, ip.String())
		if s.unclear {
			return dnsnames.Reverse{}, errors.New(secret)
		}
		return dnsnames.Reverse{Name: "7.2.0.192.in-addr.arpa", Zone: "2.0.192.in-addr.arpa", Pointers: slices.Clone(s.public), Confirmed: true}, nil
	}
	return s
}

func (s *site) must(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

// hold gives the address to a project, as an allocation of now.
func (s *site) hold(project string) Address {
	a := Address{ServiceID: "svc", NetworkID: "net", IP: theIP, ProjectID: project, AllocatedAt: time.Now().UTC()}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = []Address{a}
	return a
}

func (s *site) set(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn()
}

func (s *site) row() *Name {
	s.Helper()
	var n Name
	found, err := s.Names.Get(s.Context(), theID, &n)
	s.must(err)
	if !found {
		return nil
	}
	return &n
}

// due makes every row due, as if an hour had passed.
func (s *site) due() {
	s.Helper()
	_, err := s.Names.SetFields(s.Context(), pgdoc.M{}, pgdoc.M{"checkedAt": nil}, nil)
	s.must(err)
}

func (s *site) pass() *Name {
	s.Helper()
	s.due()
	s.Pass(s.Context())
	return s.row()
}

func (s *site) want(n *Name, state, name string, remove ...string) {
	s.Helper()
	if n == nil {
		s.Fatalf("no row, want %s %q", state, name)
	}
	if n.State != state || n.Name != name || !slices.Equal(n.Remove, remove) {
		s.Fatalf("state %s (%s), name %q, remove %v; want %s %q %v", n.State, n.Message, n.Name, n.Remove, state, name, remove)
	}
}

func (s *site) put(a Address, name string) *Name {
	s.Helper()
	n, err := s.Service.Set(s.Context(), a, name)
	s.must(err)
	return n
}

// zoneServer is the portal's zone with one address in it.
type zoneServer struct {
	s       *site
	mu      sync.Mutex
	live    string
	beside  string // one more name at the address
	ttl     int    // of live, 0 for TTL
	lost    bool   // the write arrives and its answer does not
	away    bool   // the write does not arrive
	down    bool   // the zone cannot even be read
	before  func() // under the lock of the zone, before still is asked
	after   func() // between still and the write
	here    bool
	writes  []string
	passes  int
	nowhere bool // the zone has no such address
}

func (z *zoneServer) Zone(_ context.Context, serviceID string, _ netip.Addr) (*Zone, error) {
	if z.nowhere {
		return nil, nil
	}
	return &Zone{ServiceID: serviceID, NetworkID: "net", Zone: "2.0.192.in-addr.arpa"}, nil
}

func (z *zoneServer) Set(ctx context.Context, _ *Zone, _ netip.Addr, name, from string, still func(context.Context, int) (bool, error)) (int, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if f := z.before; f != nil {
		z.before = nil
		f()
	}
	if z.down {
		return 0, errLost
	}
	switch {
	case name == "" && z.live != from: // from is not there
		return 0, nil
	case z.beside != "":
		return 0, ErrOther
	case z.live == name:
		return cmp.Or(z.ttl, TTL), nil
	case z.live != "" && z.live != from:
		return 0, ErrOther
	}
	ttl := 0
	if z.live != "" {
		ttl = cmp.Or(z.ttl, TTL)
	}
	if ok, err := still(ctx, ttl); err != nil {
		return 0, err
	} else if !ok {
		return 0, ErrChanged
	}
	if f := z.after; f != nil {
		z.after = nil
		f()
	}
	if z.away {
		return 0, errLost
	}
	z.writes = append(z.writes, z.live+">"+name)
	z.live, z.ttl = name, 0
	if z.lost {
		return 0, errLost
	}
	if name != "" {
		ttl = TTL
	}
	return ttl, nil
}

func (z *zoneServer) Here(*Zone, netip.Addr, dnsnames.Reverse) bool { return z.here }
func (z *zoneServer) Pass(context.Context)                          { z.passes++ }

func (s *site) Hold(context.Context, Address) error {
	s.set(func() { s.holding = true })
	return nil
}
func (s *site) Holding(context.Context, Address) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holding, nil
}
func (s *site) Lift(_ context.Context, a Address) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.liftErr == nil {
		s.holding = false
		s.lifted = append(s.lifted, a.ServiceID+"/"+a.NetworkID+"/"+a.IP+" "+a.ProjectID)
	}
	return s.liftErr
}

// ttlOver is the time after the TTL of what was taken out.
func (s *site) ttlOver() {
	s.Helper()
	_, err := s.Names.SetByID(s.Context(), theID, pgdoc.M{"goneAt": time.Now().UTC().Add(-301 * time.Second)}, nil)
	s.must(err)
}

// A network whose reverse names the provider of the addresses keeps: the portal only looks and says what to ask for.
func TestNameAtTheProvider(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	s.want(s.put(a, "mail.example.org"), WaitingForward, "mail.example.org")
	s.set(func() { s.noForward = errors.New(secret) })
	if n := s.pass(); n.State != WaitingForward || n.Message != msgUnclear {
		t.Errorf("no answer about the forward record: %s %q", n.State, n.Message)
	}
	s.set(func() { s.noForward, s.forward["mail.example.org"] = nil, true })
	n := s.pass()
	s.want(n, Asked, "mail.example.org")
	seen := *n.ForwardSeenAt

	s.set(func() { s.unclear = true })
	if n = s.pass(); n.State != Asked || n.Message != msgUnclear {
		t.Errorf("an incomplete answer: %s %q", n.State, n.Message)
	}
	s.set(func() { s.unclear, s.public = false, []string{"Mail.Example.org.", "other.example.net"} })
	s.want(s.pass(), Asked, "mail.example.org") // one name too many
	s.set(func() { s.public = []string{"mail.example.org"} })
	s.want(s.pass(), Active, "mail.example.org")

	s.set(func() { s.forward = map[string]bool{} })
	if n = s.pass(); n.State != Active || n.ForwardOK == nil || *n.ForwardOK || !n.ForwardSeenAt.Equal(seen) {
		t.Errorf("the forward record is gone: %+v", n)
	}
	s.set(func() { s.unclear = true })
	if n = s.pass(); n.State != Active {
		t.Errorf("no answer about a name that is there: %s", n.State)
	}

	// Taken out: it stays a request until a definite answer shows none.
	n, err := s.Clear(t.Context(), a)
	s.must(err)
	s.want(n, Removing, "", "mail.example.org")
	s.set(func() { s.unclear = false })
	s.want(s.pass(), Removing, "", "mail.example.org")
	s.set(func() { s.public = nil })
	if n = s.pass(); n != nil {
		t.Errorf("left: %+v", n)
	}
	if n, err = s.Clear(t.Context(), a); n != nil || err != nil {
		t.Errorf("nothing to take out: %+v, %v", n, err)
	}
}

// Only what stood there is ever taken out: not a name that was wished for and never came.
func TestRemoveIsNeverAWish(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"], s.public = true, []string{"a.example.org"} })
	s.want(s.put(a, "a.example.org"), Active, "a.example.org")
	s.want(s.put(a, "b.example.org"), WaitingForward, "b.example.org")
	n, err := s.Clear(t.Context(), a)
	s.must(err)
	s.want(n, Removing, "", "a.example.org")
}

// The same name again is the same wish, and another one starts again.
func TestSetAgain(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	first := s.put(a, "a.example.org")
	s.set(func() { s.forward["a.example.org"] = true })
	again := s.put(a, "a.example.org")
	if again.Revision != first.Revision || again.State != Asked {
		t.Errorf("revision %d after %d, %s", again.Revision, first.Revision, again.State)
	}
	_, err := s.Names.SetByID(t.Context(), theID, pgdoc.M{"askedAt": time.Now()}, nil)
	s.must(err)
	if n := s.put(a, "b.example.org"); n.Revision != first.Revision+1 || n.AskedAt != nil || n.ForwardSeenAt != nil || n.State != WaitingForward {
		t.Errorf("another name: %+v", n)
	}
}

func TestFirstWritesMakeOneRow(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if _, err := s.Service.Set(t.Context(), a, fmt.Sprintf("n%d.example.org", i)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if n, err := s.Names.Count(t.Context(), pgdoc.M{}); err != nil || n != 1 {
		t.Errorf("%d rows (%v), want one", n, err)
	}
}

// The next holder of an address neither gets the name of the last one nor waits for it to go, and it still goes.
func TestReleasedAndTakenAgain(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	s.set(func() { s.forward["old.example.net"], s.public = true, []string{"old.example.net"} })
	s.want(s.put(a, "old.example.net"), Active, "old.example.net")

	// The addresses cannot be read: that ends nothing.
	s.set(func() { s.held, s.heldErr = nil, errors.New("away") })
	s.want(s.pass(), Active, "old.example.net")
	s.set(func() { s.heldErr = nil })
	n := s.pass()
	s.want(n, Removing, "", "old.example.net")
	if n.ProjectID != "" || !n.AllocatedAt.Equal(a.AllocatedAt) {
		t.Errorf("the row names its holder, or not the allocation that was released: %+v", n)
	}

	b := s.hold("p2")
	if n, err := s.Clear(t.Context(), b); n != nil || err != nil {
		t.Errorf("the new holder has nothing to take out: %+v, %v", n, err)
	}
	s.set(func() { s.forward["new.example.org"] = true })
	s.want(s.put(b, "new.example.org"), Asked, "new.example.org", "old.example.net")
	s.set(func() { s.public = []string{"new.example.org"} })
	s.want(s.pass(), Active, "new.example.org")

	// The same project takes the address again before a pass: another allocation, so another holder.
	c := s.hold("p2")
	n = s.put(c, "c.example.org")
	s.want(n, WaitingForward, "c.example.org", "new.example.org")

	// The provider can remove the previous holder's name before the new one points here.
	requests, err := s.ProviderRequests(t.Context())
	s.must(err)
	if len(requests) != 1 || requests[0].Name != "" || !slices.Equal(requests[0].Remove, n.Remove) {
		t.Fatalf("expected only the old name's removal: %+v", requests)
	}
	marked, err := s.MarkAsked(t.Context(), requests[0].ID, requests[0].Revision, time.Now())
	s.must(err)
	if !marked || s.row().AskedAt == nil {
		t.Fatal("removal was not marked as sent")
	}
	s.set(func() { s.public = nil })
	s.want(s.pass(), WaitingForward, "c.example.org")
	if marked, err := s.MarkAsked(t.Context(), n.ID, n.Revision, time.Now()); err != nil || marked {
		t.Fatalf("marked completed removal: %v, %v", marked, err)
	}
}

// That the removal of the old name was sent says nothing of the new one, which is asked for when its forward record is there.
func TestMarkOfARemovalIsNotOneOfTheWish(t *testing.T) {
	for _, tc := range []struct {
		name         string
		marked, gone bool // the removal was marked as sent, the old name went before the forward record came
	}{{"marked", true, false}, {"copied", false, false}, {"marked and gone", true, true}, {"copied and gone", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSite(t)
			s.set(func() { s.forward["old.example.net"], s.public = true, []string{"old.example.net"} })
			s.want(s.put(s.hold("p1"), "old.example.net"), Active, "old.example.net")
			s.want(s.put(s.hold("p2"), "new.example.org"), WaitingForward, "new.example.org", "old.example.net")
			request := func() Name {
				t.Helper()
				rows, err := s.ProviderRequests(t.Context())
				s.must(err)
				if len(rows) != 1 {
					t.Fatalf("requests: %+v", rows)
				}
				return rows[0]
			}
			mark := func(revision int64, want bool) {
				t.Helper()
				if marked, err := s.MarkAsked(t.Context(), theID, revision, time.Now()); err != nil || marked != want {
					t.Fatalf("marked %v, %v, want %v", marked, err, want)
				}
			}
			copied := request()
			if copied.Name != "" {
				t.Fatalf("asked for before its forward record is there: %+v", copied)
			}
			if tc.marked {
				mark(copied.Revision, true)
				s.want(s.pass(), WaitingForward, "new.example.org", "old.example.net")
				if n := request(); n.AskedAt == nil || n.Revision != copied.Revision {
					t.Fatalf("the same removal lost its mark: %+v", n)
				}
			}
			if tc.gone {
				s.set(func() { s.public = nil })
				s.want(s.pass(), WaitingForward, "new.example.org")
			}
			s.set(func() { s.forward["new.example.org"] = true })
			s.pass()
			n := request()
			if n.Name != "new.example.org" || n.AskedAt != nil {
				t.Fatalf("shown as sent, or not asked for: %+v", n)
			}
			mark(copied.Revision, false)
			mark(n.Revision, true)
			s.pass()
			if again := request(); again.AskedAt == nil || again.Revision != n.Revision {
				t.Fatalf("the mark of the wish is gone: %+v", again)
			}
		})
	}
}

// A mark that is set while a pass looks stays, unless the pass ends the request it was for.
func TestMarkDuringAPass(t *testing.T) {
	s := newSite(t)
	s.set(func() { s.forward["old.example.net"], s.public = true, []string{"old.example.net"} })
	s.put(s.hold("p1"), "old.example.net")
	s.put(s.hold("p2"), "new.example.org")
	points := s.Points
	s.Points = func(ctx context.Context, resolvers []string, host string, ip netip.Addr) (bool, error) {
		if marked, err := s.MarkAsked(ctx, theID, s.row().Revision, time.Now()); err != nil || !marked {
			t.Errorf("marked %v, %v", marked, err)
		}
		return points(ctx, resolvers, host, ip)
	}
	if n := s.pass(); n.State != WaitingForward || n.AskedAt == nil {
		t.Errorf("the removal lost its mark: %+v", n)
	}
	s.set(func() { s.forward["new.example.org"] = true })
	if n := s.pass(); n.State != Asked || n.AskedAt != nil {
		t.Errorf("the mark of the removal is on the wish: %+v", n)
	}
	if n := s.pass(); n.State != Asked || n.AskedAt == nil {
		t.Errorf("the wish lost its mark: %+v", n)
	}
}

// A wish that is stored between the read of the rows and that of the addresses is not ended by the older read.
func TestWishDuringTheComparison(t *testing.T) {
	s := newSite(t)
	s.put(s.hold("p1"), "a.example.org")
	b := s.hold("p2")
	addresses := s.Addresses
	s.Addresses = func(ctx context.Context) ([]Address, error) {
		s.Addresses = addresses
		s.put(b, "b.example.org")
		return nil, nil
	}
	s.want(s.pass(), WaitingForward, "b.example.org")
}

func TestEndProject(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"], s.public = true, []string{"a.example.org"} })
	s.put(a, "a.example.org")
	s.must(s.EndProject(t.Context(), "p1"))
	s.must(s.EndProject(t.Context(), "p1"))
	s.want(s.row(), Removing, "", "a.example.org")
	if n, err := s.Names.Count(t.Context(), pgdoc.M{"projectId": "p1"}); err != nil || n != 0 {
		t.Errorf("%d rows name the project (%v)", n, err)
	}
}

// A zone of the portal: written when the forward record is there, and taken out with the address, which is given back when no DNS
// server can answer with the old name any more.
func TestNameInOurZone(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer, s.Holds = z, s
	a := s.hold("p1")
	s.want(s.put(a, "a.example.org"), WaitingForward, "a.example.org")
	if z.live != "" {
		t.Fatal("written before the forward record was there")
	}
	s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
	s.want(s.pass(), Written, "a.example.org")
	s.set(func() { s.public = []string{"a.example.org"} })
	s.want(s.pass(), Active, "a.example.org")
	writes := len(z.writes)
	s.pass()
	if len(z.writes) != writes {
		t.Error("a name that is there was written again")
	}
	z.live = "" // somebody took it out of the zone
	s.set(func() { s.public = nil })
	s.pass()
	if z.live != "a.example.org" {
		t.Error("a lost name was not written again")
	}
	z.here = false // the block is delegated elsewhere: the provider has to do it, and the zone has the name all the same
	s.want(s.pass(), Asked, "a.example.org")
	z.here = true

	s.want(s.put(a, "b.example.org"), Written, "b.example.org")
	if z.live != "b.example.org" {
		t.Errorf("the zone has %q", z.live)
	}

	s.set(func() { s.held, s.public = nil, []string{"b.example.org"} })
	s.want(s.pass(), Removing, "", "b.example.org")
	if z.live != "" {
		t.Errorf("the zone still has %q", z.live)
	}
	s.set(func() { s.public = nil })
	s.want(s.pass(), Removing, "", "b.example.org") // gone here, and its TTL runs
	s.ttlOver()
	s.set(func() { s.unclear = true })
	s.want(s.pass(), Removing, "", "b.example.org")
	s.set(func() { s.unclear, s.liftErr = false, errors.New("away") })
	if n := s.pass(); n == nil || len(s.lifted) != 0 {
		t.Fatalf("the address could not be given back: %+v, %v", n, s.lifted)
	}
	s.set(func() { s.liftErr = nil })
	if n := s.pass(); n != nil || !slices.Equal(s.lifted, []string{"svc/net/192.0.2.7 "}) {
		t.Errorf("left %+v, given back %v", n, s.lifted)
	}
	if z.passes == 0 {
		t.Error("the zones had no pass")
	}
}

// delegated is a zoneServer that goes by the delegation, as Zones does.
type delegated struct {
	*zoneServer
	state string
}

func (z *delegated) Zone(context.Context, string, netip.Addr) (*Zone, error) {
	return &Zone{ServiceID: "svc", NetworkID: "net", Block: "192.0.2.0/24", Zone: "2.0.192.in-addr.arpa.", State: z.state}, nil
}

func (z *delegated) Here(of *Zone, ip netip.Addr, r dnsnames.Reverse) bool {
	return here(*of, ip, r, []string{"ns.site.invalid."})
}

// The address was the provider's work until the portal's zone took over. Resolvers that do not agree yet do not make the
// written name the provider's again, and do not make it active.
func TestWrittenWhileResolversDisagree(t *testing.T) {
	at := func(ns string) dnsnames.Reverse {
		return dnsnames.Reverse{Name: "7.2.0.192.in-addr.arpa", Zone: "2.0.192.in-addr.arpa", NameServers: []string{ns}}
	}
	for why, c := range map[string]struct {
		zone  string
		seen  dnsnames.Reverse
		state string
	}{
		"about the pointers":               {Waiting, at("ns.site.invalid"), Written},
		"about everything, zone live":      {Live, dnsnames.Reverse{}, Written},
		"about everything, zone not live":  {Waiting, dnsnames.Reverse{}, Asked},
		"about the pointers at a provider": {Waiting, at("ns.provider.invalid"), Asked},
		// The alias of this one address went back to the provider, and others of the block still point at the portal's zone.
		"about the pointers at a provider, zone live": {Live, at("ns.provider.invalid"), Asked},
	} {
		t.Run(why, func(t *testing.T) {
			s := newSite(t)
			a := s.hold("p1")
			s.set(func() { s.forward["a.example.org"] = true })
			s.want(s.put(a, "a.example.org"), Asked, "a.example.org")
			requests := func(want int) {
				t.Helper()
				if got, err := s.ProviderRequests(t.Context()); err != nil || len(got) != want {
					t.Errorf("requests: %+v %v, want %d", got, err, want)
				}
			}
			requests(1)

			z := &delegated{&zoneServer{s: s}, c.zone}
			s.Writer = z
			look := s.Look
			s.Look = func(context.Context, []string, netip.Addr) (dnsnames.Reverse, error) { return c.seen, errLost }
			for range 2 {
				n := s.pass()
				s.want(n, c.state, "a.example.org")
				if z.live != "a.example.org" || n.Message != msgUnclear {
					t.Errorf("zone %q, message %q", z.live, n.Message)
				}
				requests(map[string]int{Asked: 1}[c.state])
			}
			// A written name is the provider's work again once the resolvers agree that the address is there.
			z.state, c.seen = Live, at("ns.provider.invalid")
			n := s.pass()
			s.want(n, Asked, "a.example.org")
			if !slices.Equal(n.NameServers, c.seen.NameServers) {
				t.Errorf("the request goes to %v", n.NameServers)
			}
			requests(1)
			s.Look = look
			s.set(func() { s.public = []string{"a.example.org"} })
			s.want(s.pass(), Active, "a.example.org")
			requests(0)
		})
	}
}

// A name that the public DNS showed before the wish is replaced. One that only the zone has is not, and not later either: a new wish has
// to say so.
func TestUnknownNameInTheZone(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true, live: "node7.example.net"}
	s.Writer = z
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"] = true })
	n := s.put(a, "a.example.org")
	for range 2 {
		if n.State != Failed || n.Message != msgOther || z.live != "node7.example.net" {
			t.Fatalf("%s %q, the zone has %q", n.State, n.Message, z.live)
		}
		s.set(func() { s.public = []string{"node7.example.net"} })
		n = s.pass()
	}
	n, err := s.Clear(t.Context(), a)
	s.must(err)
	if n != nil || z.live != "node7.example.net" { // nothing of it ever stood there
		t.Fatalf("left %+v, the zone has %q", n, z.live)
	}
	s.want(s.put(a, "a.example.org"), Written, "a.example.org")

	// Without an answer of the public DNS nobody knows yet what was there before.
	s, z = newSite(t), &zoneServer{here: true, live: "node7.example.net"}
	s.Writer = z
	s.set(func() { s.forward["a.example.org"], s.unclear = true, true })
	s.want(s.put(s.hold("p1"), "a.example.org"), Failed, "a.example.org")
	s.set(func() { s.unclear, s.public = false, []string{"node7.example.net"} })
	s.want(s.pass(), Written, "a.example.org")
}

// What came to the address after a write without an answer is not overwritten by the next try, whatever the public DNS shows by then.
func TestAnotherNameAfterALostAnswer(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true, live: "node7.example.net", lost: true}
	s.Writer = z
	s.set(func() { s.forward["a.example.org"], s.public = true, []string{"node7.example.net"} })
	s.want(s.put(s.hold("p1"), "a.example.org"), Failed, "a.example.org")
	z.lost, z.live = false, "third.example.net"
	s.set(func() { s.public = []string{"third.example.net"} })
	for range 3 {
		if n := s.pass(); n.State != Failed || n.Message != msgOther || z.live != "third.example.net" || n.Pending.From != "node7.example.net" || n.Pending.SentAt.IsZero() {
			t.Fatalf("%+v %+v, the zone has %q", n, n.Pending, z.live)
		}
	}
	z.live = "node7.example.net"
	s.want(s.pass(), Written, "a.example.org")
}

// A server that cannot be read was sent nothing, so nothing of the wish has to go.
func TestServerDown(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true, down: true}
	s.Writer = z
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
	if n := s.put(a, "a.example.org"); n.State != Failed || n.Message != msgServer || n.Pending != nil {
		t.Errorf("%+v", n)
	}
	z.down = false
	s.want(s.put(a, "b.example.org"), Written, "b.example.org")
}

// The first definite answer after a wish says what was there before it. What comes later is not overwritten, also not by a wish that waits
// for an older name to go.
func TestNameThatCameAfterTheWish(t *testing.T) {
	for _, waits := range []bool{false, true} {
		t.Run(fmt.Sprintf("waits for an older name=%t", waits), func(t *testing.T) {
			s := newSite(t)
			z := &zoneServer{s: s, here: true}
			s.Writer = z
			a := s.hold("p1")
			if waits {
				s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
				s.want(s.put(a, "a.example.org"), Written, "a.example.org")
				_, err := s.Clear(t.Context(), a)
				s.must(err)
				s.set(func() { s.unclear = true }) // the first definite answer comes after the other name
				s.want(s.put(a, "b.example.org"), Checking, "b.example.org", "a.example.org")
				s.ttlOver()
			} else {
				s.want(s.put(a, "b.example.org"), WaitingForward, "b.example.org")
			}
			z.live = "c.example.net"
			s.set(func() { s.unclear, s.forward["b.example.org"], s.public = false, true, []string{"c.example.net"} })
			for range 2 {
				if n := s.pass(); n.State != Failed || n.Message != msgOther || z.live != "c.example.net" {
					t.Fatalf("%s %q, the zone has %q", n.State, n.Message, z.live)
				}
			}
			// A new wish knows of it.
			_, err := s.Clear(t.Context(), a)
			s.must(err)
			s.want(s.put(a, "b.example.org"), Written, "b.example.org")
		})
	}

	// So does another name without the Clear.
	t.Run("another name", func(t *testing.T) {
		s := newSite(t)
		z := &zoneServer{s: s, here: true}
		s.Writer = z
		a := s.hold("p1")
		s.want(s.put(a, "b.example.org"), WaitingForward, "b.example.org")
		z.live = "c.example.net"
		s.set(func() {
			s.forward["b.example.org"], s.forward["d.example.org"], s.public = true, true, []string{"c.example.net"}
		})
		s.want(s.pass(), Failed, "b.example.org")
		s.want(s.put(a, "d.example.org"), Written, "d.example.org")
	})

	// Nobody saw what was there before a write without an answer. The next wish waits for that, and takes nothing that came meanwhile.
	s := newSite(t)
	z := &zoneServer{s: s, here: true, away: true}
	s.Writer = z
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"], s.unclear = true, true, true })
	s.want(s.put(a, "a.example.org"), Failed, "a.example.org")
	z.away = false
	s.want(s.put(a, "b.example.org"), Checking, "b.example.org", "a.example.org")
	s.ttlOver()
	z.live = "c.example.net"
	s.set(func() { s.unclear, s.public = false, []string{"c.example.net"} })
	if n := s.pass(); n.State != Failed || n.Message != msgOther || z.live != "c.example.net" {
		t.Errorf("%s %q, the zone has %q", n.State, n.Message, z.live)
	}

	// A name from before the first wish may still be replaced when a write without an answer has to be cleaned up first.
	s = newSite(t)
	z = &zoneServer{s: s, here: true, live: "node7.example.net", away: true}
	s.Writer = z
	a = s.hold("p1")
	s.set(func() {
		s.forward["a.example.org"], s.forward["b.example.org"], s.public = true, true, []string{"node7.example.net"}
	})
	s.want(s.put(a, "a.example.org"), Failed, "a.example.org")
	z.away = false
	s.want(s.put(a, "b.example.org"), Checking, "b.example.org", "a.example.org")
	s.ttlOver()
	s.want(s.pass(), Written, "b.example.org")
}

// A name that never arrived is found gone. That says nothing of the one which it was to replace: that still goes with the address.
func TestRemovalOfAnotherNameKeepsThePublished(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer, s.Holds = z, s
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
	s.want(s.put(a, "a.example.org"), Written, "a.example.org")
	z.away = true
	s.want(s.put(a, "b.example.org"), Failed, "b.example.org")
	z.away = false
	if n := s.put(a, "c.example.org"); n.State != WaitingForward || n.Published != "a.example.org" || z.live != "a.example.org" {
		t.Fatalf("%+v, the zone has %q", n, z.live)
	}
	s.set(func() { s.held = nil })
	s.want(s.pass(), Removing, "", "b.example.org", "a.example.org")
	s.ttlOver()
	if n := s.pass(); n != nil || z.live != "" || len(s.lifted) != 1 {
		t.Errorf("left %+v, the zone has %q, given back %v", n, z.live, s.lifted)
	}
}

// An address that could not be given back is looked at again before the next try, and the wait starts again when the name came back.
func TestNameIsBackAfterAFailedLift(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer, s.Holds = z, s
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"] = true })
	s.put(a, "a.example.org")
	s.set(func() { s.held, s.liftErr = nil, errors.New("away") })
	s.pass()
	s.ttlOver()
	n := s.pass()
	if s.want(n, Removing, "", "a.example.org"); n.Message != msgHeld {
		t.Fatalf("%q", n.Message)
	}
	z.live = "a.example.org"
	s.set(func() { s.liftErr = nil })
	s.want(s.pass(), Removing, "", "a.example.org")
	if z.live != "" || len(s.lifted) != 0 {
		t.Fatalf("the zone has %q, given back %v", z.live, s.lifted)
	}
	s.ttlOver()
	if n = s.pass(); n != nil || len(s.lifted) != 1 {
		t.Errorf("left %+v, given back %v", n, s.lifted)
	}
}

// What was on its way when the answer got lost is found again, and never forgotten.
func TestLostAnswer(t *testing.T) {
	for _, arrives := range []bool{true, false} {
		t.Run(fmt.Sprintf("arrives=%t", arrives), func(t *testing.T) {
			s := newSite(t)
			z := &zoneServer{s: s, here: true, lost: arrives, away: !arrives}
			s.Writer = z
			a := s.hold("p1")
			s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
			n := s.put(a, "a.example.org")
			if n.State != Failed || n.Message != msgServer || n.Pending == nil || n.Pending.Name != "a.example.org" || n.Published != "" {
				t.Fatalf("%+v", n)
			}
			// The same wish: the next pass finds it there or writes it again.
			z.lost, z.away = false, false
			if n = s.pass(); n.State != Written || n.Pending != nil || n.Published != "a.example.org" || z.live != "a.example.org" || len(z.writes) != 1 {
				t.Fatalf("%+v, written %v", n, z.writes)
			}
			// Another wish while it is open.
			z.lost, z.away = arrives, !arrives
			s.put(a, "b.example.org")
			z.lost, z.away = false, false
			n, err := s.Clear(t.Context(), a)
			s.must(err)
			s.want(n, Removing, "", "a.example.org", "b.example.org")
			if z.live != "" {
				t.Errorf("the zone still has %q", z.live)
			}
			// The taking out, too.
			s.ttlOver()
			if n = s.pass(); n != nil {
				t.Fatalf("left: %+v", n)
			}
			s.want(s.put(a, "a.example.org"), Written, "a.example.org")
			z.lost, z.away = arrives, !arrives
			_, err = s.Clear(t.Context(), a)
			s.must(err)
			if n = s.row(); n.State != Removing || n.Pending == nil || n.GoneAt != nil {
				t.Errorf("%+v", n)
			}
			z.lost, z.away = false, false
			s.pass()
			s.ttlOver()
			if n = s.pass(); n != nil || z.live != "" {
				t.Errorf("left %+v, the zone has %q", n, z.live)
			}
		})
	}
}

// A change of the customer before the last look stops the write, and one behind it waits until the answer is stored.
func TestChangeDuringAWrite(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%t", late), func(t *testing.T) {
			s := newSite(t)
			z := &zoneServer{s: s, here: true}
			s.Writer = z
			a := s.hold("p1")
			s.put(a, "a.example.org")
			s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
			changed := make(chan *Name, 1)
			change := func() {
				n, err := s.change(t.Context(), theID, func(n *Name) bool { n.wish("b.example.org"); return true })
				if err != nil {
					t.Error(err)
				}
				changed <- n
			}
			if late {
				z.after = func() {
					go change()
					time.Sleep(200 * time.Millisecond)
					if n := s.row(); n.Name != "a.example.org" {
						t.Errorf("%s was stored before the write of the older name", n.Name)
					}
				}
			} else {
				z.before = change
			}
			s.pass()
			n := <-changed
			if late && (len(z.writes) != 1 || n.Published != "a.example.org" || n.Pending != nil) || !late && len(z.writes) != 0 {
				t.Errorf("written %v, then %+v", z.writes, n)
			}
			if n = s.row(); n.Name != "b.example.org" {
				t.Fatalf("the pass overwrote the wish: %+v", n)
			}
			if n = s.pass(); n.State != Written || n.Name != "b.example.org" || z.live != "b.example.org" {
				t.Errorf("%+v, the zone has %q", n, z.live)
			}
		})
	}
}

// What a look finds out is for the wish it was made for, also when the row was removed and made again meanwhile.
func TestRowMadeAgainDuringALook(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	points := s.Points
	s.Points = func(context.Context, []string, string, netip.Addr) (bool, error) {
		s.Points = points
		if n, err := s.Clear(t.Context(), a); n != nil || err != nil {
			t.Errorf("%+v, %v", n, err)
		}
		_, err := s.changeHeld(t.Context(), a, func(n *Name) bool { n.take(a); n.wish("b.example.org"); return true })
		s.must(err)
		return true, nil
	}
	s.put(a, "a.example.org")
	if n := s.row(); n.Name != "b.example.org" || n.State != Checking || n.ForwardSeenAt != nil {
		t.Errorf("%+v", n)
	}
}

// A wish of who has the address no more changes nothing for who has it now.
func TestWishAfterTheRelease(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	b := s.hold("p2")
	s.put(b, "b.example.org")
	was := s.row()
	if _, err := s.Service.Set(t.Context(), a, "a.example.org"); !errors.Is(err, ErrNotHeld) {
		t.Errorf("Set: %v", err)
	}
	if err := s.Keep(t.Context(), a, "a.example.org"); !errors.Is(err, ErrNotHeld) {
		t.Errorf("Keep: %v", err)
	}
	if n := s.row(); n.Revision != was.Revision || !n.HeldBy(b) || n.Name != "b.example.org" {
		t.Errorf("%+v", n)
	}
}

// A name that stood there before anybody proved that it points at the address is not the portal's to take out.
func TestUnprovenNameStays(t *testing.T) {
	for _, release := range []bool{false, true} {
		s := newSite(t)
		z := &zoneServer{s: s, here: true, live: "a.example.org"}
		s.Writer = z
		a := s.hold("p1")
		s.set(func() { s.public = []string{"a.example.org"} })
		s.want(s.put(a, "a.example.org"), WaitingForward, "a.example.org")
		if release {
			s.set(func() { s.held = nil })
			s.pass()
		} else {
			_, err := s.Clear(t.Context(), a)
			s.must(err)
		}
		if n := s.row(); n != nil || z.live != "a.example.org" {
			t.Errorf("release=%t: left %+v, the zone has %q", release, n, z.live)
		}
	}
}

// A name that stands beside others is not gone: the address stays held, and no other name is written.
func TestNameBesideOthersIsNotGone(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer, s.Holds = z, s
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
	s.put(a, "a.example.org")
	z.beside = "node7.example.net"
	n, err := s.Clear(t.Context(), a)
	s.must(err)
	if s.want(n, Removing, "", "a.example.org"); n.Message != msgOther || n.GoneAt != nil {
		t.Errorf("%+v", n)
	}
	if n = s.put(a, "b.example.org"); n.State != Failed || n.Message != msgOther || len(s.lifted) != 0 || z.live != "a.example.org" {
		t.Errorf("%+v, given back %v, the zone has %q", n, s.lifted, z.live)
	}
	z.beside = ""
	s.set(func() { s.public = []string{"a.example.org"} })
	n = s.pass()
	if s.want(n, Checking, "b.example.org", "a.example.org"); n.Message != msgOld || z.live != "" {
		t.Errorf("%q, the zone has %q", n.Message, z.live)
	}
	s.ttlOver()
	s.want(s.pass(), Checking, "b.example.org", "a.example.org") // the public DNS still shows it
	s.set(func() { s.public = nil })
	if s.want(s.pass(), Written, "b.example.org"); z.live != "b.example.org" {
		t.Errorf("the zone has %q", z.live)
	}
}

// The next wish cannot keep the last name in the zone with a name whose DNS never answers.
func TestRemovalDoesNotWaitForTheForwardCheck(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer = z
	s.set(func() { s.forward["a.example.org"] = true })
	s.put(s.hold("p1"), "a.example.org")
	b := s.hold("p2")
	_, err := s.changeHeld(t.Context(), b, func(n *Name) bool { n.take(b); n.wish("b.example.org"); return true })
	s.must(err)
	s.Points = func(ctx context.Context, _ []string, _ string, _ netip.Addr) (bool, error) {
		<-ctx.Done()
		return false, ctx.Err()
	}
	_, err = s.settle(t.Context(), theID, time.Second)
	s.must(err)
	if n := s.row(); z.live != "" || n.GoneAt == nil {
		t.Errorf("%+v, the zone has %q", n, z.live)
	}
}

// A pass that is behind removes neither the row nor the hold of a newer one.
func TestFinishOfAnOlderPass(t *testing.T) {
	s := newSite(t)
	s.Holds = s
	a := s.hold("p1")
	_, err := s.changeHeld(t.Context(), a, func(n *Name) bool { n.take(a); return true })
	s.must(err)
	old := s.row()
	s.put(a, "b.example.org")
	if gone, err := s.finish(t.Context(), old, nil); gone || !errors.Is(err, errMoved) || len(s.lifted) != 0 || s.row() == nil {
		t.Errorf("%t, %v, given back %v", gone, err, s.lifted)
	}
}

// The wait for the caches is as long as the record said, also when the answer to its removal got lost.
func TestWaitIsTheTTLOfTheRecord(t *testing.T) {
	gone := func(s *site, seconds int) {
		s.Helper()
		_, err := s.Names.SetByID(s.Context(), theID, pgdoc.M{"goneAt": time.Now().UTC().Add(-time.Duration(seconds) * time.Second)}, nil)
		s.must(err)
	}
	for _, tc := range []struct {
		name string
		live string
		wait int
	}{{"lost", "k.example.org", 3600}, {"gone before anybody read it", "", 86400}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSite(t)
			z := &zoneServer{s: s, here: true, live: tc.live, ttl: 3600, lost: true}
			s.Writer, s.Holds = z, s
			a := s.hold("p1")
			s.must(s.Keep(t.Context(), a, "k.example.org"))
			_, err := s.Clear(t.Context(), a)
			s.must(err)
			if z.live != "" {
				t.Fatalf("the zone has %q", z.live)
			}
			s.want(s.pass(), Removing, "", "k.example.org")
			gone(s, tc.wait-10)
			s.want(s.pass(), Removing, "", "k.example.org")
			if gone(s, tc.wait+1); s.pass() != nil || len(s.lifted) != 1 {
				t.Errorf("left %+v, given back %v", s.row(), s.lifted)
			}
		})
	}

	// A new record whose answer got lost may have had a longer one than the record before it, or that one's is not known.
	for _, tc := range []struct {
		live string
		wait int
	}{{"k.example.org", TTL}, {"", unknownTTL}} {
		s := newSite(t)
		z := &zoneServer{s: s, here: true, live: tc.live, ttl: 60, lost: true}
		s.Writer, s.Holds = z, s
		a := s.hold("p1")
		s.must(s.Keep(t.Context(), a, "k.example.org"))
		s.set(func() { s.forward["b.example.org"] = true })
		if n := s.put(a, "b.example.org"); z.live != "b.example.org" || n.TTL != tc.wait {
			t.Fatalf("%+v, the zone has %q", n, z.live)
		}
		z.live, z.lost = "", false
		s.set(func() { s.held = nil })
		s.pass()
		gone(s, tc.wait-10)
		s.want(s.pass(), Removing, "", "k.example.org", "b.example.org")
		if gone(s, tc.wait+1); s.pass() != nil || len(s.lifted) != 1 {
			t.Errorf("left %+v, given back %v", s.row(), s.lifted)
		}
	}

	// A write that arrives late brings the name back, and the wait starts again when it is taken out again.
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer = z
	a := s.hold("p1")
	s.set(func() { s.forward["a.example.org"] = true })
	s.put(a, "a.example.org")
	_, err := s.Clear(t.Context(), a)
	s.must(err)
	gone(s, TTL+1)
	z.live = "a.example.org"
	s.want(s.pass(), Removing, "", "a.example.org")

	// Of a name that was sent and never arrived the TTL is known.
	s = newSite(t)
	z = &zoneServer{s: s, here: true, away: true}
	s.Writer = z
	a = s.hold("p1")
	s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
	s.put(a, "a.example.org")
	z.away = false
	s.want(s.put(a, "b.example.org"), Checking, "b.example.org", "a.example.org")
	gone(s, TTL+1)
	s.want(s.pass(), Written, "b.example.org")
}

// The address goes while its name is being written: nothing is written for it.
func TestReleaseDuringAWrite(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer = z
	z.before = func() { s.set(func() { s.held = nil }) }
	s.set(func() { s.forward["a.example.org"] = true })
	s.put(s.hold("p1"), "a.example.org")
	if len(z.writes) != 0 {
		t.Errorf("written for a released address: %v", z.writes)
	}
}

// What the last holder left goes although the new one's wish waits for his forward record or is the same name.
func TestRemovalDoesNotWaitForTheNewHolder(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true}
	s.Writer = z
	s.set(func() { s.forward["a.example.org"] = true })
	s.put(s.hold("p1"), "a.example.org")
	s.set(func() { s.forward = map[string]bool{}; s.public = []string{"a.example.org"} })
	b := s.hold("p2")
	s.want(s.put(b, "b.example.org"), WaitingForward, "b.example.org", "a.example.org")
	if z.live != "" {
		t.Fatalf("the zone still has %q", z.live)
	}
	s.set(func() { s.forward["a.example.org"] = true })
	s.want(s.put(b, "a.example.org"), Active, "a.example.org")
	if z.live != "a.example.org" {
		t.Errorf("the zone has %q", z.live)
	}
}

// A name whose removal failed and that is wanted again is still one that has to go, so that a release never forgets it.
func TestWantedAgainAfterAFailedRemoval(t *testing.T) {
	for _, tc := range []struct {
		sameHolder bool
		then       string
	}{{true, "release"}, {false, "release"}, {true, "another name"}, {false, "another name"}, {true, "the server is back"}} {
		t.Run(fmt.Sprintf("same holder=%t, %s", tc.sameHolder, tc.then), func(t *testing.T) {
			s := newSite(t)
			z := &zoneServer{s: s, here: true}
			s.Writer, s.Holds = z, s
			a := s.hold("p1")
			s.set(func() { s.forward["a.example.org"], s.forward["b.example.org"] = true, true })
			s.want(s.put(a, "a.example.org"), Written, "a.example.org")
			z.away = true
			if tc.sameHolder {
				_, err := s.Clear(t.Context(), a)
				s.must(err)
			} else {
				a = s.hold("p2")
			}
			if n := s.put(a, "a.example.org"); n.State != Failed || n.Message != msgServer || z.live != "a.example.org" {
				t.Fatalf("%+v, the zone has %q", n, z.live)
			}
			switch tc.then {
			case "the server is back": // it is taken out with proof and written again
				z.away = false
				if s.want(s.pass(), Written, "a.example.org"); z.live != "a.example.org" {
					t.Errorf("the zone has %q", z.live)
				}
				return
			case "another name":
				z.away = false
				s.want(s.put(a, "b.example.org"), Checking, "b.example.org", "a.example.org")
				s.ttlOver()
				if s.want(s.pass(), Written, "b.example.org"); z.live != "b.example.org" {
					t.Errorf("the zone has %q", z.live)
				}
				return
			}
			s.set(func() { s.held = nil })
			s.pass()
			z.away = false
			s.want(s.pass(), Removing, "", "a.example.org")
			s.ttlOver()
			if n := s.pass(); n != nil || z.live != "" || len(s.lifted) != 1 {
				t.Errorf("left %+v, the zone has %q, given back %v", n, z.live, s.lifted)
			}
		})
	}
}

// The old record of a name that is wanted again was taken out, and the server went away before the new one was written. The address is not
// given back while others may still answer with the old one.
func TestWantedAgainAndTheServerGoesAway(t *testing.T) {
	for _, tc := range []struct{ sameHolder, release bool }{{true, true}, {false, true}, {true, false}, {false, false}} {
		t.Run(fmt.Sprintf("same holder=%t, release=%t", tc.sameHolder, tc.release), func(t *testing.T) {
			s := newSite(t)
			z := &zoneServer{s: s, here: true}
			s.Writer, s.Holds = z, s
			a := s.hold("p1")
			s.set(func() { s.forward["a.example.org"] = true })
			s.want(s.put(a, "a.example.org"), Written, "a.example.org")
			z.ttl = 3600
			if tc.sameHolder {
				z.away = true
				_, err := s.Clear(t.Context(), a)
				s.must(err)
				z.away = false
			} else {
				a = s.hold("p2")
			}
			z.after = func() {
				z.down = true
				s.set(func() { s.unclear = true })
			}
			if s.want(s.put(a, "a.example.org"), Failed, "a.example.org", "a.example.org"); z.live != "" {
				t.Fatalf("the zone has %q", z.live)
			}
			z.down = false
			s.set(func() { s.unclear = false })
			if !tc.release {
				if s.want(s.pass(), Written, "a.example.org"); z.live != "a.example.org" {
					t.Errorf("the zone has %q", z.live)
				}
				return
			}
			s.set(func() { s.held = nil })
			s.want(s.pass(), Removing, "", "a.example.org")
			s.ttlOver() // that of the record was longer
			if s.want(s.pass(), Removing, "", "a.example.org"); len(s.lifted) != 0 {
				t.Fatalf("given back %v", s.lifted)
			}
			_, err := s.Names.SetByID(t.Context(), theID, pgdoc.M{"goneAt": time.Now().UTC().Add(-3601 * time.Second)}, nil)
			s.must(err)
			if n := s.pass(); n != nil || len(s.lifted) != 1 {
				t.Errorf("left %+v, given back %v", n, s.lifted)
			}
		})
	}
}

// The answer to the write of a name that is wanted again got lost. The next pass looks whether it stands there and does not take it out.
func TestWantedAgainAndTheAnswerIsLost(t *testing.T) {
	for _, tc := range []struct{ arrives, release bool }{{true, false}, {false, false}, {true, true}, {false, true}} {
		t.Run(fmt.Sprintf("arrives=%t, release=%t", tc.arrives, tc.release), func(t *testing.T) {
			s := newSite(t)
			z := &zoneServer{s: s, here: true}
			s.Writer, s.Holds = z, s
			a := s.hold("p1")
			s.set(func() { s.forward["a.example.org"] = true })
			s.want(s.put(a, "a.example.org"), Written, "a.example.org")
			_, err := s.Clear(t.Context(), a)
			s.must(err)
			z.lost, z.away = tc.arrives, !tc.arrives
			s.want(s.put(a, "a.example.org"), Failed, "a.example.org", "a.example.org")
			if tc.release {
				z.lost, z.away = false, false
				s.set(func() { s.held = nil })
				if s.want(s.pass(), Removing, "", "a.example.org"); z.live != "" || len(s.lifted) != 0 {
					t.Fatalf("the zone has %q, given back %v", z.live, s.lifted)
				}
				s.ttlOver()
				if n := s.pass(); n != nil || len(s.lifted) != 1 {
					t.Errorf("left %+v, given back %v", n, s.lifted)
				}
				return
			}
			if !tc.arrives { // the server answers again. When the write arrived, its answers go on getting lost
				z.away = false
				s.want(s.pass(), Written, "a.example.org")
			}
			s.set(func() { s.public = []string{"a.example.org"} })
			for range 3 {
				s.want(s.pass(), Active, "a.example.org")
			}
			if want := []string{">a.example.org", "a.example.org>", ">a.example.org"}; z.live != "a.example.org" || !slices.Equal(z.writes, want) {
				t.Errorf("the zone has %q, written %q", z.live, z.writes)
			}
		})
	}
}

// At the provider of the address, too, a name that is wanted again has to go until a clear answer says whether it is there.
func TestWantedAgainAtTheProviderWithoutAnAnswer(t *testing.T) {
	s := newSite(t)
	a := s.hold("p1")
	s.set(func() {
		s.forward["a.example.org"], s.public = true, []string{"a.example.org", "node7.example.net"}
	})
	s.want(s.put(a, "a.example.org"), Asked, "a.example.org")
	_, err := s.Clear(t.Context(), a)
	s.must(err)
	s.set(func() { s.unclear = true })
	s.want(s.put(a, "a.example.org"), Checking, "a.example.org", "a.example.org")
	s.set(func() { s.held = nil })
	s.want(s.pass(), Removing, "", "a.example.org")
	s.set(func() { s.unclear = false })
	s.want(s.pass(), Removing, "", "a.example.org")
	s.set(func() { s.public = []string{"node7.example.net"} })
	if n := s.pass(); n != nil {
		t.Errorf("left: %+v", n)
	}
}

func TestKeep(t *testing.T) {
	s := newSite(t)
	z := &zoneServer{s: s, here: true, live: "k.example.org"}
	s.Writer = z
	a := s.hold("p1")
	s.must(s.Keep(t.Context(), a, "k.example.org"))
	s.set(func() { s.public = []string{"k.example.org", "second.example.org"} })
	n := s.pass()
	s.want(n, Active, "k.example.org")
	if !n.Kept || len(z.writes) != 0 {
		t.Errorf("%+v, written %v", n, z.writes)
	}
	s.set(func() { s.forward["a.example.org"] = true })
	if n = s.put(a, "a.example.org"); n.Kept || z.live != "a.example.org" {
		t.Errorf("%+v, the zone has %q", n, z.live)
	}
	s.must(s.Keep(t.Context(), a, "k.example.org"))
	if n = s.row(); n.Name != "a.example.org" || n.Kept {
		t.Errorf("the name of the customer was replaced: %+v", n)
	}
}

// A pass takes the rows that waited longest, and a limited number of them. Without a row nobody is asked.
func TestPassTakesTheOldest(t *testing.T) {
	s := newSite(t)
	s.Addresses = func(context.Context) ([]Address, error) {
		t.Error("the addresses were read without a row")
		return nil, nil
	}
	s.Pass(t.Context())
	s.Addresses = func(context.Context) ([]Address, error) { return s.held, nil }
	now := time.Now().UTC()
	for i := range 250 {
		ip := fmt.Sprintf("192.0.2.%d", i)
		checked := now.Add(-time.Duration(250-i) * time.Minute)
		s.held = append(s.held, Address{ServiceID: "svc", NetworkID: "net", IP: ip, ProjectID: "p", AllocatedAt: now})
		_, err := s.Names.InsertOne(t.Context(), &Name{ID: NameID("svc", ip), ServiceID: "svc", NetworkID: "net", IP: ip, ProjectID: "p", AllocatedAt: now,
			Name: "a.example.org", State: WaitingForward, CreatedAt: now, CheckedAt: &checked})
		s.must(err)
	}
	s.Pass(t.Context())
	if len(s.looked) != rowsPerPass || slices.Contains(s.looked, "192.0.2.200") || !slices.Contains(s.looked, "192.0.2.0") || !slices.Contains(s.looked, "192.0.2.199") {
		t.Errorf("%d rows, want the %d oldest", len(s.looked), rowsPerPass)
	}
}

func TestDue(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		n       Name
		minutes int
	}{
		{Name{State: Asked, CreatedAt: now.Add(-time.Hour)}, 1},
		{Name{State: Asked, CreatedAt: now.Add(-25 * time.Hour)}, 10},
		{Name{State: Failed, CreatedAt: now.Add(-25 * time.Hour)}, 1},
		{Name{State: Active, CreatedAt: now.Add(-time.Hour)}, 60},
		{Name{State: Active, CreatedAt: now.Add(-25 * time.Hour), Remove: []string{"a.example.org"}}, 10},
	} {
		before, after := now.Add(-time.Duration(tc.minutes)*time.Minute+31*time.Second), now.Add(-time.Duration(tc.minutes)*time.Minute)
		tc.n.CheckedAt = &before
		early := tc.n.due(now)
		tc.n.CheckedAt = &after
		if early || !tc.n.due(now) {
			t.Errorf("%+v is not due every %d minutes", tc.n, tc.minutes)
		}
	}
}

func TestServicesAndZones(t *testing.T) {
	s, ctx := newSite(t), t.Context()
	if n, err := s.Network(ctx, "svc", "net"); err != nil || n.On {
		t.Errorf("a network nobody switched on: %+v, %v", n, err)
	}
	if use, err := s.ProviderInUse(ctx, "dns"); use != "" || err != nil {
		t.Errorf("%q, %v", use, err)
	}
	s.must(s.Networks.Upsert(ctx, "svc/net", Network{ServiceID: "svc", NetworkID: "net", On: true, DNSServiceID: "dns"}))
	if use, err := s.ProviderInUse(ctx, "dns"); !strings.Contains(use, "net") || err != nil {
		t.Errorf("%q, %v", use, err)
	}
	ip := netip.MustParseAddr(theIP)
	if z, err := s.AddressZone(ctx, "svc", ip); z != nil || err != nil {
		t.Errorf("%+v, %v", z, err)
	}
	s.must(s.Zones.Upsert(ctx, "a", Zone{ServiceID: "svc", Block: "192.0.2.0/25", Zone: "a", DNSServiceID: "dns2"}))
	s.must(s.Zones.Upsert(ctx, "other", Zone{ServiceID: "svc2", Block: "192.0.2.0/24", Zone: "other"}))
	if z, err := s.AddressZone(ctx, "svc", ip); z == nil || z.Zone != "a" || err != nil {
		t.Errorf("%+v, %v", z, err)
	}
	if use, err := s.ProviderInUse(ctx, "dns2"); use != "the reverse zone a" || err != nil {
		t.Errorf("%q, %v", use, err)
	}
	s.must(s.Zones.Upsert(ctx, "b", Zone{ServiceID: "svc", Block: "192.0.2.0/24", Zone: "b"}))
	if z, err := s.AddressZone(ctx, "svc", ip); z != nil || !errors.Is(err, ErrAmbiguous) {
		t.Errorf("%+v, %v", z, err)
	}
}

// What a DNS server or a resolver says in an error reaches neither the log nor the row.
func TestNoServerTextInLogOrRow(t *testing.T) {
	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(was)
	s := newSite(t)
	s.Writer = &zoneServer{s: s, away: true}
	s.set(func() { s.forward["a.example.org"] = true })
	s.put(s.hold("p1"), "a.example.org")
	s.set(func() { s.unclear, s.noForward = true, errors.New(secret) })
	n := s.pass()
	if got := log.String(); strings.Contains(got, secret) || !strings.Contains(got, `"op":"PATCH","providerId":"dns","status":500`) {
		t.Errorf("log: %s", got)
	}
	if strings.Contains(fmt.Sprintf("%+v %+v", *n, *n.Pending), secret) {
		t.Errorf("row: %+v", n)
	}
}
