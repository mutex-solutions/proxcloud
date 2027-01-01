package dnsnames

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// rules.go: what may be written at a name where something stands. Nothing here reads or writes.
//
// A name of type A, AAAA, CNAME, MX or PTR has one owner. TXT, CAA and SRV are shared: the values of several owners, and of
// people, stand side by side. The TXT texts of recordKinds are the exception: there may be one of each at a name.

// States of a record.
const (
	Ready    = "READY"    // it stands as wanted
	Waiting  = "WAITING"  // the portal cannot write there, or not yet: Item.Values is what to add
	Conflict = "CONFLICT" // something else stands there, and stays until somebody agrees
	Failed   = "ERROR"    // the DNS server did not do it, or did not say; tried again by the sweep
)

const spf = "v=spf1"

var (
	oneOwner = []string{"A", "AAAA", "CNAME", "MX", "PTR"}
	shared   = []string{"TXT", "CAA", "SRV"}
	// recordKinds are texts of which receivers of mail want exactly one at a name: with two they act as if there were none.
	recordKinds = []string{spf, "v=dmarc1", "v=tlsrptv1", "v=stsv1"}
	// swappable say where a name leads. Only they take each other's place at a name.
	swappable = []string{"A", "AAAA", "CNAME"}

	recordName = regexp.MustCompile(`^(\*\.)?([a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	hostName   = regexp.MustCompile(`^([a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?\.)+$`)
)

// Want is a record an owner wants.
type Want struct {
	FQDN, Type string
	Values     []string
	TTL        int // 0: 300 seconds. Beside values of others the TTL that stands there is kept
	// Replace are the values that somebody saw at the name (Item.Replace) and agreed to replace. When anything else stands
	// there, nothing is touched. Give it only when the new service works.
	Replace []string
}

// Value is a value of a row that stands in the zone.
type Value struct {
	Text  string `json:"text"`
	Found bool   `json:"found,omitempty"` // it stood there before the portal wanted it, and stays when nobody wants it any more
}

// Name is a row of dns_name: one record that one owner wants, and what the portal did for it.
type Name struct {
	ID        string `json:"id"`
	Zone      string `json:"zone"` // Place.Key
	ProjectID string `json:"projectId"`
	Owner     string `json:"owner"`          // app/<id>, cert/<id>, ...
	FQDN      string `json:"fqdn"`           // without the final dot
	Type      string `json:"type"`           //
	Kind      string `json:"kind,omitempty"` // one of recordKinds
	// Want are the values, in the form of powerdns.Canonical. None: the row is being released, and goes with its last value.
	Want    []string `json:"want"`
	TTL     int      `json:"ttl"`
	Replace []string `json:"replace,omitempty"` // Want.Replace, until it was used or something else stood there
	Values  []Value  `json:"values,omitempty"`
	// IDs are the records of the values that the portal wrote, by their text, on a server where each value is a record with an id. The
	// same text in another record is not the portal's (know).
	IDs map[string]string `json:"ids,omitempty"`
	// Writing are values that were sent, or were about to be: a crash or a lost answer leaves them. They count as written until the
	// customer puts them there himself (disown). For a record with one owner it is the whole set.
	Writing []string `json:"writing,omitempty"`
	// SentAt is when the last write began: until some minutes after it a value of Writing that does not stand there may still arrive.
	SentAt *time.Time `json:"sentAt,omitempty"`
	// Sent are the sets of that write as the server was to have them, where it takes a set only whole (WholeSets). They are here from
	// before the write until it is known what became of it: an answer came, they stand there, or they can arrive no more. A TTL below zero
	// marks a set that stood there before too, so that it stands there says nothing.
	Sent []powerdns.RRSet `json:"sent,omitempty"`
	// Added are the terms the portal put into somebody's SPF line. Only they are taken out again.
	Added []string `json:"added,omitempty"`
	// Replaced is what stood there before, for PutBack.
	Replaced []powerdns.RRSet `json:"replaced,omitempty"`
	// Old: the owner's list does not have it any more. It is left as it stands, and never written, until what takes its place
	// stands (over), and then goes.
	Old     bool   `json:"old,omitempty"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
	// There, Instead and Agree are those of the last verdict, for the to-do.
	There     []string   `json:"there,omitempty"`
	Instead   string     `json:"instead,omitempty"`
	Agree     bool       `json:"agree,omitempty"`
	CreatedAt *time.Time `json:"createdAt"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
}

func (n *Name) single() bool { return n.Kind != "" || slices.Contains(oneOwner, n.Type) }

// key is the id that only one row can have: of the record for a type with one owner, else of the owner's part in it. A second
// owner of the first sort gets the other id, and waits.
func (n *Name) key(owner string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{n.Zone, n.FQDN, n.Type, n.Kind, owner}, "\x00")))
	return hex.EncodeToString(sum[:16])
}

func (n *Name) sameRecord(o *Name) bool {
	return n.FQDN == o.FQDN && n.Type == o.Type && n.Kind == o.Kind
}

// wrote: the portal put this value there for this row.
func (n *Name) wrote(text string) bool {
	return slices.Contains(n.Writing, text) || slices.Contains(n.Values, Value{Text: text})
}

// stands: the record with one owner is the whole set that the portal wrote there, or was writing.
func (n *Name) stands(have []string) bool {
	var written []string
	for _, v := range n.Values {
		if !v.Found {
			written = append(written, v.Text)
		}
	}
	return len(have) > 0 && (sameSet(have, written) || sameSet(have, n.Writing))
}

func (n *Name) holds(text string) bool {
	return n.wrote(text) || slices.Contains(n.Values, Value{Text: text, Found: true})
}

// in are the values of this record in a zone: those in use, and those that are switched off.
func (n *Name) in(live []powerdns.RRSet) (have, off []string, set powerdns.RRSet) {
	set, _ = powerdns.Find(live, n.FQDN+".", n.Type)
	for _, r := range set.Records {
		if v := powerdns.Canonical(n.Type, r.Content); kindOf(n.Type, v) != n.Kind {
			continue
		} else if r.Disabled {
			off = append(off, v)
		} else {
			have = append(have, v)
		}
	}
	return have, off, set
}

// standing are the values of have that the portal looks after. A record with one owner counts as a whole or not at all; an SPF line
// counts when a term of it is the portal's.
func (n *Name) standing(have []string) []string {
	if n.single() && n.Kind != spf {
		var all []string
		for _, v := range n.Values {
			all = append(all, v.Text)
		}
		if n.stands(have) || sameSet(have, all) {
			return have
		}
		return nil
	}
	var out []string
	for _, v := range have {
		if n.holds(v) || n.Kind == spf && slices.ContainsFunc(n.Added, func(t string) bool { return hasTerm(v, t) }) {
			out = append(out, v)
		}
	}
	return out
}

// confirm: what was sent without an answer and stands there was written.
func (n *Name) confirm(have []string) {
	if n.single() && !(len(n.Writing) > 0 && sameSet(have, n.Writing)) {
		return
	}
	var written []Value
	var open []string
	for _, w := range n.Writing {
		if slices.Contains(have, w) {
			written = append(written, Value{Text: w})
		} else {
			open = append(open, w)
		}
	}
	if !n.single() {
		written = append(slices.Clone(n.Values), written...)
	}
	if len(open) < len(n.Writing) {
		n.Values, n.Writing = written, open
	}
}

// know brings rows up to date with what stands in a zone: what was sent without an answer, and which records the portal made. A value that
// stands there in another record than the portal's was taken out and put there again by somebody, and is his from now on. changed are
// the rows of which IDs changed: they have to be stored before the row goes that knows the record too.
func know(rows []*Name, live []powerdns.RRSet) (changed []*Name) {
	before := make([]map[string]string, len(rows))
	for i, n := range rows {
		before[i] = n.IDs
		have, _, set := n.in(live)
		n.confirm(have)
		n.learn(set)
	}
	for at, n := range rows {
		have, _, set := n.in(live)
		// Of a merged SPF line the text may change by hand, and the portal's terms in it stay the portal's; not those of a new line.
		if len(n.IDs) > 0 && len(have) > 0 && !slices.ContainsFunc(set.Records, func(r powerdns.Record) bool { return slices.Contains(n.ids(), r.ID) }) {
			n.Added = nil
		}
		for i, v := range n.Values {
			there := idsOf(set, v.Text)
			if v.Found || len(there) == 0 || slices.Contains(there, n.IDs[v.Text]) {
				continue
			}
			// Written again by the portal for another owner of the value?
			if j := slices.IndexFunc(there, func(id string) bool {
				return slices.ContainsFunc(rows, func(o *Name) bool { return o.IDs[v.Text] == id })
			}); j >= 0 {
				n.IDs[v.Text] = there[j]
				continue
			}
			n.Values = slices.Clone(n.Values)
			n.Values[i].Found = true
			delete(n.IDs, v.Text)
		}
		if !maps.Equal(n.IDs, before[at]) {
			changed = append(changed, n)
		}
	}
	return changed
}

// landed ends the wait for writes that had no answer: what was sent stands there, or can arrive no more. live is the whole zone. changed
// are the rows to store.
func landed(rows []*Name, live []powerdns.RRSet) (changed []*Name) {
	for _, n := range rows {
		if len(n.Sent) > 0 && (n.SentAt == nil || time.Since(*n.SentAt) >= arrives || !slices.ContainsFunc(n.Sent, func(s powerdns.RRSet) bool {
			now, _ := powerdns.Find(live, s.Name, s.Type)
			return s.TTL < 0 || !sameSet(values(s), values(now)) || len(now.Records) > 0 && now.TTL != s.TTL
		})) {
			n.Sent, changed = nil, append(changed, n)
		}
	}
	return changed
}

// unsettled says why nothing is written at a name now: a write of whole sets there had no answer. "" when none waits.
func unsettled(rows []*Name, fqdn string) string {
	i := slices.IndexFunc(rows, func(n *Name) bool { return n.FQDN == fqdn && len(n.Sent) > 0 })
	if i < 0 {
		return ""
	}
	return "The DNS server did not confirm the last change of this name, and that change may still arrive. Until " +
		rows[i].SentAt.Add(arrives).UTC().Format("15:04:05") + " UTC nothing else is written at the name"
}

// learn notes the records of values of which none is known yet, and forgets those of values that are not the portal's.
func (n *Name) learn(set powerdns.RRSet) {
	ids := map[string]string{}
	for _, v := range n.Values {
		if v.Found {
			continue
		}
		if id := n.IDs[v.Text]; id != "" {
			ids[v.Text] = id
		} else if there := idsOf(set, v.Text); len(there) > 0 {
			ids[v.Text] = there[0]
		}
	}
	n.IDs = ids
}

func (n *Name) ids() []string { return slices.Collect(maps.Values(n.IDs)) }

// idsOf are the ids of the records that hold a value: none on a server without ids, more than one when it is spelled in two ways.
func idsOf(set powerdns.RRSet, text string) []string {
	var out []string
	for _, r := range set.Records {
		if r.ID != "" && !r.Disabled && powerdns.Canonical(set.Type, r.Content) == text {
			out = append(out, r.ID)
		}
	}
	return out
}

// disown gives up what the row claims of a set that the customer changes himself: a value that does not stand there now is his when he
// puts it there, whatever the portal wrote once or tried to write. It says whether the row changed.
func (n *Name) disown(was, set powerdns.RRSet) bool {
	before := *n
	have, _, _ := n.in([]powerdns.RRSet{was})
	his, _, _ := n.in([]powerdns.RRSet{set})
	n.confirm(have)
	added := func(v string) bool { return slices.Contains(his, v) && !slices.Contains(have, v) }
	inLines := func(lines []string, term string) bool {
		return slices.ContainsFunc(lines, func(l string) bool { return hasTerm(l, term) })
	}
	switch {
	case len(his) == 0:
	case !n.single():
		n.Values, n.Writing = slices.Clone(n.Values), slices.Clone(n.Writing)
		for _, v := range his {
			if added(v) && n.wrote(v) {
				n.Writing = slices.DeleteFunc(n.Writing, func(w string) bool { return w == v })
				n.Values = append(slices.DeleteFunc(n.Values, func(o Value) bool { return o.Text == v }), Value{Text: v, Found: true})
			}
		}
	case !n.stands(have), len(n.Want) == 0 && n.Kind == "":
		n.Writing = nil
		n.Values = slices.DeleteFunc(slices.Clone(n.Values), func(v Value) bool { return !v.Found })
	}
	n.Added = slices.DeleteFunc(slices.Clone(n.Added), func(t string) bool { return inLines(his, t) && !inLines(have, t) })
	return !slices.Equal(n.Values, before.Values) || !slices.Equal(n.Writing, before.Writing) || !slices.Equal(n.Added, before.Added)
}

func kindOf(typ, text string) string {
	if typ == "TXT" {
		first, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(text)), ";")
		for _, k := range recordKinds {
			if f := strings.Fields(first); len(f) > 0 && f[0] == k {
				return k
			}
		}
	}
	return ""
}

// Validate checks record names, values and multiplicity without consulting a provider.
func Validate(wants []Want) error {
	_, err := records(wants)
	return err
}

// records turns the wants of an owner into rows without a zone, one per record. An owner may ask for the same name and
// type twice.
func records(wants []Want) ([]*Name, error) {
	var out []*Name
	for _, w := range wants {
		fqdn, err := cleanName(w.FQDN)
		if err != nil {
			return nil, err
		}
		typ := strings.ToUpper(strings.TrimSpace(w.Type))
		if !slices.Contains(oneOwner, typ) && !slices.Contains(shared, typ) {
			return nil, httpx.BadRequest("Records of type " + strconv.Quote(typ) + " cannot be asked for")
		}
		if len(w.Values) == 0 {
			return nil, httpx.BadRequest("The record " + fqdn + " " + typ + " has no value")
		}
		if w.TTL <= 0 {
			w.TTL = 300
		}
		for _, v := range w.Values {
			v = powerdns.Canonical(typ, v)
			if err := checkValue(typ, v); err != nil {
				return nil, err
			}
			rec := &Name{FQDN: fqdn, Type: typ, Kind: kindOf(typ, v), TTL: w.TTL}
			if i := slices.IndexFunc(out, rec.sameRecord); i >= 0 {
				rec = out[i]
			} else {
				out = append(out, rec)
			}
			if !slices.Contains(rec.Want, v) {
				rec.Want = append(rec.Want, v)
			}
			for _, r := range w.Replace {
				if !slices.Contains(rec.Replace, r) {
					rec.Replace = append(rec.Replace, r)
				}
			}
			if (rec.Kind != "" || typ == "CNAME") && len(rec.Want) > 1 {
				return nil, httpx.BadRequest("The record " + fqdn + " " + typ + " can have one value only")
			}
		}
	}
	return out, nil
}

func cleanName(name string) (string, error) {
	name = strings.TrimSuffix(strings.TrimSpace(name), ".")
	ascii, err := idna.New(idna.MapForLookup(), idna.StrictDomainName(false)).ToASCII(name)
	if ascii = strings.ToLower(ascii); err != nil || len(ascii) > 253 || !recordName.MatchString(ascii) {
		return "", httpx.BadRequest("Enter a domain name, such as shop.example.org")
	}
	return ascii, nil
}

// checkValue refuses what no DNS server would take, in the form of powerdns.Canonical.
func checkValue(typ, v string) error {
	f := strings.Fields(v)
	numbers := func(n int, limit uint64) bool {
		for _, s := range f[:n] {
			if i, err := strconv.ParseUint(s, 10, 32); err != nil || i > limit {
				return false
			}
		}
		return true
	}
	ok := false
	switch typ {
	case "A", "AAAA":
		a, err := netip.ParseAddr(v)
		ok = err == nil && a.Zone() == "" && !a.Is4In6() && a.Is4() == (typ == "A")
	case "CNAME", "PTR":
		ok = len(f) == 1 && hostName.MatchString(v)
	case "MX":
		if len(f) == 2 {
			preference, err := strconv.ParseUint(f[0], 10, 16)
			ok = err == nil && (hostName.MatchString(f[1]) || preference == 0 && f[1] == ".")
		}
	case "SRV":
		ok = len(f) == 4 && numbers(3, 65535) && (f[3] == "." || hostName.MatchString(f[3]))
	case "CAA":
		ok = len(f) >= 3 && numbers(1, 255) && len(v) <= 512
	case "TXT":
		ok = v != "" && len(v) <= 4096
	}
	if !ok || strings.ContainsFunc(v, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return httpx.BadRequest(strconv.Quote(v) + " is not a value of a record of type " + typ)
	}
	return nil
}

// verdict is what one record needs.
type verdict struct {
	state, message string
	there          []string // what stands in the way
	agree          bool     // Want.Replace settles it
	instead        string   // the SPF line that holds both
	changes        []powerdns.Change
	// The row after the changes.
	values   []Value
	added    []string
	replaced []powerdns.RRSet
}

func refuse(format string, a ...any) verdict {
	return verdict{state: Conflict, message: fmt.Sprintf(format, a...)}
}

// judge decides about row n in zone (its name, with the final dot) with the sets live. rows are all rows of the zone.
func judge(zone string, live []powerdns.RRSet, n *Name, rows []*Name) verdict {
	name := n.FQDN + "."
	var others []*Name
	for _, o := range rows {
		if o.ID != n.ID && o.FQDN == n.FQDN {
			others = append(others, o)
		}
	}
	have, off, set := n.in(live)
	if len(n.Want) == 0 {
		return release(n, have, others, set.TTL)
	}
	for _, s := range live { // an NS record below the top of the zone hands the names from there on to other servers
		cut := strings.ToLower(s.Name)
		if s.Type == "NS" && cut != zone && (name == cut || strings.HasSuffix(name, "."+cut)) {
			return refuse("%s is handed on to other name servers by an NS record in this zone. Add the record there", strings.TrimSuffix(cut, "."))
		}
	}
	if n.single() {
		for _, o := range others {
			if o.sameRecord(n) && o.ID == n.key("") {
				return keptFor(n, o)
			}
		}
	}
	for _, v := range n.Want {
		if slices.Contains(off, v) && !slices.Contains(have, v) {
			return refuse("This value stands in the zone, but it is switched off at the DNS server. Switch it on there, or delete it")
		}
	}

	// A CNAME stands alone at its name.
	if n.Type == "CNAME" && name == zone {
		return refuse("The top of a domain cannot be a CNAME record")
	}
	var way []powerdns.RRSet
	agree := true
	for _, s := range live {
		if !strings.EqualFold(s.Name, name) || s.Type == n.Type || n.Type != "CNAME" && s.Type != "CNAME" {
			continue
		}
		s.Records = slices.DeleteFunc(slices.Clone(s.Records), func(r powerdns.Record) bool { return r.Disabled })
		if len(s.Records) == 0 {
			continue
		}
		for _, o := range others {
			if o.Type == s.Type && slices.ContainsFunc(values(s), o.holds) {
				return keptFor(n, o)
			}
		}
		way = append(way, s)
		agree = agree && slices.Contains(swappable, n.Type) && slices.Contains(swappable, s.Type)
	}
	switch {
	case n.Kind == spf:
		return judgeSPF(n, have, way, set.TTL)
	case n.single():
		return judgeOne(n, have, way, agree, set)
	}
	if len(way) > 0 {
		return inTheWay(way, false)
	}
	v := verdict{state: Ready, replaced: n.Replaced}
	c := powerdns.Change{Name: name, Type: n.Type, TTL: n.TTL, Remove: dropped(n, have, others), Only: n.ids()}
	for _, w := range n.Want {
		if !slices.Contains(have, w) {
			c.Add = append(c.Add, w)
		}
		// Not ours when it stood there already, unless the portal put it there for another owner.
		found := slices.Contains(have, w) && !n.wrote(w) &&
			!slices.ContainsFunc(others, func(o *Name) bool { return o.sameRecord(n) && o.wrote(w) })
		v.values = append(v.values, Value{Text: w, Found: found})
	}
	if len(c.Add)+len(c.Remove) > 0 {
		v.changes = []powerdns.Change{c}
	}
	return v
}

// judgeOne: a record with one owner. set is what stands at its name and type.
func judgeOne(n *Name, have []string, way []powerdns.RRSet, agree bool, set powerdns.RRSet) verdict {
	c := powerdns.Change{Name: n.FQDN + ".", Type: n.Type, TTL: n.TTL, Remove: have, Add: n.Want}
	ours := n.stands(have)
	v := verdict{state: Ready, replaced: n.Replaced}
	for _, w := range n.Want {
		v.values = append(v.values, Value{Text: w})
	}
	if len(way) == 0 && sameSet(have, n.Want) {
		if !ours {
			v.replaced = nil
			for i := range v.values {
				v.values[i].Found = true
			}
		} else if len(have) == len(set.Records) && set.TTL != n.TTL { // nothing else is in it
			v.changes = []powerdns.Change{c}
		}
		return v
	}
	if len(have) > 0 && !ours {
		was := powerdns.RRSet{Name: c.Name, Type: n.Type, TTL: set.TTL, Records: contents(n.Type, have)}
		for i := range was.Records {
			was.Records[i].Proxied = proxied(set)
		}
		way = append(way, was)
	}
	if len(way) > 0 {
		if !agree || !agreed(way, n.Replace) {
			return inTheWay(way, agree)
		}
		v.replaced = way
	}
	for _, s := range way {
		if s.Type != n.Type {
			v.changes = append(v.changes, powerdns.Change{Name: c.Name, Type: s.Type, Remove: values(s)})
		}
	}
	v.changes = append(v.changes, c)
	return v
}

// judgeSPF: there may be one SPF line at a name, and it names everybody who sends mail for the domain. So the portal never
// puts its line in the place of somebody's: it adds its terms to that line, and later takes out only what it added.
func judgeSPF(n *Name, have []string, way []powerdns.RRSet, ttl int) verdict {
	c := powerdns.Change{Name: n.FQDN + ".", Type: n.Type, TTL: n.TTL}
	write := func(line string) verdict {
		c.Remove, c.Add = have, []string{line}
		return verdict{state: Ready, values: []Value{{Text: line}}, changes: []powerdns.Change{c}, replaced: n.Replaced}
	}
	switch {
	case len(way) > 0:
		return inTheWay(way, false)
	case len(have) == 0:
		return write(n.Want[0])
	case len(have) > 1:
		return refuse("There are %d SPF records at %s, and mail servers then act as if there were none. Leave one of them", len(have), n.FQDN)
	case len(n.Added) == 0 && n.wrote(have[0]):
		if have[0] == n.Want[0] {
			return verdict{state: Ready, values: []Value{{Text: have[0]}}, replaced: n.Replaced}
		}
		return write(n.Want[0])
	}
	line, terms := have[0], spfTerms(n.Want[0])
	c.TTL = ttl // the line is somebody's
	var kept, missing, stale []string
	ours := false
	for _, t := range n.Added {
		in := hasTerm(line, t)
		ours = ours || in
		if hasTerm(n.Want[0], t) {
			kept = append(kept, t)
		} else if in {
			stale = append(stale, t)
		}
	}
	for _, t := range terms {
		if !hasTerm(line, t) {
			missing = append(missing, t)
			if !slices.Contains(kept, t) {
				kept = append(kept, t)
			}
		}
	}
	if len(missing)+len(stale) == 0 {
		return verdict{state: Ready, values: []Value{{Text: line, Found: len(kept) == 0}}, added: kept, replaced: n.Replaced}
	}
	merged := spfWith(spfWithout(line, stale), missing)
	before := n.Replaced
	if !ours {
		was := []powerdns.RRSet{{Name: c.Name, Type: n.Type, TTL: ttl, Records: contents(n.Type, have)}}
		if !agreed(was, n.Replace) {
			return verdict{state: Conflict, there: have, agree: true, instead: merged,
				message: "The domain has an SPF record already, and a second one would make mail servers ignore both. This line holds both"}
		}
		before = was
	}
	v := write(merged)
	v.added, v.replaced = kept, before
	return v
}

// release takes out what the portal put there for n, and only that. What was changed since stays.
func release(n *Name, have []string, others []*Name, ttl int) verdict {
	c := powerdns.Change{Name: n.FQDN + ".", Type: n.Type, TTL: ttl, Only: n.ids()}
	switch {
	case n.Kind == spf && len(n.Added) > 0:
		for _, line := range have {
			if rest := spfWithout(line, n.Added); rest != line {
				c.Remove, c.Add = append(c.Remove, line), append(c.Add, rest)
			}
		}
	case n.single():
		if n.stands(have) {
			c.Remove = have
		}
	default:
		c.Remove = dropped(n, have, others)
	}
	if len(c.Remove) == 0 {
		return verdict{state: Ready}
	}
	return verdict{state: Ready, changes: []powerdns.Change{c}}
}

// dropped are values the portal put there for n that n does not want any more and no other owner has.
func dropped(n *Name, have []string, others []*Name) []string {
	var out []string
	for _, v := range have {
		if n.wrote(v) && !slices.Contains(n.Want, v) &&
			!slices.ContainsFunc(others, func(o *Name) bool { return o.sameRecord(n) && o.holds(v) }) {
			out = append(out, v)
		}
	}
	return out
}

func keptFor(n, by *Name) verdict {
	if by.ProjectID != n.ProjectID {
		return refuse("Another project here looks after this name")
	}
	return refuse("%s already looks after this name. Remove it there first", by.Owner)
}

func inTheWay(way []powerdns.RRSet, agree bool) verdict {
	v := verdict{state: Conflict, agree: agree, message: "Something else stands at this name. It stays until you agree to replace it"}
	if !agree {
		v.message = "A CNAME record stands alone at its name, so these two do not go together. Remove one of them, or use another name"
	}
	for _, s := range way {
		v.there = append(v.there, values(s)...)
	}
	return v
}

func values(s powerdns.RRSet) []string {
	out := make([]string, len(s.Records))
	for i, r := range s.Records {
		out[i] = powerdns.Canonical(s.Type, r.Content)
	}
	return out
}

// proxied: Cloudflare takes all addresses of a name for proxied when one of them is.
func proxied(s powerdns.RRSet) bool {
	return slices.ContainsFunc(s.Records, func(r powerdns.Record) bool { return r.Proxied })
}

func contents(typ string, values []string) []powerdns.Record {
	out := make([]powerdns.Record, len(values))
	for i, v := range values {
		out[i] = powerdns.Record{Content: powerdns.Content(typ, v)}
	}
	return out
}

func sameSet(a, b []string) bool {
	a, b = slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))
	return slices.Equal(slices.Compact(a), slices.Compact(b))
}

// agreed: what stands there is what somebody saw and agreed to replace, however he spelled a host name. Texts are compared exactly.
func agreed(there []powerdns.RRSet, replace []string) bool {
	seen := 0 // of replace
	for _, r := range replace {
		if slices.ContainsFunc(there, func(s powerdns.RRSet) bool {
			return slices.Contains(values(s), r) || s.Type != "TXT" && slices.Contains(values(s), powerdns.Canonical(s.Type, r))
		}) {
			seen++
		}
	}
	for _, s := range there {
		for _, v := range values(s) {
			if !slices.ContainsFunc(replace, func(r string) bool { return r == v || s.Type != "TXT" && powerdns.Canonical(s.Type, r) == v }) {
				return false
			}
		}
	}
	return seen > 0 && seen == len(replace)
}

// spfTerms are the terms of a line that name senders: not the version, nor what is said about everybody else.
func spfTerms(line string) []string {
	return slices.DeleteFunc(strings.Fields(line)[1:], spfEnd)
}

func spfEnd(term string) bool {
	t := strings.ToLower(term)
	return strings.TrimLeft(t, "+-~?") == "all" || strings.HasPrefix(t, "redirect=") || strings.HasPrefix(t, "exp=")
}

func hasTerm(line, term string) bool {
	return slices.ContainsFunc(strings.Fields(line), func(t string) bool { return strings.EqualFold(t, term) })
}

// spfWith puts terms before the end of the line: what follows "all" is never read.
func spfWith(line string, terms []string) string {
	f := strings.Fields(line)
	at := slices.IndexFunc(f, spfEnd)
	if at < 0 {
		at = len(f)
	}
	return strings.Join(slices.Insert(f, at, terms...), " ")
}

func spfWithout(line string, terms []string) string {
	if !slices.ContainsFunc(terms, func(t string) bool { return hasTerm(line, t) }) {
		return line
	}
	return strings.Join(slices.DeleteFunc(strings.Fields(line), func(f string) bool {
		return slices.ContainsFunc(terms, func(t string) bool { return strings.EqualFold(t, f) })
	}), " ")
}
