package dnsnames

import (
	"context"
	"errors"
	"fmt"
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

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The engine on a real PostgreSQL (TEMPLATEUPDATES_TEST_POSTGRES, which the unit test job of CI sets) and a DNS server in
// memory that, like the real one, reads a set and writes it whole. test/integration has the same on a real PowerDNS.

func pgFixture(t *testing.T) *pgdoc.DB {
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
	name := "dnsnames_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
	return db
}

// memory is a zone on a server.
type memory struct {
	mu      sync.Mutex
	sets    []powerdns.RRSet
	slow    time.Duration // between the read and the write of a change
	fail    error         // instead of a change, which never reached the server
	lost    error         // after a change
	late    []func()      // delay: each change that had no answer, as it was sent
	delay   bool
	down    error    // of a read
	changes []string // "MX example.org", in order
	before  func()   // each change
}

func (m *memory) Records(context.Context) ([]powerdns.RRSet, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.sets), m.down
}

func (m *memory) Change(_ context.Context, _ []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	if m.before != nil {
		m.before()
	}
	m.mu.Lock()
	was, fail := slices.Clone(m.sets), m.fail
	m.mu.Unlock()
	if fail != nil {
		return nil, fmt.Errorf("%w: %w", powerdns.ErrNotSent, fail)
	}
	if m.delay {
		body := powerdns.Apply(was, changes)
		m.late = append(m.late, func() { m.set(body...) })
		return nil, errors.New("no answer")
	}
	time.Sleep(m.slow)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range powerdns.Apply(was, changes) {
		m.changes = append(m.changes, s.Type+" "+s.Name)
		m.put(s)
	}
	return slices.Clone(m.sets), m.lost
}

func (m *memory) WholeSets() {}

// arrive has what was sent reach the server now.
func (m *memory) arrive() {
	for _, change := range m.late {
		change()
	}
	m.late, m.delay = nil, false
}

// byValue is a server that, like Cloudflare, takes single values: what arrives late changes these alone.
type byValue struct{ m *memory }

func (z byValue) Records(ctx context.Context) ([]powerdns.RRSet, error) { return z.m.Records(ctx) }
func (z byValue) Change(ctx context.Context, live []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	if z.m.delay {
		z.m.late = append(z.m.late, func() { z.m.set(powerdns.Apply(z.m.sets, changes)...) })
		return nil, errors.New("no answer")
	}
	return z.m.Change(ctx, live, changes)
}

// silent never answers.
type silent struct{}

func (silent) Records(ctx context.Context) ([]powerdns.RRSet, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (silent) Change(ctx context.Context, _ []powerdns.RRSet, _ []powerdns.Change) ([]powerdns.RRSet, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// put replaces a whole set.
func (m *memory) put(s powerdns.RRSet) {
	m.sets = slices.DeleteFunc(slices.Clone(m.sets), func(o powerdns.RRSet) bool { return o.Name == s.Name && o.Type == s.Type })
	if len(s.Records) > 0 {
		m.sets = append(m.sets, s)
	}
}

func (m *memory) set(sets ...powerdns.RRSet) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range sets {
		m.put(s)
	}
}

type world struct {
	*Engine
	t        *testing.T
	zone     *memory // example.org.
	places   []Place
	gone     bool
	resolver string
	public   map[string][]string
}

func newWorld(t *testing.T, sets ...powerdns.RRSet) *world {
	w := &world{t: t, zone: &memory{sets: sets}, public: map[string][]string{}}
	w.places = []Place{{Key: "z", Name: "example.org.", Backend: w.zone}}
	w.resolver = dnsServer(t, w.public, nil)
	w.Engine = NewEngine(pgFixture(t).C("dns_name"), func(context.Context, string) ([]Place, error) {
		if w.gone {
			return nil, ErrNoProject
		}
		return w.places, nil
	}, func(context.Context, string) ([]string, error) { return []string{w.resolver}, nil })
	if err := w.EnsureTable(t.Context()); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) is(what string, want ...string) {
	w.t.Helper()
	slices.Sort(want)
	if got := dump(w.zone.sets); got != strings.Join(want, "\n") {
		w.t.Errorf("%s: the zone has\n%s\nwant\n%s", what, got, strings.Join(want, "\n"))
	}
}

func (w *world) ensure(owner string, wants ...Want) string {
	w.t.Helper()
	items, err := w.Ensure(w.t.Context(), "p1", owner, wants)
	if err != nil {
		w.t.Fatal(err)
	}
	return states(items)
}

func states(items []Item) string {
	var out []string
	for _, i := range items {
		out = append(out, i.State)
	}
	return strings.Join(out, " ")
}

func (w *world) rows() []*Name {
	w.t.Helper()
	var rows []*Name
	if err := w.Store.Find(w.t.Context(), pgdoc.M{}, &rows, pgdoc.Sort(pgdoc.Asc("owner"), pgdoc.Asc("type"))); err != nil {
		w.t.Fatal(err)
	}
	return rows
}

// sweep runs the job as if d had passed.
func (w *world) sweep(d time.Duration) {
	w.t.Helper()
	for _, n := range w.rows() {
		if n.CheckedAt != nil {
			at := n.CheckedAt.Add(-d)
			if _, err := w.Store.SetByID(w.t.Context(), n.ID, pgdoc.M{"checkedAt": at}, nil); err != nil {
				w.t.Fatal(err)
			}
		}
	}
	w.Sweep(w.t.Context(), InInternet)
	w.Sweep(w.t.Context(), InPowerDNS)
}

// With more records due than one run reads, the one that nobody has looked at yet has its turn in the first run.
func TestSweepBeginsWithWhatWasNeverChecked(t *testing.T) {
	w := newWorld(t)
	w.ensure("lb/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}})
	w.zone.sets = nil
	n := w.rows()[0]
	if _, err := w.Store.SetByID(t.Context(), n.ID, nil, []string{"checkedAt"}); err != nil {
		t.Fatal(err)
	}
	// A run reads sweepRows of them, all due since long ago, and gets nowhere with them.
	if _, err := w.Store.DB().Pool.Exec(t.Context(), `INSERT INTO dns_name (id, doc) SELECT 'busy-'||i, jsonb_build_object('projectId', 'busy', 'zone', 'z', 'owner', 'lb/2',
		'fqdn', 'www.example.net', 'type', 'A', 'state', $2::text, 'createdAt', now()-interval '3 days', 'checkedAt', now()-interval '2 days') FROM generate_series(1, $1) i`, sweepRows, Failed); err != nil {
		t.Fatal(err)
	}
	places := w.Places
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		if project == "busy" {
			return nil, errors.New("not now")
		}
		return places(ctx, project)
	}
	w.Sweep(t.Context(), InPowerDNS)
	w.is("the first run", "www.example.org A 300 192.0.2.1")
}

// edit is a customer who saves the records of one name and type; none deletes them.
func (w *world) edit(name, typ string, contents ...string) ([]string, error) {
	return w.Edit(w.t.Context(), w.places[0], "p1", func(_ context.Context, _ Backend, m powerdns.Merge) error {
		sets, _ := w.zone.Records(w.t.Context())
		was, _ := powerdns.Find(sets, name+".", typ)
		set, err := m(was, rrset(name+".", typ, contents...))
		if err == nil && w.zone.fail != nil {
			return fmt.Errorf("%w: %w", powerdns.ErrNotSent, w.zone.fail)
		}
		if err == nil && w.zone.delay {
			w.zone.late = append(w.zone.late, func() { w.zone.set(set) })
			return errors.New("no answer")
		}
		if err == nil {
			time.Sleep(w.zone.slow)
			w.zone.set(set)
		}
		return err
	})
}

// The records of a mail and web app over a domain that is in use.
func mailWants(replace bool) []Want {
	wants := []Want{
		{FQDN: "example.org", Type: "MX", Values: []string{"10 mail.example.org"}},
		{FQDN: "mail.example.org", Type: "A", Values: []string{"192.0.2.1"}},
		{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}},
		{FQDN: "example.org", Type: "TXT", Values: []string{"v=spf1 ip4:192.0.2.1 ~all", "token=1"}},
	}
	if replace {
		wants[0].Replace = []string{"10 old.example.net."}
		wants[2].Replace = []string{"old.example.net."}
		wants[3].Replace = []string{"v=spf1 include:news.example -all"}
	}
	return wants
}

var inUse = []powerdns.RRSet{
	rrset("example.org.", "MX", "10 old.example.net."), rrset("www.example.org.", "CNAME", "old.example.net."),
	rrset("example.org.", "TXT", `"v=spf1 include:news.example -all"`, `"his"`, `off:"dark"`),
}

