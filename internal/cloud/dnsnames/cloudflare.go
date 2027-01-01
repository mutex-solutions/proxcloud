// Package dnsnames holds what the portal writes into DNS on somebody's behalf: the names engine (engine.go), with the rules of
// what may be written where something stands (rules.go) and the questions to the public DNS (lookup.go); the DNS tokens of
// projects and of the site (credentials.go) and the small client of Cloudflare's API that checks them and writes the zones they
// open (cloudflare.go).
package dnsnames

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	cloudflareAPI = "https://api.cloudflare.com/client/v4"
	cfPerPage     = 50   // the most the zone list gives per page
	cfPerPageRecs = 5000 // of the records of a zone
	cfMaxPages    = 40
	cfProofTTL    = 60
	cfNoRecord    = 81044 // the record to delete or change does not exist
	cfNoRoute     = 7003  // no such zone
)

// ErrToken: the token of a zone is gone, or Cloudflare does not let it at the zone. Nothing was changed.
var ErrToken = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"Cloudflare does not let the portal change this domain any more: its token expired, was withdrawn or replaced by one without the right. Enter a new token")

// lost reports that the token does not open the zone any more: Cloudflare itself refuses it, or does not know the zone for it. Any
// other refusal, and one that is not in Cloudflare's own words, says nothing about the token and may pass.
func (e *refusal) lost() bool {
	return e.code != 0 && (e.token() || e.status == http.StatusNotFound || e.code == cfNoRoute)
}

var (
	cfToken = regexp.MustCompile(`^[A-Za-z0-9_-]{40,128}$`)
	// The key of a whole account, in the form with a prefix and in the older one.
	cfGlobalKey = regexp.MustCompile(`^(cfk_.*|[0-9a-f]{37,45})$`)
)

func refuseCloudflare(fields map[string]string) string {
	token := fields["token"]
	switch {
	case cfGlobalKey.MatchString(token):
		return "This is the Global API Key, which opens the whole Cloudflare account. Make an API token instead. " + rightsMsg
	case !cfToken.MatchString(token):
		return "This is not a Cloudflare API token: one has at least 40 letters, digits, dashes and underscores, without spaces"
	}
	return ""
}

// cloudflare is Cloudflare's API with one token.
type cloudflare struct{ endpoint, token string }

type cfZone struct {
	ID, Name, Status string
	NameServers      []string `json:"name_servers"`
}

type cfInfo struct {
	TotalPages int `json:"total_pages"`
	TotalCount int `json:"total_count"`
}

func (c cloudflare) do(ctx context.Context, method, path string, query url.Values, in, out any) (cfInfo, error) {
	// Keep a single request: an order can try another Cloudflare token after a failed read.
	reply, err := sendProviderRequest(ctx, method, c.endpoint+path+"?"+query.Encode(), map[string]string{"Authorization": "Bearer " + c.token}, in)
	var no *refusal
	if err != nil && !errors.As(err, &no) {
		return cfInfo{}, err
	}
	var answer struct {
		Success bool                 `json:"success"`
		Errors  []struct{ Code int } `json:"errors"`
		Result  json.RawMessage      `json:"result"`
		Info    cfInfo               `json:"result_info"`
	}
	err = json.Unmarshal(reply.body, &answer)
	if no == nil && err == nil && !answer.Success {
		no = &refusal{status: reply.status}
	}
	if no != nil {
		if len(answer.Errors) > 0 {
			no.code = answer.Errors[0].Code
		}
		return cfInfo{}, no
	}
	if err != nil {
		return cfInfo{}, fmt.Errorf("%w: an answer that is not its API's", ErrUnavailable)
	}
	if out != nil {
		if err := json.Unmarshal(answer.Result, out); err != nil {
			return cfInfo{}, fmt.Errorf("%w: an answer that is not its API's", ErrUnavailable)
		}
	}
	return answer.Info, nil
}

func (c cloudflare) Zones(ctx context.Context) ([]Zone, error) {
	list, err := c.zones(ctx)
	if err != nil {
		return nil, err
	}
	zones := make([]Zone, len(list))
	for i, z := range list {
		zones[i] = Zone{Name: cfName(z.Name), ZoneID: z.ID, Active: z.Status == "active", NameServers: z.NameServers}
	}
	return zones, nil
}

