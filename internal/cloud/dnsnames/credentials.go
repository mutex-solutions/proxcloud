package dnsnames

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/idna"

	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Site owns what belongs to the site itself and to no project. A real project id is 24 hexadecimal characters.
const Site = "site"

const (
	maxCredentials = 10              // per owner
	busyFor        = 2 * time.Minute // longer than checkLimit: a check that still runs is never taken for a dead one
	checkLimit     = time.Minute
	cleanTries     = 5
	// settleFor is how long an empty answer proves nothing: a write whose answer was lost may still show up. Counted from
	// the claim the value was stored in, so it is far longer than checkLimit, in which the write must start.
	settleFor = 5 * time.Minute
	// giveUpAfter is how long a test record that cannot be removed holds up the deletion of its project.
	giveUpAfter = 24 * time.Hour
	challenge   = "_acme-challenge."

	noKeyMsg       = "DNS tokens are not available: the portal has no encryption key to protect them with. Ask the operator to set an encryption key of 32 characters or more"
	unavailableMsg = "%s does not answer now. Nothing was changed here. Try again in a few minutes"
	unknownMsg     = "%s did not say whether it wrote the test record at %s. The portal looks for it for some minutes and removes it. Try again in a few minutes"
	refusedMsg     = "%s does not accept this token. It may be mistyped, expired or withdrawn, or limited to addresses that are not this portal's"
	rightsMsg      = "A token needs two rights at Cloudflare, for the domain it is for: Zone, DNS, Edit and Zone, Zone, Read"
	busyMsg        = "This token is being checked or changed right now. Try again in a moment"
)

var credentialName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

// Zone is a domain a token can see. Editable says that a record was written there and removed again with this token, at
// the last check that got an answer to both; the list of a provider proves no right to write.
type Zone struct {
	Name     string `json:"name"`
	ZoneID   string `json:"zoneId"`
	Active   bool   `json:"active"` // the provider serves the domain; false while its name servers still are elsewhere
	Editable bool   `json:"editable"`
	// CheckedAt is when writing was last tried.
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
	ProvedFor string     `json:"provedFor,omitempty"` // last TXT name proved, unknown for older checks
	// NameServers are those that serve the domain there.
	NameServers []string `json:"nameServers,omitempty"`
	scoped      bool     // Only in For's result: the writer must keep this zone id.
}

// probe is a test record: stored before it is written, dropped once it is known to be gone.
type probe struct {
	ZoneID string    `json:"zoneId"`
	Name   string    `json:"name"`
	Value  string    `json:"value"`
	Tries  int       `json:"tries,omitempty"` // refusals to remove it; an outage is none
	At     time.Time `json:"at"`              // database time of the claim it was stored in
}

// txtProof belongs to a physical deSEC zone. Check identifies this proof, so
// a late refusal cannot erase a newer check for the same record.
type txtProof struct {
	ZoneID string `json:"zoneId"`
	Name   string `json:"name"`
	Check  string `json:"check"`
}

// Credential is a row of dnsCredential: a DNS token of a project, or of the site. No answer, log line or audit event
// holds the token: answers are made of View.
type Credential struct {
	ID        string     `json:"id"`
	ProjectID string     `json:"projectId"`
	Name      string     `json:"name"`
	Provider  string     `json:"provider"`
	KeyID     string     `json:"keyId"`  // the portal key the token is sealed with (public)
	Sealed    string     `json:"sealed"` // base64 of the sealed token, prefixed with v2: for provider fields
	Zones     []Zone     `json:"zones"`
	Problem   string     `json:"problem,omitempty"`
	CreatedAt *time.Time `json:"createdAt"`
	CreatedBy string     `json:"createdBy,omitempty"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"`
	Probes    []probe    `json:"probes,omitempty"`
	// BusyUntil (database time) is set while a check, a change or a cleanup of this row runs. It ends by itself after a
	// crash. Claim names that run: one that outlived its time writes nothing over the next one's work (held).
	BusyUntil  *time.Time `json:"busyUntil,omitempty"`
	Claim      string     `json:"claim,omitempty"`
	TXTProofs  []txtProof `json:"txtProofs,omitempty"` // deSEC only, oldest first
	claimedAt  time.Time  // database time
	checkedTXT *txtProof  // a check's change to the list, applied at release
}

// ProviderName labels the credential even if its provider is no longer offered.
func (c *Credential) ProviderName() string {
	if p := providerByID(c.Provider); p != nil {
		return p.Name
	}
	return c.Provider
}