func TestEnsureMovesADomainOnlyWhenAgreed(t *testing.T) {
	w := newWorld(t, inUse...)
	before := dump(w.zone.sets)

	items, err := w.Check(t.Context(), "p1", "app/1", mailWants(false))
	if err != nil || len(w.rows()) != 0 || dump(w.zone.sets) != before {
		t.Fatalf("check wrote something: %v", err)
	}
	if got := states(items); got != "CONFLICT READY CONFLICT CONFLICT READY" {
		t.Errorf("check: %s", got)
	}
	if !slices.Equal(items[0].Replace, []string{"10 old.example.net."}) || !slices.Contains(items[0].Values, LabelValue{"There now", "10 old.example.net."}) ||
		!slices.Contains(items[3].Values, LabelValue{"Value", "v=spf1 include:news.example ip4:192.0.2.1 -all"}) {
		t.Errorf("what is in the way: %+v %+v", items[0], items[3])
	}

	// Without Replace the new names and texts are written, and nothing that serves something is touched.
	if got := w.ensure("app/1", mailWants(false)...); got != "CONFLICT READY CONFLICT CONFLICT READY" {
		t.Errorf("first ensure: %s", got)
	}
	w.is("after the first ensure", "example.org MX 600 10 old.example.net.", "www.example.org CNAME 600 old.example.net.", "mail.example.org A 300 192.0.2.1",
		"example.org TXT 600 his|token=1|v=spf1 include:news.example -all|xdark")
	w.sweep(time.Hour)
	if got := w.zone.sets; len(got) != 4 {
		t.Errorf("the sweep replaced something nobody agreed to: %s", dump(got))
	}

	// One of the others does not stand: mail stays where it is, although its change is agreed.
	w.zone.changes = nil
	wants := mailWants(true)
	wants[2].Replace = []string{"another.example.net."}
	if got := w.ensure("app/1", wants...); got != "WAITING READY CONFLICT READY READY" {
		t.Errorf("one conflict left: %s", got)
	}
	w.is("with one conflict left", "example.org MX 600 10 old.example.net.", "www.example.org CNAME 600 old.example.net.", "mail.example.org A 300 192.0.2.1",
		"example.org TXT 600 his|token=1|v=spf1 include:news.example ip4:192.0.2.1 -all|xdark")
	if got := w.ensure("app/1", mailWants(true)...); got != "READY READY READY READY READY" {
		t.Errorf("all agreed: %s", got)
	}
	after := []string{"example.org MX 300 10 mail.example.org.", "www.example.org A 300 192.0.2.1", "mail.example.org A 300 192.0.2.1",
		"example.org TXT 600 his|token=1|v=spf1 include:news.example ip4:192.0.2.1 -all|xdark"}
	w.is("after the switch", after...)
	if last := w.zone.changes[len(w.zone.changes)-1]; last != "MX example.org." {
		t.Errorf("mail was not the last change: %q", w.zone.changes)
	}
	// Asked again, and swept: nothing changes.
	w.zone.changes = nil
	if got := w.ensure("app/1", mailWants(false)...); got != "READY READY READY READY READY" {
		t.Errorf("again: %s", got)
	}
	w.sweep(2 * time.Hour)
	if len(w.zone.changes) != 0 {
		t.Errorf("written again: %q", w.zone.changes)
	}

	// Put back, record by record, whole and with the old TTL.
	for _, v := range w.list() {
		if len(v.Replaced) == 0 {
			if _, err := w.PutBack(t.Context(), "p1", v.ID); err == nil {
				t.Errorf("%s: put back nothing", v.Title)
			}
			continue
		}
		if _, err := w.PutBack(t.Context(), "p2", v.ID); err == nil {
			t.Errorf("%s: another project put it back", v.Title)
		}
		if got, err := w.PutBack(t.Context(), "p1", v.ID); err != nil || len(got) != 1 || got[0].State != Conflict {
			t.Errorf("%s: %+v %v", v.Title, got, err)
		}
		if _, err := w.PutBack(t.Context(), "p1", v.ID); err == nil {
			t.Errorf("%s: put back twice", v.Title)
		}
	}
	back := []string{"example.org MX 600 10 old.example.net.", "www.example.org CNAME 600 old.example.net.", "mail.example.org A 300 192.0.2.1",
		"example.org TXT 600 his|token=1|v=spf1 include:news.example -all|xdark"}
	w.is("put back", back...)
	w.sweep(2 * time.Hour)
	w.is("the sweep leaves it so", back...)

	// Release: what was there stays, twice too.
	for range 2 {
		if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
			t.Fatal(err)
		}
	}
	w.is("released", strings.Split(before, "\n")...)
	if n := len(w.rows()); n != 0 {
		t.Errorf("%d rows are left", n)
	}
}

func (w *world) list() []NameView {
	w.t.Helper()
	l, err := w.List(w.t.Context(), "p1")
	if err != nil {
		w.t.Fatal(err)
	}
	return l
}

