// Package powerdns serves tenant DNS zones from a PowerDNS Authoritative server over its HTTP API.
//
// A zone belongs to the project named in its account field. Every call that takes a zone name reads that field first:
// the zone namespace is global on the server, and a name in a request proves nothing.
package powerdns

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// ErrZone is a request the server or the rules refuse; the message is safe to show.
var ErrZone = errors.New("zone")

// ErrNotSent: the server was not reached with the change, or refused it, so it cannot arrive later either. After any other error but ErrZone
// it can.
var ErrNotSent = errors.New("the change was not sent, or was refused")

func zonef(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrZone, fmt.Sprintf(format, a...))
}

const accountPrefix = "proxcloud:"

// recordTypes is what a tenant may write. SOA and the apex NS stay the operator's: they decide who serves the zone.
var recordTypes = []string{"A", "AAAA", "CAA", "CNAME", "MX", "NS", "PTR", "SRV", "TXT"}

var zoneNameRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]\.$`)

// Service is one PowerDNS server.
type Service struct {
	URL, ServerID, APIKey string
	ProviderID            string   // the external service, not the server id in the URL
	Nameservers           []string // the NS records of a new zone, fully qualified
	HTTP                  *http.Client
	DNSPort               string // where Test asks the name servers; "" is 53
}

// New builds a service; serverID defaults to localhost, PowerDNS's only server id in practice.
func New(url, serverID, apiKey string, nameservers []string) (*Service, error) {
	if url == "" || apiKey == "" {
		return nil, fmt.Errorf("powerdns: apiUrl and apiKey are required")
	}
	if len(nameservers) == 0 {
		return nil, fmt.Errorf("powerdns: nameservers are required")
	}
	if serverID == "" {
		serverID = "localhost"
	}
	ns := make([]string, 0, len(nameservers))
	for _, n := range nameservers {
		ns = append(ns, strings.TrimRight(n, ".")+".")
	}
	return &Service{URL: strings.TrimRight(url, "/"), ServerID: serverID, APIKey: apiKey, Nameservers: ns,
		// A redirect would carry X-API-Key to a server that nobody entered, and turn a PATCH or DELETE into a GET.
		HTTP: &http.Client{Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Server names the server behind the client: two providers with the same one show the same zones.
func (s *Service) Server() string {
	u, err := url.Parse(s.URL)
	if err != nil {
		return s.URL + " " + s.ServerID
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443"}[u.Scheme]
	}
	return net.JoinHostPort(strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), cmp.Or(port, "80")) + u.Path + " " + s.ServerID
}

// Zone is one tenant zone.
type Zone struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Kind    string  `json:"kind,omitempty"`
	Account string  `json:"account"`
	Serial  int64   `json:"serial,omitempty"`
	RRSets  []RRSet `json:"rrsets,omitempty"`
	// EditedSerial is the serial the server gives in DNS answers: SOA-EDIT makes it differ from Serial.
	EditedSerial int64 `json:"edited_serial,omitempty"`
}

// RRSet is all records of one name and type.
type RRSet struct {
	Name       string   `json:"name"`
	Type       string   `json:"type"`
	TTL        int      `json:"ttl,omitempty"`
	ChangeType string   `json:"changetype,omitempty"`
	Records    []Record `json:"records"`
}

// Record is one record's content.
type Record struct {
	Content  string `json:"content"`
	Disabled bool   `json:"disabled"`
	// Proxied: Cloudflare answers for the record with addresses of its own. Never set for a record on PowerDNS.
	Proxied bool `json:"proxied,omitempty"`
	// ID names the record on a server where each value is one of its own (Cloudflare). "" on PowerDNS. It is in no answer.
	ID string `json:"-"`
}

// do makes one call. With out it wants a JSON document: an answer that has none, or null, or that breaks off, is an error
// and never an empty result, because the sync removes rows on the word of an empty list.
func (s *Service) do(ctx context.Context, method, path string, in, out any) error {
	failure := Failure{Op: method, ProviderID: s.ProviderID}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return failure
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.URL+"/api/v1/servers/"+s.ServerID+path, body)
	if err != nil {
		failure.Reason = "the API address is not valid"
		return failure
	}
	req.Header.Set("X-API-Key", s.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.HTTP.Do(req)
	if err != nil {
		failure.Reason = transportReason(err)
		if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" && method == http.MethodPatch {
			return fmt.Errorf("%w: %w", ErrNotSent, failure)
		}
		return failure
	}
	defer resp.Body.Close()
	failure.Status = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return failure
	}
	if out == nil {
		return nil
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		failure.Reason = "the answer broke off"
		return failure
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) || json.Unmarshal(data, out) != nil {
		failure.Reason = "the answer is not from the PowerDNS API"
		return failure
	}
	return nil
}

// NormalizeZone lowercases a zone name and adds the root dot.
func NormalizeZone(name string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".") + "."
}

// All returns every zone of the server: its API cannot filter by account.
func (s *Service) All(ctx context.Context) ([]Zone, error) {
	var all []Zone
	err := s.do(ctx, http.MethodGet, "/zones", nil, &all)
	return all, err
}

func ownedBy(all []Zone, projectID string) []Zone {
	out := []Zone{}
	for _, z := range all {
		if z.Account == accountPrefix+projectID {
			out = append(out, z)
		}
	}
	return out
}

// List returns the project's zones.
func (s *Service) List(ctx context.Context, projectID string) ([]Zone, error) {
	all, err := s.All(ctx)
	if err != nil {
		return nil, err
	}
	return ownedBy(all, projectID), nil
}

// checkOverlap refuses a name equal to, above or below anything the project does not own. The server answers from the
// longest matching zone with no delegation step, so a child zone would take over its parent's names at once, and a parent
// zone everything its child does not hold. The name server hosts count too: they are not the tenant's to answer for.
func (s *Service) checkOverlap(ctx context.Context, projectID, name string) error {
	all, err := s.All(ctx)
	if err != nil {
		return err
	}
	return s.overlap(all, projectID, name)
}

func (s *Service) overlap(all []Zone, projectID, name string) error {
	foreign := slices.Clone(s.Nameservers)
	for _, z := range all {
		if z.Account != accountPrefix+projectID {
			foreign = append(foreign, NormalizeZone(z.Name))
		}
	}
	for _, f := range foreign {
		if name == f {
			return zonef("zone %s is already taken", name)
		}
		if strings.HasSuffix(name, "."+f) || strings.HasSuffix(f, "."+name) {
			return zonef("zone %s overlaps a zone held elsewhere on this server", name)
		}
	}
	return nil
}

// Create makes a native zone owned by the project. A name the server already holds is refused for any owner, and so is
// one that overlaps what the project does not own. A public suffix is refused because holding co.uk would lock everyone
// else out of every name below it.
func (s *Service) Create(ctx context.Context, projectID, name string) (*Zone, error) {
	return s.create(ctx, projectID, name, nil)
}

// CreateWithGate runs the platform's durable authorization AFTER all live
// preflight I/O and immediately BEFORE POST. The low-level client knows account
// isolation, not user permissions; tenant HTTP/MCP creation must use this gate.
func (s *Service) CreateWithGate(ctx context.Context, projectID, name string, authorize func() error) (*Zone, error) {
	if authorize == nil {
		return nil, fmt.Errorf("powerdns: create authorization gate required")
	}
	return s.create(ctx, projectID, name, authorize)
}

func (s *Service) create(ctx context.Context, projectID, name string, authorize func() error) (*Zone, error) {
	var err error
	name, err = CanonicalZone(name)
	if err != nil {
		return nil, err
	}
	if err := s.CheckAvailable(ctx, projectID, name); err != nil {
		return nil, err
	}
	return s.postZone(ctx, projectID, name, nil, authorize)
}

func (s *Service) postZone(ctx context.Context, projectID, name string, sets []RRSet, authorize func() error) (*Zone, error) {
	body := map[string]any{"name": name, "kind": "Native", "account": accountPrefix + projectID, "nameservers": s.Nameservers}
	soa, err := s.defaultSOA(ctx)
	if err != nil && !settingsHidden(err) { // before the proof is spent: a later try gets the operator's own SOA
		return nil, err
	}
	if placeholderSOA(soa) {
		sets = append(sets, RRSet{Name: name, Type: "SOA", TTL: 3600, Records: []Record{
			{Content: s.Nameservers[0] + " hostmaster." + name + " 0 10800 3600 604800 3600"}}})
	}
	if len(sets) != 0 {
		body["rrsets"] = sets
	}
	if authorize != nil {
		if err := authorize(); err != nil {
			return nil, err
		}
	}
	var z Zone
	err = s.do(ctx, http.MethodPost, "/zones", body, &z)
	switch apiError(err) {
	case http.StatusConflict:
		return nil, zonef("zone %s is already taken", name)
	case http.StatusUnprocessableEntity:
		return nil, zonef("the DNS server refused zone %s or its records", name)
	}
	if err != nil {
		return nil, err
	}
	// Two creates can pass the check together and the server takes both. Each one looks again, so an overlap never stays;
	// when both see it both lose, and a retry settles it.
	if err := s.checkOverlap(ctx, projectID, name); err != nil {
		if derr := s.Delete(ctx, projectID, name); derr != nil {
			return nil, derr
		}
		return nil, err
	}
	return &z, nil
}

// defaultSOA is the server's default-soa-content: the SOA of a zone made without one.
func (s *Service) defaultSOA(ctx context.Context) (string, error) {
	var settings []struct{ Name, Value string }
	if err := s.do(ctx, http.MethodGet, "/config", nil, &settings); err != nil {
		return "", err
	}
	for _, c := range settings {
		if c.Name == "default-soa-content" {
			return c.Value, nil
		}
	}
	return "", nil
}

// settingsHidden reports that the server, or a proxy before it, does not give out its settings: asking again changes
// nothing. A create then goes on without them. Any other error may be over in a minute.
func settingsHidden(err error) bool {
	return slices.Contains([]int{http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented}, apiError(err))
}

// placeholderSOA reports a default that must not reach a zone: PowerDNS ships one that names a server
// "a.misconfigured...". What the operator set instead is used as it is, and a server that does not say counts as unset.
func placeholderSOA(content string) bool {
	content = strings.TrimSpace(content)
	return content == "" || strings.HasPrefix(content, "a.misconfigured.")
}

// PowerDNS encodes a slash in a zone id as =2F, not as a path separator.
func zonePath(name string) string {
	return "/zones/" + strings.ReplaceAll(url.PathEscape(NormalizeZone(name)), "%2F", "=2F")
}

// get reads a zone and proves the project owns it. A zone of another project looks absent.
func (s *Service) get(ctx context.Context, projectID, name string) (*Zone, error) {
	var z Zone
	err := s.do(ctx, http.MethodGet, zonePath(name), nil, &z)
	if apiError(err) == http.StatusNotFound {
		return nil, zonef("zone not found")
	}
	if err != nil {
		return nil, err
	}
	if NormalizeZone(z.Name) != NormalizeZone(name) {
		return nil, Failure{Op: http.MethodGet, ProviderID: s.ProviderID, Reason: "the answer is for another zone"}
	}
	if z.Account != accountPrefix+projectID {
		return nil, zonef("zone not found")
	}
	return &z, nil
}

// Records lists a zone's record sets. The SOA is the server's business and stays out.
func (s *Service) Records(ctx context.Context, projectID, name string) ([]RRSet, error) {
	z, err := s.get(ctx, projectID, name)
	if err != nil {
		return nil, err
	}
	out := make([]RRSet, 0, len(z.RRSets))
	for _, r := range z.RRSets {
		if r.Type != "SOA" {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b RRSet) int { return strings.Compare(a.Name+a.Type, b.Name+b.Type) })
	return out, nil
}

// recordName turns what the user typed ("www", "@", a full name with or without the root dot) into a name inside the
// zone. A literal www.example.org.example.org. has to be typed with the dot.
func recordName(zone, name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	bare := strings.TrimSuffix(zone, ".")
	switch {
	case strings.Contains(name, `\`): // a server reads \097 as an a: the rules about names (Merge) would not know the name
		return "", zonef("a name cannot have a backslash. Type the characters themselves")
	case name == "" || name == "@":
		return zone, nil
	case strings.HasSuffix(name, "."):
	case name == bare || strings.HasSuffix(name, "."+bare):
		name += "."
	default:
		name += "." + zone
	}
	if name != zone && !strings.HasSuffix(name, "."+zone) {
		return "", zonef("%s is outside zone %s", name, zone)
	}
	return name, nil
}

// CheckWritable refuses what nobody may write into zone, and a name outside it. Names end in a dot.
func CheckWritable(zone, name, typ string) error {
	if !slices.Contains(recordTypes, typ) {
		return zonef("record type %s is not available (use one of %s)", typ, strings.Join(recordTypes, ", "))
	}
	if name != zone && !strings.HasSuffix(name, "."+zone) {
		return zonef("%s is outside zone %s", name, zone)
	}
	if typ == "NS" && name == zone {
		return zonef("the zone's own NS records cannot be changed here")
	}
	return nil
}

// Merge has the last word on an edit of one name and type: was is the set that stands there, without records when there is
// none, and set the one that was asked for, without records for a delete. It answers what to write.
type Merge func(was, set RRSet) (RRSet, error)

// SetRecord replaces all records of one name and type. TXT content is quoted when the user did not. A record that is switched
// off on the server stays off: who saves a list cannot see that it was. merge may be nil.
func (s *Service) SetRecord(ctx context.Context, projectID, zone, name, typ string, ttl int, contents []string, merge Merge) error {
	return s.edit(ctx, projectID, zone, func(sets []RRSet) (RRSet, error) {
		return SetOf(NormalizeZone(zone), sets, name, typ, cmp.Or(max(ttl, 0), 3600), contents, merge)
	})
}

// DeleteRecord removes all records of one name and type. merge may be nil.
func (s *Service) DeleteRecord(ctx context.Context, projectID, zone, name, typ string, merge Merge) error {
	return s.edit(ctx, projectID, zone, func(sets []RRSet) (RRSet, error) {
		return NoneOf(NormalizeZone(zone), sets, name, typ, merge)
	})
}

func (s *Service) edit(ctx context.Context, projectID, zone string, build func([]RRSet) (RRSet, error)) error {
	z, err := s.get(ctx, projectID, zone)
	if err != nil {
		return err
	}
	set, err := build(z.RRSets)
	if err != nil {
		return err
	}
	return s.patch(ctx, z.Name, set)
}

const (
	maxZoneSets     = 5000
	maxRecordValues = 100
)

// ErrRecordLimit is a DNS edit refused before any records were written.
var ErrRecordLimit = fmt.Errorf("%w: record limit", ErrZone)

// SetOf is the set that SetRecord writes into zone (its name, with the final dot), which holds the sets live. Whoever stores
// zones elsewhere takes it from here too, so that an edit follows the same rules on every server.
func SetOf(zone string, live []RRSet, name, typ string, ttl int, contents []string, merge Merge) (RRSet, error) {
	was, set, err := editable(zone, live, name, typ)
	if err != nil {
		return set, err
	}
	if len(contents) == 0 {
		return set, zonef("a record needs content")
	}
	if len(live) >= maxZoneSets {
		if _, exists := Find(live, set.Name, set.Type); !exists {
			return set, fmt.Errorf("%w: a zone can have at most %d record sets; delete one before adding another", ErrRecordLimit, maxZoneSets)
		}
	}
	// A record set above the limit can still be changed without growing.
	limit := max(maxRecordValues, len(was.Records))
	if len(contents) > limit {
		return set, fmt.Errorf("%w: a record set can grow to at most %d values", ErrRecordLimit, maxRecordValues)
	}
	set.TTL = ttl
	proxied := slices.ContainsFunc(was.Records, func(r Record) bool { return r.Proxied })
	for _, c := range contents {
		c = strings.TrimSpace(c)
		if set.Type == "TXT" && !strings.HasPrefix(c, `"`) {
			c = Content(set.Type, c)
		}
		off := slices.ContainsFunc(was.Records, func(r Record) bool {
			return r.Disabled && Canonical(set.Type, r.Content) == Canonical(set.Type, c)
		})
		set.Records = append(set.Records, Record{Content: c, Disabled: off, Proxied: proxied})
	}
	set, err = merge.apply(was, set)
	if err == nil && len(set.Records) > limit {
		return set, fmt.Errorf("%w: a record set can grow to at most %d values, including values kept by the portal", ErrRecordLimit, maxRecordValues)
	}
	return set, err
}

