package dnsnames

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// engine.go: the names engine. Everything the portal writes into a zone goes through it, the customer's own edits too, so that
// one lock covers every write of a zone. It keeps what was asked for in the table dns_name and brings the zone to it, at once
// and again in the sweep; it stores what it is about to write before it writes it, and takes out only that.

const (
	waitForZone = 10 * time.Second // for the lock of a zone
	workLimit   = 30 * time.Second // of one piece of work under the lock, beside reading the zones
	readLimit   = 10 * time.Second // of reading a zone
	storeLimit  = 10 * time.Second
	sweepLimit  = 4 * time.Minute // shorter than the lock of the job
	sweepRows   = 500             // of each group
	// arrives is how long a write without an answer may still reach the zone, with some room: who sent it may be gone, and its lock too.
	arrives = settleFor
	// maxAtOnce is how many pieces of work a replica does at the same time with the servers of each group (groupOf). Each holds a connection
	// of the engine's own, and there are eight of those.
	maxAtOnce = 4

	elsewhere = "elsewhere/" // the "zone" of a project's names that lie in no zone the portal can write

	// SiteNames is the lock of the names that belong to the site (Place.Reserved). All work under a zone's lock shares it, and reads the
	// names under it. Who changes them takes it alone, in the transaction that stores the change: then no work goes by the old ones
	// once that is done.
	SiteNames = "dns-site-names"

	busyZone    = "Another change of this zone is running. Try again in a moment"
	busyPortal  = "The portal is busy with other DNS changes. Try again in a moment"
	downMessage = "The DNS server does not answer, or not as expected. The portal tries again every minute"
)

// ErrNoProject is Places' answer for a project that is gone. Its rows go too.
var ErrNoProject = errors.New("the project does not exist any more")

// ErrNoZone: the project does not have the zone any more, or connected it again since it was looked up.
var ErrNoZone = httpx.NotFound("DNS zone not found")

var errRowGone = conflict("This record was removed meanwhile")

// Backend is the server that holds a zone.
type Backend interface {
	// Records are all sets of the zone. The SOA may be left out.
	Records(ctx context.Context) ([]powerdns.RRSet, error)
	// Change takes single values out and adds others; what else stands at the names stays. All changes, or none. live is the zone as
	// Records gave it when the changes were decided, and the answer is the zone after them.
	Change(ctx context.Context, live []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error)
}

// WholeSets is a Backend whose server takes a record set only whole. A change without an answer may still arrive there, and then takes
// back what was written since. So nothing else is written at that name before it is known what became of it (Name.Sent).
type WholeSets interface{ WholeSets() }

func (PowerDNS) WholeSets() {}

// PowerDNS is a project's zone on a PowerDNS server.
type PowerDNS struct {
	Service         *powerdns.Service
	ProjectID, Zone string
}

func (p PowerDNS) Records(ctx context.Context) ([]powerdns.RRSet, error) {
	return p.Service.Records(ctx, p.ProjectID, p.Zone)
}

func (p PowerDNS) Change(ctx context.Context, live []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	return after(live, changes), p.Service.Change(ctx, p.ProjectID, p.Zone, changes)
}

func (p PowerDNS) SetRecord(ctx context.Context, name, typ string, ttl int, contents []string, merge powerdns.Merge) error {
	return p.Service.SetRecord(ctx, p.ProjectID, p.Zone, name, typ, ttl, contents, merge)
}

func (p PowerDNS) DeleteRecord(ctx context.Context, name, typ string, merge powerdns.Merge) error {
	return p.Service.DeleteRecord(ctx, p.ProjectID, p.Zone, name, typ, merge)
}

// Place is a zone the portal can write.
type Place struct {
	// Key names the physical zone: whoever comes to it, by whichever provider, finds the same key, and so the same lock and rows.
	Key string
	// Row is the project's connection of a zone at Cloudflare. Connected again after a disconnect it is another one, and work that
	// waited with the old one does nothing.
	Row     string
	Name    string // with the final dot
	Backend Backend
	Err     error // the zone exists, but its server cannot be used now
	// Reserved are names that belong to the site although the zone is a project's: a domain that both opened with a token of their
	// own. At them and below them the project writes nothing.
	Reserved []string
	// Ending, of a zone of the site, is what the names it gives out end with, without the final dot. The zone may be a larger domain.
	Ending string
	// Servers are the name servers a domain has to name for this zone to be asked. None: it is asked, or that is not known here.
	Servers []string
	// Token is the stored DNS token that opens a zone at Cloudflare. NoWrite is why it may not change the zone, found out at CheckedAt,
	// when writing was last tried. Who only reads the zone is not kept from it.
	Token, NoWrite string
	CheckedAt      time.Time
}

// Editor is a Backend that a customer edits too.
type Editor interface {
	Backend
	SetRecord(ctx context.Context, name, typ string, ttl int, contents []string, merge powerdns.Merge) error
	DeleteRecord(ctx context.Context, name, typ string, merge powerdns.Merge) error
}

// reserved is the refusal of a record that is the site's to write; nil when the project may write it. With an NS record above a
// reserved name the project would answer for it on servers of its own.
func (p Place) reserved(fqdn, typ string) error {
	for _, end := range p.Reserved {
		if fqdn == end || strings.HasSuffix(fqdn, "."+end) || typ == "NS" && strings.HasSuffix(end, "."+fqdn) {
			return conflict("Names at " + end + " belong to this cloud and are given out by it. Use another name")
		}
	}
	return nil
}

// Engine is the names engine.
type Engine struct {
	Store *pgdoc.Store // dns_name
	// Places are the zones of a project. A failure is an error, never a shorter list: names in a missing zone move out of it.
	Places func(ctx context.Context, projectID string) ([]Place, error)
	// Resolvers are asked about names that lie elsewhere (powerdns.OwnershipResolvers).
	Resolvers func(ctx context.Context, projectID string) ([]string, error)
	// Holder is the project that has the server or the load balancer which a row of the site is for (Name.Owner), "" when nobody has
	// it now. That project may prove the name. nil: the site gives no names.
	Holder func(ctx context.Context, owner string) (projectID string, err error)

	// Lately is how old an answer of the public DNS may be for who only shows it (AtLately).
	Lately time.Duration
	said   said

	turns turns
	// locks is the same database with lock connections of the engine's own. A command in a sandbox holds one of the shared eight
	// for as long as it runs, and a customer's edit must not wait for that.
	locks *pgdoc.DB
	wait  time.Duration // for the lock of a zone
	// unlocked is for the control of the tests: what is lost without the lock.
	unlocked bool
}

// ponytail: a replica does four pieces of work at a time in a group and gives up after waitForZone; raise maxAtOnce, and the engine's own
// connections with it, if people see busyPortal. All PowerDNS servers are one group, and resolvers count with Cloudflare: a site with several
// servers gets a group for each when one that hangs keeps the others waiting.

// NewEngine keeps its rows in s.
func NewEngine(s *pgdoc.Store, places func(context.Context, string) ([]Place, error), resolvers func(context.Context, string) ([]string, error)) *Engine {
	e := &Engine{Store: s, Places: places, Resolvers: resolvers, Lately: 20 * time.Second, wait: waitForZone}
	if db := s.DB(); db != nil {
		e.locks = &pgdoc.DB{Pool: db.Pool}
	}
	return e
}

// EnsureTable creates the table and its indexes.
func (e *Engine) EnsureTable(ctx context.Context) error {
	if err := e.Store.Ensure(ctx); err != nil {
		return err
	}
	if err := e.Store.EnsureIndex(ctx, "zone", false, pgdoc.F("zone")); err != nil {
		return err
	}
	return e.Store.EnsureIndex(ctx, "project_owner", false, pgdoc.F("projectId"), pgdoc.F("owner"))
}

// LabelValue is a line of an Item.
type LabelValue struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Item is what a person has to know, do or wait for before something works, such as a record he adds at his DNS provider.
// Names, certificates and apps all answer it in this form, and the consoles show them in one place.
type Item struct {
	ID        string       `json:"id"`
	Kind      string       `json:"kind"` // "dns", "certificate"
	Required  bool         `json:"required"`
	Title     string       `json:"title"`
	Values    []LabelValue `json:"values"`
	State     string       `json:"state"`
	CheckedAt *time.Time   `json:"checkedAt"`
	Message   string       `json:"message,omitempty"`
	// Replace is what stands there now, to be sent back as Want.Replace by who agrees. Absent when that settles nothing.
	Replace []string `json:"replace,omitempty"`
}

// area is one zone while it is worked on, with all its rows.
type area struct {
	Place
	project string
	dry     bool // nothing is stored or written: Check
	live    []powerdns.RRSet
	err     error
	rows    []*Name
	public  map[*Name]Item // of names that lie elsewhere: the state the public DNS gives them
}

func (a *area) elsewhere() bool { return strings.HasPrefix(a.Key, elsewhere) }

func (a *area) byID(id string) *Name {
	for _, n := range a.rows {
		if n.ID == id {
			return n
		}
	}
	return nil
}

func (a *area) wholeSets() bool { _, ok := a.Backend.(WholeSets); return ok }

func placeOf(places []Place, projectID, fqdn string) Place {
	best := Place{Key: elsewhere + projectID}
	for _, p := range places {
		if (fqdn+"." == p.Name || strings.HasSuffix(fqdn+".", "."+p.Name)) && len(p.Name) > len(best.Name) {
			best = p
		}
	}
	return best
}

