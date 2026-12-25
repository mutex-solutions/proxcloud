package dnsnames

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// door.go: the way of a certificate's proof into the DNS, a TXT value at a challenge name (_acme-challenge.<domain>). A project gets it
// there through its own zone, by a CNAME record that it made at the challenge name, or because the domain is a name this cloud gave to
// something it has. For the last two the site writes, in its own zone, so which way is open is asked again before each proof and never
// taken from the caller.

// The ways of a Door.
const (
	ByAlias = "cname" // a CNAME record at the challenge name leads to the project's own label in the site's zone
	ByZone  = "zone"  // a zone of the project holds the name
	ByName  = "name"  // the site gave the name to a server or a load balancer of the project
)

// Door says how a project's proof gets to a challenge name.
type Door struct {
	Way    string // "": none is open
	At, As string // the name where the value is written, and whose record it is: the project's, or the Site's
	Place  string // Place.Key of the zone that holds At
	Zone   string // that zone, without the final dot
	// Ending is the site's, when the name lies below it. Nothing but ByName opens such a name.
	Ending string
	// Target is where a CNAME record at the challenge name has to lead: the label of this name for this project. "": the site has no zone.
	Target string
	// Leads is where a CNAME record there leads instead, and Looked that a resolver answered.
	Leads  string
	Looked bool
	// Problem is why nothing can be written there now, although the way is open. OfToken: another token for the zone could.
	Problem string
	OfToken bool
	// Token and CheckedAt are those of the Place.
	Token     string
	CheckedAt time.Time
	// Unserved is a zone of the project that holds the name and is no way: the domain names other servers (Shows) than those of the zone
	// (Servers), so no authority would see what is written there.
	Unserved, Servers, Shows string
}

// Look is how closely Doors looks.
type Look int

const (
	AtRows   Look = iota // at the rows alone
	AtPublic             // also into the public DNS: at the CNAME records, and at who serves the domains
	AtZones              // and into the zones, for what stands in the way
)

// lookLimit is for all questions of one call to the public DNS.
const lookLimit = 5 * time.Second

// label names the place of the proofs of one challenge name for one project. It is made of the two and stored nowhere: the same at
// every call, also with a restored database, and nobody else's ever, since no two projects have one id, a deleted one neither.
func label(projectID, name string) string {
	sum := sha256.Sum256([]byte("dns-delegation\x00" + projectID + "\x00" + name))
	return hex.EncodeToString(sum[:16]) + ".acme."
}

// Doors says how the proofs of a project get to challenge names. A name the project may not write at is no error, and the answer is
// the same whether it is somebody else's or nobody's.
func (e *Engine) Doors(ctx context.Context, projectID string, names []string, look Look) (map[string]Door, error) {
	site, err := e.Places(ctx, Site)
	if err != nil {
		return nil, err
	}
	places, err := e.Places(ctx, projectID)
	if err != nil {
		return nil, err
	}
	site = slices.DeleteFunc(slices.Clone(site), func(p Place) bool { return p.Ending == "" })
	slices.SortFunc(site, func(a, b Place) int { return strings.Compare(a.Ending, b.Ending) }) // the target asked for is the same at every call
	doors, asked := map[string]Door{}, []string{}
	for _, name := range names {
		if _, twice := doors[name]; twice {
			continue
		}
		d := Door{}
		i := slices.IndexFunc(site, func(p Place) bool { return strings.HasSuffix(name, "."+p.Ending) })
		if i >= 0 && projectID != Site {
			d.Ending = site[i].Ending
			if given, err := e.given(ctx, projectID, site, strings.TrimPrefix(name, challenge)); err != nil {
				return nil, err
			} else if given {
				d.open(ByName, name, Site, placeOf(site, "", name))
			}
			doors[name] = d
			continue
		}
		if p := placeOf(places, projectID, name); !strings.HasPrefix(p.Key, elsewhere) {
			d.open(ByZone, name, projectID, p)
		}
		if len(site) > 0 {
			d.Target = label(projectID, name) + site[0].Ending
			asked = append(asked, name)
		}
		doors[name] = d
	}
	if look >= AtPublic {
		if err := e.lookPublic(ctx, projectID, site, places, asked, doors); err != nil {
			return nil, err
		}
	}
	if look >= AtZones {
		err = e.obstacles(ctx, doors)
	}
	return doors, err
}

func (d *Door) open(way, at, as string, p Place) {
	d.Way, d.At, d.As, d.Place, d.Zone, d.Token, d.CheckedAt = way, at, as, p.Key, strings.TrimSuffix(p.Name, "."), p.Token, p.CheckedAt
	d.Problem = p.NoWrite
	if p.Err != nil {
		d.Problem = failed(p.Err).message
	}
	d.OfToken = d.Problem != "" && p.Token != ""
}