func TestPutBackOnlyWhatIsStillOurs(t *testing.T) {
	w := newWorld(t, rrset("www.example.org.", "A", "192.0.2.9"))
	w.ensure("app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, Replace: []string{"192.0.2.9"}})
	id := w.list()[0].ID
	w.zone.set(rrset("www.example.org.", "A", "192.0.2.5"))
	if _, err := w.PutBack(t.Context(), "p1", id); err == nil {
		t.Error("put back over a change by hand")
	}
	w.is("changed by hand", "www.example.org A 600 192.0.2.5")
	w.sweep(2 * time.Hour)
	if got := w.list()[0]; got.State != Conflict {
		t.Errorf("a record changed by hand is %s", got.State)
	}
	w.is("and after the sweep", "www.example.org A 600 192.0.2.5")
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	w.is("and after the release", "www.example.org A 600 192.0.2.5")
}

// Who agreed to replace one value, and another stood there, agreed to nothing: also when the first comes back.
func TestConsentIsForWhatWasSeen(t *testing.T) {
	w := newWorld(t, rrset("www.example.org.", "A", "192.0.2.8"))
	if got := w.ensure("app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, Replace: []string{"192.0.2.9"}}); got != Conflict {
		t.Errorf("%s", got)
	}
	w.zone.set(rrset("www.example.org.", "A", "192.0.2.9"))
	w.sweep(time.Hour)
	w.is("later", "www.example.org A 600 192.0.2.9")
}

func TestTextsOfSeveralOwners(t *testing.T) {
	w := newWorld(t, rrset("_acme-challenge.example.org.", "TXT", `"before"`))
	const name = "_acme-challenge.example.org"
	add := func(owner, v string) {
		t.Helper()
		if it, err := w.AddTXT(t.Context(), "p1", owner, name, v); err != nil || it.State != Ready {
			t.Fatalf("add %s: %+v %v", v, it, err)
		}
	}
	remove := func(owner, v string) {
		t.Helper()
		if err := w.RemoveTXT(t.Context(), "p1", owner, name, v); err != nil {
			t.Fatal(err)
		}
	}
	add("cert/1", "both")
	add("cert/1", "both")
	add("cert/1", "one")
	add("cert/2", "both")
	add("cert/2", "before")
	w.is("four adds", name+" TXT 600 before|both|one")
	remove("cert/1", "both")
	w.is("one of two owners left", name+" TXT 600 before|both|one")
	remove("cert/2", "both")
	w.is("the last owner left", name+" TXT 600 before|one")
	remove("cert/2", "before")
	remove("cert/2", "before")
	remove("cert/2", "never there")
	remove("cert/1", "one")
	w.is("what stood there before stays", name+" TXT 600 before")
	if n := len(w.rows()); n != 0 {
		t.Errorf("%d rows are left", n)
	}
	w.zone.set(rrset("x.example.org.", "CNAME", "y.example.net."))
	if it, err := w.AddTXT(t.Context(), "p1", "cert/3", "x.example.org", "v"); err != nil || it.State != Conflict {
		t.Errorf("beside a CNAME: %+v %v", it, err)
	}
	if _, err := w.AddTXT(t.Context(), "p1", "cert/3", "example.org", "v=spf1 -all"); err == nil {
		t.Error("an SPF line as one of several texts")
	}
}

// Two owners write a text each and take it out again, and a customer saves a list of his own from an old page, all at one
// name. Without the lock the same must lose something, or the test proves nothing: a text whose writer was told that it stands there. There a
// writer may also meet what another one just sent, and is told no.
func TestNoTextIsLost(t *testing.T) {
	const name, rounds = "_acme-challenge.example.org", 100
	run := func(unlocked bool) (lost int) {
		w := newWorld(t)
		w.unlocked = unlocked
		w.zone.slow = 300 * time.Microsecond
		for i := range rounds {
			w.zone.set(rrset(name+".", "TXT"))
			var wg sync.WaitGroup
			var stands [3]string // what each was told
			for o := range 2 {
				wg.Go(func() {
					v := fmt.Sprintf("v%d", o)
					if it, err := w.AddTXT(t.Context(), "p1", fmt.Sprintf("cert/%d", o), name, v); err == nil && it.State == Ready {
						stands[o] = v
					} else if !unlocked {
						t.Errorf("round %d: %+v %v", i, it, err)
					}
				})
			}
			wg.Go(func() {
				if _, err := w.edit(name, "TXT", `"his"`); err == nil {
					stands[2] = "his"
				} else if !unlocked {
					t.Error(err)
				}
			})
			wg.Wait()
			set, _ := powerdns.Find(w.zone.sets, name+".", "TXT")
			if slices.ContainsFunc(stands[:], func(v string) bool { return v != "" && !slices.Contains(values(set), v) }) {
				lost++
			}
			for o := range 2 {
				if err := w.RemoveTXT(t.Context(), "p1", fmt.Sprintf("cert/%d", o), name, fmt.Sprintf("v%d", o)); err != nil && !unlocked {
					t.Fatal(err)
				}
			}
			if !unlocked {
				if got := dump(w.zone.sets); got != name+" TXT 600 his" {
					t.Fatalf("round %d, after the removal: %s", i, got)
				}
			}
		}
		return lost
	}
	if n := run(false); n != 0 {
		t.Errorf("%d of %d rounds lost a value", n, rounds)
	}
	if n := run(true); n == 0 {
		t.Error("the control without the lock lost nothing: the test proves nothing")
	} else {
		t.Logf("without the lock %d of %d rounds lost a value", n, rounds)
	}
}

func TestAServerThatIsDownOrLosesTheAnswer(t *testing.T) {
	www := Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, Replace: []string{"192.0.2.9"}}
	old := rrset("www.example.org.", "A", "192.0.2.9")
	down := errors.New("connection refused")

	t.Run("no write", func(t *testing.T) {
		w := newWorld(t, old)
		w.zone.fail = down
		if got := w.ensure("app/1", www); got != Failed {
			t.Errorf("%s", got)
		}
		w.is("nothing written", "www.example.org A 600 192.0.2.9")
		w.zone.fail = nil
		w.sweep(time.Minute)
		w.is("the sweep goes on with what was agreed", "www.example.org A 300 192.0.2.1")
		if v := w.list()[0]; v.State != Ready || len(v.Replaced) != 1 {
			t.Errorf("%+v", v)
		}
	})
	t.Run("written, answer lost", func(t *testing.T) {
		w := newWorld(t, old)
		w.zone.lost = down
		if got := w.ensure("app/1", www); got != Failed {
			t.Errorf("%s", got)
		}
		w.zone.lost = nil
		w.sweep(time.Minute)
		if v := w.list()[0]; v.State != Ready || len(v.Replaced) != 1 {
			t.Errorf("%+v", v)
		}
		if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
			t.Fatal(err)
		}
		w.is("the portal knows it wrote it", []string{}...)
	})
	t.Run("written, answer lost, and the next change fails", func(t *testing.T) {
		w := newWorld(t, old)
		w.zone.lost = down
		w.ensure("app/1", www)
		w.zone.lost, w.zone.fail = nil, down
		next := Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.2"}}
		if got := w.ensure("app/1", next); got != Failed {
			t.Error(got)
		}
		w.zone.fail = nil
		w.sweep(time.Minute)
		w.is("the first one is known as the portal's", "www.example.org A 300 192.0.2.2")
	})
	// What a crash right after the write leaves is known: the row was stored first.
	t.Run("a crash", func(t *testing.T) {
		w := newWorld(t, old)
		var row Name
		w.zone.before = func() { row = *w.rows()[0] }
		w.ensure("app/1", www)
		w.zone.before = nil
		if !slices.Equal(row.Writing, []string{"192.0.2.1"}) || len(row.Replaced) != 1 {
			t.Fatalf("stored before the write: %+v", row)
		}
		if err := w.Store.Upsert(t.Context(), row.ID, &row); err != nil {
			t.Fatal(err)
		}
		if _, err := w.PutBack(t.Context(), "p1", row.ID); err != nil {
			t.Error(err)
		}
		w.is("put back after the crash", "www.example.org A 600 192.0.2.9")
	})
	t.Run("a server that never answers", func(t *testing.T) {
		w := newWorld(t)
		w.places[0].Backend = silent{}
		if got := w.ensure("app/1", www); got != Failed || len(w.rows()) != 1 {
			t.Errorf("%s, %d rows", got, len(w.rows()))
		}
	})
	t.Run("a release", func(t *testing.T) {
		w := newWorld(t)
		www := Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}
		w.ensure("app/1", www)
		w.zone.down = down
		if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
			t.Fatal(err)
		}
		if n := len(w.list()); n != 0 {
			t.Errorf("a released name is still listed")
		}
		w.zone.down = nil
		w.sweep(time.Minute)
		w.is("the sweep releases it", []string{}...)
		if n := len(w.rows()); n != 0 {
			t.Errorf("%d rows are left", n)
		}
	})
	t.Run("a certificate's text", func(t *testing.T) {
		w := newWorld(t)
		w.zone.lost = down
		if _, err := w.AddTXT(t.Context(), "p1", "cert/1", "_acme-challenge.example.org", "v"); err == nil {
			t.Error("not known to be written, and no error")
		}
		w.zone.lost, w.zone.fail = nil, down
		if err := w.RemoveTXT(t.Context(), "p1", "cert/1", "_acme-challenge.example.org", "v"); err == nil {
			t.Error("not removed, and no error")
		}
		w.zone.fail = nil
		if err := w.RemoveTXT(t.Context(), "p1", "cert/1", "_acme-challenge.example.org", "v"); err != nil {
			t.Error(err)
		}
		w.is("removed in the end", []string{}...)
	})
	t.Run("a clear no", func(t *testing.T) {
		w := newWorld(t)
		w.zone.fail = fmt.Errorf("%w: Record x: bad content", powerdns.ErrZone)
		items, err := w.Ensure(t.Context(), "p1", "app/1", []Want{{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}})
		if err != nil || items[0].State != Conflict || !strings.HasSuffix(items[0].Message, "Record x: bad content") {
			t.Errorf("%+v %v", items, err)
		}
	})
	t.Run("a zone whose provider is broken", func(t *testing.T) {
		w := newWorld(t)
		w.places[0].Backend, w.places[0].Err = nil, errors.New("no key")
		if got := w.ensure("app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}); got != Failed {
			t.Errorf("%s: it must not be taken for a domain that is elsewhere", got)
		}
	})
}

func TestOneOwnerPerName(t *testing.T) {
	w := newWorld(t)
	a := func(v string, replace ...string) Want {
		return Want{FQDN: "shop.example.org", Type: "A", Values: []string{v}, Replace: replace}
	}
	w.ensure("app/1", a("192.0.2.1"))
	if got := w.ensure("app/2", a("192.0.2.2", "192.0.2.1")); got != Conflict {
		t.Errorf("the second owner: %s", got)
	}
	w.is("the first has it", "shop.example.org A 300 192.0.2.1")
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	w.sweep(time.Minute)
	w.is("then the second gets it", "shop.example.org A 300 192.0.2.2")
	if got := w.ensure("app/3", a("192.0.2.3", "192.0.2.2")); got != Conflict {
		t.Errorf("a third: %s. Nobody agrees for another owner", got)
	}
	w.is("the second keeps it", "shop.example.org A 300 192.0.2.2")
	// An owner that changes its mind about the type of a name.
	if got := w.ensure("app/2", Want{FQDN: "shop.example.org", Type: "CNAME", Values: []string{"x.example.net"}}); got != Ready {
		t.Errorf("an address becomes an alias: %s", got)
	}
	w.is("an alias", "shop.example.org CNAME 300 x.example.net.")
}

// A domain the portal cannot write is a to-do, looked at until it is right, and moves into a zone that is added later. A zone
// that goes takes nothing with it that somebody still wants.
func TestADomainElsewhere(t *testing.T) {
	w := newWorld(t)
	here := w.places
	w.places = nil
	wants := []Want{{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}, {FQDN: "example.org", Type: "MX", Values: []string{"10 mail.example.org"}}}
	if got := w.ensure("app/1", wants...); got != "WAITING WAITING" {
		t.Errorf("%s", got)
	}
	if m := w.list()[0]; m.Type != "MX" || !strings.HasPrefix(m.Message, "Change this one last") {
		t.Errorf("mail comes last there too: %+v", m)
	}
	w.zoneless(t)
	w.public["www.example.org A"] = []string{"192.0.2.1"}
	w.sweep(time.Minute)
	if l := w.list(); l[1].State != Ready || l[0].State != Waiting || strings.HasPrefix(l[0].Message, "Change this one last") {
		t.Errorf("after the first record: %+v", l)
	}
	w.places = here
	w.sweep(time.Hour)
	w.is("in the new zone", "www.example.org A 300 192.0.2.1", "example.org MX 300 10 mail.example.org.")
	if rows := w.rows(); len(rows) != 2 || rows[0].Zone != "z" || rows[1].Zone != "z" {
		t.Errorf("rows %+v", rows)
	}
	// Deleted with its zone.
	removed := 0
	if err := w.Disconnect(t.Context(), here[0], "p1", func(context.Context) error { removed++; w.places = nil; return nil }, nil); err != nil || removed != 1 {
		t.Fatal(err)
	}
	w.zoneless(t)
	w.places, w.zone.sets = here, nil
	w.ensure("app/1", wants...)
	w.zone.set(rrset("example.org.", "TXT", `"his"`))
	w.ensure("app/2", Want{FQDN: "example.org", Type: "TXT", Values: []string{"ours", "his"}})
	// Disconnected: the zone lives on, without the portal's values.
	if err := w.Disconnect(t.Context(), here[0], "p1", nil, nil); err != nil {
		t.Fatal(err)
	}
	w.is("disconnected", "example.org TXT 600 his")
	w.places = nil
	w.sweep(time.Minute)
	w.zoneless(t)
	// Found gone by the sweep: the same.
	w.places = here
	w.sweep(time.Hour)
	w.places = nil
	w.sweep(2 * time.Hour)
	w.zoneless(t)
	w.gone = true
	w.sweep(time.Hour)
	if n := len(w.rows()); n != 0 {
		t.Errorf("%d rows of a deleted project", n)
	}
}