// ZoneOf is the zone among places that holds a name, without the final dot; "" when none does.
func ZoneOf(places []Place, fqdn string) string {
	return strings.TrimSuffix(placeOf(places, "", fqdn).Name, ".")
}

// placeOfRow is the zone a row is in. false: the project has it no more.
func placeOfRow(places []Place, n *Name) (Place, bool) {
	if strings.HasPrefix(n.Zone, elsewhere) {
		return Place{Key: n.Zone}, true
	}
	i := slices.IndexFunc(places, func(p Place) bool { return p.Key == n.Zone })
	if i < 0 {
		return Place{}, false
	}
	return places[i], true
}

func zoneLock(key string) string { return "dns-zone:" + key }

// The groups of zones: those on the PowerDNS servers of the site, and what is in the internet, which is Cloudflare and names that lie
// elsewhere. Work with the servers of one never waits for work with those of the other, so one that hangs holds up only its own group.
const (
	InPowerDNS = "powerdns"
	InInternet = "internet"

	inBoth = "both" // work that calls servers of the two
)

// zonesOf is how the keys of a group's zones read, for a query of the rows.
var zonesOf = map[string]string{InInternet: "^(cloudflare|elsewhere)/", InPowerDNS: "^(?!cloudflare/|elsewhere/)"}

func groupOf(zone string) string {
	if strings.HasPrefix(zone, HostedKey("")) || strings.HasPrefix(zone, elsewhere) {
		return InInternet
	}
	return InPowerDNS
}

// groupsOf are the groups of zones whose servers a piece of work calls. What it only locks, to change rows, is no part of that.
func groupsOf(zones []string) (groups []string) {
	for _, z := range zones {
		if g := groupOf(z); !slices.Contains(groups, g) {
			groups = append(groups, g)
		}
	}
	if len(groups) > 1 {
		groups = append(groups, inBoth)
	}
	return groups
}

// turns counts the pieces of work that a replica does now.
type turns struct {
	mu sync.Mutex
	n  map[turn]int
}

type turn struct{ group, project string }

// take gives a project a turn in each of groups, or in none. The last free turn of a group is for a project that has none there, so
// that who asks for many at a time never has them all, and somebody else is next. Work in both groups has one turn less than there are in
// each: when it waits for a server of one group, it leaves room in the other.
func (t *turns) take(projectID string, groups []string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, g := range groups {
		free := maxAtOnce
		if g == inBoth {
			free--
		}
		for k, n := range t.n {
			if k.group == g {
				free -= n
			}
		}
		if free < 1 || free == 1 && t.n[turn{g, projectID}] > 0 {
			return false
		}
	}
	if t.n == nil {
		t.n = map[turn]int{}
	}
	for _, g := range groups {
		t.n[turn{g, projectID}]++
	}
	return true
}

func (t *turns) give(projectID string, groups []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, g := range groups {
		k := turn{g, projectID}
		if t.n[k]--; t.n[k] == 0 {
			delete(t.n, k)
		}
	}
}

var errNoTurn = errors.New("the replica does as much DNS work as it may")

// lock runs fn, work that a project asked for and that calls servers of groups, while this process alone may change what keys name, among
// all replicas. It gets all of them or none: who waits holds no database connection, and no two wait for each other.
func (e *Engine) lock(ctx context.Context, projectID string, groups, keys []string, fn func(context.Context) error) error {
	if e.unlocked {
		return fn(ctx)
	}
	keys = slices.Compact(slices.Sorted(slices.Values(keys)))
	wait, cancel := context.WithTimeout(ctx, e.wait)
	defer cancel()
	busy := busyPortal
	for {
		got, err := e.try(wait, projectID, groups, keys, func() error {
			work, cancel := context.WithTimeout(ctx, workLimit+readLimit*time.Duration(len(keys)))
			defer cancel()
			return fn(work)
		})
		switch {
		case got:
			return err
		case wait.Err() != nil:
			return conflict(busy)
		case err == nil:
			busy = busyZone
		case !errors.Is(err, errNoTurn):
			return err
		}
		select {
		case <-time.After(50 * time.Millisecond):
		case <-wait.Done():
			return conflict(busy)
		}
	}
}

// try is one try of lock. got: fn ran. ctx is only for getting there.
func (e *Engine) try(ctx context.Context, projectID string, groups, keys []string, fn func() error) (got bool, err error) {
	if !e.turns.take(projectID, groups) {
		return false, errNoTurn
	}
	defer e.turns.give(projectID, groups)
	_, err = e.locks.WithAdvisoryLockSession(ctx, keys[0], true, func(s pgdoc.LockSession) error {
		return withLocks(ctx, s, append(slices.Clone(keys[1:]), SiteNames), func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			got = true
			return fn()
		})
	})
	return got, err
}

// withLocks takes more locks on the session of one, that of SiteNames together with others. Without all of them fn does not run.
func withLocks(ctx context.Context, s pgdoc.LockSession, keys []string, fn func() error) error {
	if len(keys) == 0 {
		return fn()
	}
	var ok bool
	shared := ""
	if keys[0] == SiteNames {
		shared = "_shared"
	}
	if err := s.QueryRow(ctx, "SELECT pg_try_advisory_lock"+shared+"(hashtext($1))", keys[0]).Scan(&ok); err != nil || !ok {
		return err
	}
	defer func() { // when this fails the connection is broken, and the lock went with it
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.Exec(ctx, "SELECT pg_advisory_unlock"+shared+"(hashtext($1))", keys[0])
	}()
	return withLocks(ctx, s, keys[1:], fn)
}

// rowsOf are all rows of an owner.
func (e *Engine) rowsOf(ctx context.Context, projectID, owner string) (rows []*Name, err error) {
	err = e.Store.Find(ctx, pgdoc.M{"projectId": projectID, "owner": owner}, &rows)
	return rows, err
}

type HeldName struct {
	Name      string   `json:"name"`
	Type      string   `json:"type"`
	Values    []string `json:"values"`
	Elsewhere bool     `json:"elsewhere"`
}

// Held includes rows awaiting removal. An owner must not return its addresses
// while a record that points to one of them can still be in use.
func (e *Engine) Held(ctx context.Context, projectID, owner string) ([]HeldName, error) {
	rows, err := e.rowsOf(ctx, projectID, owner)
	if err != nil {
		return nil, err
	}
	out := make([]HeldName, 0, len(rows))
	for _, n := range rows {
		values := n.Want
		if len(values) == 0 {
			for _, v := range n.Values {
				values = append(values, v.Text)
			}
		}
		out = append(out, HeldName{n.FQDN, n.Type, values, strings.HasPrefix(n.Zone, elsewhere)})
	}
	return out, nil
}

// owned runs fn with the zones of a project and the rows of an owner while nothing else changes them: under the lock of the owner, of the
// zones his rows are in, and of those that hold names. Without names the zones are not looked up before fn asks for them. by is the project
// that asked for it. only is the one name that fn changes, "" for all of his: the zones of his other names stay free then, since a server
// that hangs would keep everybody from them.
func (e *Engine) owned(ctx context.Context, by, projectID, owner string, names []string, only string, fn func(ctx context.Context, places func() ([]Place, error), rows []*Name) error) error {
	look := func(ctx context.Context) (zones []string, places []Place, rows []*Name, err error) {
		if len(names) > 0 {
			if places, err = e.Places(ctx, projectID); err != nil {
				return nil, nil, nil, err
			}
		}
		if rows, err = e.rowsOf(ctx, projectID, owner); err != nil {
			return nil, nil, nil, err
		}
		for _, name := range names {
			zones = append(zones, placeOf(places, projectID, name).Key)
		}
		for _, n := range rows {
			if only == "" || n.FQDN == only {
				zones = append(zones, n.Zone)
			}
		}
		return zones, places, rows, nil
	}
	for range 5 {
		held, _, _, err := look(ctx)
		if err != nil {
			return err
		}
		keys := []string{"dns-owner:" + projectID + "/" + owner}
		for _, z := range held {
			keys = append(keys, zoneLock(z))
		}
		moved := false
		if err := e.lock(ctx, by, groupsOf(held), keys, func(ctx context.Context) error {
			zones, places, rows, err := look(ctx)
			if err != nil {
				return err
			}
			// A zone came or went, or he got a row in another one, while this waited: that zone has to be locked too.
			if moved = slices.ContainsFunc(zones, func(z string) bool { return !slices.Contains(held, z) }); moved {
				return nil
			}
			return fn(ctx, func() ([]Place, error) {
				if len(names) > 0 {
					return places, nil
				}
				return e.Places(ctx, projectID)
			}, rows)
		}); err != nil || !moved {
			return err
		}
	}
	return conflict(busyZone)
}

// now is a place as it is for who has its lock: while he waited the project may have given the zone up or opened it with another token,
// and the site may have taken names in it.
func (e *Engine) now(ctx context.Context, p Place, projectID string) (Place, error) {
	if strings.HasPrefix(p.Key, elsewhere) {
		return p, nil
	}
	places, err := e.Places(ctx, projectID)
	if err != nil {
		return p, err
	}
	i := slices.IndexFunc(places, func(o Place) bool { return o.Key == p.Key && o.Row == p.Row })
	if i < 0 {
		return p, ErrNoZone
	}
	return places[i], nil
}