// Record is a TXT record the portal wrote, or may have written, and has not removed.
type Record struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// View is a credential as the API answers it.
type View struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Provider  string     `json:"provider"`
	Levels    []string   `json:"levels"`
	Zones     []Zone     `json:"zones"`
	Problem   string     `json:"problem,omitempty"` // why the provider refused the token at the last check
	CreatedAt *time.Time `json:"createdAt"`
	CheckedAt *time.Time `json:"checkedAt,omitempty"` // when the provider last listed the domains
	// Pending are test records the portal still tries to remove.
	Pending []Record `json:"pending,omitempty"`
	// Leftover are test records the portal gave up removing. The owner of the domain can delete them.
	Leftover []Record `json:"leftover,omitempty"`
}

// CheckResult is what a check found.
type CheckResult struct {
	OK      bool   `json:"ok"`
	Zone    string `json:"zone,omitempty"`
	Record  string `json:"record,omitempty"` // the name the test record was written at
	Message string `json:"message"`
}

func (c *Credential) view() View {
	v := View{ID: c.ID, Name: c.Name, Provider: c.Provider, Zones: c.Zones, Problem: c.Problem, CreatedAt: c.CreatedAt, CheckedAt: c.CheckedAt}
	if p := providerByID(c.Provider); p != nil {
		v.Levels = p.Levels
	}
	if v.Zones == nil {
		v.Zones = []Zone{}
	}
	for _, p := range c.Probes {
		if p.Tries >= cleanTries {
			v.Leftover = append(v.Leftover, Record{Name: p.Name, Value: p.Value})
		} else {
			v.Pending = append(v.Pending, Record{Name: p.Name, Value: p.Value})
		}
	}
	return v
}

// records names every test record of the row.
func (c *Credential) records() []Record {
	out := make([]Record, len(c.Probes))
	for i, p := range c.Probes {
		out[i] = Record{Name: p.Name, Value: p.Value}
	}
	return out
}

// Credentials keeps the DNS tokens. Keys nil: no token is taken or used.
type Credentials struct {
	Store    *pgdoc.Store
	Keys     *textcrypt.BlobKeys
	Endpoint string // test override for the driver's fixed API address
}

// NewCredentials keeps the rows in s, each token sealed with keys.
func NewCredentials(s *pgdoc.Store, keys *textcrypt.BlobKeys) *Credentials {
	return &Credentials{Store: s, Keys: keys}
}

func conflict(msg string) error { return httpx.NewError(http.StatusConflict, http.StatusConflict, msg) }

func notFound() error { return httpx.NotFound("DNS token not found") }

// Older replicas replace the whole row when claiming a check. They preserve
// sealed but drop unknown fields, and reject the colon when decoding base64.
func (c *Credential) sealFormat() (prefix string, aad []byte) {
	ownerAndID := c.ProjectID + "\x00" + c.ID
	if c.Provider == "cloudflare" {
		return "", []byte("dns-credential\x00" + ownerAndID)
	}
	return "v2:", []byte("dns-credential\x00v2\x00" + c.Provider + "\x00" + ownerAndID)
}

func (s *Credentials) seal(c *Credential, fields map[string]string) error {
	prefix, aad := c.sealFormat()
	var plain []byte
	if prefix == "" {
		plain = []byte(fields["token"])
	} else {
		var err error
		plain, err = json.Marshal(fields)
		if err != nil {
			return errors.New("the DNS credential could not be encoded")
		}
	}
	keyID, blob, err := s.Keys.Seal(plain, aad)
	if errors.Is(err, textcrypt.ErrBlobKey) {
		return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, noKeyMsg)
	} else if err != nil {
		return errors.New("the DNS token could not be sealed")
	}
	c.KeyID, c.Sealed = keyID, prefix+base64.StdEncoding.EncodeToString(blob)
	return nil
}

// client opens the token of a row. It fails closed: a blob that is not this owner's and this id's does not open.
func (s *Credentials) client(c *Credential) (Driver, error) {
	unreadable := httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "This token cannot be read: the portal's encryption key is missing or is not the one it was stored with. Enter the token again")
	p := providerByID(c.Provider)
	prefix, aad := c.sealFormat()
	encoded, ok := strings.CutPrefix(c.Sealed, prefix)
	if p == nil || !ok {
		return nil, unreadable
	}
	blob, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || s.Keys == nil {
		return nil, unreadable
	}
	plain, err := s.Keys.Open(c.KeyID, blob, aad)
	if err != nil {
		return nil, unreadable
	}
	var fields map[string]string
	if prefix != "" {
		if json.Unmarshal(plain, &fields) != nil || fields == nil {
			return nil, unreadable
		}
	} else {
		fields = map[string]string{"token": string(plain)}
	}
	driver, err := p.open(fields, s.Endpoint)
	if err != nil {
		return nil, unreadable
	}
	if p.Writes == "set" || p.Writes == "guarded-set" {
		d := setDriver{Driver: driver, provider: p, db: s.Store.DB()}
		if p.ID == "desec" {
			d.denied = func(ctx context.Context, zone, name string) { s.forgetTXTProof(ctx, c, zone, name) }
		}
		return d, nil
	}
	return driver, nil
}

