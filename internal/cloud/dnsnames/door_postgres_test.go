package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	hers   = "_acme-challenge.shop.example.com" // of a domain served elsewhere
	server = "shop-3f9a1c.hcm.apps.example.net" // an automatic name
)

// siteWorld is a site that gives out names below apps.example.net, in its domain example.net. Project p1 has the zone example.org here, and
// p2 has none. The server s1 is p1's, and s2 is p2's.
type siteWorld struct {
	*world
	site    *memory
	holders map[string]string
}

func newSiteWorld(t *testing.T, sets ...powerdns.RRSet) *siteWorld {
	w := &siteWorld{world: newWorld(t, sets...), site: &memory{}, holders: map[string]string{"server/s1": "p1", "server/s2": "p2"}}
	w.wire(w.Engine)
	for owner, name := range map[string]string{"server/s1": server, "server/s2": "web-a1b2c3.hcm.apps.example.net"} {
		if got := states(w.as(Site, owner, Want{FQDN: name, Type: "A", Values: []string{"192.0.2.5"}, TTL: 60})); got != Ready {
			t.Fatal(got)
		}
	}
	return w
}

func (w *siteWorld) wire(e *Engine) {
	e.Places = func(_ context.Context, project string) ([]Place, error) {
		switch project {
		case Site:
			return []Place{{Key: "site", Name: "example.net.", Backend: w.site, Ending: "apps.example.net"}}, nil
		case "p1":
			return w.places, nil
		}
		return nil, nil
	}
	e.Holder = func(_ context.Context, owner string) (string, error) { return w.holders[owner], nil }
}

func (w *siteWorld) door(project, name string, look Look) Door {
	w.t.Helper()
	doors, err := w.Doors(w.t.Context(), project, []string{name}, look)
	if err != nil {
		w.t.Fatal(err)
	}
	return doors[name]
}

// texts are the TXT values in the site's zone.
func (w *siteWorld) texts() (out []string) {
	sets, _ := w.site.Records(w.t.Context())
	for _, s := range sets {
		if s.Type == "TXT" {
			out = append(out, fmt.Sprintf("%s %d %s", s.Name, s.TTL, strings.Join(values(s), "|")))
		}
	}
	slices.Sort(out)
	return out
}

func TestWhichDoorIsOpen(t *testing.T) {
	w := newSiteWorld(t)
	target := w.door("p1", hers, AtRows).Target
	if !strings.HasSuffix(target, ".acme.apps.example.net") || len(target) != 32+len(".acme.apps.example.net") {
		t.Fatalf("the target of a CNAME record: %q", target)
	}
	// The label is the same at every call and for one project and name alone.
	labels := map[string]string{}
	for _, project := range []string{"p1", "p2", Site} {
		for _, name := range []string{hers, "_acme-challenge.example.com", "_acme-challenge.www.shop.example.com"} {
			got := w.door(project, name, AtRows).Target
			if was, twice := labels[got]; twice || got != w.door(project, name, AtRows).Target {
				t.Errorf("%s for %s has the target of %q", name, project, was)
			}
			labels[got] = project + " " + name
		}
	}

	for _, c := range []struct {
		what, project, name string
		cname               []string // at the name in the public DNS
		want                string   // Way, As, At, Leads
	}{
		{"a zone of the project", "p1", "_acme-challenge.www.example.org", nil, "zone p1 _acme-challenge.www.example.org "},
		{"a zone of another project", "p2", "_acme-challenge.www.example.org", nil, "   "},
		{"a domain nobody has here", "p2", "_acme-challenge.www.example.com", nil, "   "},
		{"a CNAME record to the project's label", "p1", hers, []string{target}, "cname site " + target + " "},
		{"the same record, another project", "p2", hers, []string{target}, "   " + target},
		{"the label of another name of the project", "p1", hers, []string{w.door("p1", "_acme-challenge.example.com", AtRows).Target}, "   " + w.door("p1", "_acme-challenge.example.com", AtRows).Target},
		{"the label of another project for the name", "p1", hers, []string{w.door("p2", hers, AtRows).Target}, "   " + w.door("p2", hers, AtRows).Target},
		{"below the label", "p1", hers, []string{"x." + target}, "   x." + target},
		{"a CNAME record to somewhere", "p1", hers, []string{"proofs.example.com"}, "   proofs.example.com"},
		{"a CNAME record goes before the zone", "p1", "_acme-challenge.example.org", []string{w.door("p1", "_acme-challenge.example.org", AtRows).Target}, "cname site " + w.door("p1", "_acme-challenge.example.org", AtRows).Target + " "},
		{"a wildcard further up is in nobody's way", "p1", "_acme-challenge.shop.example.org", []string{"web.example.com"}, "zone p1 _acme-challenge.shop.example.org web.example.com"},
		{"the name of a server of the project", "p1", challenge + server, nil, "name site " + challenge + server + " "},
		{"the name of a server of another project", "p1", challenge + "web-a1b2c3.hcm.apps.example.net", nil, "   "},
		{"a name nobody has", "p1", challenge + "nobody-000000.hcm.apps.example.net", nil, "   "},
		{"a name below one's own", "p1", challenge + "x." + server, nil, "   "},
		{"all names of a region", "p1", challenge + "hcm.apps.example.net", nil, "   "},
		{"the ending itself", "p1", challenge + "apps.example.net", nil, "   "},
		{"a CNAME record opens no name of the site", "p2", challenge + server, []string{w.door("p2", challenge+server, AtRows).Target}, "   "},
		{"the site's own name", Site, challenge + "s3.hcm.apps.example.net", nil, "zone site " + challenge + "s3.hcm.apps.example.net "},
	} {
		for _, to := range c.cname {
			w.public[c.name+" CNAME"] = []string{to + "."}
		}
		d := w.door(c.project, c.name, AtZones)
		if got := strings.Join([]string{d.Way, d.As, d.At, d.Leads}, " "); got != c.want || d.Problem != "" {
			t.Errorf("%s: %q %q, want %q", c.what, got, d.Problem, c.want)
		}
		delete(w.public, c.name+" CNAME")
	}
	if a, b := w.door("p1", challenge+"web-a1b2c3.hcm.apps.example.net", AtZones), w.door("p1", challenge+"nobody-000000.hcm.apps.example.net", AtZones); a != b || a.Ending != "apps.example.net" {
		t.Errorf("a name of another project %+v is told from one nobody has %+v", a, b)
	}
	if len(w.zone.changes)+len(w.texts()) != 0 || len(w.rows()) != 2 {
		t.Errorf("looking wrote something: %v, %v, %d rows", w.zone.changes, w.texts(), len(w.rows()))
	}

	// One resolver still remembers another target: not followed. (The control: both say the same.)
	other := dnsServer(t, map[string][]string{hers + " CNAME": {"proofs.example.com."}}, nil)
	w.public[hers+" CNAME"] = []string{target + "."}
	resolvers := []string{w.resolver, other}
	w.Resolvers = func(context.Context, string) ([]string, error) { return resolvers, nil }
	for range 20 { // whichever answers first
		if d := w.door("p1", hers, AtPublic); d.Way != "" || d.Leads != "proofs.example.com" {
			t.Fatalf("the resolvers do not agree: %+v", d)
		}
	}
	resolvers[1] = "127.0.0.1:1" // answers nothing
	if d := w.door("p1", hers, AtPublic); d.Way != ByAlias || !d.Looked {
		t.Errorf("one resolver is down: %+v", d)
	}
	resolvers[0] = "127.0.0.1:1"
	if d := w.door("p1", hers, AtPublic); d.Way != "" || d.Looked {
		t.Errorf("no resolver answers: %+v", d)
	}
}

