package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
)

// lookup.go: what the DNS says in public. The answers come from the operator's resolvers, over TCP, and are somebody else's
// text: only records that belong to the question are read, and host names that are none are left out.

const (
	typeCAA = dnsmessage.Type(257)
	typeDS  = dnsmessage.Type(43)
	// maxAliases is how many CNAME records in a row are followed.
	maxAliases = 8
)

var questions = map[string]dnsmessage.Type{"A": dnsmessage.TypeA, "AAAA": dnsmessage.TypeAAAA, "CNAME": dnsmessage.TypeCNAME,
	"MX": dnsmessage.TypeMX, "NS": dnsmessage.TypeNS, "PTR": dnsmessage.TypePTR, "SOA": dnsmessage.TypeSOA,
	"SRV": dnsmessage.TypeSRV, "TXT": dnsmessage.TypeTXT, "CAA": typeCAA, "DS": typeDS}

// ask asks one resolver for the records of name (without the final dot), in the form of powerdns.Canonical. Aliases are
// followed, and last is the name the records stand at. No records is an answer; an error is none.
func ask(ctx context.Context, resolver, name, typ string) (found []string, last string, err error) {
	answers, err := powerdns.Query(ctx, resolver, name+".", questions[typ])
	if err != nil {
		return nil, "", err
	}
	at, asked := name+".", name+"."
	for range maxAliases {
		next := ""
		for _, a := range answers {
			if a.Header.Class != dnsmessage.ClassINET || !strings.EqualFold(a.Header.Name.String(), at) {
				continue
			}
			if a.Header.Type == questions[typ] {
				if v, ok := value(typ, a.Body); ok {
					found = append(found, v)
				}
			} else if c, ok := a.Body.(*dnsmessage.CNAMEResource); ok {
				next = strings.ToLower(c.CNAME.String())
			}
		}
		if len(found) > 0 || next == "" {
			if typ == "A" && len(found) == 0 && at != asked {
				// Some resolvers return the alias without its terminal A records.
				asked = at
				answers, err = powerdns.Query(ctx, resolver, asked, questions[typ])
				if err != nil {
					return nil, "", err
				}
				continue
			}
			return found, strings.TrimSuffix(at, "."), nil
		}
		if !hostName.MatchString(next) {
			return nil, "", errors.New("an alias that is no host name")
		}
		at = next
	}
	return nil, "", errors.New("too many aliases")
}

// value reads one record. ok is false for one that says nothing a zone could hold.
func value(typ string, body dnsmessage.ResourceBody) (string, bool) {
	out := ""
	switch r := body.(type) {
	case *dnsmessage.AResource:
		out = netip.AddrFrom4(r.A).String()
	case *dnsmessage.AAAAResource:
		out = netip.AddrFrom16(r.AAAA).String()
	case *dnsmessage.CNAMEResource:
		out = r.CNAME.String()
	case *dnsmessage.PTRResource:
		out = r.PTR.String()
	case *dnsmessage.NSResource:
		out = r.NS.String()
	case *dnsmessage.SOAResource:
		return "SOA", true // that there is one is all that is asked, as with DS
	case *dnsmessage.MXResource:
		out = fmt.Sprintf("%d %s", r.Pref, r.MX)
	case *dnsmessage.SRVResource:
		out = fmt.Sprintf("%d %d %d %s", r.Priority, r.Weight, r.Port, r.Target)
	case *dnsmessage.TXTResource:
		return strings.Join(r.TXT, ""), true
	case *dnsmessage.UnknownResource:
		if typ == "DS" {
			return "DS", true
		}
		d := r.Data // CAA: flags, length of the tag, tag, value
		if typ != "CAA" || len(d) < 2 || len(d) < 2+int(d[1]) {
			return "", false
		}
		tag, rest := string(d[2:2+d[1]]), string(d[2+d[1]:])
		out = fmt.Sprintf("%d %s %s", d[0], tag, powerdns.Content("TXT", rest))
	}
	if typ == "NS" {
		return strings.TrimSuffix(strings.ToLower(out), "."), hostName.MatchString(strings.ToLower(out))
	}
	out = powerdns.Canonical(typ, out)
	return out, checkValue(typ, out) == nil
}

// shows says whether the public DNS has the record as n wants it: at least one resolver answered, and each one that did
// shows it. there is what the last one showed.
func shows(ctx context.Context, resolvers []string, n *Name) (right, answered bool, there []string) {
	right = true
	for _, r := range resolvers {
		all, _, err := ask(ctx, r, n.FQDN, n.Type)
		if err != nil {
			continue
		}
		answered = true
		there = nil
		for _, v := range all {
			if kindOf(n.Type, v) == n.Kind {
				there = append(there, v)
			}
		}
		switch {
		case n.Kind == spf:
			right = right && len(there) == 1 && !slices.ContainsFunc(spfTerms(n.Want[0]), func(t string) bool { return !hasTerm(there[0], t) })
		case n.single():
			right = right && sameSet(there, n.Want)
		default:
			right = right && !slices.ContainsFunc(n.Want, func(w string) bool { return !slices.Contains(there, w) })
		}
	}
	return right && answered, answered, there
}