// tokenZones checks a new credential with one read. A named driver reads the
// single zone specified by its fields; a list driver must return every page.
func (s *Credentials) tokenZones(ctx context.Context, owner, provider string, fields map[string]string) ([]Zone, error) {
	p := providerByID(provider)
	if p == nil {
		return nil, httpx.BadRequest("Unknown DNS provider. See certificate-options")
	}
	if owner == Site && !p.records() {
		return nil, httpx.BadRequest("The site's DNS provider must support records")
	}
	if err := p.validate(fields); err != nil {
		return nil, err
	}
	if s.Keys.ActiveID() == "" { // before the credential travels
		return nil, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, noKeyMsg)
	}
	driver, err := p.open(fields, s.Endpoint)
	if err != nil {
		return nil, httpx.BadRequest("Invalid DNS credential fields")
	}
	zones, err := driver.Zones(ctx)
	if err != nil {
		return nil, p.listErr(err)
	}
	if len(zones) == 0 {
		if provider == "cloudflare" {
			return nil, httpx.BadRequest("This token sees no domain. " + rightsMsg)
		}
		return nil, httpx.BadRequest("This key sees no domain")
	}
	if p.Zones == "named" && len(zones) != 1 {
		return nil, httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, "The provider did not return a single domain")
	}
	for i := range zones {
		zones[i].Editable, zones[i].CheckedAt, zones[i].ProvedFor = false, nil, ""
	}
	return zones, nil
}

// Keep only the numeric refusal or a known outage in the log. A driver may
// otherwise pass along a parser error containing the credential.
func (p *Provider) listErr(err error) error {
	var no *refusal
	switch {
	case errors.As(err, &no):
		msg := fmt.Sprintf(refusedMsg, p.Name)
		if p.ID == "cloudflare" {
			msg += ". " + rightsMsg
		}
		return httpx.BadRequest(msg).WithCause(no)
	case errors.Is(err, errTooMany):
		if p.ID == "cloudflare" {
			return httpx.BadRequest("This token sees more than 2000 domains. Make one for the domain you need")
		}
		return httpx.BadRequest("This token sees more than 2000 domains. Use the CNAME if offered, or upload a certificate")
	}
	return httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, fmt.Sprintf(unavailableMsg, p.Name)).WithCause(ErrUnavailable)
}

// listZones reads the domains the token sees; what was proved about a domain in known is kept.
func listZones(ctx context.Context, driver Driver, known []Zone) ([]Zone, error) {
	zones, err := driver.Zones(ctx)
	if err != nil {
		return nil, err
	}
	for i, z := range zones {
		if at := slices.IndexFunc(known, func(k Zone) bool { return k.ZoneID == z.ZoneID }); at >= 0 {
			zones[i].Editable, zones[i].CheckedAt, zones[i].ProvedFor = known[at].Editable, known[at].CheckedAt, known[at].ProvedFor
		}
	}
	return zones, nil
}

// open reads a row of the owner and opens its token. ErrToken: there is no such row. One that this portal cannot read, for want of its
// key, is another error: the token is as good as before.
func (s *Credentials) open(ctx context.Context, owner, id string) (c Credential, driver Driver, err error) {
	found, err := s.Store.Get(ctx, id, &c)
	if err != nil {
		return c, driver, err
	}
	if !found || c.ProjectID != owner {
		return c, driver, fmt.Errorf("%w (no such token)", ErrToken)
	}
	driver, err = s.client(&c)
	return c, driver, err
}

// HostedKey is the Place.Key of a zone at Cloudflare.
func HostedKey(zoneID string) string { return "cloudflare/" + zoneID }

// Zone is the zone at Cloudflare that a token of the owner opens. What is wrong with the token is an HTTPError, ErrToken
// when it is gone.
func (s *Credentials) Zone(ctx context.Context, owner, id, zoneID, name string) (Place, error) {
	p := Place{Key: HostedKey(zoneID), Name: powerdns.NormalizeZone(name), Token: id}
	c, driver, err := s.open(ctx, owner, id)
	if err != nil {
		return p, err
	}
	zoner, ok := driver.(Zoner)
	if !ok || !providerByID(c.Provider).records() {
		return p, ErrToken
	}
	p.Backend = zoner.Zone(zoneID, p.Name, func(ctx context.Context) { s.mayNotWrite(ctx, c, zoneID) })
	checked := c.CheckedAt
	if i := slices.IndexFunc(c.Zones, func(z Zone) bool { return z.ZoneID == zoneID }); c.Problem != "" {
		p.NoWrite = "DNS token " + c.Name + ": " + c.Problem
	} else if i >= 0 {
		if checked = c.Zones[i].CheckedAt; checked != nil && !c.Zones[i].Editable {
			p.NoWrite = "DNS token " + c.Name + " may not change its records. " + rightsMsg + ". When it has them, choose Prove writing beside the token"
		}
	}
	if checked != nil {
		p.CheckedAt = *checked
	}
	return p, nil
}