// A name is the project's as long as its server is: not when it only asked for it, not for a server that went or moved, and not for a name
// that is being given up.
func TestANameThatIsNotTheProjectsAnyMore(t *testing.T) {
	w := newSiteWorld(t)
	name := challenge + server
	way := func(project string) string { w.t.Helper(); return w.door(project, name, AtRows).Way }
	if way("p1") != ByName || way("p2") != "" {
		t.Fatalf("%q %q", way("p1"), way("p2"))
	}
	// The project's own record at the name, in a zone it shares with the site, is none that the site gave.
	w.places = append(w.places, Place{Key: "site", Name: "example.net.", Backend: w.site, Reserved: []string{"apps.example.net"}})
	ask := Want{FQDN: "mine-000000.hcm.apps.example.net", Type: "A", Values: []string{"192.0.2.6"}}
	w.holders["server/s3"] = "p1"
	if got := states(w.as("p1", "server/s3", ask)); got != Conflict || w.door("p1", challenge+ask.FQDN, AtRows).Way != "" {
		t.Errorf("a project gave itself a name: %s %+v", got, w.door("p1", challenge+ask.FQDN, AtRows))
	}
	w.holders["server/s1"] = "p2"
	if way("p1") != "" || way("p2") != ByName {
		t.Errorf("a server that moved: %q %q", way("p1"), way("p2"))
	}
	w.holders["server/s1"] = "p1"
	w.site.fail = errors.New("no answer")
	if err := w.Release(t.Context(), Site, "server/s1"); err != nil {
		t.Fatal(err)
	}
	if w.site.fail = nil; way("p1") != "" {
		t.Error("a name that is being given up")
	}
}