// open reads a zone. The caller has its lock, or writes nothing (dry).
func (e *Engine) open(ctx context.Context, p Place, projectID string, dry bool) (*area, error) {
	a := &area{Place: p, project: projectID, dry: dry, err: p.Err, public: map[*Name]Item{}}
	if err := e.Store.Find(ctx, pgdoc.M{"zone": p.Key}, &a.rows); err != nil {
		return nil, err
	}
	if a.err == nil && p.Backend != nil {
		// Shorter than workLimit: a server that never answers leaves time to store what is wanted.
		read, cancel := context.WithTimeout(ctx, readLimit)
		defer cancel()
		if a.live, a.err = p.Backend.Records(read); a.err == nil {
			for _, n := range slices.Concat(landed(a.rows, a.live), know(a.rows, a.live)) {
				if err := e.save(ctx, a, n); err != nil {
					return nil, err
				}
			}
		}
	}
	return a, nil
}

// at runs fn on a zone of the project, looked up again and read under its lock. more are other zones to lock, whose rows alone fn changes.
func (e *Engine) at(ctx context.Context, p Place, projectID string, fn func(context.Context, *area) error, more ...string) error {
	keys := []string{zoneLock(p.Key)}
	for _, z := range more {
		keys = append(keys, zoneLock(z))
	}
	return e.lock(ctx, projectID, groupsOf([]string{p.Key}), keys, func(ctx context.Context) error {
		p, err := e.now(ctx, p, projectID)
		if err != nil {
			return err
		}
		a, err := e.open(ctx, p, projectID, false)
		if err != nil {
			return err
		}
		return fn(ctx, a)
	})
}

// save stores a row, also when the caller is gone: what was written has to be known.
func (e *Engine) save(ctx context.Context, a *area, n *Name) error {
	if a.dry {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeLimit)
	defer cancel()
	ok, err := e.Store.Replace(ctx, n.ID, n)
	if err == nil && !ok {
		err = errRowGone
	}
	return err
}

func (e *Engine) drop(ctx context.Context, a *area, n *Name) error {
	a.rows = slices.DeleteFunc(a.rows, func(o *Name) bool { return o == n })
	if a.dry {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeLimit)
	defer cancel()
	_, err := e.Store.DeleteByID(ctx, n.ID)
	return err
}

// put finds or makes the owner's row of a record in the zone, and stores what is wanted now.
func (e *Engine) put(ctx context.Context, a *area, owner string, rec *Name) (*Name, error) {
	for _, n := range a.rows {
		if n.ProjectID == a.project && n.Owner == owner && n.sameRecord(rec) {
			if !slices.Equal(n.Want, rec.Want) {
				n.end(verdict{state: Waiting})
			}
			n.Want, n.TTL, n.Replace, n.Old = rec.Want, rec.TTL, rec.Replace, false
			return n, e.save(ctx, a, n)
		}
	}
	now := time.Now().UTC()
	n := &Name{Zone: a.Key, ProjectID: a.project, Owner: owner, FQDN: rec.FQDN, Type: rec.Type, Kind: rec.Kind,
		Want: rec.Want, TTL: rec.TTL, Replace: rec.Replace, State: Waiting, CreatedAt: &now}
	if n.ID = n.key(""); !n.single() || a.byID(n.ID) != nil { // claim has the last word
		n.ID = n.key(a.project + "/" + owner)
	}
	if !a.dry {
		if _, err := e.Store.InsertOne(ctx, n); pgdoc.IsDup(err) {
			return nil, conflict(busyZone)
		} else if err != nil {
			return nil, err
		}
	}
	a.rows = append(a.rows, n)
	return n, nil
}

// claim gives a row of a record with one owner the id it should have: one that waited gets that of the record, once it is free. At a name
// which belongs to the site no project gets it, and one that has it from before gives it up when nothing of his stands there: it would
// keep the site from the name.
func (e *Engine) claim(ctx context.Context, a *area, n *Name) error {
	old, record := n.ID, n.key("")
	switch {
	case !n.single():
	case a.reserved(n.FQDN, n.Type) != nil:
		have, _, _ := n.in(a.live)
		if n.ID == record && (len(n.Values)+len(n.Writing) == 0 || a.err == nil && len(n.standing(have)) == 0) {
			n.ID = n.key(n.ProjectID + "/" + n.Owner)
			n.Values, n.IDs, n.Added, n.Writing = nil, nil, nil, nil // else the site's record with the same value would count as his
		}
	case !n.Old && len(n.Want) > 0 && a.byID(record) == nil:
		n.ID = record
	}
	if n.ID == old || a.dry {
		return nil
	}
	return e.Store.DB().WithTx(ctx, func(tc context.Context) error {
		if ok, err := e.Store.DeleteByID(tc, old); err != nil {
			return err
		} else if !ok {
			return errRowGone
		}
		_, err := e.Store.InsertOne(tc, n)
		return err
	})
}

// judge decides about row n. When its owner asks for an alias where he had another record, or the other way round, the old one goes in
// the same change (out), but only when everything he wants at the name now can be written then. If not, it stays.
func (a *area) judge(n *Name) (v verdict, out []*Name) {
	var rows, next []*Name
	var first []powerdns.Change
	for _, o := range a.rows {
		his := o.ProjectID == n.ProjectID && o.Owner == n.Owner && o.FQDN == n.FQDN
		if his && o.Old && (o.Type == "CNAME") != (n.Type == "CNAME") {
			out, first = append(out, o), append(first, a.without(o)...)
			continue
		}
		rows = append(rows, o)
		if his && !o.Old && len(o.Want) > 0 {
			next = append(next, o)
		}
	}
	if len(out) == 0 || len(n.Want) == 0 {
		return judge(a.Name, a.live, n, a.rows), nil
	}
	live := after(a.live, first)
	if v = judge(a.Name, live, n, rows); v.state != Ready {
		return v, nil
	}
	for _, o := range next {
		if judge(a.Name, live, o, rows).state != Ready {
			return verdict{state: Waiting, message: "What " + n.Owner + " had at this name stays until all its new records there can be written"}, nil
		}
	}
	// What all of them had replaced can be put back in place of n now. What n itself replaces is newer.
	for _, o := range out {
		v.replaced = withReplaced(v.replaced, o.Replaced)
	}
	v.changes = append(first, v.changes...)
	return v, out
}

// without are the changes that take out what the portal wrote for n.
func (a *area) without(n *Name) []powerdns.Change {
	gone := *n
	gone.Want = nil
	return judge(a.Name, a.live, &gone, a.rows).changes
}

// withReplaced adds what one more row had replaced, as far as it can stand beside the rest.
func withReplaced(have, more []powerdns.RRSet) []powerdns.RRSet {
	have = slices.Clone(have)
	for _, s := range more {
		if !slices.ContainsFunc(have, func(r powerdns.RRSet) bool { return r.Type == s.Type || !beside(r.Type, s.Type) }) {
			have = append(have, s)
		}
	}
	return have
}

// beside says whether records of two types can stand at one name.
func beside(x, y string) bool { return x == y || x != "CNAME" && y != "CNAME" }