// mayNotWrite notes on the row of a token that Cloudflare just refused a write of it in a zone, as a check that finds it does: whoever needs
// the zone next knows it before he tries. Not after somebody entered another token meanwhile.
func (s *Credentials) mayNotWrite(ctx context.Context, c Credential, zoneID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeLimit)
	defer cancel()
	if err := s.Store.DB().WithTx(ctx, func(tc context.Context) error {
		var row Credential
		found, err := s.Store.GetForUpdate(tc, c.ID, &row)
		i := slices.IndexFunc(row.Zones, func(z Zone) bool { return z.ZoneID == zoneID })
		if err != nil || !found || row.Sealed != c.Sealed || i < 0 {
			return err
		}
		now := time.Now().UTC()
		row.Zones[i].Editable, row.Zones[i].CheckedAt, row.Zones[i].ProvedFor = false, &now, ""
		_, err = s.Store.Replace(tc, row.ID, &row)
		return err
	}); err != nil {
		slog.Warn("DNS token: that it may not write is not stored", "credential", c.ID, "zone", zoneID, "err", err)
	}
}

// Domains asks Cloudflare which domains a token of the owner sees now, and stores nothing. ErrToken: Cloudflare refuses it, or it is
// gone. After any other error nothing is known.
func (s *Credentials) Domains(ctx context.Context, owner, id string) ([]Zone, error) {
	_, driver, err := s.open(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	zones, err := driver.Zones(ctx)
	if no := (*refusal)(nil); errors.As(err, &no) && no.lost() {
		err = fmt.Errorf("%w (%w)", ErrToken, err)
	}
	return zones, err
}

// Holding is the domain that holds name, of those the token saw at the last check.
func (c *Credential) Holding(name string) Zone {
	if z := zoneOf(c.Zones, name); z != nil {
		return *z
	}
	return Zone{}
}

// Hold keeps a credential of the owner in place until the transaction of tc ends, for a row that will name it. It refuses one that was
// deleted since its check, or whose token was changed and has not proved that it may write the zone.
func (s *Credentials) Hold(tc context.Context, owner, id, zoneID string) error {
	var c Credential
	found, err := s.Store.GetForUpdate(tc, id, &c)
	switch {
	case err != nil:
		return err
	case !found || c.ProjectID != owner:
		return notFound()
	case !providerByID(c.Provider).records():
		return httpx.BadRequest("This DNS provider does not support editing records")
	case !slices.ContainsFunc(c.Zones, func(z Zone) bool { return z.ZoneID == zoneID && z.Editable }):
		return conflict("This token was changed meanwhile. Try again")
	}
	return nil
}

// List is the owner's credentials, newest first.
func (s *Credentials) List(ctx context.Context, owner string) ([]View, error) {
	var rows []Credential
	if err := s.Store.Find(ctx, pgdoc.M{"projectId": owner}, &rows, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime))); err != nil {
		return nil, err
	}
	out := make([]View, len(rows))
	for i := range rows {
		out[i] = rows[i].view()
	}
	return out, nil
}

func checkName(name string) error {
	if !credentialName.MatchString(name) {
		return httpx.BadRequest("Names of DNS tokens use lowercase letters, digits and dashes, at most 32 characters")
	}
	return nil
}

// Create accepts the original single-token input.
func (s *Credentials) Create(ctx context.Context, owner, sub, name, provider, token string, allowed func(context.Context) error) (*Credential, error) {
	in := credentialInput{name: name, provider: provider}
	if err := in.setToken(token, true); err != nil {
		return nil, err
	}
	return s.create(ctx, owner, sub, in, allowed)
}