// Every door writes the value where the authority finds it, beside what stands there, and takes it out again: also when another door is
// open by then, or none.
func TestAProofGoesInAndOut(t *testing.T) {
	his := rrset("_acme-challenge.example.org.", "TXT", `"his"`)
	for _, c := range []struct {
		what, name string
		close      func(w *siteWorld)
		find       func(w *siteWorld) []string
	}{
		{"zone", "_acme-challenge.example.org", func(w *siteWorld) {
			w.public["_acme-challenge.example.org CNAME"] = []string{w.door("p1", "_acme-challenge.example.org", AtRows).Target + "."}
		},
			func(w *siteWorld) []string { return strings.Split(dump(w.zone.sets), "\n") }},
		{"cname", hers, func(w *siteWorld) { delete(w.public, hers+" CNAME") }, (*siteWorld).texts},
		{"name", challenge + server, func(w *siteWorld) { delete(w.holders, "server/s1") }, (*siteWorld).texts},
	} {
		t.Run(c.what, func(t *testing.T) {
			w := newSiteWorld(t, his)
			ctx := t.Context()
			w.public[hers+" CNAME"] = []string{w.door("p1", hers, AtRows).Target + "."}
			before := c.find(w)
			d := w.door("p1", c.name, AtPublic)
			if d.Way != c.what {
				t.Fatalf("%+v", d)
			}
			// The two values of a name and the wildcard below it, and another certificate for the same name.
			for _, v := range [][2]string{{"cert/1", "one"}, {"cert/1", "two"}, {"cert/2", "three"}, {"cert/1", "one"}} {
				if err := w.Prove(ctx, "p1", d, v[0], v[1]); err != nil {
					t.Fatal(err)
				}
			}
			if got := strings.Join(c.find(w), "\n"); !strings.Contains(got, "one") || !strings.Contains(got, "two") || !strings.Contains(got, "three") || !strings.Contains(got, d.At+".") && !strings.Contains(got, d.At+" ") {
				t.Fatalf("written: %s", got)
			}
			c.close(w)
			for _, v := range [][2]string{{"cert/1", "one"}, {"cert/1", "two"}, {"cert/2", "three"}} {
				for range 2 { // an order asks more than once
					if err := w.Unprove(ctx, "p1", v[0], c.name, v[1]); err != nil {
						t.Errorf("%s: %v", v[1], err)
					}
				}
			}
			if got := c.find(w); !slices.Equal(got, before) {
				t.Errorf("left: %q, want %q", got, before)
			}
			if n := len(w.rows()); n != 2 {
				t.Errorf("%d rows are left", n)
			}
		})
	}
	t.Run("none", func(t *testing.T) {
		w := newSiteWorld(t)
		if err := w.Prove(t.Context(), "p2", w.door("p2", hers, AtPublic), "cert/1", "v"); err == nil || len(w.rows()) != 2 {
			t.Errorf("written without a door: %v, %d rows", err, len(w.rows()))
		}
	})
}

// What stands in the way is said before the order, in the words of the zone.
func TestADoorThatOpensOnNothing(t *testing.T) {
	name := "_acme-challenge.sub.example.org"
	w := newSiteWorld(t, rrset("sub.example.org.", "NS", "ns.example.com."), rrset("_acme-challenge.example.org.", "CNAME", "x.example.com."))
	if d := w.door("p1", name, AtZones); d.Way != ByZone || !strings.Contains(d.Problem, "handed on to other name servers") {
		t.Errorf("a part that is served elsewhere: %+v", d)
	}
	if d := w.door("p1", "_acme-challenge.example.org", AtZones); !strings.Contains(d.Problem, "CNAME record stands alone") {
		t.Errorf("behind an alias: %+v", d)
	}
	if d := w.door("p1", name, AtPublic); d.Problem != "" {
		t.Errorf("nobody asked for a look into the zone: %+v", d)
	}
	w.zone.down = errors.New("connection refused")
	if d := w.door("p1", "_acme-challenge.www.example.org", AtZones); d.Problem != downMessage {
		t.Errorf("a server that is down: %+v", d)
	}
	w.places[0].Err = ErrToken
	if d := w.door("p1", "_acme-challenge.www.example.org", AtRows); d.Problem != ErrToken.Error() {
		t.Errorf("a token that does not work: %+v", d)
	}
}

// The site's zone does not take a value back now. That is the site's to mend, so the order is done with it, and the sweep goes on.
func TestAProofTheSiteCannotTakeOutYet(t *testing.T) {
	w := newSiteWorld(t)
	if err := w.Prove(t.Context(), "p1", w.door("p1", challenge+server, AtRows), "cert/1", "v"); err != nil {
		t.Fatal(err)
	}
	w.site.down = errors.New("connection refused")
	if err := w.Unprove(t.Context(), "p1", "cert/1", challenge+server, "v"); err != nil {
		t.Error(err)
	}
	w.site.down = nil
	w.sweep(time.Minute)
	if got := w.texts(); len(got) != 0 {
		t.Errorf("left: %q", got)
	}
	// The control: a zone of the project is named to it, so there it is an error.
	if err := w.Prove(t.Context(), "p1", w.door("p1", "_acme-challenge.example.org", AtRows), "cert/1", "v"); err != nil {
		t.Fatal(err)
	}
	w.zone.down = errors.New("connection refused")
	if err := w.Unprove(t.Context(), "p1", "cert/1", "_acme-challenge.example.org", "v"); err == nil || errors.Is(err, ErrStillWanted) {
		t.Error("not taken out of the project's zone, and no error")
	}
}