// zoneless: every row is a to-do for wherever the domain is.
func (w *world) zoneless(t *testing.T) {
	t.Helper()
	rows := w.rows()
	if len(rows) == 0 {
		t.Error("the names are gone")
	}
	for _, n := range rows {
		if n.Zone != "elsewhere/p1" || len(n.Values) > 0 {
			t.Errorf("row %+v", n)
		}
	}
}

// A record that vanishes is written again within the hour; a longer zone takes over the names it holds.
func TestTheSweepRepairs(t *testing.T) {
	w := newWorld(t)
	w.ensure("app/1", Want{FQDN: "a.shop.example.org", Type: "A", Values: []string{"192.0.2.1"}})
	w.zone.sets = nil
	w.sweep(10 * time.Minute)
	w.is("not looked at yet", []string{}...)
	w.sweep(time.Hour)
	w.is("written again", "a.shop.example.org A 300 192.0.2.1")
	child := &memory{}
	w.places = append(w.places, Place{Key: "child", Name: "shop.example.org.", Backend: child})
	w.sweep(time.Hour)
	if got := dump(child.sets); got != "a.shop.example.org A 300 192.0.2.1" {
		t.Errorf("the child zone has %q", got)
	}
	w.is("and the parent", []string{}...)
}

// Who waits for a zone gets an answer, and holds no connection of the pool all locks share.
func TestABusyZone(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	held, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_ = w.lock(ctx, "p1", nil, []string{"z"}, func(ctx context.Context) error { close(held); <-ctx.Done(); return nil })
	}()
	<-held
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			short, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			err := w.lock(short, "p1", nil, []string{"z"}, func(context.Context) error { return nil })
			var he *httpx.HTTPError
			if !errors.As(err, &he) || he.Status != 409 {
				t.Errorf("busy: %v", err)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	other, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer stop()
	if ok, err := w.Store.DB().WithAdvisoryLock(other, "something else", true, func() error { return nil }); !ok || err != nil {
		t.Errorf("another lock: %t %v", ok, err)
	}
	wg.Wait()
	cancel()
	<-done
}

// held keeps an advisory lock as another replica would, until the test ends or free is called.
func (w *world) held(key string) (free func()) {
	w.t.Helper()
	free, ok, err := (&pgdoc.DB{Pool: w.Store.DB().Pool}).TryAdvisoryLock(w.t.Context(), key)
	if err != nil || !ok {
		w.t.Fatalf("lock %s: %t %v", key, ok, err)
	}
	w.t.Cleanup(free)
	return free
}

// A list that was not taken moves nothing, neither now nor by the sweep. Else mail goes to a host that has no address.
func TestAListIsTakenWholeOrNotAtAll(t *testing.T) {
	wants := []Want{
		{FQDN: "example.org", Type: "MX", Values: []string{"10 mail.example.net"}, Replace: []string{"10 old.example.net."}},
		{FQDN: "mail.example.net", Type: "A", Values: []string{"192.0.2.1"}},
	}
	const old, moved = "example.org MX 600 10 old.example.net.", "example.org MX 300 10 mail.example.net."
	newer := func(t *testing.T) (*world, *memory) {
		w := newWorld(t, rrset("example.org.", "MX", "10 old.example.net."))
		net := &memory{}
		w.places = append(w.places, Place{Key: "net", Name: "example.net.", Backend: net})
		return w, net
	}
	t.Run("the other zone is busy", func(t *testing.T) {
		w, net := newer(t)
		free := w.held("dns-zone:net")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := w.Ensure(ctx, "p1", "app/1", wants); err == nil {
			t.Fatal("no error")
		}
		w.sweep(time.Hour)
		w.is("after the error", old)
		free()
		if got := w.ensure("app/1", wants...); got != "READY READY" || dump(net.sets) != "mail.example.net A 300 192.0.2.1" {
			t.Errorf("%s, %s", got, dump(net.sets))
		}
		w.is("asked again", moved)
	})
	t.Run("the list cannot be stored", func(t *testing.T) {
		w, _ := newer(t)
		if _, err := w.Store.DB().Pool.Exec(t.Context(), `ALTER TABLE "dns_name" ADD CONSTRAINT no CHECK (doc->>'type' <> 'MX')`); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Ensure(t.Context(), "p1", "app/1", wants); err == nil || len(w.rows()) != 0 { // the MX record is stored last
			t.Fatalf("%d rows, %v", len(w.rows()), err)
		}
		w.sweep(time.Hour)
		w.is("after the error", old)
	})
}