// step brings one row and its record together, as far as that is allowed. ready: every other record of the owner stands, so
// that one which moves mail may be changed. What a DNS server or a person has to settle is in the row, not in the error.
func (e *Engine) step(ctx context.Context, a *area, n *Name, ready bool) error {
	now := time.Now().UTC()
	n.CheckedAt = &now
	if err := e.claim(ctx, a, n); err != nil {
		return err
	}
	if n.Old && len(n.Want) > 0 { // nobody wants it any more: it is never written, only left where it stands
		return e.save(ctx, a, n)
	}
	end := func(v verdict) error {
		n.end(v)
		return e.save(ctx, a, n)
	}
	if a.elsewhere() {
		if len(n.Want) == 0 {
			return e.drop(ctx, a, n)
		}
		if h := a.byID(n.key("")); n.single() && h != nil && h != n {
			return end(keptFor(n, h))
		}
		pub := a.public[n]
		if n.Type == "MX" && !ready && pub.State == Waiting {
			pub.Message = "Change this one last, when every other record stands and the new mail server works"
		}
		return end(verdict{state: pub.State, message: pub.Message})
	}
	if a.err != nil {
		slog.Warn("dns names: a zone cannot be read", "zone", a.Key, "err", a.err)
		if len(n.Want) == 0 && errors.Is(a.err, powerdns.ErrZone) { // the zone is gone, and everything in it
			return e.drop(ctx, a, n)
		}
		return end(failed(a.err))
	}
	if err := a.reserved(n.FQDN, n.Type); err != nil && len(n.Want) > 0 {
		n.Replace = nil
		return end(refuse("%s", err))
	}

	v, out := a.judge(n)
	if v.state != Ready {
		if v.state == Conflict {
			n.Replace = nil // what somebody agreed to is not what stands there
		}
		return end(v)
	}
	if len(v.changes) > 0 {
		if n.Type == "MX" && len(n.Want) > 0 && !ready {
			return end(verdict{state: Waiting, message: "Mail moves last: the portal writes this record when every other one stands"})
		}
		if held := unsettled(a.rows, n.FQDN); held != "" {
			return end(verdict{state: Waiting, message: held})
		}
		before := *n
		if err := e.write(ctx, a, n, v); err != nil {
			if errors.Is(err, errRowGone) {
				return err
			}
			slog.Warn("dns names: a record is not written", "zone", a.Key, "record", n.FQDN, "type", n.Type, "owner", n.Owner, "err", err)
			var slow *throttled
			if errors.Is(err, powerdns.ErrZone) || errors.As(err, &slow) { // nothing was written, and nothing will be
				n.Writing, n.IDs, n.Added, n.Replaced = before.Writing, before.IDs, before.Added, before.Replaced
			}
			if errors.Is(err, powerdns.ErrZone) { // a clear no
				if errors.Is(err, errChanged) { // the sweep decides again, by what stands there then
					return end(verdict{state: Failed, message: "Somebody changed this name at the same moment. The portal looks again in a minute"})
				}
				return end(refuse("The DNS server refuses this record: %s", strings.TrimPrefix(err.Error(), powerdns.ErrZone.Error()+": ")))
			}
			return end(failed(err))
		}
	}
	// Values of a write that nobody saw the end of and that do not stand there yet: they may arrive after this look.
	late := n.Writing
	if !n.single() {
		late = slices.DeleteFunc(slices.Clone(late), func(w string) bool {
			return slices.ContainsFunc(v.values, func(s Value) bool { return s.Text == w })
		})
	}
	if len(n.Sent) == 0 && (n.single() || a.wholeSets() || n.SentAt == nil || now.Sub(*n.SentAt) >= arrives) {
		late = nil
	}
	if len(n.Want) == 0 && len(n.Sent)+len(late) > 0 {
		if len(n.Sent) == 0 {
			n.Values, n.Added = nil, nil
		}
		return end(verdict{state: Waiting, message: "A write to the DNS server had no answer. The portal looks for some minutes whether it arrives, and takes it out"})
	}
	if len(n.Want) == 0 {
		// What n replaced is still kept out by another record of its owner there: that one can put it back from now on.
		for _, o := range a.rows {
			if n.neighbour(o) && !o.Old && o.State == Ready && slices.ContainsFunc(n.Replaced, func(s powerdns.RRSet) bool { return !beside(o.Type, s.Type) }) {
				o.Replaced = withReplaced(o.Replaced, n.Replaced)
				if err := e.save(ctx, a, o); err != nil {
					return err
				}
				break
			}
		}
		return e.drop(ctx, a, n)
	}
	n.Values, n.Added, n.Replaced, n.Writing, n.Replace = v.values, v.added, v.replaced, late, nil
	_, _, set := n.in(a.live)
	n.learn(set)
	if err := end(v); err != nil {
		return err
	}
	for _, o := range out {
		if err := e.drop(ctx, a, o); err != nil {
			return err
		}
	}
	return nil
}

// failed is the verdict on a server that did not do it.
func failed(err error) verdict {
	if he := (*httpx.HTTPError)(nil); errors.As(err, &he) { // it is worded for a person: what is wrong with the token
		return verdict{state: Failed, message: he.Error()}
	}
	return verdict{state: Failed, message: downMessage}
}

// write sends the changes of a verdict. What is about to be written is stored first, so that a crash or a lost answer leaves
// nothing in the zone that nobody knows.
func (e *Engine) write(ctx context.Context, a *area, n *Name, v verdict) error {
	if !a.dry {
		sent := *n
		sent.Writing, sent.State, sent.Message = slices.Clone(n.Writing), Failed, downMessage
		if n.single() { // the whole set, as it will stand there
			sent.Writing = nil
		}
		for _, w := range v.values {
			if !w.Found && (n.single() || !n.wrote(w.Text)) {
				sent.Writing = append(sent.Writing, w.Text)
			}
		}
		now := time.Now().UTC()
		if a.wholeSets() {
			sent.Sent, sent.SentAt = powerdns.Apply(a.live, v.changes), &now
		}
		if len(n.Want) > 0 {
			sent.SentAt, sent.Added, sent.Replaced = &now, v.added, v.replaced
			// In which record a value will stand that does not stand now is not known before the answer.
			have, _, _ := n.in(a.live)
			sent.IDs = maps.Clone(n.IDs)
			for _, c := range v.changes {
				maps.DeleteFunc(sent.IDs, func(text, _ string) bool { return slices.Contains(c.Add, text) && !slices.Contains(have, text) })
			}
		}
		if err := e.save(ctx, a, &sent); err != nil {
			return err
		}
		n.Writing, n.Sent, n.SentAt, n.IDs, n.Added, n.Replaced = sent.Writing, sent.Sent, sent.SentAt, sent.IDs, sent.Added, sent.Replaced
		live, err := a.Backend.Change(ctx, a.live, v.changes)
		if answered(err) {
			n.Sent = nil
		}
		if err != nil {
			return err
		}
		a.live = live
		for _, c := range v.changes {
			slog.Info("dns names: changed", "zone", a.Key, "name", c.Name, "type", c.Type, "owner", n.Owner, "removed", len(c.Remove), "added", len(c.Add))
		}
		return nil
	}
	a.live = after(a.live, v.changes)
	return nil
}

// answered says whether nothing of a write is on its way any more, by the error of the write.
func answered(err error) bool {
	var slow *throttled
	return err == nil || errors.As(err, &slow) || errors.Is(err, powerdns.ErrZone) || errors.Is(err, powerdns.ErrNotSent)
}

// after is what a zone holds after changes.
func after(live []powerdns.RRSet, changes []powerdns.Change) []powerdns.RRSet {
	return with(live, powerdns.Apply(live, changes))
}

// with is live with sets in the place of those of the same name and type.
func with(live, sets []powerdns.RRSet) []powerdns.RRSet {
	for _, s := range sets {
		live = slices.DeleteFunc(slices.Clone(live), func(o powerdns.RRSet) bool { return o.Type == s.Type && strings.EqualFold(o.Name, s.Name) })
		if len(s.Records) > 0 {
			live = append(live, s)
		}
	}
	return live
}

// look asks the public DNS about the rows of names that lie elsewhere, all at once.
func (e *Engine) look(ctx context.Context, a *area, rows []*Name) error {
	if !a.elsewhere() || len(rows) == 0 {
		return nil
	}
	resolvers, err := e.Resolvers(ctx, a.project)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	turn := make(chan struct{}, 16)
	for _, n := range rows {
		if len(n.Want) == 0 {
			continue
		}
		wg.Go(func() {
			turn <- struct{}{}
			defer func() { <-turn }()
			right, answered, there := shows(ctx, resolvers, n)
			it := Item{State: Ready}
			switch {
			case right:
			case !answered:
				it = Item{State: Waiting, Message: "Add this record where the domain is served. The portal could not look whether it is there: no DNS resolver answered"}
			case n.Kind == spf && len(there) == 1:
				it = Item{State: Waiting, Message: "The domain has an SPF record already, and there may be only one. Change it to: " + spfWith(there[0],
					slices.DeleteFunc(spfTerms(n.Want[0]), func(t string) bool { return hasTerm(there[0], t) }))}
			case n.single() && len(there) > 0:
				it = Item{State: Waiting, Message: "Change this record where the domain is served. Now it is " + strings.Join(there, ", ")}
			default:
				it = Item{State: Waiting, Message: "Add this record where the domain is served. The portal looks for it every few minutes"}
			}
			mu.Lock()
			defer mu.Unlock()
			a.public[n] = it
		})
	}
	wg.Wait()
	return nil
}

// retire marks a row that its owner does not want any more. What he agreed to while he did is void.
func (n *Name) retire() {
	n.Old, n.Replace = true, nil
	n.end(verdict{state: n.State, message: "This record is not wanted any more. It goes when what takes its place stands"})
}

// end is what a step says about the row.
func (n *Name) end(v verdict) {
	n.State, n.Message, n.There, n.Instead, n.Agree = v.state, v.message, v.there, v.instead, v.agree
}

// todo words the row for a person.
func (n *Name) todo() Item {
	it := Item{ID: n.ID, Kind: "dns", Required: true, Title: n.Type + " record " + n.FQDN, State: n.State, CheckedAt: n.CheckedAt, Message: n.Message,
		Values: []LabelValue{{"Name", n.FQDN}, {"Type", n.Type}}}
	want := n.Want
	if n.Instead != "" {
		want = []string{n.Instead}
	}
	for _, w := range want {
		it.Values = append(it.Values, LabelValue{"Value", w})
	}
	for _, t := range n.There {
		it.Values = append(it.Values, LabelValue{"There now", t})
	}
	if n.Agree {
		it.Replace = n.There
	}
	return it
}

// ForeignRecordsAt reports whether a portal zone has any record at name that
// the named owner did not write. An equal value alone is not proof of ownership.
func (e *Engine) ForeignRecordsAt(ctx context.Context, projectID, owner, name string) (bool, error) {
	name, err := cleanName(name)
	if err != nil {
		return false, err
	}
	places, err := e.Places(ctx, projectID)
	if err != nil {
		return false, err
	}
	p := placeOf(places, projectID, name)
	if p.Name == "" {
		return false, nil
	}
	a, err := e.open(ctx, p, projectID, true)
	if err != nil {
		return false, err
	}
	if a.err != nil {
		return false, a.err
	}
	for _, set := range a.live {
		if !strings.EqualFold(set.Name, name+".") {
			continue
		}
		for _, r := range set.Records {
			value := powerdns.Canonical(set.Type, r.Content)
			if r.Disabled || owner == "" || !slices.ContainsFunc(a.rows, func(n *Name) bool {
				return n.ProjectID == projectID && n.Owner == owner && n.FQDN == name && n.Type == set.Type && n.wrote(value)
			}) {
				return true, nil
			}
		}
	}
	return false, nil
}