// lookPublic opens the doors of the CNAME records that lead to the project's labels, and closes those to zones that nobody asks.
func (e *Engine) lookPublic(ctx context.Context, projectID string, site, places []Place, asked []string, doors map[string]Door) error {
	var asks []question
	for _, name := range asked {
		asks = append(asks, question{name, "CNAME"})
	}
	for _, d := range doors {
		if q := (question{d.Zone, "NS"}); d.Way == ByZone && !slices.Contains(asks, q) && len(placeOf(places, projectID, d.At).Servers) > 0 {
			asks = append(asks, q)
		}
	}
	if len(asks) == 0 {
		return nil
	}
	answers, err := e.public(ctx, projectID, asks)
	if err != nil {
		return err
	}
	served := map[string]bool{}
	for name, d := range doors {
		if d.Way != ByZone {
			continue
		}
		p, shows := placeOf(places, projectID, name), slices.Concat(answers[question{d.Zone, "NS"}]...)
		if _, known := served[p.Key]; !known {
			served[p.Key] = len(p.Servers) == 0 || answers[question{d.Zone, "NS"}] == nil || serves(ctx, p, shows)
		}
		if !served[p.Key] {
			slices.Sort(shows)
			doors[name] = Door{Target: d.Target, Unserved: d.Zone, Servers: strings.Join(p.Servers, ", "), Shows: strings.Join(slices.Compact(shows), ", ")}
		}
	}
	for _, name := range asked {
		var to []string
		for _, found := range answers[question{name, "CNAME"}] {
			to = append(to, strings.TrimSuffix(strings.Join(found, " "), "."))
		}
		if len(to) == 0 {
			continue
		}
		d := doors[name]
		d.Looked = true
		// Every resolver that answered has to say it: one of them may remember what stood there before.
		own := slices.ContainsFunc(site, func(p Place) bool { return to[0] == label(projectID, name)+p.Ending })
		if own && !slices.ContainsFunc(to, func(t string) bool { return t != to[0] }) {
			d.open(ByAlias, to[0], Site, placeOf(site, "", to[0]))
		} else if i := slices.IndexFunc(to, func(t string) bool { return t != "" && (!own || t != to[0]) }); i >= 0 {
			d.Leads = to[i]
		}
		doors[name] = d
	}
	return nil
}

// serves says whether one of the name servers that the public DNS shows for a zone is one of its own: by the settings here, or, since those
// may have changed after the zone was made, by the NS records at its top. When the zone cannot be read it is taken for served.
func serves(ctx context.Context, p Place, shows []string) bool {
	own := slices.Clone(p.Servers)
	if p.Backend != nil && !slices.ContainsFunc(shows, func(s string) bool { return slices.Contains(own, s) }) {
		ctx, cancel := context.WithTimeout(ctx, readLimit)
		defer cancel()
		sets, err := p.Backend.Records(ctx)
		if err != nil {
			return true
		}
		top, _ := powerdns.Find(sets, p.Name, "NS")
		for _, v := range values(top) {
			own = append(own, strings.TrimSuffix(v, "."))
		}
	}
	return slices.ContainsFunc(shows, func(s string) bool { return slices.Contains(own, s) })
}

// given says whether name is one that the site gave to a server or a load balancer which the project has now: the site's own address
// record at exactly this name, for that server. A row of the project itself at such a name says only that it asked for it.
func (e *Engine) given(ctx context.Context, projectID string, site []Place, name string) (bool, error) {
	var rows []*Name
	if e.Holder == nil {
		return false, nil
	}
	if err := e.Store.Find(ctx, pgdoc.M{"projectId": Site, "fqdn": name}, &rows); err != nil {
		return false, err
	}
	for _, n := range rows {
		if n.Type != "A" && n.Type != "AAAA" || n.Old || len(n.Want) == 0 || !slices.ContainsFunc(site, func(p Place) bool { return p.Key == n.Zone }) {
			continue
		}
		if holder, err := e.Holder(ctx, n.Owner); err != nil || holder == projectID {
			return err == nil, err
		}
	}
	return false, nil
}

type question struct{ name, typ string }