// Two calls for one owner end as if one came after the other, also when their records are in different zones.
func TestTwoListsOfOneOwner(t *testing.T) {
	w := newWorld(t)
	net := &memory{}
	w.places = append(w.places, Place{Key: "net", Name: "example.net.", Backend: net})
	for i := range 40 {
		var wg sync.WaitGroup
		for _, name := range []string{"www.example.org", "www.example.net"} {
			wg.Go(func() {
				if _, err := w.Ensure(t.Context(), "p1", "app/1", []Want{{FQDN: name, Type: "A", Values: []string{"192.0.2.1"}}}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if rows, sets := len(w.rows()), len(w.zone.sets)+len(net.sets); rows != 1 || sets != 1 {
			t.Fatalf("round %d: %d rows, %d records", i, rows, sets)
		}
		if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
			t.Fatal(err)
		}
	}
}

// What a customer puts at a name is his, also when the portal once failed to write the same.
func TestWhatACustomerPutsThereIsHis(t *testing.T) {
	down := errors.New("connection refused")
	const name = "_acme-challenge.example.org"
	w := newWorld(t)
	w.zone.fail = down
	if _, err := w.AddTXT(t.Context(), "p1", "cert/1", name, "v"); err == nil {
		t.Fatal("no error")
	}
	if got := w.ensure("app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}},
		Want{FQDN: "example.org", Type: "TXT", Values: []string{"v=spf1 ip4:192.0.2.1 ~all"}}); got != "ERROR ERROR" {
		t.Fatal(got)
	}
	w.zone.fail = nil
	for _, r := range [][]string{{name, "TXT", `"v"`}, {"www.example.org", "A", "192.0.2.1"}, {"example.org", "TXT", `"v=spf1 ip4:192.0.2.1 ~all"`}} {
		if _, err := w.edit(r[0], r[1], r[2]); err != nil {
			t.Fatal(err)
		}
	}
	his := []string{name + " TXT 600 v", "www.example.org A 600 192.0.2.1", "example.org TXT 600 v=spf1 ip4:192.0.2.1 ~all"}
	w.sweep(time.Hour)
	for _, owner := range []string{"cert/1", "app/1"} {
		if err := w.Release(t.Context(), "p1", owner); err != nil {
			t.Fatal(err)
		}
	}
	w.is("released", his...)

	// The control: a write whose answer was lost is the portal's.
	w.zone.sets, w.zone.lost = nil, down
	if _, err := w.AddTXT(t.Context(), "p1", "cert/1", name, "v"); err == nil {
		t.Fatal("no error")
	}
	w.zone.lost = nil
	if kept, err := w.edit(name, "TXT", `"his"`); err != nil || !slices.Equal(kept, []string{"v"}) {
		t.Errorf("kept %q %v", kept, err)
	}
	if err := w.Release(t.Context(), "p1", "cert/1"); err != nil {
		t.Fatal(err)
	}
	w.is("only his is left", name+" TXT 600 his")
}

// A zone that is added below another takes the names over one by one, and a record in the old one goes only when the new one stands.
func TestANameMovesIntoANewZone(t *testing.T) {
	const name = "a.shop.example.org"
	a := Want{FQDN: name, Type: "A", Values: []string{"192.0.2.1"}}
	for _, how := range []string{"by the sweep", "by its owner"} {
		t.Run(how, func(t *testing.T) {
			w := newWorld(t)
			w.ensure("app/1", a)
			child := &memory{down: errors.New("connection refused")}
			w.places = append(w.places, Place{Key: "child", Name: "shop.example.org.", Backend: child})
			if how == "by its owner" {
				if got := w.ensure("app/1", a); got != Failed {
					t.Error(got)
				}
			}
			for range 2 {
				w.sweep(time.Hour)
				w.is("the new zone does not answer", name+" A 300 192.0.2.1")
			}
			child.down = nil
			child.set(rrset(name+".", "A", "192.0.2.9"))
			w.sweep(time.Minute)
			w.is("something else stands in the new zone", name+" A 300 192.0.2.1")
			child.set(rrset(name+".", "A"))
			w.sweep(11 * time.Minute)
			w.sweep(time.Minute)
			w.is("moved", []string{}...)
			if got := dump(child.sets); got != name+" A 300 192.0.2.1" || len(w.rows()) != 1 {
				t.Errorf("%s, %d rows", got, len(w.rows()))
			}
		})
	}
	t.Run("the texts of a certificate", func(t *testing.T) {
		w := newWorld(t)
		add := func(v string) {
			t.Helper()
			if it, err := w.AddTXT(t.Context(), "p1", "cert/1", name, v); err != nil || it.State != Ready {
				t.Fatalf("%+v %v", it, err)
			}
		}
		add("first")
		child := &memory{}
		w.places = append(w.places, Place{Key: "child", Name: "shop.example.org.", Backend: child})
		add("second")
		w.sweep(time.Hour)
		if got := dump(child.sets); got != name+" TXT 60 first|second" {
			t.Errorf("the new zone has %s", got)
		}
		w.is("the old zone", []string{}...)
		for _, v := range []string{"first", "second"} {
			if err := w.RemoveTXT(t.Context(), "p1", "cert/1", name, v); err != nil {
				t.Fatal(err)
			}
		}
		if len(child.sets)+len(w.rows()) != 0 {
			t.Errorf("left: %s, %d rows", dump(child.sets), len(w.rows()))
		}
	})
}

// An owner that wants an alias where he had an address, or the other way round, keeps the old one until the new one can stand.
func TestAnotherTypeAtAName(t *testing.T) {
	a := Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}
	alias := Want{FQDN: "www.example.org", Type: "CNAME", Values: []string{"new.example.net"}}
	w := newWorld(t)
	w.ensure("app/1", a)
	w.zone.set(rrset("www.example.org.", "TXT", `"his"`))
	items, err := w.Check(t.Context(), "p1", "app/1", []Want{alias})
	if err != nil || states(items) != Conflict {
		t.Errorf("check: %+v %v", items, err)
	}
	if got := w.ensure("app/1", alias); got != Conflict {
		t.Error(got)
	}
	w.sweep(time.Hour)
	w.is("a text is in the way", "www.example.org A 300 192.0.2.1", "www.example.org TXT 600 his")
	w.zone.set(rrset("www.example.org.", "TXT"))
	w.zone.fail = errors.New("connection refused")
	w.sweep(time.Minute)
	w.is("the server does not take it", "www.example.org A 300 192.0.2.1")
	w.zone.fail = nil
	calls := 0
	w.zone.before = func() { calls++ }
	w.sweep(time.Minute)
	w.is("swapped", "www.example.org CNAME 300 new.example.net.")
	if len(w.rows()) != 1 || calls != 1 {
		t.Errorf("%d rows, %d changes: want one", len(w.rows()), calls)
	}
	calls = 0
	if got := w.ensure("app/1", a); got != Ready || calls != 1 || len(w.rows()) != 1 {
		t.Errorf("back: %s, %d changes, %d rows", got, calls, len(w.rows()))
	}
	w.is("back", "www.example.org A 300 192.0.2.1")
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	w.is("released", []string{}...)
}

// An alias goes only when everything that is wanted at its name instead can be written.
func TestAnAliasStaysForAllOfItsRecords(t *testing.T) {
	w := newWorld(t, rrset("www.example.org.", "TXT", `off:"x"`))
	w.ensure("app/1", Want{FQDN: "www.example.org", Type: "CNAME", Values: []string{"old.example.net"}})
	wants := []Want{{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}, {FQDN: "www.example.org", Type: "TXT", Values: []string{"x"}}}
	if got := w.ensure("app/1", wants...); got != "WAITING CONFLICT" {
		t.Error(got)
	}
	w.sweep(time.Hour)
	w.is("the text is switched off", "www.example.org CNAME 300 old.example.net.", "www.example.org TXT 600 xx")
	w.zone.set(rrset("www.example.org.", "TXT"))
	w.sweep(time.Minute)
	w.is("both can be written", "www.example.org A 300 192.0.2.1", "www.example.org TXT 300 x")
	if len(w.rows()) != 2 {
		t.Errorf("%d rows", len(w.rows()))
	}
}

// What its owner does not want any more is never written, whatever he agreed to before: it was not in the zone, and it stays out.
func TestAnOldRecordIsNeverWritten(t *testing.T) {
	host := func(name string, replace ...string) []Want {
		return []Want{{FQDN: "example.org", Type: "MX", Values: []string{"10 " + name}}, {FQDN: name, Type: "A", Values: []string{"192.0.2.1"}, Replace: replace}}
	}
	down := errors.New("connection refused")
	sweeps := func(w *world) {
		for range 4 {
			w.sweep(11 * time.Minute)
		}
	}
	for _, how := range []string{"no change is taken", "nothing is read"} {
		t.Run("a mail host, "+how, func(t *testing.T) {
			w := newWorld(t, rrset("m1.example.org.", "A", "192.0.2.9"))
			if w.zone.fail = down; how == "nothing is read" {
				w.zone.down = down
			}
			if got := w.ensure("app/1", host("m1.example.org", "192.0.2.9")...); !strings.HasSuffix(got, Failed) {
				t.Fatal(got)
			}
			w.ensure("app/1", host("m2.example.org")...)
			w.zone.fail, w.zone.down = nil, nil
			sweeps(w)
			w.is("the server is back", "example.org MX 300 10 m2.example.org.", "m1.example.org A 600 192.0.2.9", "m2.example.org A 300 192.0.2.1")
			if n := len(w.rows()); n != 2 {
				t.Errorf("%d rows", n)
			}
		})
	}
	t.Run("an alias", func(t *testing.T) {
		w := newWorld(t, rrset("www.example.org.", "A", "192.0.2.9"))
		w.zone.fail = down
		w.ensure("app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, Replace: []string{"192.0.2.9"}})
		if got := w.ensure("app/1", Want{FQDN: "www.example.org", Type: "CNAME", Values: []string{"new.example.net"}}); got != Conflict {
			t.Error(got)
		}
		if a := w.rows()[0]; !a.Old || len(a.Replace) != 0 {
			t.Errorf("what was agreed to for the address is still there: %+v", a)
		}
		w.zone.fail = nil
		sweeps(w)
		w.is("nobody agreed to the alias", "www.example.org A 600 192.0.2.9")
	})
	t.Run("a conflict that ends", func(t *testing.T) {
		w := newWorld(t, rrset("m1.example.org.", "A", "192.0.2.9"), rrset("m2.example.org.", "A", "192.0.2.9"))
		w.ensure("app/1", host("m1.example.org")...)
		w.ensure("app/1", host("m2.example.org")...)
		w.zone.set(rrset("m1.example.org.", "A"))
		sweeps(w)
		w.is("he deleted his record", "m2.example.org A 600 192.0.2.9")
	})
	t.Run("a zone below", func(t *testing.T) {
		w := newWorld(t, rrset("a.shop.example.org.", "A", "192.0.2.9"))
		w.zone.fail = down
		w.ensure("app/1", Want{FQDN: "a.shop.example.org", Type: "A", Values: []string{"192.0.2.1"}, Replace: []string{"192.0.2.9"}})
		w.places = append(w.places, Place{Key: "child", Name: "shop.example.org.", Backend: &memory{down: down}})
		w.sweep(time.Minute)
		w.zone.fail = nil
		sweeps(w)
		w.is("it moved before it was written", "a.shop.example.org A 600 192.0.2.9")
	})
}

// A record that its owner does not want any more and that was never written takes the name from nobody.
func TestAnOldRecordKeepsNobodyFromTheName(t *testing.T) {
	w := newWorld(t, rrset("x.example.org.", "TXT", `"by hand"`))
	a := func(v string) Want { return Want{FQDN: "x.example.org", Type: "A", Values: []string{v}} }
	one, two := w.ensure("app/1", a("192.0.2.1")), w.ensure("app/2", a("192.0.2.2"))
	// Now app/2 wants an alias, which cannot stand beside the text. So its address stays an old record.
	if three := w.ensure("app/2", Want{FQDN: "x.example.org", Type: "CNAME", Values: []string{"host.example.net."}}); one+" "+two+" "+three != "READY CONFLICT CONFLICT" {
		t.Fatal(one, two, three)
	}
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	w.sweep(time.Hour)
	if got := w.ensure("app/3", a("192.0.2.3")); got != Ready {
		t.Errorf("a name that nobody has: %s", got)
	}
}

// What stood at a name comes back whole, also when the owner has more there than the record it was replaced by.
func TestPutBackWhereAnAliasAndAddressesMeet(t *testing.T) {
	const name = "www.example.org"
	a := func(replace ...string) Want {
		return Want{FQDN: name, Type: "A", Values: []string{"192.0.2.1"}, Replace: replace}
	}
	aaaa := func(replace ...string) Want {
		return Want{FQDN: name, Type: "AAAA", Values: []string{"2001:db8::1"}, Replace: replace}
	}
	text := Want{FQDN: name, Type: "TXT", Values: []string{"token"}}
	alias := Want{FQDN: name, Type: "CNAME", Values: []string{"new.example.net"}}
	const his4, his6, hisAlias = name + " A 600 192.0.2.9", name + " AAAA 600 2001:db8::9", name + " CNAME 600 old.example.net."
	addresses := []powerdns.RRSet{rrset(name+".", "A", "192.0.2.9"), rrset(name+".", "AAAA", "2001:db8::9")}
	oldAlias := rrset(name+".", "CNAME", "old.example.net.")
	put := func(w *world, typ string) error {
		w.t.Helper()
		for _, v := range w.list() {
			if v.Type == typ {
				_, err := w.PutBack(w.t.Context(), "p1", v.ID)
				return err
			}
		}
		w.t.Fatalf("no %s record", typ)
		return nil
	}
	back := func(w *world, want ...string) {
		w.t.Helper()
		w.is("put back", want...)
		w.sweep(2 * time.Hour)
		w.is("the sweep leaves it so", want...)
		for _, v := range w.list() {
			if v.State != Conflict || len(v.Replaced) != 0 {
				w.t.Errorf("%s: %s, replaced %+v", v.Title, v.State, v.Replaced)
			}
		}
		if err := w.Release(w.t.Context(), "p1", "app/1"); err != nil {
			w.t.Fatal(err)
		}
		w.is("released", want...)
	}

	t.Run("an alias for two addresses and a text", func(t *testing.T) {
		w := newWorld(t, oldAlias)
		if got := w.ensure("app/1", a("old.example.net."), aaaa("old.example.net."), text); got != "READY READY READY" {
			t.Fatal(got)
		}
		if err := put(w, "AAAA"); err == nil || !strings.Contains(err.Error(), "with the A record") {
			t.Errorf("the other address: %v", err)
		}
		calls := 0
		w.zone.before = func() { calls++ }
		if err := put(w, "A"); err != nil || calls != 1 {
			t.Fatalf("%v, %d changes", err, calls)
		}
		back(w, hisAlias)
	})
	t.Run("one address waits with a consent", func(t *testing.T) {
		w := newWorld(t, oldAlias)
		w.ensure("app/1", a("old.example.net."))
		w.zone.fail = errors.New("connection refused")
		w.ensure("app/1", a(), aaaa("old.example.net."))
		w.zone.fail = nil
		if err := put(w, "A"); err != nil {
			t.Fatal(err)
		}
		back(w, hisAlias)
	})
	t.Run("something of somebody else is in the way", func(t *testing.T) {
		for what, there := range map[string]powerdns.RRSet{"2001:db8::7": rrset(name+".", "AAAA", "2001:db8::7"), "his": rrset(name+".", "TXT", `"his"`)} {
			w := newWorld(t, oldAlias)
			w.ensure("app/1", a("old.example.net."), aaaa())
			w.zone.set(there)
			before := dump(w.zone.sets)
			if err := put(w, "A"); err == nil || !strings.Contains(err.Error(), what) {
				t.Errorf("%s: %v", what, err)
			}
			w.is("nothing is changed", strings.Split(before, "\n")...)
		}
	})
	t.Run("two addresses for an alias, one after the other", func(t *testing.T) {
		w := newWorld(t, addresses...)
		w.ensure("app/1", a("192.0.2.9"), aaaa("2001:db8::9"))
		if got := w.ensure("app/1", alias); got != Ready {
			t.Fatal(got)
		}
		if err := put(w, "CNAME"); err != nil {
			t.Fatal(err)
		}
		back(w, his4, his6)
	})
	t.Run("and then two addresses again", func(t *testing.T) {
		w := newWorld(t, addresses...)
		w.ensure("app/1", a("192.0.2.9"), aaaa("2001:db8::9"))
		w.ensure("app/1", alias)
		if got := w.ensure("app/1", a(), aaaa()); got != "READY READY" {
			t.Fatal(got)
		}
		if err := put(w, "A"); err != nil {
			t.Fatal(err)
		}
		back(w, his4, his6)
	})
	t.Run("the address that replaced the alias is not wanted any more", func(t *testing.T) {
		w := newWorld(t, oldAlias)
		w.ensure("app/1", a("old.example.net."), aaaa())
		if got := w.ensure("app/1", aaaa()); got != Ready {
			t.Fatal(got)
		}
		w.sweep(2 * time.Hour)
		if err := put(w, "AAAA"); err != nil {
			t.Fatal(err)
		}
		back(w, hisAlias)
	})
	t.Run("a text takes the place of the alias that did", func(t *testing.T) {
		w := newWorld(t, oldAlias)
		w.ensure("app/1", Want{FQDN: name, Type: "CNAME", Values: []string{"new.example.net"}, Replace: []string{"old.example.net."}})
		for _, typ := range []Want{text, {FQDN: name, Type: "TXT", Values: []string{"v=spf1 -all"}}} {
			if got := w.ensure("app/1", typ); got != Ready {
				t.Fatal(got)
			}
			w.sweep(2 * time.Hour)
		}
		if err := put(w, "TXT"); err != nil {
			t.Fatal(err)
		}
		back(w, hisAlias)
	})
}

// Two texts of one owner are two rows and one set: an alias takes the place of both at once.
func TestAnAliasForTwoTexts(t *testing.T) {
	w := newWorld(t)
	w.ensure("app/1", Want{FQDN: "sub.example.org", Type: "A", Values: []string{"192.0.2.1"}},
		Want{FQDN: "sub.example.org", Type: "TXT", Values: []string{"token", "v=spf1 ip4:192.0.2.1 ~all"}})
	alias := Want{FQDN: "sub.example.org", Type: "CNAME", Values: []string{"new.example.net"}}
	w.zone.changes = nil
	if got := w.ensure("app/1", alias); got != Ready || len(w.zone.changes) != 3 {
		t.Errorf("%s %q", got, w.zone.changes)
	}
	w.is("swapped", "sub.example.org CNAME 300 new.example.net.")
	if n := len(w.rows()); n != 1 {
		t.Errorf("%d rows", n)
	}
}

// The address of a mail host stays while mail still goes to it.
func TestAnOldMailHostGoesLast(t *testing.T) {
	list := func(host string, replace ...string) []Want {
		return []Want{{FQDN: "example.org", Type: "MX", Values: []string{"10 " + host}, Replace: replace}, {FQDN: host, Type: "A", Values: []string{"192.0.2.1"}}}
	}
	w := newWorld(t, rrset("m2.example.org.", "A", "192.0.2.9"))
	w.ensure("app/1", list("m1.example.org")...)
	if got := w.ensure("app/1", list("m2.example.org")...); got != "WAITING CONFLICT" {
		t.Error(got)
	}
	w.sweep(time.Hour)
	w.is("the new host is not there", "example.org MX 300 10 m1.example.org.", "m1.example.org A 300 192.0.2.1", "m2.example.org A 600 192.0.2.9")
	w.zone.set(rrset("m2.example.org.", "A"))
	w.sweep(11 * time.Minute)
	w.sweep(11 * time.Minute)
	w.sweep(time.Minute)
	w.is("moved", "example.org MX 300 10 m2.example.org.", "m2.example.org A 300 192.0.2.1")
}

// One address of two that an operator took out stays out, and nothing is released or put back over it.
func TestHalfOfARecordTakenOutByHand(t *testing.T) {
	w := newWorld(t, rrset("www.example.org.", "A", "192.0.2.9"))
	w.ensure("app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1", "192.0.2.2"}, Replace: []string{"192.0.2.9"}})
	w.zone.set(rrset("www.example.org.", "A", "192.0.2.1"))
	const half = "www.example.org A 600 192.0.2.1"
	w.sweep(2 * time.Hour)
	w.is("after the sweep", half)
	l := w.list()[0]
	if l.State != Conflict || !slices.Equal(l.Item.Replace, []string{"192.0.2.1"}) {
		t.Errorf("%+v", l)
	}
	if _, err := w.PutBack(t.Context(), "p1", l.ID); err == nil {
		t.Error("put back over it")
	}
	if _, err := w.edit("www.example.org", "A", "192.0.2.1", "192.0.2.2"); err != nil {
		t.Errorf("the customer cannot change it: %v", err)
	}
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	w.is("released", "www.example.org A 600 192.0.2.1|192.0.2.2")
}

// Several owners want a text at one name of a domain that is elsewhere: each hears about his own.
func TestTwoTextsElsewhere(t *testing.T) {
	w := newWorld(t)
	w.places = nil
	w.public["example.org TXT"] = []string{"one"}
	want := map[string]string{"app/1": Ready, "app/2": Waiting, "app/3": Waiting}
	for owner, v := range map[string]string{"app/1": "one", "app/2": "two", "app/3": "three"} {
		if got := w.ensure(owner, Want{FQDN: "example.org", Type: "TXT", Values: []string{v}}); got != want[owner] {
			t.Errorf("%s: %s", owner, got)
		}
	}
	w.sweep(2 * time.Hour)
	for _, n := range w.list() {
		if n.State != want[n.Owner] {
			t.Errorf("after the sweep %s is %s", n.Owner, n.State)
		}
	}
}

// The list says what Ensure said: the line that holds both, not the portal's alone.
func TestTheListSaysWhatIsInTheWay(t *testing.T) {
	w := newWorld(t, inUse...)
	items, err := w.Ensure(t.Context(), "p1", "app/1", mailWants(false))
	if err != nil {
		t.Fatal(err)
	}
	for _, sweeps := range []int{0, 1} {
		if sweeps > 0 {
			w.sweep(time.Hour)
		}
		conflicts := 0
		for _, n := range w.list() {
			i := slices.IndexFunc(items, func(it Item) bool { return it.ID == n.ID })
			if i < 0 || !slices.Equal(n.Item.Values, items[i].Values) || !slices.Equal(n.Item.Replace, items[i].Replace) || n.Message != items[i].Message {
				t.Errorf("%d sweeps: %+v\nwant %+v", sweeps, n.Item, items)
			}
			if len(n.Item.Replace) > 0 {
				conflicts++
			}
		}
		if conflicts != 3 {
			t.Errorf("%d conflicts to agree to, want 3", conflicts)
		}
	}
}

// Long commands in sandboxes hold the lock connections that a replica shares. An edit does not wait for them.
func TestAnEditNeedsNoSharedLockConnection(t *testing.T) {
	w := newWorld(t)
	for i := range 8 {
		free, ok, err := w.Store.DB().TryAdvisoryLock(t.Context(), fmt.Sprintf("sandbox %d", i))
		if err != nil || !ok {
			t.Fatal(err)
		}
		defer free()
	}
	start := time.Now()
	if _, err := w.edit("www.example.org", "A", "192.0.2.1"); err != nil || time.Since(start) > 5*time.Second {
		t.Errorf("after %s: %v", time.Since(start), err)
	}
	// With the engine's own used up the answer comes in time, says so, and nothing is written later.
	w.wait = 300 * time.Millisecond
	here := groupsOf([]string{w.places[0].Key})
	for i := range maxAtOnce {
		w.turns.take(fmt.Sprint("another ", i), here)
	}
	start = time.Now()
	_, err := w.edit("www.example.org", "A", "192.0.2.2")
	var he *httpx.HTTPError
	if !errors.As(err, &he) || he.Status != 409 || he.Error() != busyPortal || time.Since(start) > 5*time.Second {
		t.Errorf("after %s: %v", time.Since(start), err)
	}
	w.is("not written", "www.example.org A 600 192.0.2.1")
	// The same when a connection is what is missing.
	w.turns.give("another 0", here)
	var free []func()
	for i := range 8 {
		f, ok, err := w.locks.TryAdvisoryLock(t.Context(), fmt.Sprintf("own %d", i))
		if err != nil || !ok {
			t.Fatal(err)
		}
		free = append(free, f)
	}
	if _, err = w.edit("www.example.org", "A", "192.0.2.2"); !errors.As(err, &he) || he.Status != 409 || he.Error() != busyPortal {
		t.Errorf("no connection: %v", err)
	}
	for _, f := range free {
		f()
	}
	if _, err = w.edit("www.example.org", "A", "192.0.2.2"); err != nil {
		t.Errorf("free again: %v", err)
	}
}

// While a released record waits for the server, the customer may do with it what he likes.
func TestAnEditWhileAReleaseWaits(t *testing.T) {
	w := newWorld(t, rrset("example.org.", "TXT", `"his"`))
	w.ensure("app/1", Want{FQDN: "example.org", Type: "TXT", Values: []string{"v=spf1 ip4:192.0.2.1 ~all", "token"}},
		Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}, Want{FQDN: "api.example.org", Type: "A", Values: []string{"192.0.2.1"}})
	w.zone.down = errors.New("connection refused")
	if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
		t.Fatal(err)
	}
	w.zone.down = nil
	for _, r := range [][]string{
		{"example.org", "TXT", `"his"`, `"v=spf1 include:news.example ip4:192.0.2.1 -all"`}, {"www.example.org", "A", "192.0.2.7"}, {"api.example.org", "A", "192.0.2.1"},
	} {
		if kept, err := w.edit(r[0], r[1], r[2:]...); err != nil || len(kept) != 0 {
			t.Errorf("%s: kept %q %v", r[0], kept, err)
		}
	}
	w.sweep(time.Hour)
	w.is("released", "example.org TXT 600 his|v=spf1 include:news.example -all", "www.example.org A 600 192.0.2.7", "api.example.org A 600 192.0.2.1")
	if n := len(w.rows()); n != 0 {
		t.Errorf("%d rows are left", n)
	}
}