// Recheck allowed in the transaction: the project may have been suspended or deleted during the read.
func (s *Credentials) create(ctx context.Context, owner, sub string, in credentialInput, allowed func(context.Context) error) (*Credential, error) {
	if err := checkName(in.name); err != nil {
		return nil, err
	}
	asked, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	zones, err := s.tokenZones(asked, owner, in.provider, in.fields)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	c := &Credential{ID: pgdoc.NewID(), ProjectID: owner, Name: in.name, Provider: in.provider, Zones: zones, CreatedAt: &now, CreatedBy: sub, CheckedAt: &now}
	if err := s.seal(c, in.fields); err != nil {
		return nil, err
	}
	return c, s.Store.DB().WithTx(ctx, func(tc context.Context) error {
		if err := s.nameFree(tc, c); err != nil {
			return err
		}
		if n, err := s.Store.Count(tc, pgdoc.M{"projectId": owner}); err != nil {
			return err
		} else if n >= maxCredentials {
			return conflict(fmt.Sprintf("At most %d DNS tokens can be kept here. Delete one that is not used", maxCredentials))
		}
		if err := allowed(tc); err != nil {
			return err
		}
		_, err := s.Store.InsertOne(tc, c)
		return err
	})
}

// nameFree takes the owner's lock until the transaction ends and refuses a name another row of the owner has.
func (s *Credentials) nameFree(tc context.Context, c *Credential) error {
	if err := s.Store.DB().LockXact(tc, "dns-credentials:"+c.ProjectID); err != nil {
		return err
	}
	taken, err := s.Store.Exists(tc, pgdoc.M{"projectId": c.ProjectID, "name": c.Name, "_id": pgdoc.M{"$ne": c.ID}})
	if err == nil && taken {
		err = conflict("There is already a DNS token named " + c.Name)
	}
	return err
}