// cfName is a name of Cloudflare's as the portal writes names. Cloudflare takes a name with other letters than ASCII in
// Punycode and answers it in Unicode. An odd name stays as it is: it must not hide the others of its list.
func cfName(name string) string {
	if ascii, err := cleanName(name); err == nil {
		return ascii
	}
	return strings.ToLower(name)
}

// zones lists every domain the token sees. Seeing one says nothing about writing to it.
func (c cloudflare) zones(ctx context.Context) ([]cfZone, error) {
	return cfList[cfZone](ctx, c, "/zones", url.Values{}, cfPerPage)
}

// cfList reads a list page by page. A list that is not whole is an error, never a shorter list.
func cfList[T any](ctx context.Context, c cloudflare, path string, query url.Values, perPage int) ([]T, error) {
	var all []T
	query.Set("per_page", strconv.Itoa(perPage))
	for page := 1; page <= cfMaxPages; page++ {
		var items []T
		query.Set("page", strconv.Itoa(page))
		info, err := c.do(ctx, http.MethodGet, path, query, nil, &items)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if page >= info.TotalPages && (info.TotalPages > 0 || len(items) < perPage) {
			if info.TotalCount > 0 && info.TotalCount != len(all) { // it changed while it was read
				return nil, fmt.Errorf("%w: %d of %d entries", ErrUnavailable, len(all), info.TotalCount)
			}
			return all, nil
		}
	}
	return nil, errTooMany
}

// AddTXT looks first: a certificate order may already have written its value.
func (c cloudflare) AddTXT(ctx context.Context, zoneID, name, value string) (string, error) {
	ids, err := c.txt(ctx, zoneID, name, value)
	if err != nil {
		return "", err
	}
	if len(ids) > 0 {
		return ids[0], nil
	}
	return c.addTXT(ctx, zoneID, name, value)
}

// addTXT writes one TXT value beside those that stand at the name, and returns its record id.
func (c cloudflare) addTXT(ctx context.Context, zoneID, name, value string) (string, error) {
	var rec struct{ ID string }
	_, err := c.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(zoneID)+"/dns_records", nil,
		map[string]any{"type": "TXT", "name": name, "content": `"` + value + `"`, "ttl": cfProofTTL}, &rec)
	if err == nil && rec.ID == "" {
		err = fmt.Errorf("%w: a record without an id", ErrUnavailable)
	}
	return rec.ID, err
}

// txt lists the records with this name and exactly this value.
func (c cloudflare) txt(ctx context.Context, zoneID, name, value string) (ids []string, err error) {
	var recs []struct{ ID, Type, Name, Content string }
	if _, err := c.do(ctx, http.MethodGet, "/zones/"+url.PathEscape(zoneID)+"/dns_records", url.Values{"type": {"TXT"}, "name": {name}, "per_page": {"1000"}}, nil, &recs); err != nil {
		return nil, err
	}
	for _, r := range recs {
		if r.Type == "TXT" && cfName(r.Name) == cfName(name) && strings.Trim(r.Content, `"`) == value {
			ids = append(ids, r.ID)
		}
	}
	return ids, nil
}

func (c cloudflare) RemoveTXT(ctx context.Context, zoneID, name, value, id string) (bool, error) {
	if id != "" {
		return c.deleteRecord(ctx, zoneID, id)
	}
	return c.removeTXT(ctx, zoneID, name, value)
}

// removeTXT deletes the one record with this name and exactly this value; every other value at the name stays.
// found false: the list shows no such record. After a write whose answer was lost that may be too early to tell.
func (c cloudflare) removeTXT(ctx context.Context, zoneID, name, value string) (found bool, err error) {
	ids, err := c.txt(ctx, zoneID, name, value)
	for _, id := range ids {
		if _, err := c.deleteRecord(ctx, zoneID, id); err != nil {
			return true, err
		}
		found = true
	}
	return found, err
}