// public asks each resolver each question: one answer for each that gave one, empty for no record. A question that none of them answered
// is left out. That a wildcard further up leads elsewhere shows at a CNAME question too, and is in nobody's way.
func (e *Engine) public(ctx context.Context, projectID string, asks []question) (map[question][][]string, error) {
	resolvers, err := e.Resolvers(ctx, projectID)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, lookLimit)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	out, turn := map[question][][]string{}, make(chan struct{}, 16)
	for _, q := range asks {
		for _, r := range resolvers {
			wg.Go(func() {
				turn <- struct{}{}
				defer func() { <-turn }()
				found, _, err := ask(ctx, r, q.name, q.typ)
				if err != nil {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				out[q] = append(out[q], found)
			})
		}
	}
	wg.Wait()
	return out, nil
}

// obstacles notes on each open door why a value could not be written there now. It reads the zones, each once, and writes nothing.
func (e *Engine) obstacles(ctx context.Context, doors map[string]Door) error {
	wants, asked := map[string][]Want{}, map[string][]string{}
	for name, d := range doors {
		if d.Way != "" && d.Problem == "" {
			wants[d.As] = append(wants[d.As], Want{FQDN: d.At, Type: "TXT", Values: []string{"proof"}})
			asked[d.As] = append(asked[d.As], name)
		}
	}
	for as, list := range wants {
		items, err := e.Check(ctx, as, "", list)
		if err != nil {
			return err
		}
		for i, name := range asked[as] {
			if d := doors[name]; items[i].State != Ready {
				d.Problem, d.OfToken = items[i].Message, items[i].Message == ErrToken.Error() && d.Token != ""
				doors[name] = d
			}
		}
	}
	return nil
}

// Prove writes one value of a proof through a door that Doors just answered. An error says that it is not known to stand there. Work of
// others in the same zone is waited for as long as ctx lasts: the zone of the site is everybody's.
func (e *Engine) Prove(ctx context.Context, d Door, owner, value string) error {
	if d.Way == "" {
		return errors.New("no way is open to write this value")
	}
	for {
		item, err := e.AddTXT(ctx, d.As, owner, d.At, value)
		if says(err, busyZone, busyPortal) && ctx.Err() == nil {
			continue
		}
		if err == nil && item.State != Ready {
			err = errors.New(item.Message)
		}
		return err
	}
}

// Unprove gives up what Prove wrote for an owner at a challenge name, and takes it out, whichever door is open by now. ErrStillWanted: it did
// not get so far as to give it up. After any other error it is given up and may still stand in a zone of the project; when it stands in the
// site's, there is nothing its customer could do, and the sweep takes it out alone.
func (e *Engine) Unprove(ctx context.Context, projectID, owner, name, value string) error {
	var errs []error
	for _, as := range slices.Compact([]string{projectID, Site}) {
		rows, err := e.rowsOf(ctx, as, owner)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrStillWanted, err)
		}
		for _, n := range rows {
			if n.Type != "TXT" || n.FQDN != name && (as != Site || !strings.HasPrefix(n.FQDN, label(projectID, name))) {
				continue
			}
			err := e.RemoveTXT(ctx, as, owner, n.FQDN, value)
			switch {
			case errors.Is(err, ErrNoProject): // its rows go too
			case err != nil && as != projectID && !errors.Is(err, ErrStillWanted):
				slog.Warn("dns names: a proof stays in the site's zone until it can be taken out", "record", n.FQDN, "owner", owner, "err", err)
			default:
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// provingFor is how long a proof can stand while its order runs, with much room.
const provingFor = time.Hour

// Proving says whether proofs of certificates stand in a zone of the site, or may. The caller has SiteNames alone, so none is on its way
// there. One that could not be taken out for provingFor keeps nobody any more: it does no harm, and is named in the log.
func Proving(ctx context.Context, names *pgdoc.Store, zone string) (bool, error) {
	if err := names.Ensure(ctx); err != nil { // in a transaction a missing table is an error, not an empty one
		return false, err
	}
	var rows []*Name
	if err := names.Find(ctx, pgdoc.M{"zone": zone, "projectId": Site, "type": "TXT"}, &rows); err != nil {
		return false, err
	}
	rows = slices.DeleteFunc(rows, func(n *Name) bool { return !strings.HasPrefix(n.Owner, "cert/") })
	if slices.ContainsFunc(rows, func(n *Name) bool { return n.CreatedAt != nil && time.Since(*n.CreatedAt) < provingFor }) {
		return true, nil
	}
	for _, n := range rows {
		slog.Warn("dns names: a proof stays in a zone that the site gives up", "zone", zone, "record", n.FQDN, "values", n.Values)
	}
	return false, nil
}

// says whether err is one of these answers of the engine.
func says(err error, answers ...string) bool {
	he := (*httpx.HTTPError)(nil)
	return errors.As(err, &he) && slices.Contains(answers, he.Msg)
}