// claim marks the row busy and returns it: one check, change or cleanup at a time, across replicas. No lock and no
// database connection is held while the provider is asked. The time is the database's: the replicas' clocks may differ.
func (s *Credentials) claim(ctx context.Context, owner, id string) (*Credential, error) {
	var c Credential
	err := s.Store.DB().WithTx(ctx, func(tc context.Context) error {
		found, err := s.Store.GetForUpdate(tc, id, &c)
		if err != nil {
			return err
		}
		if !found || c.ProjectID != owner {
			return notFound()
		}
		tx, err := s.Store.DB().Tx(tc)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(tc, "SELECT clock_timestamp()").Scan(&c.claimedAt); err != nil {
			return err
		}
		if c.BusyUntil != nil && c.claimedAt.Before(*c.BusyUntil) {
			return conflict(busyMsg)
		}
		until := c.claimedAt.UTC().Add(busyFor)
		c.BusyUntil, c.Claim = &until, pgdoc.NewID()
		_, err = s.Store.Replace(tc, id, &c)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// held runs write in a transaction that locks the row, and only while the claim is still this one's: a run that was
// stopped for longer than busyFor finds the row changed, claimed by another or gone, and must leave it alone.
func (s *Credentials) held(ctx context.Context, c *Credential, write func(tc context.Context, row *Credential) error) error {
	return s.Store.DB().WithTx(ctx, func(tc context.Context) error {
		var row Credential
		found, err := s.Store.GetForUpdate(tc, c.ID, &row)
		switch {
		case err != nil:
			return err
		case !found:
			return notFound()
		case row.Claim != c.Claim:
			return conflict(busyMsg)
		}
		return write(tc, &row)
	})
}

// release writes the claimed row back and ends the claim, in the transaction of held.
func (s *Credentials) release(tc context.Context, c, row *Credential) error {
	c.syncTXTProofs(row)
	done := *c
	done.BusyUntil, done.Claim = nil, ""
	_, err := s.Store.Replace(tc, c.ID, &done)
	return err
}

// save writes the claimed row back and ends the claim. The caller may be gone by then, so its context does not count.
func (s *Credentials) save(ctx context.Context, c *Credential) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	return s.held(ctx, c, func(tc context.Context, row *Credential) error { return s.release(tc, c, row) })
}

// giveBack ends the claim of a row whose change failed. When that fails too, the claim ends by itself.
func (s *Credentials) giveBack(ctx context.Context, c *Credential) {
	if err := s.save(ctx, c); err != nil {
		slog.Warn("DNS token: the claim of a failed change was not given back", "credential", c.ID, "err", err)
	}
}

// Update renames a credential, replaces its token, or both; an empty text leaves that as it is. With a new token
// nothing is proved any more.
func (s *Credentials) Update(ctx context.Context, owner, id, name, token string, allowed func(context.Context) error) (*Credential, error) {
	in := credentialInput{name: name}
	if err := in.setToken(token, false); err != nil {
		return nil, err
	}
	return s.update(ctx, owner, id, in, allowed)
}

func (s *Credentials) update(ctx context.Context, owner, id string, in credentialInput, allowed func(context.Context) error) (*Credential, error) {
	if in.name == "" && in.fields == nil {
		return nil, httpx.BadRequest("Send a new name, a new token or both")
	}
	if in.name != "" {
		if err := checkName(in.name); err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	old, err := s.claim(ctx, owner, id)
	if err != nil {
		return nil, err
	}
	c := *old
	if in.name != "" {
		c.Name = in.name
	}
	if in.provider != "" && in.provider != old.Provider {
		err = httpx.BadRequest("A token cannot change its DNS provider. Only Cloudflare takes token instead of fields")
	} else if in.fields != nil {
		now := time.Now().UTC()
		c.CheckedAt, c.Problem = &now, ""
		if c.Zones, err = s.tokenZones(ctx, owner, c.Provider, in.fields); err == nil {
			s.clean(ctx, old, true) // the new token may not reach what the old one wrote
			c.Probes = slices.Clone(old.Probes)
			for i := range c.Probes {
				c.Probes[i].Tries = 0 // what the old token was refused, the new one may do
			}
			err = s.seal(&c, in.fields)
		}
	}
	if err == nil {
		err = s.held(ctx, old, func(tc context.Context, row *Credential) error {
			if err := s.nameFree(tc, &c); err != nil {
				return err
			}
			if err := allowed(tc); err != nil {
				return err
			}
			return s.release(tc, &c, row)
		})
	}
	if err != nil {
		s.giveBack(ctx, old)
		return nil, err
	}
	return &c, nil
}

// Delete removes a credential, and first what a check left at the provider. A token the provider refuses does not keep
// its row: the answer then names the records that stay. inUse, when there is one, refuses a token that something needs
// (Access.InUse): once before the provider is asked for anything, and again in the transaction that deletes the row.
func (s *Credentials) Delete(ctx context.Context, owner, id string, inUse func(ctx context.Context, id string) error) (*Credential, []Record, error) {
	if inUse == nil {
		inUse = func(context.Context, string) error { return nil }
	}
	if err := inUse(ctx, id); err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	c, err := s.claim(ctx, owner, id)
	if err != nil {
		return nil, nil, err
	}
	s.clean(ctx, c, true)
	if err := s.remove(ctx, c, inUse); err != nil {
		return nil, nil, err
	}
	return c, c.records(), nil
}

// remove deletes the claimed row, or gives it back. inUse is nil or as in Delete.
func (s *Credentials) remove(ctx context.Context, c *Credential, inUse func(ctx context.Context, id string) error) error {
	err := s.held(ctx, c, func(tc context.Context, _ *Credential) error {
		if inUse != nil {
			if err := inUse(tc, c.ID); err != nil {
				return err
			}
		}
		_, err := s.Store.DeleteByID(tc, c.ID)
		return err
	})
	if err != nil {
		s.giveBack(ctx, c)
	}
	return err
}

// DeleteOwner removes every credential of a project that is being deleted. An error asks for another pass: a check still
// runs, the database failed, or a test record is not removed yet. Records that five refusals or a day of trying did not
// remove no longer hold up the deletion; they are logged, since the list that would name them goes with the project.
func (s *Credentials) DeleteOwner(ctx context.Context, owner string) error {
	var rows []Credential
	// The lock waits for a Create that was allowed before the deletion began; a later one is refused.
	if err := s.Store.DB().WithTx(ctx, func(tc context.Context) error {
		if err := s.Store.DB().LockXact(tc, "dns-credentials:"+owner); err != nil {
			return err
		}
		return s.Store.Find(tc, pgdoc.M{"projectId": owner}, &rows)
	}); err != nil {
		return err
	}
	var errs []error
	for _, r := range rows {
		if err := s.deleteOrRetry(ctx, owner, r.ID); err != nil {
			errs = append(errs, fmt.Errorf("DNS token %s: %w", r.ID, err))
		}
	}
	return errors.Join(errs...)
}

func (s *Credentials) deleteOrRetry(ctx context.Context, owner, id string) error {
	ctx, cancel := context.WithTimeout(ctx, checkLimit)
	defer cancel()
	c, err := s.claim(ctx, owner, id)
	if err != nil {
		return err
	}
	s.clean(ctx, c, true)
	if slices.ContainsFunc(c.Probes, func(p probe) bool { return p.Tries < cleanTries && c.claimedAt.Sub(p.At) < giveUpAfter }) {
		if err := s.save(ctx, c); err != nil {
			return err
		}
		return errors.New("a test record at the provider is not removed yet")
	}
	if err := s.remove(ctx, c, nil); err != nil {
		return err
	}
	for _, r := range c.records() {
		slog.Warn("DNS token: deleted with its project, a test record may be left at the provider; the owner of the domain can delete it",
			"project", owner, "credential", id, "record", r.Name, "value", r.Value)
	}
	return nil
}

// challengeName is the record an authority asks for to prove name, which may be a wildcard.
func challengeName(name string) (bare, record string, err error) {
	bare = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(name), "."), "*.")
	bare, err = idna.Lookup.ToASCII(bare)
	bare = strings.ToLower(bare)
	if err != nil || !strings.Contains(bare, ".") || len(challenge+bare) > 253 {
		return "", "", httpx.BadRequest("Enter a domain name, such as shop.example.org or *.example.org")
	}
	return bare, challenge + bare, nil
}

// zoneOf is the longest domain of the list that holds name, and of two with the same name the one the provider serves.
func zoneOf(zones []Zone, name string) *Zone {
	var best *Zone
	for i := range zones {
		z := &zones[i]
		if name != z.Name && !strings.HasSuffix(name, "."+z.Name) {
			continue
		}
		if best == nil || len(z.Name) > len(best.Name) || len(z.Name) == len(best.Name) && z.Active && !best.Active {
			best = z
		}
	}
	return best
}

// Check reads again which domains the token sees. With a name it also proves the right a certificate for that name
// needs: it writes a random TXT value at the name's challenge record and removes it. What stands there stays.
//
// The value is stored before it is written, so that a crash in between leaves nothing unknown in the domain: Sweep
// removes it. A check that began is finished also when the caller hangs up.
func (s *Credentials) Check(ctx context.Context, owner, id, name string) (*Credential, *CheckResult, error) {
	return s.checkCredential(ctx, owner, id, name, "", owner == Site)
}

// CheckZone refuses certificates-only credentials. A nonempty place pins
// the probe to that physical zone even if the refreshed list has a closer one.
func (s *Credentials) CheckZone(ctx context.Context, owner, id, name, place string) (*Credential, *CheckResult, error) {
	return s.checkCredential(ctx, owner, id, name, place, true)
}

func (s *Credentials) checkCredential(ctx context.Context, owner, id, name, place string, records bool) (*Credential, *CheckResult, error) {
	var bare, record string
	if name != "" {
		var err error
		if bare, record, err = challengeName(name); err != nil {
			return nil, nil, err
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkLimit)
	defer cancel()
	c, err := s.claim(ctx, owner, id)
	if err != nil {
		return nil, nil, err
	}
	if records && !providerByID(c.Provider).records() {
		s.giveBack(ctx, c)
		return nil, nil, httpx.BadRequest("This DNS provider does not support editing records")
	}
	res, err := s.check(ctx, c, bare, record, place)
	if serr := s.save(ctx, c); err == nil {
		err = serr
	}
	if err != nil {
		return nil, nil, err
	}
	return c, res, nil
}

func (s *Credentials) check(ctx context.Context, c *Credential, bare, record, place string) (*CheckResult, error) {
	driver, err := s.client(c)
	if err != nil {
		return nil, err
	}
	provider := providerByID(c.Provider)
	now := time.Now().UTC()
	zones, err := listZones(ctx, driver, c.Zones)
	if no := (*refusal)(nil); errors.As(err, &no) {
		c.Problem, c.CheckedAt = fmt.Sprintf(refusedMsg, provider.Name), &now
		for i := range c.Zones {
			c.Zones[i].Editable, c.Zones[i].ProvedFor = false, ""
		}
		return &CheckResult{Message: c.Problem}, nil
	} else if err != nil {
		return nil, provider.listErr(err)
	}
	c.Zones, c.CheckedAt, c.Problem = zones, &now, ""
	s.clean(ctx, c, true)
	if record == "" {
		return &CheckResult{OK: true, Message: provider.Name + " accepts this token. Whether it may write is proved for one name at a time"}, nil
	}
	z := c.writerZone(place, bare)
	if z == nil {
		return &CheckResult{Message: "This token does not see a domain that holds " + bare}, nil
	}
	res := &CheckResult{Zone: z.Name, Record: record}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	p := probe{ZoneID: z.ZoneID, Name: record, Value: "proxcloud-check-" + base64.RawURLEncoding.EncodeToString(raw), At: c.claimedAt.UTC()}
	c.Probes = append(c.Probes, p)
	if err := s.held(ctx, c, func(tc context.Context, row *Credential) error { // the row stays claimed
		c.syncTXTProofs(row)
		_, err := s.Store.Replace(tc, c.ID, c)
		return err
	}); err != nil {
		return nil, err // also when it was deleted, or claimed by another since: nothing is written then
	}
	// A fresh random probe needs no duplicate lookup. Keep the single POST
	// for drivers that can add a value directly.
	add := driver.AddTXT
	if direct, ok := driver.(interface {
		addTXT(context.Context, string, string, string) (string, error)
	}); ok {
		add = direct.addTXT
	}
	rejectTXT := func(no *refusal) {
		if c.Provider == "desec" && !no.recordDenied { // record denials are saved by the set driver
			c.checkedTXT = &txtProof{ZoneID: z.ZoneID, Name: record}
			if no.token() {
				c.checkedTXT.Name = "" // a refusal of the token is not limited to this name
			}
		}
	}
	recID, err := add(ctx, p.ZoneID, p.Name, p.Value)
	var no *refusal
	var slow *throttled
	if errors.As(err, &slow) && !slow.wrote {
		c.Probes = c.Probes[:len(c.Probes)-1]
		return nil, provider.listErr(err)
	} else if errors.As(err, &no) {
		rejectTXT(no)
		c.Probes = c.Probes[:len(c.Probes)-1] // a clear no: nothing was written
		res.Message = provider.Name + " did not take a record at " + record + ". A CNAME or NS record at that name can be the reason"
		if no.recordDenied {
			res.Message = "This token may not change the TXT record at " + record
		} else if no.token() {
			z.Editable, z.CheckedAt, z.ProvedFor = false, &now, ""
			res.Message = "This token may not change records of " + z.Name
			if provider.ID == "cloudflare" {
				res.Message += ". " + rightsMsg
			}
		} else if z.ProvedFor == record {
			z.ProvedFor = "" // A record conflict says nothing about the rest of the zone.
		}
		return res, nil
	} else if err != nil { // written or not: the probe stays until that is known
		return nil, httpx.NewError(http.StatusBadGateway, http.StatusBadGateway, fmt.Sprintf(unknownMsg, provider.Name, record)).WithCause(err)
	}
	if _, err := driver.RemoveTXT(ctx, p.ZoneID, p.Name, p.Value, recID); err != nil { // proved is writing and removing; an outage disproves nothing
		if errors.As(err, &no) {
			rejectTXT(no)
			if !no.recordDenied {
				z.Editable, z.CheckedAt, z.ProvedFor = false, &now, ""
			}
		}
		slog.Warn("DNS token check: the test record is not removed yet", "credential", c.ID, "record", p.Name, "err", err)
		res.Message = "The test record at " + record + " was written, but it is not removed yet. The portal tries that again. Check again in a few minutes"
		return res, nil
	}
	c.Probes = c.Probes[:len(c.Probes)-1]
	z.Editable, z.CheckedAt, z.ProvedFor = true, &now, record
	if c.Provider == "desec" {
		c.checkedTXT = &txtProof{ZoneID: z.ZoneID, Name: record, Check: c.Claim}
	}
	res.OK, res.Message = true, "Writing proved for "+record
	if !z.Active {
		res.Message += ", but " + provider.Name + " does not serve that domain yet: its name servers are elsewhere"
	}
	return res, nil
}

// clean removes the test records a check left. Only a clear refusal of the provider counts as a try: an outage passes, and
// so does a missing portal key. all: also those that were given up, since somebody asked.
func (s *Credentials) clean(ctx context.Context, c *Credential, all bool) {
	if len(c.Probes) == 0 {
		return
	}
	driver, err := s.client(c)
	if err != nil {
		slog.Warn("DNS token: test records wait, the token cannot be read", "credential", c.ID, "records", len(c.Probes))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, checkLimit/2)
	defer cancel()
	var left []probe
	for _, p := range c.Probes {
		if all || p.Tries < cleanTries {
			found, err := driver.RemoveTXT(ctx, p.ZoneID, p.Name, p.Value, "")
			if err == nil && (found || c.claimedAt.Sub(p.At) >= settleFor) {
				continue
			}
			if no := (*refusal)(nil); errors.As(err, &no) {
				p.Tries++
			}
			if err != nil {
				slog.Warn("DNS token: a test record could not be removed", "credential", c.ID, "record", p.Name, "tries", p.Tries, "err", err)
			}
		}
		left = append(left, p)
	}
	c.Probes = left
}

// Sweep removes the test records of checks that did not get to it: a crash, or a provider that did not answer. After
// cleanTries refusals a record is left to its owner, who sees it in the list (View.Leftover).
func (s *Credentials) Sweep(ctx context.Context) {
	var rows []Credential
	if err := s.Store.Find(ctx, pgdoc.M{"probes": pgdoc.M{"$exists": true}}, &rows); err != nil {
		slog.Error("DNS tokens: cleanup", "err", err)
		return
	}
	for _, r := range rows {
		if !slices.ContainsFunc(r.Probes, func(p probe) bool { return p.Tries < cleanTries }) {
			continue
		}
		c, err := s.claim(ctx, r.ProjectID, r.ID)
		if err != nil {
			continue // a check of it runs, or it is gone
		}
		s.clean(ctx, c, false)
		if err := s.save(ctx, c); err != nil {
			slog.Error("DNS tokens: cleanup", "credential", c.ID, "err", err)
		}
	}
}