func (c cloudflare) deleteRecord(ctx context.Context, zoneID, id string) (bool, error) {
	_, err := c.do(ctx, http.MethodDelete, "/zones/"+url.PathEscape(zoneID)+"/dns_records/"+url.PathEscape(id), nil, nil, nil)
	if no := (*refusal)(nil); errors.As(err, &no) && no.status == http.StatusNotFound {
		return false, nil // gone already
	}
	return true, err
}

func (c cloudflare) Zone(zoneID, name string, refused func(context.Context)) Editor {
	return CloudflareZone{api: c, id: zoneID, name: name, refused: refused}
}

// CloudflareZone is a zone at Cloudflare, opened with the token of the project that connected it, or of the site. There every value
// is a record of its own with an id. No call replaces a set or a record, and a delete names one record.
type CloudflareZone struct {
	api      cloudflare
	id, name string                // name with the final dot
	refused  func(context.Context) // is told that the token may not write here
}

type cfRecord struct {
	ID       string          `json:"id"`
	Type     string          `json:"type"`
	Name     string          `json:"name"`
	Content  string          `json:"content"`
	TTL      int             `json:"ttl"` // 1: Cloudflare chooses
	Proxied  bool            `json:"proxied"`
	Priority int             `json:"priority"`
	Data     json.RawMessage `json:"data"` // the fields of SRV and CAA; other types have others
}

type cfData struct {
	Priority int    `json:"priority"`
	Weight   int    `json:"weight"`
	Port     int    `json:"port"`
	Target   string `json:"target"`
	Flags    int    `json:"flags"`
	Tag      string `json:"tag"`
	Value    string `json:"value"`
}

// value is the content of the record as a zone file has it.
func (r cfRecord) value() string {
	var d cfData
	switch r.Type {
	case "MX":
		return powerdns.Canonical(r.Type, fmt.Sprintf("%d %s", r.Priority, r.Content))
	case "SRV":
		if json.Unmarshal(r.Data, &d) == nil && d.Target != "" {
			return powerdns.Canonical(r.Type, fmt.Sprintf("%d %d %d %s", d.Priority, d.Weight, d.Port, d.Target))
		}
	case "CAA":
		if json.Unmarshal(r.Data, &d) == nil && d.Tag != "" {
			return powerdns.Canonical(r.Type, fmt.Sprintf("%d %s %s", d.Flags, d.Tag, powerdns.Content("TXT", d.Value)))
		}
	case "TXT":
		return r.Content
	}
	return powerdns.Canonical(r.Type, r.Content)
}

// cfNew is a value as Cloudflare takes a new record.
func cfNew(name, typ, content string, ttl int, proxied bool) (map[string]any, error) {
	rec := map[string]any{"name": strings.TrimSuffix(name, "."), "type": typ, "ttl": max(ttl, 1)}
	if proxied {
		rec["proxied"], rec["ttl"] = true, 1 // it takes no other
	}
	host := func(h string) string {
		if h == "." {
			return h
		}
		return strings.TrimSuffix(h, ".")
	}
	v := powerdns.Canonical(typ, content)
	if err := checkValue(typ, v); err != nil && typ != "NS" {
		return nil, err
	}
	f := strings.Fields(v)
	n := func(i int) int { x, _ := strconv.Atoi(f[i]); return x } // numbers, by checkValue
	switch typ {
	case "MX":
		rec["priority"], rec["content"] = n(0), host(f[1])
	case "SRV":
		rec["data"] = cfData{Priority: n(0), Weight: n(1), Port: n(2), Target: host(f[3])}
	case "CAA":
		rec["data"] = cfData{Flags: n(0), Tag: f[1], Value: powerdns.Canonical("TXT", strings.Join(f[2:], " "))}
	case "CNAME", "NS", "PTR":
		rec["content"] = host(v)
	case "TXT":
		rec["content"] = powerdns.Content(typ, v)
	default:
		rec["content"] = v
	}
	return rec, nil
}

// read lists records of the zone: all, or those of one name.
func (z CloudflareZone) read(ctx context.Context, name string) ([]cfRecord, error) {
	query := url.Values{}
	if name != "" {
		query.Set("name", strings.TrimSuffix(name, "."))
	}
	recs, err := cfList[cfRecord](ctx, z.api, "/zones/"+url.PathEscape(z.id)+"/dns_records", query, cfPerPageRecs)
	if no := (*refusal)(nil); errors.As(err, &no) && no.lost() {
		return nil, fmt.Errorf("%w (%w)", ErrToken, err)
	}
	for i := range recs {
		recs[i].Name = cfName(recs[i].Name)
	}
	return recs, err
}