// An edit that the DNS server clearly refused, or that the portal did, gave the customer nothing: the portal still takes out its own.
func TestARefusedEditChangesNoOwner(t *testing.T) {
	w := newWorld(t)
	a := Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}}
	release := func() {
		t.Helper()
		w.ensure("app/1", a)
		w.zone.down = errors.New("connection refused")
		if err := w.Release(t.Context(), "p1", "app/1"); err != nil {
			t.Fatal(err)
		}
		w.zone.down = nil
	}
	release()
	w.zone.fail = fmt.Errorf("%w: bad content", powerdns.ErrZone)
	if _, err := w.edit("www.example.org", "A", "192.0.2.7"); err == nil {
		t.Fatal("no error")
	}
	w.zone.fail = nil
	w.sweep(time.Hour)
	w.is("refused", []string{}...)
	// The control: without an answer it may be his, and stays.
	release()
	w.zone.delay = true
	if _, err := w.edit("www.example.org", "A", "192.0.2.1"); err == nil {
		t.Fatal("no error")
	}
	w.zone.arrive()
	w.sweep(time.Hour)
	w.is("not known", "www.example.org A 600 192.0.2.1")

	// The portal refuses the second SPF line, and so the value beside it is not his either.
	w = newWorld(t, rrset("example.org.", "TXT", `"v=spf1 mx -all"`))
	w.ensure("app/1", Want{FQDN: "example.org", Type: "TXT", Values: []string{"v=spf1 mx -all"}})
	w.zone.fail = errors.New("no answer")
	if _, err := w.AddTXT(t.Context(), "p1", "cert/1", "example.org", "v"); err == nil {
		t.Fatal("no error")
	}
	w.zone.fail = nil
	if _, err := w.edit("example.org", "TXT", `"v"`, `"v=spf1 -all"`, `"v=spf1 a -all"`); err == nil {
		t.Error("two SPF lines")
	}
	if n := w.rows()[1]; n.Owner != "cert/1" || !n.wrote("v") {
		t.Errorf("%+v", n)
	}
}