// ProvesCNAME asks both ownership resolvers at once so a slow first resolver
// cannot hide a negative answer from the second. Silence is not a negative.
func (e *Engine) ProvesCNAME(ctx context.Context, projectID, name, target string) (bool, error) {
	if e == nil || e.Resolvers == nil {
		return false, errNoAnswer
	}
	resolvers, err := e.Resolvers(ctx, projectID)
	if err != nil {
		return false, errNoAnswer
	}
	owner := strings.TrimSuffix(name, ".") + "."
	want := strings.TrimSuffix(target, ".") + "."
	answers := make([]struct {
		match bool
		err   error
	}, len(resolvers))
	var wg sync.WaitGroup
	for i, r := range resolvers {
		wg.Go(func() { answers[i].match, answers[i].err = powerdns.DirectCNAME(ctx, r, owner, want) })
	}
	wg.Wait()
	answered := false
	for _, a := range answers {
		if a.err == nil {
			if !a.match {
				return false, nil
			}
			answered = true
		}
	}
	if !answered {
		return false, errNoAnswer
	}
	return true, nil
}

// Hosted says who serves a name in public.
type Hosted struct {
	Name string `json:"name"`
	// Zone is the domain that holds the name, "" when nobody serves it.
	Zone        string   `json:"zone,omitempty"`
	NameServers []string `json:"nameServers"`
	Provider    string   `json:"provider,omitempty"` // one of Providers, when its name servers serve the zone
	// Signed: the registry has a DS record for the zone, so its name servers cannot simply be changed.
	Signed bool `json:"signed"`
	// Alias is where a CNAME record at the name leads. Addresses and Pointer are its A and PTR records.
	Alias     string   `json:"alias,omitempty"`
	Addresses []string `json:"addresses,omitempty"`
	Pointer   []string `json:"pointer,omitempty"`
	// Here: a zone of this project holds the name.
	Here string `json:"here,omitempty"`
}

var errNoAnswer = errors.New("no DNS resolver answers")

// Resolve returns distinct values from every resolver that answers. A negative
// answer counts; a timeout, refusal or malformed response does not.
func Resolve(ctx context.Context, resolvers []string, name, typ string) ([]string, error) {
	name, err := cleanName(name)
	if err != nil {
		return nil, err
	}
	if _, ok := questions[typ]; !ok {
		return nil, errors.New("unsupported DNS question type")
	}
	type answer struct {
		values []string
		err    error
	}
	answers := make(chan answer, len(resolvers))
	for _, resolver := range resolvers {
		go func() {
			values, _, err := ask(ctx, resolver, name, typ)
			answers <- answer{values, err}
		}()
	}
	var values []string
	answered := false
	for range resolvers {
		if a := <-answers; a.err == nil {
			answered = true
			values = append(values, a.values...)
		}
	}
	if !answered {
		return nil, errNoAnswer
	}
	slices.Sort(values)
	return slices.Compact(values), nil
}

// maxLabels is how deep a name may lie below the domain that holds it.
const maxLabels = 10

// Lookup asks the resolvers in turn who serves name; the first one that answers a question counts, and is asked the next one.
func Lookup(ctx context.Context, resolvers []string, name string) (Hosted, error) {
	name, err := cleanName(name)
	if err != nil {
		return Hosted{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	answers := 0 // the resolver that answered last: asked first, so that one that hangs costs its time once only
	first := func(name, typ string) (found []string, last string, err error) {
		for i := range resolvers {
			try := (answers + i) % len(resolvers)
			if found, last, err = ask(ctx, resolvers[try], name, typ); err == nil {
				answers = try
				return found, last, nil
			}
		}
		return nil, "", errNoAnswer
	}
	out := Hosted{Name: name, NameServers: []string{}}
	// The SOA record stands at the top of the zone that holds the name, not at the target of an alias.
	for zone, i := strings.TrimPrefix(name, "*."), 0; strings.Contains(zone, ".") && i < maxLabels; i++ {
		soa, at, err := first(zone, "SOA")
		if err != nil {
			return Hosted{}, err
		}
		if len(soa) > 0 && at == zone {
			out.Zone = zone
			break
		}
		_, zone, _ = strings.Cut(zone, ".")
	}
	if out.Zone != "" {
		ns, _, err := first(out.Zone, "NS")
		if err != nil {
			return Hosted{}, err
		}
		slices.Sort(ns)
		out.NameServers = append(out.NameServers, ns...)
		if len(ns) > 0 && !slices.ContainsFunc(ns, func(h string) bool { return !strings.HasSuffix(h, ".ns.cloudflare.com") }) {
			out.Provider = "cloudflare"
		}
		ds, _, err := first(out.Zone, "DS")
		if err != nil {
			return Hosted{}, err
		}
		out.Signed = len(ds) > 0
	}
	a, last, err := first(name, "A")
	if err != nil {
		return Hosted{}, err
	}
	out.Addresses = a
	if last != name {
		out.Alias = last
	}
	if strings.HasSuffix(name, ".in-addr.arpa") || strings.HasSuffix(name, ".ip6.arpa") {
		if out.Pointer, _, err = first(name, "PTR"); err != nil {
			return Hosted{}, err
		}
	}
	return out, nil
}