// NoneOf is SetOf for DeleteRecord: the set without the caller's records.
func NoneOf(zone string, live []RRSet, name, typ string, merge Merge) (RRSet, error) {
	was, set, err := editable(zone, live, name, typ)
	if err != nil {
		return set, err
	}
	return merge.apply(was, set)
}

func (m Merge) apply(was, set RRSet) (RRSet, error) {
	if m == nil {
		return set, nil
	}
	return m(was, set)
}

// editable finds the set of a name that a user typed, and an empty one to take its place.
func editable(zone string, live []RRSet, name, typ string) (was, set RRSet, err error) {
	set = RRSet{Type: strings.ToUpper(typ), Records: []Record{}}
	if set.Name, err = recordName(zone, name); err != nil {
		return was, set, err
	}
	if err := CheckWritable(zone, set.Name, set.Type); err != nil {
		return was, set, err
	}
	was, _ = Find(live, set.Name, set.Type)
	return was, set, nil
}

// Change writes several changes of a project's zone in one request: all of them, or none.
func (s *Service) Change(ctx context.Context, projectID, zone string, changes []Change) error {
	z, err := s.get(ctx, projectID, zone)
	if err != nil && !errors.Is(err, ErrZone) {
		err = fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	if err != nil {
		return err
	}
	sets := Apply(z.RRSets, changes)
	for _, r := range sets {
		if err := CheckWritable(z.Name, r.Name, r.Type); err != nil {
			return err
		}
	}
	if len(sets) == 0 {
		return nil
	}
	return s.patch(ctx, z.Name, sets...)
}

// patch writes whole sets; one without records is deleted.
func (s *Service) patch(ctx context.Context, zone string, sets ...RRSet) error {
	for i := range sets {
		if err := sets[i].CheckNullMX(); err != nil {
			return err
		}
		sets[i].ChangeType = "REPLACE"
		if len(sets[i].Records) == 0 {
			sets[i].ChangeType = "DELETE"
		}
	}
	err := s.do(ctx, http.MethodPatch, zonePath(zone), map[string]any{"rrsets": sets}, nil)
	status := apiError(err)
	if status == http.StatusUnprocessableEntity || status == http.StatusConflict {
		names := make([]string, len(sets))
		for i, set := range sets {
			names[i] = set.Name + " (" + set.Type + ")"
		}
		return zonef("the DNS server refused the change of %s; check the record values and any conflicting records", strings.Join(names, ", "))
	}
	if status/100 == 3 || status/100 == 4 {
		return fmt.Errorf("%w: %w", ErrNotSent, err)
	}
	return err
}

// Delete removes a zone. One already gone is a no-op.
func (s *Service) Delete(ctx context.Context, projectID, name string) error {
	z, err := s.get(ctx, projectID, name)
	if errors.Is(err, ErrZone) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.do(ctx, http.MethodDelete, zonePath(z.Name), nil, nil)
}

// ZoneData is the cache row payload.
func (s *Service) ZoneData(z *Zone) map[string]any {
	return map[string]any{"zone": map[string]any{
		"name": z.Name, "status": "ACTIVE", "serial": z.Serial, "nameservers": anyStrings(s.Nameservers),
	}}
}

func anyStrings(in []string) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

// ZoneSyncProvider gives the periodic sync a project's zones (providers.Provider + ProjectScoped + VanishGrace).
type ZoneSyncProvider struct {
	svc               *Service
	region, projectID string
	all               []Zone
}

// ZoneSyncProvider builds the sync provider of one project from a list of the whole server (All): a run of the sync
// reads that list once for all projects. Reconcile against the time the list was read.
func (s *Service) ZoneSyncProvider(region, projectID string, all []Zone) *ZoneSyncProvider {
	return &ZoneSyncProvider{svc: s, region: region, projectID: projectID, all: all}
}

func (p *ZoneSyncProvider) Type() string          { return cloud.TypeDNSZone }
func (p *ZoneSyncProvider) ProjectID() string     { return p.projectID }
func (p *ZoneSyncProvider) CompareKeys() []string { return []string{} }

// VanishGrace keeps the row of a zone made after the list was read, and does not bring back one deleted since. The minute
// is for the clocks of two API replicas.
func (p *ZoneSyncProvider) VanishGrace() time.Duration { return time.Minute }

// List is the project's part of the list.
func (p *ZoneSyncProvider) List(context.Context) ([]cloud.CloudResource, error) {
	list := ownedBy(p.all, p.projectID)
	out := make([]cloud.CloudResource, 0, len(list))
	for i := range list {
		out = append(out, cloud.CloudResource{
			ExternalID: list[i].Name, ProjectID: p.projectID, Region: p.region, Type: cloud.TypeDNSZone,
			Data: p.svc.ZoneData(&list[i]),
		})
	}
	return out, nil
}