// A name that its owner asked for again while its zone was gone is not overwritten by what he wanted before.
func TestAZoneThatGoes(t *testing.T) {
	w := newWorld(t)
	add := func(v string) {
		if _, err := w.AddTXT(t.Context(), "p1", "cert/1", "x.example.org", v); err != nil {
			t.Fatal(err)
		}
	}
	add("first")
	w.places = nil
	add("second")
	w.sweep(2 * time.Hour)
	rows := w.rows()
	if len(rows) != 1 || !slices.Equal(rows[0].Want, []string{"first", "second"}) {
		t.Errorf("%d rows, %+v", len(rows), rows[0])
	}
}

// A project that changes many zones at a time leaves room for the others, and a DNS server that hangs keeps nobody from a zone elsewhere.
func TestNobodyKeepsTheOthersFromTheirZones(t *testing.T) {
	place := func(kind string, n any) Place {
		return Place{Key: fmt.Sprint(kind, "/", n), Name: fmt.Sprint("z", n, ".example.org."), Backend: &memory{}}
	}
	for _, c := range []struct {
		what            string
		projects, zones int
		busy, other     string // the kind of the zones
		inside          int    // how many of them run at a time
		wanted, delete  bool
	}{
		{"one project with ten zones", 1, 10, "cloudflare", "cloudflare", maxAtOnce - 1, true, false},
		{"one project with ten zones here", 1, 10, "powerdns/a", "powerdns/a", maxAtOnce - 1, true, false},
		{"four projects, whose server hangs", 4, 1, "powerdns/a", "cloudflare", maxAtOnce, true, false},
		{"four projects, while Cloudflare hangs", 4, 1, "cloudflare", "powerdns/a", maxAtOnce, true, false},
		{"four projects on the server of the fifth", 4, 1, "powerdns/a", "powerdns/a", maxAtOnce, false, false},
		{"four projects delete a zone, and the server hangs", 4, 1, "powerdns/a", "cloudflare", maxAtOnce, true, true},
		{"four projects disconnect one, and Cloudflare hangs", 4, 1, "cloudflare", "powerdns/a", maxAtOnce, true, true},
	} {
		t.Run(c.what, func(t *testing.T) {
			w := newWorld(t)
			w.wait = 10 * time.Second
			zones := map[string][]Place{"other": {place(c.other, "other")}}
			for p := range c.projects {
				for z := range c.zones {
					id := fmt.Sprint("p", p)
					zones[id] = append(zones[id], place(c.busy, fmt.Sprint(p, "-", z)))
				}
			}
			w.Places = func(_ context.Context, id string) ([]Place, error) { return zones[id], nil }
			started, free := make(chan string, 100), make(chan struct{})
			var wg sync.WaitGroup
			for id, list := range zones {
				if id == "other" {
					continue
				}
				for _, z := range list {
					wg.Go(func() {
						hang := func() error { started <- id; <-free; return nil }
						var err error
						if c.delete {
							err = w.Disconnect(t.Context(), z, id, func(context.Context) error { return hang() }, nil)
						} else {
							_, err = w.Edit(t.Context(), z, id, func(context.Context, Backend, powerdns.Merge) error { return hang() })
						}
						if err != nil {
							t.Errorf("%s: %v", z.Key, err)
						}
					})
				}
			}
			comes(t, started, c.inside)
			time.Sleep(200 * time.Millisecond) // the rest tries on
			if n := len(started); n != 0 {
				t.Errorf("%d more run at the same time", n)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			ran := false
			_, err := w.Edit(ctx, zones["other"][0], "other", func(context.Context, Backend, powerdns.Merge) error { ran = true; return nil })
			if ran != c.wanted || (err == nil) != c.wanted {
				t.Errorf("the other project: ran %t, %v", ran, err)
			}
			close(free)
			wg.Wait()
			if len(w.turns.n) != 0 {
				t.Errorf("turns are left: %v", w.turns.n)
			}
		})
	}

	// Work in both groups gets its turn in both, or in none.
	var all turns
	both := groupsOf([]string{"powerdns/a/z.", "cloudflare/z1", elsewhere + "p1"})
	if !slices.Equal(both, []string{InPowerDNS, InInternet, inBoth}) {
		t.Fatalf("groups: %q", both)
	}
	for i := range maxAtOnce {
		all.take(fmt.Sprint(i), both[1:2])
	}
	if all.take("p1", both) || len(all.n) != maxAtOnce {
		t.Errorf("half a turn was taken: %v", all.n)
	}
}

// comes waits for n signs, and not for ever.
func comes[T any](t *testing.T, signs <-chan T, n int) {
	t.Helper()
	for i := range n {
		select {
		case <-signs:
		case <-time.After(readLimit / 2):
			t.Errorf("%d came, want %d", i, n)
			return
		}
	}
}

// stuck is a zone whose server hangs until it is freed. reads says when somebody waits for it.
type stuck struct {
	*memory
	reads chan string
	free  chan struct{}
}

func (s stuck) Records(ctx context.Context) ([]powerdns.RRSet, error) {
	s.reads <- "read"
	select {
	case <-s.free:
	case <-ctx.Done():
	}
	return s.memory.Records(ctx)
}

// Work that calls servers of both groups leaves room in each: a server that hangs keeps nobody from the other group by it. A proof calls one
// server alone and locks the zone of its name alone, whatever other zones its certificate has names in: these may be other projects' too.
func TestWorkInBothGroupsLeavesRoom(t *testing.T) {
	const here, there = "_acme-challenge.example.org", "_acme-challenge.example.com"
	for _, c := range []struct{ work, hangs, other string }{
		{"lists", "powerdns/a/", "cloudflare/"},
		{"proofs go in", "powerdns/a/", "cloudflare/"},
		{"proofs go in", "cloudflare/", "powerdns/a/"},
		{"proofs go out", "powerdns/a/", "cloudflare/"},
		{"proofs go out", "cloudflare/", "powerdns/a/"},
	} {
		t.Run(c.work+", and "+c.hangs+" hangs", func(t *testing.T) {
			w := newWorld(t)
			w.wait = time.Second
			hangs := stuck{&memory{}, make(chan string, 100), make(chan struct{})}
			var server Backend = hangs.memory // it answers at first
			w.Places = func(_ context.Context, id string) ([]Place, error) {
				return []Place{{Key: c.hangs + id, Name: "example.org.", Backend: server}, {Key: c.other + id, Name: "example.com.", Backend: &memory{}}}, nil
			}
			add := func(id, name string) {
				t.Helper()
				if _, err := w.AddTXT(t.Context(), id, "cert/1", name, "v"); err != nil {
					t.Fatal(err)
				}
			}
			proofs := c.work != "lists"
			for p := range maxAtOnce {
				if proofs { // each has a value on the other side already
					add(fmt.Sprint("p", p), there)
				}
				if c.work == "proofs go out" {
					add(fmt.Sprint("p", p), here)
				}
			}
			server = hangs
			var wg sync.WaitGroup
			for p := range maxAtOnce {
				wg.Go(func() {
					id := fmt.Sprint("p", p)
					switch c.work {
					case "proofs go in":
						_, _ = w.AddTXT(t.Context(), id, "cert/1", here, "v")
					case "proofs go out":
						_ = w.RemoveTXT(t.Context(), id, "cert/1", here, "v")
					default:
						_, _ = w.Ensure(t.Context(), id, "app/1", []Want{{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}},
							{FQDN: "www.example.com", Type: "A", Values: []string{"192.0.2.1"}}})
					}
				})
			}
			inside := maxAtOnce - 1
			if proofs {
				inside = maxAtOnce
			}
			comes(t, hangs.reads, inside)
			free, _ := w.Places(t.Context(), "other") // a place is free in each
			if proofs {
				his, _ := w.Places(t.Context(), "p0")
				free = []Place{free[1], his[1]}
			}
			for _, z := range free {
				id := z.Key[strings.LastIndex(z.Key, "/")+1:]
				if _, err := w.Edit(t.Context(), z, id, func(context.Context, Backend, powerdns.Merge) error { return nil }); err != nil {
					t.Errorf("an edit of %s: %v", z.Key, err)
				}
			}
			close(hangs.free)
			wg.Wait()
			if len(w.turns.n) != 0 {
				t.Errorf("turns are left: %v", w.turns.n)
			}
		})
	}
	// One project with much of it leaves a turn to the next one, here too.
	var all turns
	both := groupsOf([]string{"powerdns/a", "cloudflare/z"})
	for all.take("p1", both) {
	}
	if !all.take("p2", both) || all.take("p3", both) || !all.take("p3", both[:1]) || !all.take("p3", both[1:2]) {
		t.Errorf("%v", all.n)
	}
}