func cfSets(recs []cfRecord) []powerdns.RRSet {
	at := map[string]int{}
	out := []powerdns.RRSet{}
	for _, r := range recs {
		name := powerdns.NormalizeZone(r.Name)
		i, ok := at[r.Type+" "+name]
		if !ok {
			i = len(out)
			at[r.Type+" "+name] = i
			out = append(out, powerdns.RRSet{Name: name, Type: r.Type, TTL: r.TTL})
		}
		out[i].Records = append(out[i].Records, powerdns.Record{Content: r.value(), Proxied: r.Proxied, ID: r.ID})
	}
	slices.SortFunc(out, func(a, b powerdns.RRSet) int { return strings.Compare(a.Name+a.Type, b.Name+b.Type) })
	return out
}

// Records are the sets of the zone. Cloudflare keeps the zone's own SOA and NS records apart.
func (z CloudflareZone) Records(ctx context.Context) ([]powerdns.RRSet, error) {
	recs, err := z.read(ctx, "")
	if err != nil {
		return nil, err
	}
	return cfSets(recs), nil
}

// Change writes only while the names hold what live says of them.
func (z CloudflareZone) Change(ctx context.Context, live []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	for _, c := range changes {
		if err := powerdns.CheckWritable(z.name, strings.ToLower(c.Name), c.Type); err != nil {
			return nil, err
		}
	}
	sets, err := z.write(ctx, live, powerdns.Apply(live, changes))
	if err != nil {
		return nil, err
	}
	return with(live, sets), nil
}

// SetRecord is the customer's edit of one name and type; without a TTL Cloudflare chooses.
func (z CloudflareZone) SetRecord(ctx context.Context, name, typ string, ttl int, contents []string, merge powerdns.Merge) error {
	return z.edit(ctx, func(live []powerdns.RRSet) (powerdns.RRSet, error) {
		return powerdns.SetOf(z.name, live, name, typ, max(ttl, 1), contents, merge)
	})
}

// DeleteRecord is the customer's delete of one name and type.
func (z CloudflareZone) DeleteRecord(ctx context.Context, name, typ string, merge powerdns.Merge) error {
	return z.edit(ctx, func(live []powerdns.RRSet) (powerdns.RRSet, error) {
		return powerdns.NoneOf(z.name, live, name, typ, merge)
	})
}

func (z CloudflareZone) edit(ctx context.Context, build func([]powerdns.RRSet) (powerdns.RRSet, error)) error {
	live, err := z.Records(ctx)
	if err != nil {
		return err
	}
	set, err := build(live)
	if err != nil {
		return err
	}
	_, err = z.write(ctx, live, []powerdns.RRSet{set})
	return err
}

// errChanged is a clear no of the portal: between the look at a name and the write somebody changed it at Cloudflare, so what was
// decided is not about what stands there.
var errChanged = fmt.Errorf("%w: somebody changed this name at Cloudflare at the same moment. Nothing was written. Try again", powerdns.ErrZone)

// sameRecords: the same records with the same values, in any order.
func sameRecords(typ string, a, b []powerdns.Record) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(x powerdns.Record) bool {
		return !slices.ContainsFunc(b, func(y powerdns.Record) bool {
			return x.ID == y.ID && x.Proxied == y.Proxied && powerdns.Canonical(typ, x.Content) == powerdns.Canonical(typ, y.Content)
		})
	})
}