// Check answers what Ensure would, and writes nothing.
func (e *Engine) Check(ctx context.Context, projectID, owner string, wants []Want) ([]Item, error) {
	return e.settle(ctx, projectID, owner, wants, true)
}

// Ensure makes wants the whole list of records of an owner. The answer has one item for each record, in the order asked for; a
// record that cannot be written, or not yet, is an item and no error, and the sweep goes on with it. After an error the list is
// stored whole or not at all. A record that holds something else is touched only with Want.Replace, and an MX record is changed
// last, when every other record of the list stands. What is no longer in the list is released, but not before what takes its place
// stands (over).
func (e *Engine) Ensure(ctx context.Context, projectID, owner string, wants []Want) ([]Item, error) {
	return e.settle(ctx, projectID, owner, wants, false)
}

// Release takes out what the portal wrote for an owner, as far as it is still what the portal wrote. What the DNS server does
// not do now the sweep does later.
func (e *Engine) Release(ctx context.Context, projectID, owner string) error {
	_, err := e.settle(ctx, projectID, owner, nil, false)
	return err
}

func (e *Engine) settle(ctx context.Context, projectID, owner string, wants []Want, dry bool) (items []Item, err error) {
	recs, err := records(wants)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, r := range recs {
		names = append(names, r.FQDN)
	}
	run := func(ctx context.Context, places []Place, old []*Name) error {
		for _, r := range recs {
			r.Zone = placeOf(places, projectID, r.FQDN).Key
		}
		items, err = e.list(ctx, projectID, owner, places, recs, old, dry)
		return err
	}
	if !dry {
		err = e.owned(ctx, projectID, projectID, owner, names, "", func(ctx context.Context, places func() ([]Place, error), old []*Name) error {
			list, err := places()
			if err != nil {
				return err
			}
			return run(ctx, list, old)
		})
		return items, err
	}
	places, err := e.Places(ctx, projectID)
	if err != nil {
		return nil, err
	}
	old, err := e.rowsOf(ctx, projectID, owner)
	if err != nil {
		return nil, err
	}
	err = run(ctx, places, old)
	return items, err
}

// list makes recs the records of an owner who has the rows old.
func (e *Engine) list(ctx context.Context, projectID, owner string, places []Place, recs, old []*Name, dry bool) ([]Item, error) {
	asked := slices.Clone(recs)
	slices.SortStableFunc(recs, func(x, y *Name) int { return rank(x) - rank(y) })
	areas := map[string]*area{}
	var order []*area
	var gone []string // the project has the zone no more: nothing can be taken out there
	for _, r := range slices.Concat(recs, old) {
		if areas[r.Zone] != nil {
			continue
		}
		p, ok := placeOfRow(places, r)
		if !ok {
			gone = append(gone, r.ID)
			continue
		}
		a, err := e.open(ctx, p, projectID, dry)
		if err != nil {
			return nil, err
		}
		areas[r.Zone], order = a, append(order, a)
	}

	// The whole list is stored before anything is written, or none of it: nobody, the sweep neither, goes by half of it.
	done := map[*Name]*Name{} // the row of each wanted record
	var left []*Name          // the rows of what is not wanted any more
	store := func(ctx context.Context) error {
		for _, a := range order {
			for _, n := range a.rows {
				if n.ProjectID != projectID || n.Owner != owner ||
					slices.ContainsFunc(recs, func(r *Name) bool { return r.Zone == a.Key && r.sameRecord(n) }) {
					continue
				}
				if len(recs) > 0 && len(n.Want) > 0 && !a.elsewhere() {
					n.retire()
				} else {
					n.Want, n.State, n.Old = []string{}, Waiting, false
				}
				if err := e.save(ctx, a, n); err != nil {
					return err
				}
				left = append(left, n)
			}
		}
		for _, r := range recs {
			n, err := e.put(ctx, areas[r.Zone], owner, r)
			if err != nil {
				return err
			}
			done[r] = n
		}
		if dry {
			return nil
		}
		for _, id := range gone {
			if _, err := e.Store.DeleteByID(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}
	var err error
	if dry {
		err = store(ctx)
	} else {
		err = e.Store.DB().WithTx(ctx, store)
	}
	if err != nil {
		return nil, err
	}

	// Addresses and aliases first, since another record can depend on them, and mail last.
	var wanted []*Name
	for _, r := range recs {
		wanted = append(wanted, done[r])
	}
	for _, a := range order {
		if err := e.look(ctx, a, slices.DeleteFunc(slices.Clone(wanted), func(n *Name) bool { return n.Zone != a.Key })); err != nil {
			return nil, err
		}
	}
	for _, n := range wanted {
		if err := e.step(ctx, areas[n.Zone], n, othersReady(n, wanted)); err != nil {
			return nil, err
		}
	}
	for _, n := range left {
		a := areas[n.Zone]
		if !slices.Contains(a.rows, n) { // it went with the record that took its place
			continue
		}
		if n.Old && over(n, wanted) {
			n.Want = []string{}
		}
		if len(n.Want) == 0 {
			if err := e.step(ctx, a, n, true); err != nil && !errors.Is(err, errRowGone) {
				return nil, err
			}
		}
	}
	items := make([]Item, len(asked))
	for i, r := range asked {
		items[i] = done[r].todo()
	}
	return items, nil
}

// othersReady says whether every wanted record of the owner but its MX records stands. Only an MX record waits for that.
func othersReady(n *Name, wanted []*Name) bool {
	return n.Type != "MX" || !slices.ContainsFunc(wanted, func(o *Name) bool { return o.Type != "MX" && o.State != Ready })
}

// over says whether a record that its owner does not want any more may go: what takes its place stands. While his mail has not moved
// all his old addresses stay, because one of them can be that of the old mail host.
func over(n *Name, wanted []*Name) bool {
	leads := func(x *Name) bool { return slices.Contains(swappable, x.Type) }
	return !slices.ContainsFunc(wanted, func(o *Name) bool {
		instead := o.FQDN == n.FQDN && (o.sameRecord(n) || leads(o) && leads(n) || o.Type == "CNAME" || n.Type == "CNAME")
		return o.State != Ready && (instead || o.Type == "MX" && leads(n))
	})
}

// wantedOf are the rows of what the owner of n wants now.
func (e *Engine) wantedOf(ctx context.Context, n *Name) ([]*Name, error) {
	rows, err := e.rowsOf(ctx, n.ProjectID, n.Owner)
	return slices.DeleteFunc(rows, func(o *Name) bool { return o.Old || len(o.Want) == 0 }), err
}

// Items are the tasks of what an owner wants, as the last look at each record left them. Ensure's answer is that of its own
// time: the sweep goes on with the records after it. MX records come last.
func (e *Engine) Items(ctx context.Context, projectID, owner string) ([]Item, error) {
	rows, err := e.wantedOf(ctx, &Name{ProjectID: projectID, Owner: owner})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(rows, func(x, y *Name) int {
		return cmp.Or(rank(x)-rank(y), strings.Compare(x.FQDN, y.FQDN), strings.Compare(x.Type, y.Type), strings.Compare(x.ID, y.ID))
	})
	items := make([]Item, len(rows))
	for i, n := range rows {
		items[i] = n.todo()
	}
	return items, nil
}

func rank(n *Name) int {
	switch {
	case n.Type == "MX":
		return 2
	case slices.Contains(swappable, n.Type):
		return 0
	}
	return 1
}

// AddTXT puts one value beside the others at a name. An error says that it is not known to stand there; a value that cannot be
// written, because the domain is elsewhere or an alias stands at the name, is an item. Not for an owner that uses Ensure.
func (e *Engine) AddTXT(ctx context.Context, projectID, owner, fqdn, value string) (Item, error) {
	return e.addTXT(ctx, projectID, projectID, owner, fqdn, value)
}

// addTXT is AddTXT that the project by asked for: a proof of its own can stand in the zone of the site.
func (e *Engine) addTXT(ctx context.Context, by, projectID, owner, fqdn, value string) (Item, error) {
	recs, err := records([]Want{{FQDN: fqdn, Type: "TXT", Values: []string{powerdns.Content("TXT", value)}, TTL: 60}})
	if err != nil {
		return Item{}, err
	}
	rec := recs[0]
	if rec.Kind != "" {
		return Item{}, httpx.BadRequest("There can be only one such value at a name. Ask for it with Ensure")
	}
	var item Item
	err = e.owned(ctx, by, projectID, owner, []string{rec.FQDN}, rec.FQDN, func(ctx context.Context, places func() ([]Place, error), rows []*Name) error {
		// His other values, also those in a zone that held the name before: the sweep takes them out there when they stand here.
		var want []string
		for _, n := range rows {
			for _, v := range n.Want {
				if n.sameRecord(rec) && v != rec.Want[0] && !slices.Contains(want, v) {
					want = append(want, v)
				}
			}
		}
		rec.Want = append(want, rec.Want[0])
		list, err := places()
		if err != nil {
			return err
		}
		a, err := e.open(ctx, placeOf(list, projectID, rec.FQDN), projectID, false)
		if err != nil {
			return err
		}
		n, err := e.put(ctx, a, owner, rec)
		if err != nil {
			return err
		}
		if err := e.look(ctx, a, []*Name{n}); err != nil {
			return err
		}
		err = e.step(ctx, a, n, true)
		item = n.todo()
		return err
	})
	if err == nil && item.State == Failed {
		err = httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, downMessage)
	}
	return item, err
}

// ErrStillWanted: the value is on the list of its owner as before, so nobody takes it out before RemoveTXT is asked again.
var ErrStillWanted = errors.New("the DNS value is not given up yet")

// RemoveTXT takes out one value of AddTXT, unless another owner has it too or it stood there before. An error says that it may
// still stand there. A value that is not there is no error. That nobody wants the value is stored before anything else is asked: after
// that the sweep takes it out, whatever becomes of this call. ErrStillWanted: it did not get so far.
func (e *Engine) RemoveTXT(ctx context.Context, projectID, owner, fqdn, value string) error {
	return e.removeTXT(ctx, projectID, projectID, owner, fqdn, value)
}

// removeTXT is RemoveTXT that the project by asked for.
func (e *Engine) removeTXT(ctx context.Context, by, projectID, owner, fqdn, value string) error {
	name, err := cleanName(fqdn)
	if err != nil {
		return err
	}
	given := false
	err = e.owned(ctx, by, projectID, owner, nil, name, func(ctx context.Context, places func() ([]Place, error), rows []*Name) error {
		rows = slices.DeleteFunc(rows, func(r *Name) bool { return r.FQDN != name || r.Type != "TXT" })
		for _, r := range rows {
			if i := slices.Index(r.Want, value); i >= 0 {
				r.Want = slices.Delete(r.Want, i, i+1)
				r.end(verdict{state: Waiting})
				if err := e.save(ctx, &area{}, r); err != nil && !errors.Is(err, errRowGone) {
					return err
				}
			}
		}
		given = true
		if len(rows) == 0 {
			return nil
		}
		list, err := places()
		if err != nil {
			return err
		}
		for _, r := range rows {
			p, ok := placeOfRow(list, r)
			if !ok {
				if len(r.Values)+len(r.Writing) > 0 {
					slog.Warn("dns names: a record stays in a zone that is not here any more", "project", projectID, "zone", r.Zone, "record", r.FQDN, "values", r.Values)
				}
				if _, err := e.Store.DeleteByID(ctx, r.ID); err != nil {
					return err
				}
				continue
			}
			a, err := e.open(ctx, p, projectID, false)
			if err != nil {
				return err
			}
			n := a.byID(r.ID)
			if n == nil {
				continue
			}
			if err := e.look(ctx, a, []*Name{n}); err != nil {
				return err
			}
			if err := e.step(ctx, a, n, true); err != nil && !errors.Is(err, errRowGone) {
				return err
			}
			have, _, _ := n.in(a.live)
			if a.byID(n.ID) != nil && (n.State == Failed && (len(n.Want) == 0 || n.holds(value)) || slices.Contains(have, value) && n.wrote(value)) {
				return httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, n.Message)
			}
		}
		return nil
	})
	if err != nil && !given {
		err = fmt.Errorf("%w: %w", ErrStillWanted, err)
	}
	return err
}