// The zone of the site is everybody's: a proof waits for the work of others in it longer than an edit does.
func TestAProofWaitsForABusyZone(t *testing.T) {
	w := newSiteWorld(t)
	w.wait = 200 * time.Millisecond
	free := w.held(zoneLock("site"))
	d := w.door("p1", challenge+server, AtRows)
	if _, err := w.AddTXT(t.Context(), d.As, "cert/1", d.At, "v"); !says(err, busyZone) {
		t.Fatalf("the zone is not busy: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := w.Prove(ctx, "p1", d, "cert/1", "v"); err == nil {
		t.Fatal("written while somebody else had the zone")
	}
	time.AfterFunc(700*time.Millisecond, free)
	if err := w.Prove(t.Context(), "p1", d, "cert/1", "v"); err != nil || len(w.texts()) != 1 {
		t.Errorf("%v, %q", err, w.texts())
	}
}

// victim is a process that dies at its nth step, a statement of its database or a call to a zone: from then on it does nothing, and its
// connections and locks are gone. A change that it was about to send may still arrive.
type victim struct {
	mu   sync.Mutex
	n    int
	last string // what it died at
	dead chan struct{}
	end  chan struct{}
	late []func()
}

func (v *victim) step(what string) (alive bool) {
	v.mu.Lock()
	v.n--
	died := v.n == 0
	if died {
		v.last = what
		close(v.dead)
	}
	alive = v.n > 0
	v.mu.Unlock()
	if !alive {
		<-v.end
	}
	return alive
}

func (v *victim) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	v.step(d.SQL)
	return ctx
}
func (v *victim) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// watched is a zone as the victim reaches it.
type watched struct {
	*memory
	v *victim
}

var errDead = errors.New("the process is dead")

func (z watched) Records(ctx context.Context) ([]powerdns.RRSet, error) {
	if !z.v.step("read") {
		return nil, errDead
	}
	return z.memory.Records(ctx)
}

func (z watched) Change(ctx context.Context, live []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	z.v.mu.Lock()
	if z.v.n == 1 { // sent, and the process dies before anything comes of it
		body := powerdns.Apply(live, changes) // the whole set, as it was sent
		z.v.late = append(z.v.late, func() { z.memory.set(body...) })
	}
	z.v.mu.Unlock()
	if !z.v.step("write") {
		return nil, errDead
	}
	live, err := z.memory.Change(ctx, live, changes)
	if !z.v.step("written") {
		return nil, errDead
	}
	return live, err
}

// process is the engine of a process that dies at step n.
func (w *siteWorld) process(n int) (*Engine, *victim, func()) {
	w.t.Helper()
	v := &victim{n: 1 << 30, dead: make(chan struct{}), end: make(chan struct{})}
	cfg := w.Store.DB().Pool.Config()
	name := fmt.Sprintf("victim-%p", v)
	cfg.ConnConfig.RuntimeParams["application_name"], cfg.ConnConfig.Tracer = name, v
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
		select {
		case <-v.dead:
			return errDead
		default:
			return nil
		}
	}
	pool, err := pgxpool.NewWithConfig(w.t.Context(), cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	e := NewEngine((&pgdoc.DB{Pool: pool}).C("dns_name"), nil, w.Resolvers)
	w.wire(e)
	places := e.Places
	e.Places = func(ctx context.Context, project string) ([]Place, error) {
		list, err := places(ctx, project)
		list = slices.Clone(list)
		for i := range list {
			list[i].Backend = watched{list[i].Backend.(*memory), v}
		}
		return list, err
	}
	if _, err := e.Store.Exists(w.t.Context(), pgdoc.M{"_id": "x"}); err != nil { // it is up
		w.t.Fatal(err)
	}
	v.n = n
	return e, v, func() {
		if _, err := w.Store.DB().Pool.Exec(context.Background(), "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name=$1", name); err != nil {
			w.t.Error(err)
		}
	}
}