// Each group of zones has a sweep of its own, which neither the number of due names in the other nor a server that hangs there holds up.
func TestASweepPassesAServerThatHangs(t *testing.T) {
	w := newWorld(t)
	good := &memory{}
	hangs := stuck{&memory{}, make(chan string, 100), make(chan struct{})}
	zones := map[string][]Place{
		"p1": {{Key: "powerdns/a/example.org.", Name: "example.org.", Backend: hangs}},
		"p2": {{Key: "cloudflare/z2", Name: "example.com.", Backend: byValue{good}}},
		"p3": {{Key: "powerdns/a/example.net.", Name: "example.net.", Backend: hangs}},
	}
	w.Places = func(_ context.Context, id string) ([]Place, error) { return zones[id], nil }
	due := func(project, zone, name string, looked *time.Time) {
		t.Helper()
		n := &Name{ProjectID: project, Zone: zone, Owner: "app/" + name, FQDN: name, Type: "A", Want: []string{"192.0.2.1"}, TTL: 60, State: Waiting, CheckedAt: looked}
		n.ID = n.key(project + "/" + n.Owner)
		if _, err := w.Store.InsertOne(t.Context(), n); err != nil {
			t.Fatal(err)
		}
	}
	pass := func(what, name string) { // a run of the sweep at Cloudflare
		t.Helper()
		start := time.Now()
		w.Sweep(t.Context(), InInternet)
		if sets, _ := good.Records(t.Context()); time.Since(start) > readLimit/2 || !slices.ContainsFunc(sets, func(s powerdns.RRSet) bool { return s.Name == name+"." }) {
			t.Errorf("%s: after %s the zone has %q", what, time.Since(start), dump(sets))
		}
	}
	long, short := time.Now().Add(-3*time.Hour), time.Now().Add(-2*time.Hour)
	for i := range sweepRows + 10 { // more than one run takes, and due for longer than the others
		due("p1", zones["p1"][0].Key, fmt.Sprintf("n%d.example.org", i), &long)
	}
	due("p2", "cloudflare/z2", "www.example.com", &short)
	done := make(chan struct{})
	go func() { defer close(done); w.Sweep(t.Context(), InPowerDNS) }()
	comes(t, hangs.reads, 1)
	pass("beside a full run that hangs", "www.example.com")

	// Names that become due meanwhile, one of them in a zone that the project got on the server that hangs.
	due("p3", elsewhere+"p3", "www.example.net", nil)
	due("p2", "cloudflare/z2", "new.example.com", nil)
	pass("in the next minute", "new.example.com")
	if rows, _ := w.rowsOf(t.Context(), "p3", "app/www.example.net"); len(rows) != 1 || rows[0].Zone != "powerdns/a/example.net." || rows[0].CheckedAt != nil {
		t.Errorf("the name that moved is not left to the other sweep: %+v", rows)
	}
	select {
	case <-done:
		t.Error("the server does not hang")
	default:
	}
	close(hangs.free)
	<-done
	w.Sweep(t.Context(), InPowerDNS)
	w.Sweep(t.Context(), InPowerDNS)
	if sets, _ := hangs.memory.Records(t.Context()); len(sets) != sweepRows+11 {
		t.Errorf("%d names stand", len(sets))
	}
}