// write brings sets of the zone from what live says to what they should be, in one request that Cloudflare does whole or not at all,
// and answers them with the ids of their records. It reads their names again just before: when a set is not what live says,
// nothing is written (errChanged). A value that stays keeps its record: its id, whether it is proxied, its comment.
//
// ponytail: Cloudflare has no delete on a condition. A value changed by hand in the moment between that look and the request goes.
func (z CloudflareZone) write(ctx context.Context, live, sets []powerdns.RRSet) ([]powerdns.RRSet, error) {
	type id struct {
		ID  string `json:"id"`
		TTL int    `json:"ttl,omitempty"`
	}
	var batch struct {
		Deletes []id             `json:"deletes,omitempty"`
		Patches []id             `json:"patches,omitempty"`
		Posts   []map[string]any `json:"posts,omitempty"`
	}
	names := map[string][]cfRecord{}
	type post struct {
		name, typ string
		record    *powerdns.Record
	}
	var posted []post // of batch.Posts
	out := make([]powerdns.RRSet, len(sets))
	for i, s := range sets {
		if err := s.CheckNullMX(); err != nil {
			return nil, err
		}
		s.Records = slices.Clone(s.Records)
		out[i] = s
		recs, seen := names[s.Name]
		if !seen {
			var err error
			if recs, err = z.read(ctx, s.Name); err != nil {
				return nil, err
			}
			names[s.Name] = recs
		}
		was, _ := powerdns.Find(live, s.Name, s.Type)
		if now, _ := powerdns.Find(cfSets(recs), s.Name, s.Type); !sameRecords(s.Type, was.Records, now.Records) {
			return nil, errChanged
		}
		for _, r := range recs {
			if r.Type != s.Type || powerdns.NormalizeZone(r.Name) != powerdns.NormalizeZone(s.Name) {
				continue
			}
			v := powerdns.Canonical(r.Type, r.value())
			at := slices.IndexFunc(s.Records, func(w powerdns.Record) bool { return w.ID == r.ID })
			if at < 0 {
				at = slices.IndexFunc(s.Records, func(w powerdns.Record) bool { return w.ID == "" && powerdns.Canonical(s.Type, w.Content) == v })
			}
			if at < 0 {
				batch.Deletes = append(batch.Deletes, id{ID: r.ID})
				continue
			}
			if s.Records[at].ID = r.ID; s.TTL != was.TTL && s.TTL != r.TTL && !r.Proxied {
				batch.Patches = append(batch.Patches, id{ID: r.ID, TTL: s.TTL})
			}
		}
		stands := map[string]bool{}
		for _, r := range s.Records {
			stands[powerdns.Canonical(s.Type, r.Content)] = r.ID != "" || stands[powerdns.Canonical(s.Type, r.Content)]
		}
		for j := range s.Records {
			r := &s.Records[j]
			v := powerdns.Canonical(s.Type, r.Content)
			if stands[v] {
				continue
			}
			stands[v] = true
			rec, err := cfNew(s.Name, s.Type, r.Content, s.TTL, r.Proxied)
			if err != nil {
				return nil, err
			}
			batch.Posts, posted = append(batch.Posts, rec), append(posted, post{powerdns.NormalizeZone(s.Name), s.Type, r})
		}
	}
	if len(batch.Deletes)+len(batch.Patches)+len(batch.Posts) == 0 {
		return out, nil
	}
	var done struct{ Posts []cfRecord }
	_, err := z.api.do(ctx, http.MethodPost, "/zones/"+url.PathEscape(z.id)+"/dns_records/batch", nil, batch, &done)
	var no *refusal
	switch {
	case !errors.As(err, &no):
		if err != nil {
			return nil, err
		}
	case no.code == cfNoRecord: // deleted since that look
		return nil, fmt.Errorf("%w (%w)", errChanged, err)
	case no.lost():
		if z.refused != nil {
			z.refused(ctx)
		}
		return nil, fmt.Errorf("%w (%w)", ErrToken, err)
	case no.code == 0: // not Cloudflare's own words: something on the way there refused it
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	default:
		return nil, fmt.Errorf("%w: Cloudflare does not take this change (code %d)", powerdns.ErrZone, no.code)
	}
	for _, p := range posted {
		i := slices.IndexFunc(done.Posts, func(r cfRecord) bool {
			return r.Type == p.typ && powerdns.NormalizeZone(cfName(r.Name)) == p.name && powerdns.Canonical(r.Type, r.value()) == powerdns.Canonical(p.typ, p.record.Content)
		})
		if i < 0 || done.Posts[i].ID == "" {
			return nil, fmt.Errorf("%w: an answer without the new records", ErrUnavailable) // the next look finds them
		}
		p.record.ID = done.Posts[i].ID
	}
	return out, nil
}