// PutBack writes what stood at a name before the portal replaced it, if the portal's own record is still there. What else the owner has
// at the name goes in the same change when the two cannot stand together, such as the second address beside an alias that comes
// back. The answer is every record that was taken out, the asked one first. All of them are a conflict afterwards, so nothing takes
// the name again without being told to.
func (e *Engine) PutBack(ctx context.Context, projectID, id string) ([]NameView, error) {
	places, err := e.Places(ctx, projectID)
	if err != nil {
		return nil, err
	}
	var row Name
	if found, err := e.Store.Get(ctx, id, &row); err != nil {
		return nil, err
	} else if !found || row.ProjectID != projectID {
		return nil, httpx.NotFound("DNS name not found")
	}
	p, ok := placeOfRow(places, &row)
	if !ok || p.Backend == nil && p.Err == nil {
		return nil, conflict("The portal replaced nothing with this record")
	}
	var views []NameView
	err = e.at(ctx, p, projectID, func(ctx context.Context, a *area) error {
		n := a.byID(id)
		if n == nil || !n.same(&row) {
			return httpx.NotFound("DNS name not found")
		}
		if len(n.Replaced) == 0 {
			for _, o := range a.rows {
				if n.neighbour(o) && slices.ContainsFunc(o.Replaced, func(s powerdns.RRSet) bool { return n.blocks(s.Type) }) {
					return conflict(fmt.Sprintf("What stood here before comes back with the %s record of this name. Put that one back", o.Type))
				}
			}
			return conflict("The portal replaced nothing with this record")
		}
		if err := a.reserved(n.FQDN, n.Type); err != nil {
			return err
		}
		if a.err != nil {
			return a.err
		}
		if held := unsettled(a.rows, n.FQDN); held != "" {
			return conflict(held)
		}
		changes := a.without(n)
		if len(changes) == 0 {
			return conflict("The record was changed since. Nothing was put back")
		}
		back := n.Replaced
		if n.Kind == spf { // from an SPF line only the portal's part goes: it may have been edited since
			back = slices.DeleteFunc(slices.Clone(back), func(s powerdns.RRSet) bool { return s.Type == n.Type })
		}
		taken := []*Name{n}
		for _, o := range a.rows {
			if n.neighbour(o) && slices.ContainsFunc(back, func(s powerdns.RRSet) bool { return o.blocks(s.Type) }) {
				taken, changes = append(taken, o), append(changes, a.without(o)...)
			}
		}
		// What is left at the name is not this owner's, or not as the portal wrote it.
		for _, s := range after(a.live, changes) {
			s.Records = slices.DeleteFunc(slices.Clone(s.Records), func(r powerdns.Record) bool { return r.Disabled })
			if len(s.Records) > 0 && strings.EqualFold(s.Name, n.FQDN+".") && slices.ContainsFunc(back, func(b powerdns.RRSet) bool {
				return !beside(b.Type, s.Type) || b.Type == s.Type && b.Type != n.Type && !sameSet(values(b), values(s))
			}) {
				return conflict(fmt.Sprintf("The %s record %s stands at this name now and is in the way. Nothing was put back. Remove it first",
					s.Type, strings.Join(values(s), ", ")))
			}
		}
		for _, s := range back {
			changes = append(changes, powerdns.Change{Name: s.Name, Type: s.Type, TTL: s.TTL, Add: values(s), Proxied: proxied(s)})
		}
		if a.wholeSets() {
			now := time.Now().UTC()
			n.Sent, n.SentAt = powerdns.Apply(a.live, changes), &now
			if err := e.save(ctx, a, n); err != nil {
				return err
			}
		}
		_, err := a.Backend.Change(ctx, a.live, changes)
		if answered(err) && n.Sent != nil {
			if n.Sent = nil; err != nil {
				return errors.Join(err, e.save(ctx, a, n))
			}
		}
		if err != nil {
			return err
		}
		for _, o := range taken {
			o.Values, o.IDs, o.Added, o.Writing, o.Replaced, o.Replace = nil, nil, nil, nil, nil, nil
			o.end(refuse("What stood here before was put back"))
			views = append(views, o.view())
			if err := e.save(ctx, a, o); err != nil {
				return err
			}
		}
		return nil
	})
	return views, err
}

// same: the row that stands under the id of o now is still that one. The id of a record with one owner goes on to the next owner, of any
// project.
func (n *Name) same(o *Name) bool {
	return n.ProjectID == o.ProjectID && n.Owner == o.Owner && n.Zone == o.Zone
}

// neighbour: another record of the same owner at the same name.
func (n *Name) neighbour(o *Name) bool {
	return o != n && o.ProjectID == n.ProjectID && o.Owner == n.Owner && o.FQDN == n.FQDN
}

// blocks says whether the row's record has to go before a record of type typ comes back at its name.
func (n *Name) blocks(typ string) bool {
	return !beside(n.Type, typ) || n.Type == typ && slices.Contains(swappable, typ)
}

