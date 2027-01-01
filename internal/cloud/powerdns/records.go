package powerdns

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// records.go: single values in a set. The server replaces whole sets, so a change of one value is made from the set as it was
// read: every other record in it stays as it is, with the TTL of the set and switched off when it was.

// Change takes values out of one name and type and adds others. Values are in the form of Canonical, names end in a dot.
type Change struct {
	Name, Type  string
	TTL         int // of a set that holds nothing else afterwards; one that does keeps its own
	Remove, Add []string
	Proxied     bool // the added ones: Record.Proxied
	// Only are the ids (Record.ID) that Remove is about, when it is not about every record with these values.
	Only []string
}

// Find is the set of one name and type.
func Find(sets []RRSet, name, typ string) (RRSet, bool) {
	i := slices.IndexFunc(sets, func(r RRSet) bool { return r.Type == typ && strings.EqualFold(r.Name, name) })
	if i < 0 {
		return RRSet{Name: name, Type: typ}, false
	}
	return sets[i], true
}

// Apply answers the sets that changes leave of live, only those that change. A set without records is one to delete. A record
// that is switched off is never removed. Several changes of one set follow one another, and answer one set.
func Apply(live []RRSet, changes []Change) []RRSet {
	var out []RRSet
	for _, c := range changes {
		was, again := Find(out, c.Name, c.Type)
		if !again {
			was, _ = Find(live, c.Name, c.Type)
		}
		set := RRSet{Name: c.Name, Type: c.Type, TTL: was.TTL, Records: []Record{}}
		for _, r := range was.Records {
			if r.Disabled || !slices.Contains(c.Remove, Canonical(c.Type, r.Content)) || len(c.Only) > 0 && r.ID != "" && !slices.Contains(c.Only, r.ID) {
				set.Records = append(set.Records, r)
			}
		}
		if len(set.Records) == 0 {
			set.TTL = c.TTL
		}
		for _, v := range c.Add {
			if !slices.ContainsFunc(set.Records, func(r Record) bool { return Canonical(c.Type, r.Content) == v }) {
				set.Records = append(set.Records, Record{Content: Content(c.Type, v), Proxied: c.Proxied})
			}
		}
		if again {
			out = slices.DeleteFunc(out, func(o RRSet) bool { return o.Type == c.Type && strings.EqualFold(o.Name, c.Name) })
		}
		out = append(out, set)
	}
	return slices.DeleteFunc(out, func(s RRSet) bool {
		was, _ := Find(live, s.Name, s.Type)
		return slices.Equal(s.Records, was.Records) && (s.TTL == was.TTL || len(s.Records) == 0)
	})
}

// Canonical is the one form of a record's content that values are compared in: host names in lower case with the final dot,
// and of a TXT record the text itself, joined (the server splits a long one) and without quotes and escapes.
func Canonical(typ, content string) string {
	content = strings.TrimSpace(content)
	if typ == "TXT" {
		return text(content)
	}
	host := func(s string) string { return strings.TrimRight(strings.ToLower(s), ".") + "." }
	f := strings.Fields(content)
	switch {
	case typ == "A" || typ == "AAAA":
		if a, err := netip.ParseAddr(content); err == nil {
			return a.String()
		}
	case len(f) == 2 && typ == "MX":
		if preference, err := strconv.ParseUint(f[0], 10, 16); err == nil {
			f[0] = strconv.FormatUint(preference, 10)
		}
		f[1] = host(f[1])
	case len(f) == 1 && (typ == "CNAME" || typ == "NS" || typ == "PTR"), len(f) == 4 && typ == "SRV":
		f[len(f)-1] = host(f[len(f)-1])
	case typ == "CAA" && len(f) >= 3:
		return f[0] + " " + strings.ToLower(f[1]) + ` "` + text(strings.Join(f[2:], " ")) + `"`
	}
	return strings.Join(f, " ")
}

// CheckNullMX enforces RFC 7505 on the entire set that will be written.
func (s RRSet) CheckNullMX() error {
	if s.Type == "MX" {
		for _, r := range s.Records {
			f := strings.Fields(Canonical(s.Type, r.Content))
			if len(f) == 2 && f[1] == "." && (f[0] != "0" || len(s.Records) != 1) {
				return zonef("a null MX record must be the only MX record at its name and have preference 0")
			}
		}
	}
	return nil
}

// Content writes a value in the form of Canonical as the content of a record.
func Content(typ, value string) string {
	if typ != "TXT" {
		return value
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range []byte(value) {
		switch {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < ' ' || c > '~':
			fmt.Fprintf(&b, `\%03d`, c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// text joins the quoted strings of a TXT record. Content that does not start with a quote is the text itself.
func text(content string) string {
	if !strings.HasPrefix(content, `"`) {
		return content
	}
	var b strings.Builder
	quoted := false
	for i := 0; i < len(content); i++ {
		c := content[i]
		switch {
		case c == '"':
			quoted = !quoted
		case c == '\\' && i+3 < len(content) && digits(content[i+1:i+4]):
			n := int(content[i+1]-'0')*100 + int(content[i+2]-'0')*10 + int(content[i+3]-'0')
			b.WriteByte(byte(n))
			i += 3
		case c == '\\' && i+1 < len(content):
			i++
			b.WriteByte(content[i])
		case quoted || c != ' ' && c != '\t':
			b.WriteByte(c)
		}
	}
	return b.String()
}

func digits(s string) bool {
	return strings.Trim(s, "0123456789") == "" && s <= "255"
}