// The process is killed at each step of writing a value, and at each of taking it out, one after the other. What it was about to send may
// arrive while the next process looks, or after that. The next process takes the value out as the order asks it to: at once, and once more
// when nothing can arrive any more. Nothing but the customer's own value is left.
func TestKilledAtEveryStepOfAProof(t *testing.T) {
	name := "_acme-challenge.example.org"
	w := newSiteWorld(t, rrset(name+".", "TXT", `"his"`))
	ctx := t.Context()
	for _, c := range []struct {
		what, name string
		out        bool
	}{{"in", name, false}, {"out", name, true}, {"in", challenge + server, false}} {
		steps, wrote := 0, 0
		for done := false; !done; {
			steps++
			value := fmt.Sprintf("%s-%d", c.what, steps)
			if c.out {
				if err := w.Prove(ctx, "p1", w.door("p1", c.name, AtRows), "cert/1", value); err != nil {
					t.Fatal(err)
				}
			}
			e, v, kill := w.process(steps)
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				if c.out {
					_ = e.Unprove(ctx, "p1", "cert/1", c.name, value)
				} else if doors, err := e.Doors(ctx, "p1", []string{c.name}, AtRows); err == nil {
					_ = e.Prove(ctx, "p1", doors[c.name], "cert/1", value)
				}
			}()
			select {
			case <-ended:
				done = true
			case <-v.dead:
				kill()
			}
			if v.last == "written" {
				wrote++
			}
			at := fmt.Sprintf("%s %s, step %d (%.40s)", c.what, c.name, steps, v.last)
			// While something may arrive, a value that stands there stays: the answer is an error, and the order asks again.
			if err := w.Unprove(ctx, "p1", "cert/1", c.name, value); err != nil && (len(v.late) == 0 || !strings.Contains(err.Error(), "may still arrive")) {
				t.Fatalf("%s: %v", at, err)
			}
			for _, arrive := range v.late {
				arrive()
			}
			if err := w.Unprove(ctx, "p1", "cert/1", c.name, value); err != nil {
				t.Fatalf("%s: once more: %v", at, err)
			}
			if got, texts := dump(w.zone.sets), w.texts(); got != name+" TXT 600 his" || len(texts) != 0 {
				t.Fatalf("%s: left\n%s\n%q", at, got, texts)
			}
			close(v.end)
			<-ended
			if got, texts := dump(w.zone.sets), w.texts(); got != name+" TXT 600 his" || len(texts) != 0 {
				t.Fatalf("%s: the dead process wrote\n%s\n%q", at, got, texts)
			}
		}
		if steps < 10 || wrote != 1 {
			t.Errorf("%s: only %d steps, %d times right after the write", c.what, steps, wrote)
		}
	}
	w.sweep(time.Hour)
	if _, err := w.Store.SetFields(ctx, pgdoc.M{}, pgdoc.M{"sentAt": time.Now().Add(-time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	w.sweep(time.Hour)
	if n := len(w.rows()); n != 2 {
		t.Errorf("%d rows are left", n)
	}
}

// after moves the clock of every row on by d, for what counts from a write.
func (w *world) after(d time.Duration) {
	w.t.Helper()
	for _, n := range w.rows() {
		if n.SentAt != nil {
			if _, err := w.Store.SetByID(w.t.Context(), n.ID, pgdoc.M{"sentAt": n.SentAt.Add(-d)}, nil); err != nil {
				w.t.Fatal(err)
			}
		}
	}
	w.sweep(d)
}

// A value whose write had no answer, and that nobody wants any more, is looked for until it can arrive no more: beside another value of the
// same owner too, and on a server that takes whole sets as on one that takes single values.
func TestAWriteThatArrivesLate(t *testing.T) {
	const name = "_acme-challenge.example.org"
	for _, whole := range []bool{true, false} {
		for _, beside := range []bool{false, true} {
			w := newWorld(t)
			if !whole {
				w.places[0].Backend = byValue{w.zone}
			}
			if beside {
				if _, err := w.AddTXT(t.Context(), "p1", "cert/1", name, "other"); err != nil {
					t.Fatal(err)
				}
			}
			before := dump(w.zone.sets)
			w.zone.delay = true
			if _, err := w.AddTXT(t.Context(), "p1", "cert/1", name, "v"); err == nil {
				t.Fatal("no error")
			}
			w.zone.delay = false
			if err := w.RemoveTXT(t.Context(), "p1", "cert/1", name, "v"); err != nil {
				t.Fatal(err)
			}
			if l := w.list(); len(l) != 0 && !beside {
				t.Errorf("a record nobody wants is a to-do: %+v", l)
			}
			if w.zone.arrive(); dump(w.zone.sets) == before {
				t.Fatal("it does not arrive")
			}
			if beside && !whole {
				if err := w.RemoveTXT(t.Context(), "p1", "cert/1", name, "v"); err != nil {
					t.Fatal(err)
				}
			} else {
				w.sweep(time.Minute) // nobody asks again
			}
			if got := dump(w.zone.sets); got != before {
				t.Errorf("whole sets %v, beside another %v: left %s", whole, beside, got)
			}
			if w.after(arrives); !beside && len(w.rows()) != 0 {
				t.Errorf("whole sets %v: %d rows are left", whole, len(w.rows()))
			}
		}
	}
}

// A server that takes whole sets gets a set of the portal late, after the portal gave it up. Nothing that was answered with yes is taken
// back by it, and no proof is back for good.
func TestAWholeSetThatArrivesLate(t *testing.T) {
	const name = "_acme-challenge.example.org"
	his := rrset(name+".", "TXT", `"his"`)
	add := func(w *world, value string) error {
		_, err := w.AddTXT(t.Context(), "p1", "cert/1", name, value)
		return err
	}
	remove := func(w *world, value string) error { return w.RemoveTXT(t.Context(), "p1", "cert/1", name, value) }
	for _, arrived := range []string{"late", "never"} {
		t.Run("an edit, "+arrived, func(t *testing.T) {
			w := newWorld(t, his)
			w.zone.delay = true
			if add(w, "v") == nil {
				t.Fatal("no error")
			}
			w.zone.delay = false
			if err := remove(w, "v"); err != nil {
				t.Fatal(err)
			}
			if _, err := w.edit(name, "TXT", `"new"`); err == nil || !strings.Contains(err.Error(), "may still arrive") {
				t.Fatalf("an edit that the late write takes back is answered with: %v", err)
			}
			if _, err := w.edit("www.example.org", "TXT", `"x"`); err != nil {
				t.Errorf("another name waits too: %v", err)
			}
			if arrived == "late" {
				w.zone.arrive()
				w.sweep(time.Minute)
			} else {
				w.after(arrives)
			}
			if _, err := w.edit(name, "TXT", `"new"`); err != nil {
				t.Fatal(err)
			}
			w.after(arrives)
			w.is("the edit stays", name+" TXT 600 new", "www.example.org TXT 600 x")
			if n := len(w.rows()); n != 0 {
				t.Errorf("%d rows are left", n)
			}
		})
	}
	t.Run("the domain and the wildcard below it", func(t *testing.T) {
		w := newWorld(t, his)
		if err := add(w, "one"); err != nil {
			t.Fatal(err)
		}
		w.zone.delay = true
		if add(w, "two") == nil {
			t.Fatal("no error")
		}
		w.zone.delay = false
		if remove(w, "one") == nil {
			t.Error("one still stands there, and that is no error")
		}
		_ = remove(w, "two")
		w.zone.arrive()
		w.sweep(time.Minute)
		w.after(arrives)
		w.is("both proofs", name+" TXT 600 his")
		if n := len(w.rows()); n != 0 {
			t.Errorf("%d rows are left", n)
		}
	})
	t.Run("a removal", func(t *testing.T) {
		w := newWorld(t, his)
		for _, v := range []string{"one", "two"} {
			if err := add(w, v); err != nil {
				t.Fatal(err)
			}
		}
		w.zone.delay = true
		if remove(w, "one") == nil { // it sends "his" and "two"
			t.Error("no answer, and no error")
		}
		w.zone.delay = false
		if remove(w, "two") == nil {
			t.Error("two still stands there, and that is no error")
		}
		w.zone.arrive()
		w.sweep(time.Minute)
		w.is("both proofs", name+" TXT 600 his")
	})
	t.Run("the customer's own edit, with a proof in it", func(t *testing.T) {
		w := newWorld(t, his)
		if err := add(w, "one"); err != nil {
			t.Fatal(err)
		}
		w.zone.delay = true
		if _, err := w.edit(name, "TXT", `"new"`); err == nil { // the portal keeps "one" in what is sent
			t.Fatal("no error")
		}
		w.zone.delay = false
		_ = remove(w, "one")
		w.zone.arrive()
		w.sweep(time.Minute)
		w.is("the proof", name+" TXT 600 new")
		if n := len(w.rows()); n != 0 {
			t.Errorf("%d rows are left", n)
		}
	})
	t.Run("an edit that changes nothing", func(t *testing.T) {
		w := newWorld(t, his)
		if err := add(w, "one"); err != nil {
			t.Fatal(err)
		}
		w.zone.delay = true
		if _, err := w.edit(name, "TXT", `"his"`); err == nil {
			t.Fatal("no error")
		}
		w.zone.delay = false
		if remove(w, "one") == nil {
			t.Error("what was sent has not arrived only because the same stands there: one would come back")
		}
		w.zone.arrive()
		w.after(arrives)
		w.is("the proof", name+" TXT 600 his")
	})
	t.Run("put back", func(t *testing.T) {
		w := newWorld(t, rrset("www.example.org.", "A", "192.0.2.9"))
		www := Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.1"}, Replace: []string{"192.0.2.9"}}
		w.ensure("app/1", www)
		id := w.list()[0].ID
		w.zone.delay = true
		if _, err := w.PutBack(t.Context(), "p1", id); err == nil {
			t.Fatal("no error")
		}
		w.zone.delay = false
		if _, err := w.PutBack(t.Context(), "p1", id); err == nil || !strings.Contains(err.Error(), "may still arrive") {
			t.Errorf("once more at once: %v", err)
		}
		if got := w.ensure("app/1", Want{FQDN: "www.example.org", Type: "A", Values: []string{"192.0.2.2"}}); got != Waiting {
			t.Errorf("another address meanwhile: %s", got)
		}
	})
}

// That nobody wants a proof is stored before the zones are looked up: an order that gives up asking leaves nothing that comes back.
func TestAProofIsGivenUpWhenItsZoneCannotBeLookedUp(t *testing.T) {
	w := newSiteWorld(t)
	ctx, name := t.Context(), challenge+server
	if err := w.Prove(ctx, "p1", w.door("p1", name, AtRows), "cert/1", "v"); err != nil {
		t.Fatal(err)
	}
	places := w.Places
	w.Places = func(ctx context.Context, project string) ([]Place, error) {
		if project == Site {
			return nil, errors.New("the settings cannot be read")
		}
		return places(ctx, project)
	}
	for range 5 { // as often as an order asks
		if err := w.Unprove(ctx, "p1", "cert/1", name, "v"); err != nil {
			t.Errorf("the customer is told of the site's zone: %v", err)
		}
	}
	w.Places = places
	w.site.set(powerdns.RRSet{Name: name + ".", Type: "TXT"}) // somebody removes it by hand
	w.sweep(time.Minute)
	w.sweep(time.Hour)
	if got := w.texts(); len(got) != 0 || len(w.rows()) != 2 {
		t.Errorf("it is back: %q, %d rows", got, len(w.rows()))
	}

	// Not even that can be stored: the order is told so, and that is no try of it.
	if err := w.Prove(ctx, "p1", w.door("p1", name, AtRows), "cert/1", "v"); err != nil {
		t.Fatal(err)
	}
	w.wait = 100 * time.Millisecond
	free := w.held(zoneLock("site"))
	if err := w.Unprove(ctx, "p1", "cert/1", name, "v"); !errors.Is(err, ErrStillWanted) {
		t.Errorf("the zone is busy: %v", err)
	}
	free()
	if err := w.Unprove(ctx, "p1", "cert/1", name, "v"); err != nil || len(w.texts()) != 0 {
		t.Errorf("%v, left %q", err, w.texts())
	}
}

// A zone of the project is a way only when the domain asks it.
func TestAZoneThatNobodyAsks(t *testing.T) {
	const name = "_acme-challenge.www.example.org"
	w := newSiteWorld(t, rrset("example.org.", "NS", "old.example.net."))
	w.places[0].Servers = []string{"ns1.example.net", "ns2.example.net"}
	for _, c := range []struct {
		what string
		ns   []string
		want bool
	}{
		{"not registered with any", nil, false},
		{"served elsewhere", []string{"ns.example.com."}, false},
		{"served here", []string{"NS2.example.net.", "ns.example.com."}, true},
		{"by the names the zone was made with", []string{"old.example.net."}, true},
	} {
		w.public["example.org NS"] = c.ns
		d := w.door("p1", name, AtPublic)
		if (d.Way == ByZone) != c.want || (d.Unserved == "example.org") == c.want || !c.want && (d.Servers != "ns1.example.net, ns2.example.net" || d.Shows != strings.TrimSuffix(strings.Join(c.ns, ""), ".")) {
			t.Errorf("%s: %+v", c.what, d)
		}
	}
	w.public["example.org NS"] = []string{"ns.example.com."}
	w.public[name+" CNAME"] = []string{w.door("p1", name, AtRows).Target + "."}
	if d := w.door("p1", name, AtPublic); d.Way != ByAlias {
		t.Errorf("the CNAME record is the way: %+v", d)
	}
	delete(w.public, name+" CNAME")
	// One resolver remembers the servers of before.
	other := dnsServer(t, map[string][]string{"example.org NS": {"ns1.example.net."}}, nil)
	resolvers := []string{w.resolver, other}
	w.Resolvers = func(context.Context, string) ([]string, error) { return resolvers, nil }
	if d := w.door("p1", name, AtPublic); d.Way != ByZone {
		t.Errorf("one resolver shows the zone's servers: %+v", d)
	}
	resolvers = []string{"127.0.0.1:1"}
	if d := w.door("p1", name, AtPublic); d.Way != ByZone {
		t.Errorf("nothing is known: %+v", d)
	}
}

// counted counts how often a zone was read.
type counted struct {
	*memory
	reads *atomic.Int32
}

func (c counted) Records(ctx context.Context) ([]powerdns.RRSet, error) {
	c.reads.Add(1)
	time.Sleep(20 * time.Millisecond)
	return c.memory.Records(ctx)
}

// A page that is read again and again asks the public DNS, and the server of a zone, once in a while. An order always asks.
func TestAPageAsksThePublicDNSOnceInAWhile(t *testing.T) {
	w := newSiteWorld(t)
	var asked, reads atomic.Int32
	fail := false
	w.places[0].Servers, w.places[0].Backend = []string{"ns1.example.net"}, counted{w.zone, &reads}
	w.public["example.org NS"] = []string{"ns.example.com."}
	resolver := dnsServer(t, w.public, func(_ dnsmessage.Question, m *dnsmessage.Message) {
		asked.Add(1)
		time.Sleep(20 * time.Millisecond)
		if fail {
			m.RCode = dnsmessage.RCodeRefused
		}
	})
	w.Resolvers = func(context.Context, string) ([]string, error) { return []string{resolver}, nil }
	w.Lately = time.Hour
	names := []string{"_acme-challenge.www.example.org"}
	for i := range 19 {
		names = append(names, fmt.Sprintf("_acme-challenge.n%d.example.com", i))
	}
	const questions = 21 // the CNAME of each, and the NS of the zone
	look := func(what, project string, look Look, atLeast, atMost, zone int32) map[string]Door {
		t.Helper()
		asked.Store(0)
		reads.Store(0)
		doors, err := w.Doors(t.Context(), project, names, look)
		if err != nil {
			t.Fatal(err)
		}
		if n, r := asked.Load(), reads.Load(); n < atLeast || n > atMost || r != zone {
			t.Errorf("%s: %d questions and %d reads of the zone, want %d to %d and %d", what, n, r, atLeast, atMost, zone)
		}
		return doors
	}

	var wg sync.WaitGroup
	for range 30 {
		wg.Go(func() {
			if doors, err := w.Doors(t.Context(), "p1", names, AtLately); err != nil || doors[names[0]].Unserved != "example.org" {
				t.Errorf("%+v %v", doors[names[0]], err)
			}
		})
	}
	wg.Wait()
	if n := asked.Load(); n < questions || n > 2*questions { // who comes just when the first is done asks once more
		t.Errorf("30 pages at once: %d questions", n)
	}
	if n := reads.Load(); n != 1 {
		t.Errorf("30 pages at once read the zone %d times", n)
	}
	if doors := look("one more page", "p1", AtLately, 0, 0, 0); doors[names[0]].Unserved != "example.org" || doors[names[1]].Way != "" {
		t.Errorf("a page: %+v", doors)
	}
	look("another project", "p2", AtLately, 20, 20, 0) // it has no zone

	// The customer adds the record. An order sees it at once, and a page after it.
	w.public[names[1]+" CNAME"] = []string{w.door("p1", names[1], AtRows).Target + "."}
	if doors := look("a page, before anybody looked", "p1", AtLately, 0, 0, 0); doors[names[1]].Way != "" {
		t.Errorf("%+v", doors[names[1]])
	}
	if doors := look("an order", "p1", AtPublic, questions, questions, 1); doors[names[1]].Way != ByAlias {
		t.Errorf("%+v", doors[names[1]])
	}
	if doors := look("a page after an order", "p1", AtLately, 0, 0, 0); doors[names[1]].Way != ByAlias {
		t.Errorf("%+v", doors[names[1]])
	}

	// That none answered is an answer to a page too.
	fail = true
	look("an order without a resolver", "p1", AtPublic, questions, questions, 0)
	if doors := look("a page", "p1", AtLately, 0, 0, 0); doors[names[1]].Looked || doors[names[1]].Way != "" {
		t.Errorf("%+v", doors[names[1]])
	}
	// But not that who asked went away.
	fail = false
	look("an order", "p1", AtPublic, questions, questions, 1)
	gone, cancel := context.WithCancel(t.Context())
	time.AfterFunc(10*time.Millisecond, cancel)
	_, _ = w.Doors(gone, "p1", names, AtPublic)
	if doors := look("a page", "p1", AtLately, 0, 0, 0); doors[names[1]].Way != ByAlias {
		t.Errorf("%+v", doors[names[1]])
	}
	w.Lately = 0
	look("later", "p1", AtLately, questions, questions, 1)
}

// A proof that stands in the zone of the site counts for the project that wants it: with its other changes it leaves the last turn to others.
func TestAProofInTheSitesZoneIsTheProjects(t *testing.T) {
	w := newSiteWorld(t)
	w.wait = 500 * time.Millisecond
	site := stuck{w.site, make(chan string, 100), make(chan struct{})}
	zones := func(project string) (out []Place) {
		for i := range maxAtOnce - 1 {
			out = append(out, Place{Key: fmt.Sprint("cloudflare/", project, i), Name: fmt.Sprint(project, i, ".example.com."), Backend: byValue{&memory{}}})
		}
		return out
	}
	w.Places = func(_ context.Context, project string) ([]Place, error) {
		if project == Site {
			return []Place{{Key: "cloudflare/site", Name: "example.net.", Backend: site, Ending: "apps.example.net"}}, nil
		}
		return zones(project), nil
	}
	if _, err := w.Store.SetFields(t.Context(), pgdoc.M{"projectId": Site}, pgdoc.M{"zone": "cloudflare/site"}, nil); err != nil {
		t.Fatal(err)
	}
	name := challenge + server
	d := w.door("p1", name, AtRows)
	if d.Way != ByName || d.As != Site {
		t.Fatalf("%+v", d)
	}
	for _, take := range []bool{false, true} { // the proof goes in, and out again
		var wg sync.WaitGroup
		inside, free := make(chan struct{}, maxAtOnce), make(chan struct{})
		for _, z := range zones("p1") {
			wg.Go(func() {
				if _, err := w.Edit(t.Context(), z, "p1", func(context.Context, Backend, powerdns.Merge) error { inside <- struct{}{}; <-free; return nil }); err != nil {
					t.Error(err)
				}
			})
		}
		comes(t, inside, maxAtOnce-1)
		proof := make(chan error, 1)
		go func() {
			if !take {
				proof <- w.Prove(t.Context(), "p1", d, "cert/1", "v")
				return
			}
			for { // the order asks again
				if err := w.Unprove(t.Context(), "p1", "cert/1", name, "v"); !errors.Is(err, ErrStillWanted) {
					proof <- err
					return
				}
			}
		}()
		time.Sleep(200 * time.Millisecond)
		if n := len(site.reads); n != 0 {
			t.Errorf("out %t: the proof has the last turn", take)
		}
		if _, err := w.Edit(t.Context(), zones("p2")[0], "p2", func(context.Context, Backend, powerdns.Merge) error { return nil }); err != nil {
			t.Errorf("out %t: the edit of another project: %v", take, err)
		}
		close(free)
		wg.Wait()
		comes(t, site.reads, 1)
		select {
		case site.free <- struct{}{}:
		case <-time.After(readLimit):
		}
		if err := <-proof; err != nil {
			t.Errorf("out %t: %v", take, err)
		}
		if stands := len(w.texts()) == 1; stands == take {
			t.Errorf("out %t: %q", take, w.texts())
		}
	}
}
