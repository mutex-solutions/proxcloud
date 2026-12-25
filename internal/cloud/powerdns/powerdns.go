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
		HTTP: &http.Client{Timeout: 30 * time.Second}}, nil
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
}

type apiError struct {
	Status int
	Msg    string
}

func (e *apiError) Error() string { return fmt.Sprintf("powerdns: %d: %s", e.Status, e.Msg) }

// do makes one call. With out it wants a JSON document: an answer that has none, or null, or that breaks off, is an error
// and never an empty result, because the sync removes rows on the word of an empty list.
func (s *Service) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.URL+"/api/v1/servers/"+s.ServerID+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", s.APIKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(data))
		}
		return &apiError{Status: resp.StatusCode, Msg: e.Error}
	}
	if out == nil {
		return nil
	}
	if readErr != nil {
		return fmt.Errorf("powerdns: the answer broke off: %w", readErr)
	}
	if d := bytes.TrimSpace(data); len(d) == 0 || string(d) == "null" {
		return fmt.Errorf("powerdns: HTTP %d without the data that was asked for", resp.StatusCode)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("powerdns: HTTP %d with an answer that is not from its API: %w", resp.StatusCode, err)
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
	body := map[string]any{"name": name, "kind": "Native", "account": accountPrefix + projectID, "nameservers": s.Nameservers}
	soa, err := s.defaultSOA(ctx)
	if err != nil && !settingsHidden(err) { // before the proof is spent: a later try gets the operator's own SOA
		return nil, err
	}
	if placeholderSOA(soa) {
		body["rrsets"] = []RRSet{{Name: name, Type: "SOA", TTL: 3600, Records: []Record{
			{Content: s.Nameservers[0] + " hostmaster." + name + " 0 10800 3600 604800 3600"}}}}
	}
	if authorize != nil {
		if err := authorize(); err != nil {
			return nil, err
		}
	}
	var z Zone
	err = s.do(ctx, http.MethodPost, "/zones", body, &z)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusConflict {
		return nil, zonef("zone %s is already taken", name)
	}
	if errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity {
		return nil, zonef("%s", ae.Msg)
	}
	if err != nil {
		return nil, err
	}
	// Two creates can pass the check together and the server takes both. Each one looks again, so an overlap never stays;
	// when both see it both lose, and a retry settles it.
	if err := s.checkOverlap(ctx, projectID, name); err != nil {
		if derr := s.do(ctx, http.MethodDelete, "/zones/"+name, nil, nil); derr != nil {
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
	var ae *apiError
	return errors.As(err, &ae) && slices.Contains([]int{http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented}, ae.Status)
}

// placeholderSOA reports a default that must not reach a zone: PowerDNS ships one that names a server
// "a.misconfigured...". What the operator set instead is used as it is, and a server that does not say counts as unset.
func placeholderSOA(content string) bool {
	content = strings.TrimSpace(content)
	return content == "" || strings.HasPrefix(content, "a.misconfigured.")
}

// get reads a zone and proves the project owns it. A zone of another project looks absent.
func (s *Service) get(ctx context.Context, projectID, name string) (*Zone, error) {
	var z Zone
	err := s.do(ctx, http.MethodGet, "/zones/"+NormalizeZone(name), nil, &z)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
		return nil, zonef("zone not found")
	}
	if err != nil {
		return nil, err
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

func checkWritable(zone, name, typ string) error {
	if !slices.Contains(recordTypes, typ) {
		return zonef("record type %s is not available (use one of %s)", typ, strings.Join(recordTypes, ", "))
	}
	if typ == "NS" && name == zone {
		return zonef("the zone's own NS records are set by the operator")
	}
	return nil
}

// SetRecord replaces all records of one name and type. TXT content is quoted when the user did not.
func (s *Service) SetRecord(ctx context.Context, projectID, zone, name, typ string, ttl int, contents []string) error {
	z, err := s.get(ctx, projectID, zone)
	if err != nil {
		return err
	}
	typ = strings.ToUpper(typ)
	full, err := recordName(z.Name, name)
	if err != nil {
		return err
	}
	if err := checkWritable(z.Name, full, typ); err != nil {
		return err
	}
	if len(contents) == 0 {
		return zonef("a record needs content")
	}
	if ttl <= 0 {
		ttl = 3600
	}
	records := make([]Record, 0, len(contents))
	for _, c := range contents {
		c = strings.TrimSpace(c)
		if typ == "TXT" && !strings.HasPrefix(c, `"`) {
			c = `"` + strings.ReplaceAll(c, `"`, `\"`) + `"`
		}
		records = append(records, Record{Content: c})
	}
	return s.patch(ctx, z.Name, RRSet{Name: full, Type: typ, TTL: ttl, ChangeType: "REPLACE", Records: records})
}

// DeleteRecord removes all records of one name and type.
func (s *Service) DeleteRecord(ctx context.Context, projectID, zone, name, typ string) error {
	z, err := s.get(ctx, projectID, zone)
	if err != nil {
		return err
	}
	typ = strings.ToUpper(typ)
	full, err := recordName(z.Name, name)
	if err != nil {
		return err
	}
	if err := checkWritable(z.Name, full, typ); err != nil {
		return err
	}
	return s.patch(ctx, z.Name, RRSet{Name: full, Type: typ, ChangeType: "DELETE", Records: []Record{}})
}

func (s *Service) patch(ctx context.Context, zone string, rr RRSet) error {
	err := s.do(ctx, http.MethodPatch, "/zones/"+zone, map[string]any{"rrsets": []RRSet{rr}}, nil)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status == http.StatusUnprocessableEntity {
		return zonef("%s", ae.Msg) // what the server says about bad content is what the user must fix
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
	return s.do(ctx, http.MethodDelete, "/zones/"+z.Name, nil, nil)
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