// Edit runs a customer's own change of one name and type of a zone under the zone's lock. write gets the zone and the rule that keeps what
// the portal wrote there: a shared record keeps the portal's values beside his, one with an owner is refused. kept are the
// values that stayed although he did not send them.
func (e *Engine) Edit(ctx context.Context, p Place, projectID string, write func(context.Context, Backend, powerdns.Merge) error) (kept []string, err error) {
	err = e.lock(ctx, projectID, groupsOf([]string{p.Key}), []string{zoneLock(p.Key)}, func(ctx context.Context) error {
		p, err := e.now(ctx, p, projectID)
		if err == nil {
			err = p.Err
		}
		if err != nil {
			return err
		}
		var rows, changed []*Name
		if err := e.Store.Find(ctx, pgdoc.M{"zone": p.Key}, &rows); err != nil {
			return err
		}
		_, whole := p.Backend.(WholeSets)
		var mark *Name // it says what he sent, while that may still arrive
		var his, before []*Name
		save := func(rows []*Name) error {
			for _, n := range rows {
				if err := e.save(ctx, &area{}, n); err != nil && !errors.Is(err, errRowGone) {
					return err
				}
			}
			return nil
		}
		if slices.ContainsFunc(rows, func(n *Name) bool { return len(n.Sent) > 0 }) {
			live, err := p.Backend.Records(ctx)
			if err == nil {
				err = save(landed(rows, live))
			}
			if err != nil {
				return err
			}
		}
		if err := write(ctx, p.Backend, func(was, set powerdns.RRSet) (out powerdns.RRSet, err error) {
			if err := p.reserved(nameOf(set), set.Type); err != nil {
				return set, err
			}
			if held := unsettled(rows, nameOf(set)); held != "" {
				return set, conflict(held)
			}
			know(rows, []powerdns.RRSet{was})
			for _, n := range rows {
				old := *n
				if n.FQDN == nameOf(set) && n.Type == set.Type && n.disown(was, set) {
					his, before = append(his, n), append(before, &old)
				}
			}
			if out, kept, changed, err = merge(projectID, was, set, rows); err != nil {
				return set, err
			}
			// The set he sends holds what the portal keeps there: when it arrives late, that would be back with nobody to take it out.
			if i := slices.IndexFunc(rows, func(n *Name) bool { return n.FQDN == nameOf(set) && n.Type == set.Type }); whole && i >= 0 {
				now, sent := time.Now().UTC(), out
				if out.TTL == was.TTL && sameSet(values(out), values(was)) {
					sent.TTL = -1
				}
				old := *rows[i]
				mark = rows[i]
				if mark.Sent, mark.SentAt = []powerdns.RRSet{sent}, &now; !slices.Contains(his, mark) {
					his, before = append(his, mark), append(before, &old)
				}
			}
			// What becomes his is stored as his before it is written: no crash may leave it as the portal's.
			return out, save(his)
		}); err != nil {
			if answered(err) { // a clear no: nothing became his
				if err := save(before); err != nil {
					slog.Warn("dns names: a refused edit", "zone", p.Key, "err", err)
				}
			}
			return err
		}
		if mark != nil {
			if mark.Sent = nil; !slices.ContainsFunc(changed, func(n *Name) bool { return n.ID == mark.ID }) {
				changed = append(changed, mark)
			}
		}
		return save(changed)
	})
	return kept, err
}

func nameOf(s powerdns.RRSet) string { return strings.TrimSuffix(strings.ToLower(s.Name), ".") }

// merge is the rule of Edit for a customer of a project. changed are the rows as they are after the write.
func merge(projectID string, was, set powerdns.RRSet, rows []*Name) (out powerdns.RRSet, kept []string, changed []*Name, err error) {
	name, remove := nameOf(set), len(set.Records) == 0
	have := map[string]powerdns.Record{}
	for _, r := range was.Records {
		if !r.Disabled {
			have[powerdns.Canonical(set.Type, r.Content)] = r
		}
	}
	asked := func(v string) bool {
		return slices.ContainsFunc(set.Records, func(r powerdns.Record) bool { return powerdns.Canonical(set.Type, r.Content) == v })
	}
	held := func(n *Name) error {
		if n.ProjectID != projectID { // of whom, or for what, is not for this one to know
			return conflict(fmt.Sprintf("Another project here looks after the %s record of %s", n.Type, name))
		}
		return conflict(fmt.Sprintf("The %s record of %s belongs to %s. Change it there", n.Type, name, n.Owner)).(*httpx.HTTPError).
			WithDetails(map[string]string{"owner": n.Owner, "nameId": n.ID})
	}
	for _, n := range rows {
		if n.FQDN != name || n.Type != set.Type {
			continue
		}
		has, _, _ := n.in([]powerdns.RRSet{was})
		stand := n.standing(has)
		if len(stand) == 0 {
			continue // it waits, or it stands in a conflict: the record is the customer's
		}
		his, _, _ := n.in([]powerdns.RRSet{set})
		released := len(n.Want) == 0 // it only waits for the server: nobody needs it any more
		switch {
		case n.Kind != "" && len(his) == 1 && his[0] == stand[0]:
			continue
		case n.Kind == spf && len(his) > 1:
			return set, nil, nil, conflict("Only one SPF record can stand at a name: with two, mail servers act as if there were none")
		case n.Kind == spf && len(his) == 1: // his line, with the portal's part in it
			line, part := his[0], n.Added
			if len(part) == 0 && n.wrote(stand[0]) {
				part = spfTerms(stand[0])
			}
			var missing []string
			if !released {
				missing = slices.DeleteFunc(spfTerms(n.Want[0]), func(t string) bool { return hasTerm(line, t) })
			}
			line = spfWith(line, missing)
			part = slices.DeleteFunc(slices.Concat(part, missing), func(t string) bool { return !hasTerm(line, t) })
			slices.Sort(part)
			i := slices.IndexFunc(set.Records, func(r powerdns.Record) bool { return kindOf(n.Type, powerdns.Canonical(n.Type, r.Content)) == spf })
			set.Records[i].Content = powerdns.Content(n.Type, line)
			after := *n
			after.Added = slices.Compact(part)
			after.Values, after.Writing = []Value{{Text: line, Found: len(part) == 0}}, nil
			kept, changed = append(kept, missing...), append(changed, &after)
			continue
		case released:
			continue
		case n.single() && (n.Kind == "" || len(his) > 0):
			return set, nil, nil, held(n)
		}
		for _, v := range stand {
			if asked(v) {
				continue
			}
			set.Records = append(set.Records, have[v])
			kept = append(kept, v)
			// He does not want it any more: it goes with the last owner, also when it was his.
			if i := slices.Index(n.Values, Value{Text: v, Found: true}); i >= 0 {
				after := *n
				after.Values = slices.Clone(n.Values)
				after.Values[i].Found = false
				changed = append(changed, &after)
			}
		}
	}
	if set.TTL == 0 {
		set.TTL = was.TTL
	}
	if remove && len(kept) > 0 && sameSet(values(set), values(was)) {
		return set, nil, nil, conflict("What stands at this name is needed by something in the project that is in use. Remove it there")
	}
	return set, kept, changed, nil
}

// Disconnect ends the portal's work in a zone of a project. With remove, which deletes the zone, everything in it goes;
// without it the portal takes out its own values one by one and leaves the zone alone. The names that are still wanted become
// to-dos for wherever the domain is served then. gone, when there is one, comes last and under the same lock: it takes the zone from
// the project. A zone that the project's token does not open any more is given up as it stands; the values left there are in the log.
// After any other error the project still has the zone, and the sweep writes again what was taken out before it.
func (e *Engine) Disconnect(ctx context.Context, p Place, projectID string, remove, gone func(context.Context) error) error {
	return e.at(ctx, p, projectID, func(ctx context.Context, a *area) error {
		if remove != nil {
			if err := remove(ctx); err != nil {
				return err
			}
		} else if a.err != nil && !errors.Is(a.err, powerdns.ErrZone) && !errors.Is(a.err, ErrToken) {
			return a.err
		}
		for _, n := range slices.Clone(a.rows) {
			if n.ProjectID != projectID {
				continue
			}
			if remove == nil {
				if changes := a.without(n); a.err == nil && len(changes) > 0 {
					if live, err := a.Backend.Change(ctx, a.live, changes); errors.Is(err, ErrToken) {
						a.err = err
					} else if errors.Is(err, errChanged) { // others may be taken out already
						return conflict("Somebody changed a record of this domain at Cloudflare at the same moment. The domain is still connected. Try again")
					} else if err != nil {
						return err
					} else {
						a.live = live
					}
				}
				if errors.Is(a.err, ErrToken) && len(n.Values)+len(n.Writing) > 0 {
					slog.Warn("dns names: a record stays in a zone that is disconnected, its token does not work", "project", projectID, "zone", a.Key,
						"record", n.FQDN, "type", n.Type, "values", n.Values)
				}
			}
			if err := e.rehome(ctx, n, projectID); err != nil {
				return err
			}
			a.rows = slices.DeleteFunc(a.rows, func(o *Name) bool { return o == n })
		}
		if gone != nil {
			return gone(ctx)
		}
		return nil
	}, elsewhere+projectID)
}

// rehome moves a row out of a zone the project has no more. The sweep looks at it next. The caller has the locks of both zones.
func (e *Engine) rehome(ctx context.Context, n *Name, projectID string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeLimit)
	defer cancel()
	return e.Store.DB().WithTx(ctx, func(tc context.Context) error {
		if ok, err := e.Store.DeleteByID(tc, n.ID); err != nil || !ok || len(n.Want) == 0 || n.Old {
			return err
		}
		to := Name{Zone: elsewhere + projectID, ProjectID: projectID, Owner: n.Owner, FQDN: n.FQDN, Type: n.Type, Kind: n.Kind, Want: n.Want,
			TTL: n.TTL, State: Waiting, Message: "The zone that held this record is not in this project any more", CreatedAt: n.CreatedAt}
		rows, err := e.rowsOf(tc, projectID, n.Owner)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(rows, func(o *Name) bool { return o.Zone == to.Zone && o.sameRecord(&to) && len(o.Want) > 0 }) {
			return nil // asked for since, and so newer
		}
		to.ID = to.key(projectID + "/" + n.Owner)
		return e.Store.Upsert(tc, to.ID, &to)
	})
}

// Sweep goes on with what does not stand yet in the zones of a group, and looks once an hour whether the rest still does. Each group is a
// job of its own with its own rows, so that a server that hangs keeps no name in the other waiting.
func (e *Engine) Sweep(ctx context.Context, group string) {
	ctx, cancel := context.WithTimeout(ctx, sweepLimit)
	defer cancel()
	now := time.Now().UTC()
	ago := func(d time.Duration) pgdoc.M { return pgdoc.M{"$lt": now.Add(-d)} }
	var due []*Name
	// One that nobody has looked at yet comes first: last, it would never have its turn while more are due than one run reads.
	if err := e.Store.Find(ctx, pgdoc.M{"zone": pgdoc.M{"$regex": zonesOf[group]}, "$or": []pgdoc.M{
		{"checkedAt": nil},
		{"checkedAt": ago(time.Hour)},
		// Every minute at first; a to-do that nobody does for a day only every ten.
		{"state": pgdoc.M{"$ne": Ready}, "checkedAt": ago(10 * time.Minute)},
		{"state": pgdoc.M{"$ne": Ready}, "createdAt": pgdoc.M{"$gt": now.Add(-24 * time.Hour)}, "checkedAt": ago(50 * time.Second)},
		{"state": Failed, "checkedAt": ago(50 * time.Second)},
		{"old": true, "checkedAt": ago(50 * time.Second)},
		{"sent": pgdoc.M{"$exists": true}, "checkedAt": ago(50 * time.Second)},
	}}, &due, pgdoc.Sort(pgdoc.SortKey{Field: "checkedAt", Kind: pgdoc.KTime, NullsFirst: true}), pgdoc.Limit(sweepRows)); err != nil {
		slog.Error("dns names: sweep", "err", err)
		return
	}
	type work struct{ project, zone string }
	rows, order := map[work][]*Name{}, []work{}
	for _, n := range due {
		w := work{n.ProjectID, n.Zone}
		if rows[w] == nil {
			order = append(order, w)
		}
		rows[w] = append(rows[w], n)
	}
	places := map[string][]Place{}
	for _, w := range order {
		if ctx.Err() != nil {
			return
		}
		list, known := places[w.project]
		if !known {
			var err error
			if list, err = e.Places(ctx, w.project); errors.Is(err, ErrNoProject) {
				_, err = e.Store.DeleteMany(ctx, pgdoc.M{"projectId": w.project})
				if err == nil {
					continue
				}
			}
			if err != nil {
				slog.Warn("dns names: sweep: the zones of a project cannot be read", "project", w.project, "err", err)
				continue
			}
			places[w.project] = list
		}
		if err := e.sweepZone(ctx, w.project, list, rows[w]); err != nil && !errors.Is(err, ErrNoZone) { // next time without it
			slog.Warn("dns names: sweep", "project", w.project, "zone", w.zone, "err", err)
		}
	}
}

// sweepZone goes on with due, rows of a project in one zone. They and places were read before the lock: a name may have another owner by
// then, also in another project that has the same zone.
func (e *Engine) sweepZone(ctx context.Context, projectID string, places []Place, due []*Name) error {
	from, ok := placeOfRow(places, due[0])
	if !ok { // the project has the zone no more
		return e.lock(ctx, projectID, groupsOf([]string{due[0].Zone}), []string{zoneLock(due[0].Zone), zoneLock(elsewhere + projectID)}, func(ctx context.Context) error {
			places, err := e.Places(ctx, projectID)
			if err != nil {
				return err
			}
			if _, ok := placeOfRow(places, due[0]); ok {
				return nil // it has it again
			}
			for _, d := range due {
				var n Name
				if found, err := e.Store.Get(ctx, d.ID, &n); err != nil {
					return err
				} else if found && n.same(d) {
					if err := e.rehome(ctx, &n, projectID); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	slices.SortStableFunc(due, func(x, y *Name) int { return rank(x) - rank(y) })
	for _, n := range due {
		// A zone that was added since holds the name now.
		if to := placeOf(places, projectID, n.FQDN); to.Key != n.Zone && !n.Old && len(n.Want) > 0 {
			if err := e.move(ctx, projectID, to, n); err != nil {
				return err
			}
		}
	}
	return e.at(ctx, from, projectID, func(ctx context.Context, a *area) error {
		var rows []*Name
		for _, d := range due {
			if n := a.byID(d.ID); n != nil && n.same(d) {
				rows = append(rows, n)
			}
		}
		if err := e.look(ctx, a, rows); err != nil {
			return err
		}
		for _, n := range rows {
			if !slices.Contains(a.rows, n) { // it went with the record that took its place
				continue
			}
			var wanted []*Name
			if n.Old || n.Type == "MX" {
				var err error
				if wanted, err = e.wantedOf(ctx, n); err != nil {
					return err
				}
			}
			if n.Old && over(n, wanted) {
				n.Want = []string{}
			}
			if err := e.step(ctx, a, n, othersReady(n, wanted)); err != nil && !errors.Is(err, errRowGone) {
				return err
			}
		}
		return nil
	})
}

// move gives a name to another zone of the project. Where it was it stays as an old one, until the new one stands (over). When that zone is
// of the other group only the rows change here, and the sweep of that group calls the server.
func (e *Engine) move(ctx context.Context, projectID string, to Place, d *Name) error {
	other := groupOf(to.Key) != groupOf(d.Zone)
	return e.lock(ctx, projectID, groupsOf([]string{d.Zone}), []string{zoneLock(to.Key), zoneLock(d.Zone)}, func(ctx context.Context) error {
		to, err := e.now(ctx, to, projectID)
		if err != nil {
			return err
		}
		if other {
			to.Backend = nil
		}
		a, err := e.open(ctx, to, projectID, false)
		if err != nil {
			return err
		}
		var row Name
		if found, err := e.Store.Get(ctx, d.ID, &row); err != nil || !found || !row.same(d) || row.Old || len(row.Want) == 0 {
			return err
		}
		var n *Name
		if err := e.Store.DB().WithTx(ctx, func(ctx context.Context) (err error) {
			if i := slices.IndexFunc(a.rows, func(o *Name) bool {
				return o.ProjectID == projectID && o.Owner == row.Owner && o.sameRecord(&row) && !o.Old && len(o.Want) > 0
			}); i >= 0 {
				n = a.rows[i] // asked for since, and so newer
			} else if n, err = e.put(ctx, a, row.Owner, &row); err != nil {
				return err
			}
			if strings.HasPrefix(row.Zone, elsewhere) { // there the portal wrote nothing
				_, err = e.Store.DeleteByID(ctx, row.ID)
				return err
			}
			row.retire()
			_, err = e.Store.Replace(ctx, row.ID, &row)
			return err
		}); err != nil || other {
			return err
		}
		if err := e.look(ctx, a, []*Name{n}); err != nil {
			return err
		}
		wanted, err := e.wantedOf(ctx, n)
		if err != nil {
			return err
		}
		return e.step(ctx, a, n, othersReady(n, wanted))
	})
}

// NameView is a row as the API answers it: the to-do, and what it is about.
type NameView struct {
	Item
	Name   string   `json:"name"`
	Type   string   `json:"type"`
	Owner  string   `json:"owner"`
	Wanted []string `json:"wanted"`
	TTL    int      `json:"ttl"`
	// Replaced is what PutBack would write.
	Replaced []powerdns.RRSet `json:"replaced,omitempty"`
}

func (n *Name) view() NameView {
	return NameView{Item: n.todo(), Name: n.FQDN, Type: n.Type, Owner: n.Owner, Wanted: n.Want, TTL: n.TTL, Replaced: n.Replaced}
}

// List is what the owners of a project want, by name.
func (e *Engine) List(ctx context.Context, projectID string) ([]NameView, error) {
	var rows []*Name
	if err := e.Store.Find(ctx, pgdoc.M{"projectId": projectID}, &rows, pgdoc.Sort(pgdoc.Asc("fqdn"), pgdoc.Asc("type"), pgdoc.Asc("owner"))); err != nil {
		return nil, err
	}
	out := []NameView{}
	for _, n := range rows {
		if len(n.Want) > 0 {
			out = append(out, n.view())
		}
	}
	return out, nil
}

// Managed says which values of a set the portal wrote or relies on, and for whom.
type Managed struct {
	NameID string   `json:"nameId,omitempty"`
	Owner  string   `json:"owner"`
	Values []string `json:"values"`
}

// Set is a record set with what the portal wrote in it.
type Set struct {
	powerdns.RRSet
	Managed []Managed `json:"managed,omitempty"`
}

// otherProject is the Managed.Owner that a project sees of what the portal does in the same zone for another one, or for the site.
const otherProject = "another project"

// Mark says to a project which values of a zone's sets the portal looks after.
func (e *Engine) Mark(ctx context.Context, p Place, projectID string, sets []powerdns.RRSet) ([]Set, error) {
	var rows []*Name
	if err := e.Store.Find(ctx, pgdoc.M{"zone": p.Key}, &rows, pgdoc.Sort(pgdoc.Asc("owner"))); err != nil {
		return nil, err
	}
	out := make([]Set, len(sets))
	for i, s := range sets {
		out[i].RRSet = s
		for _, n := range rows {
			if n.Type != s.Type || !strings.EqualFold(n.FQDN+".", s.Name) {
				continue
			}
			m := Managed{NameID: n.ID, Owner: n.Owner}
			if n.ProjectID != projectID {
				m = Managed{Owner: otherProject}
			}
			have, _, _ := n.in([]powerdns.RRSet{s})
			m.Values = n.standing(have)
			if len(m.Values) > 0 {
				out[i].Managed = append(out[i].Managed, m)
			}
		}
	}
	return out, nil
}
