package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// proof.go: the TXT values of a certificate's proof, written with a stored token. Which token is the one for a name is asked
// anew for each value: tokens and what they see change between a certificate and its renewal.

func (s *Credentials) rows(ctx context.Context, owner string) (rows []Credential, err error) {
	return rows, s.Store.Find(ctx, pgdoc.M{"projectId": owner}, &rows, pgdoc.Sort(pgdoc.AscK("createdAt", pgdoc.KTime)))
}

// Only usable tokens for this name take part in a provider choice.
func otherZone(rows []Credential, name string) *Zone {
	for _, c := range rows {
		if c.Provider != "cloudflare" && c.Problem == "" {
			if z := zoneOf(c.Zones, name); z != nil {
				return z
			}
		}
	}
	return nil
}

// Keep these answers separate from zone checks, which follow aliases.
const tokenNS = "delegation NS"

// LookTokens finds the first delegation at or above each challenge. Ask in
// one batch, only down to domains a token covers, before any deletion lock.
func (s *Credentials) LookTokens(ctx context.Context, owner string, e *Engine, doors map[string]Door, look Look) error {
	rows, err := s.rows(ctx, owner)
	if err != nil {
		return err
	}
	asks := map[question]bool{}
	for name, d := range doors {
		if d.Ending != "" || d.Way == ByAlias || otherZone(rows, name) == nil {
			continue
		}
		d.NeedsDelegation = true
		doors[name] = d
		outer := len(name) + 1
		for _, c := range rows {
			if c.Problem != "" || c.ID == d.Token && d.OfToken {
				continue
			}
			for _, z := range c.Zones {
				if len(z.Name) < outer && (name == z.Name || strings.HasSuffix(name, "."+z.Name)) {
					outer = len(z.Name)
				}
			}
		}
		for zone := name; zone != "" && len(zone) >= outer; {
			asks[question{zone, tokenNS}] = true
			_, zone, _ = strings.Cut(zone, ".")
		}
	}
	if len(asks) == 0 || e.Resolvers == nil {
		return nil
	}
	answers, err := e.public(ctx, owner, slices.Collect(maps.Keys(asks)), look == AtLately)
	if err != nil {
		return nil // leave the delegation unknown; For will not guess
	}
	for name, d := range doors {
		if !d.NeedsDelegation {
			continue
		}
		for zone := name; zone != ""; {
			replies := answers[question{zone, tokenNS}]
			if len(replies) == 0 { // no answer is not evidence for the parent
				break
			}
			if servers := slices.Concat(replies...); len(servers) > 0 {
				slices.Sort(servers)
				d.TokenZone, d.TokenServers = zone, strings.Join(slices.Compact(servers), ", ")
				doors[name] = d
				break
			}
			_, zone, _ = strings.Cut(zone, ".")
		}
	}
	return nil
}

// For returns the token for a proof. A zone without a token means that
// public DNS did not identify one provider and the order must wait.
func (s *Credentials) For(ctx context.Context, owner, name string, d Door, without ...string) (*Credential, *Zone, error) {
	if s == nil || d.Ending != "" || d.Way == ByAlias {
		return nil, nil, nil
	}
	rows, err := s.rows(ctx, owner)
	if err != nil {
		return nil, nil, err
	}
	other := otherZone(rows, name)
	connected := strings.HasPrefix(d.Place, HostedKey(""))
	if other == nil && connected && !d.OfToken {
		return nil, nil, nil
	}
	rows = slices.DeleteFunc(rows, func(c Credential) bool {
		return slices.Contains(without, c.ID) || c.ID == d.Token && (!connected || d.OfToken)
	})
	if other != nil {
		if d.TokenZone == "" {
			return nil, other, nil
		}
		local := d.Way == ByZone && !connected
		if local && len(d.TokenZone) < len(d.Zone) {
			return nil, nil, nil
		}
		if c, z := delegated(rows, name, d); c != nil {
			// Only a unique match can go through the connected zone's names engine.
			if !d.OfToken && d.Zone == z.Name && d.Place == c.Provider+"/"+z.ZoneID {
				return nil, nil, nil
			}
			z.scoped = true
			return c, z, nil
		}
		// A local zone can serve its own names, not a delegation below it.
		if local && d.TokenZone == d.Zone {
			return nil, nil, nil
		}
		return nil, other, nil
	}
	c, z := reaching(rows, name)
	if c == nil || !z.Active && d.Unserved != "" || d.Way != "" && !(z.Active && len(z.Name) >= len(d.Zone)) {
		return nil, nil, nil
	}
	return c, z, nil
}

// delegated matches the closest public zone. More than one matching
// provider is not a choice; keys of one provider are ranked for the challenge name.
func delegated(rows []Credential, name string, d Door) (*Credential, *Zone) {
	servers := strings.Split(d.TokenServers, ", ")
	public := func(ns string) bool {
		return slices.Contains(servers, strings.TrimSuffix(strings.ToLower(ns), "."))
	}
	var matches []Credential
	for _, c := range rows {
		if c.Problem != "" {
			continue
		}
		// One token can list several physical zones with the same name.
		var zones []Zone
		for _, z := range c.Zones {
			if z.Name == d.TokenZone && (z.Active || c.Provider != "cloudflare") && slices.ContainsFunc(z.NameServers, public) {
				zones = append(zones, z)
			}
		}
		if len(zones) == 0 {
			continue
		}
		if len(matches) > 0 && matches[0].Provider != c.Provider {
			return nil, nil
		}
		c.Zones = zones
		matches = append(matches, c)
	}
	return reaching(matches, name)
}

// ProvedTXT reports whether this token proved the exact TXT name in z.
func (c *Credential) ProvedTXT(z *Zone, name string) bool {
	if c.Provider == "desec" {
		return c.txtProofIndex(z.ZoneID, name) >= 0
	}
	return z.Editable && z.ProvedFor == name
}

func (c *Credential) txtProofIndex(zone, name string) int {
	return slices.IndexFunc(c.TXTProofs, func(p txtProof) bool { return p.ZoneID == zone && p.Name == name })
}

// Keep the current history under the row lock: an order or cleanup can be
// refused during a check, rename, or sweep. A replacement starts empty.
func (c *Credential) syncTXTProofs(row *Credential) {
	if c.Provider != "desec" {
		return
	}
	c.TXTProofs = nil
	if c.Sealed == row.Sealed && c.Problem == "" {
		checked := c.checkedTXT
		for _, p := range row.TXTProofs {
			if checked != nil && p.ZoneID == checked.ZoneID && (checked.Name == "" || p.Name == checked.Name) {
				continue
			}
			if slices.ContainsFunc(c.Zones, func(z Zone) bool { return z.ZoneID == p.ZoneID }) {
				c.TXTProofs = append(c.TXTProofs, p)
			}
		}
		if checked != nil && checked.Check != "" {
			c.TXTProofs = append(c.TXTProofs, *checked)
		}
		const maxProofs = 64
		c.TXTProofs = c.TXTProofs[max(0, len(c.TXTProofs)-maxProofs):]
	}
	c.showTXTProofs()
}

// Keep the API's last proof, without putting the history in responses.
func (c *Credential) showTXTProofs() {
	for i := range c.Zones {
		z := &c.Zones[i]
		z.Editable, z.ProvedFor = false, ""
		for _, p := range slices.Backward(c.TXTProofs) {
			if p.ZoneID == z.ZoneID {
				z.Editable, z.ProvedFor = true, p.Name
				break
			}
		}
	}
}

func (s *Credentials) forgetTXTProof(ctx context.Context, c *Credential, zone, name string) {
	i := c.txtProofIndex(zone, name)
	if i < 0 {
		return
	}
	proof := c.TXTProofs[i]
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), storeLimit)
	defer cancel()
	if err := s.Store.DB().WithTx(ctx, func(tc context.Context) error {
		var row Credential
		found, err := s.Store.GetForUpdate(tc, c.ID, &row)
		i := slices.Index(row.TXTProofs, proof)
		if err != nil || !found || row.Sealed != c.Sealed || i < 0 {
			return err
		}
		row.TXTProofs = slices.Delete(row.TXTProofs, i, i+1)
		row.showTXTProofs()
		_, err = s.Store.Replace(tc, c.ID, &row)
		return err
	}); err != nil {
		slog.Warn("DNS token: record denial not stored", "credential", c.ID, "record", name, "err", err)
	}
}

// reaching is the choice of For among rows.
func reaching(rows []Credential, name string) (*Credential, *Zone) {
	var c *Credential
	var best *Zone
	rank := func(c *Credential, z *Zone) int {
		n := 8 * len(z.Name)
		// Providers with record-scoped policies can have multiple writers
		// for one zone. A proof for another name is not evidence for this one.
		if c.Provider != "cloudflare" && c.ProvedTXT(z, name) {
			n += 4
		}
		if z.Active {
			n += 2
		}
		if z.Editable {
			n++
		}
		return n
	}
	for i := range rows {
		if rows[i].Problem != "" {
			continue
		}
		if z := zoneOf(rows[i].Zones, name); z != nil && (best == nil || rank(&rows[i], z) > rank(c, best)) {
			c, best = &rows[i], z
		}
	}
	return c, best
}

// Refused is a token of the owner that sees the domain of name and that the provider refused, nil without one.
func (s *Credentials) Refused(ctx context.Context, owner, name string) (*Credential, error) {
	rows, err := s.rows(ctx, owner)
	i := slices.IndexFunc(rows, func(c Credential) bool { return c.Problem != "" && zoneOf(c.Zones, name) != nil })
	if err != nil || i < 0 {
		return nil, err
	}
	return &rows[i], nil
}

// Writer keeps only the token id for Cloudflare-only orders. With another
// provider in the choice it also records the provider and zone.
func (c *Credential) Writer(z *Zone) (string, time.Duration, time.Duration, error) {
	p := providerByID(c.Provider)
	if p == nil {
		return "", 0, 0, ErrUnavailable
	}
	if c.Provider == "cloudflare" && !z.scoped {
		return c.ID, 0, p.Poll, nil // keep the order's shared deadline
	}
	return c.ID + "/" + c.Provider + "/" + z.ZoneID, p.Wait, p.Poll, nil
}

// ProofSettlement is the late-write window after the last possible send.
// The names engine and unscoped token ids retain the original deadlines.
func ProofSettlement(by string) time.Duration {
	if !strings.Contains(by, "/") {
		return 0
	}
	return arrives
}

// A scoped writer must use the selected zone even if the same token also
// opens a more specific zone.
func (c *Credential) writerZone(zone, fqdn string) *Zone {
	if zone == "" {
		return zoneOf(c.Zones, fqdn)
	}
	for i := range c.Zones {
		z := &c.Zones[i]
		if zone == c.Provider+"/"+z.ZoneID && (fqdn == z.Name || strings.HasSuffix(fqdn, "."+z.Name)) {
			return z
		}
	}
	return nil
}

// AddTXT writes one value with a token of the owner, beside those that stand at the name; one that stands there already is not written
// again. A refusal of the token (not just the record) marks it unusable until somebody replaces it or checks it again.
func (s *Credentials) AddTXT(ctx context.Context, owner, by, fqdn, value string) error {
	id, zone, _ := strings.Cut(by, "/")
	rows, err := s.rows(ctx, owner)
	if err != nil {
		return err
	}
	c, z := reaching(slices.DeleteFunc(rows, func(c Credential) bool { return c.ID != id }), fqdn)
	if c != nil && zone != "" {
		z = c.writerZone(zone, fqdn)
	}
	if z == nil {
		return errors.New("no DNS token reaches the domain of " + fqdn)
	}
	driver, err := s.client(c)
	if err != nil {
		return err
	}
	err = patiently(ctx, func() error {
		_, err := driver.AddTXT(ctx, z.ZoneID, fqdn, value)
		return err
	})
	if no := (*refusal)(nil); errors.As(err, &no) && no.token() && !no.recordDenied {
		msg := c.ProviderName() + " refused to change a record with this token. It may be expired or withdrawn, or lack a right."
		if c.Provider == "cloudflare" {
			msg += " " + rightsMsg
		}
		// Not after somebody entered another token meanwhile.
		if _, serr := s.Store.SetFieldsOne(ctx, pgdoc.M{"_id": c.ID, "sealed": c.Sealed}, pgdoc.M{"problem": msg}, nil); serr != nil {
			slog.Warn("DNS token: that it was refused is not stored", "credential", c.ID, "err", serr)
		}
	}
	return err
}

// RemoveTXT keeps the Cloudflare search when no other provider participates.
// Otherwise try the writer first. For older orders even a hit after a token
// change cannot rule out a copy in the original zone.
func (s *Credentials) RemoveTXT(ctx context.Context, owner, by, fqdn, value string) error {
	rows, err := s.rows(ctx, owner)
	if err != nil {
		return err
	}
	id, zone, _ := strings.Cut(by, "/")
	if zone == "" && otherZone(rows, fqdn) == nil {
		return s.removeCloudflare(ctx, slices.DeleteFunc(rows, func(c Credential) bool { return c.Provider != "cloudflare" }), fqdn, value)
	}
	type result struct {
		err   error
		retry bool
	}
	done := map[string]result{}
	remove := func(c *Credential, z *Zone) {
		key := c.Provider + "/" + z.ZoneID
		if last, seen := done[key]; seen && !last.retry || zone != "" && key != zone {
			return
		}
		driver, err := s.client(c)
		if err != nil {
			done[key] = result{err, true}
			return
		}
		// Cloudflare reports found even if the DELETE reply was lost.
		// A failed lookup sent no DELETE, so another token can try now.
		var found bool
		err = patiently(ctx, func() (err error) {
			found, err = driver.RemoveTXT(ctx, z.ZoneID, fqdn, value, "")
			return err
		})
		var no *refusal
		var slow *throttled
		done[key] = result{err, errors.As(err, &no) || errors.As(err, &slow) || c.Provider == "cloudflare" && !found && err != nil}
	}
	var tried *Zone
	if i := slices.IndexFunc(rows, func(c Credential) bool { return c.ID == id }); i >= 0 {
		c := &rows[i]
		tried = c.writerZone(zone, fqdn)
		if tried != nil {
			remove(c, tried)
		}
	}
	for i := range rows {
		c := &rows[i]
		for j := range c.Zones {
			z := &c.Zones[j]
			if z != tried && (fqdn == z.Name || strings.HasSuffix(fqdn, "."+z.Name)) {
				remove(c, z)
			}
		}
	}
	if len(done) == 0 {
		return fmt.Errorf("no DNS token reaches the domain of %s any more", fqdn)
	}
	var errs []error
	for _, r := range done {
		errs = append(errs, r.err)
	}
	return errors.Join(errs...)
}

// Keep Cloudflare's order and fallback on any failed lookup or removal.
func (s *Credentials) removeCloudflare(ctx context.Context, rows []Credential, fqdn, value string) error {
	seen, done := []string{}, map[string]error{}
	for i := range rows {
		for _, z := range rows[i].Zones {
			if !strings.HasSuffix(fqdn, "."+z.Name) {
				continue
			}
			if last, tried := done[z.ZoneID]; tried && last == nil {
				continue
			}
			driver, err := s.client(&rows[i])
			if err == nil {
				_, err = driver.RemoveTXT(ctx, z.ZoneID, fqdn, value, "")
			}
			if done[z.ZoneID] = err; !slices.Contains(seen, z.ZoneID) {
				seen = append(seen, z.ZoneID)
			}
		}
	}
	if len(seen) == 0 {
		return fmt.Errorf("no DNS token reaches the domain of %s any more", fqdn)
	}
	var errs []error
	for _, id := range seen {
		errs = append(errs, done[id])
	}
	return errors.Join(errs...)
}

// A guarded API may report errSetChanged only if it rejected the whole
// change, never on a lost reply.
var errSetChanged = errors.New("the DNS record set changed")

// ErrTXTSettling means no request was sent because a previous change may still land.
var ErrTXTSettling = fmt.Errorf("%w: waiting for an earlier TXT change", ErrUnavailable)

// setDriver covers orders, checks and both cleanup paths. Each call to the
// driver reads the current set before changing it.
type setDriver struct {
	Driver
	provider *Provider
	db       *pgdoc.DB
	denied   func(context.Context, string, string) // record-level refusals only
}

func (d setDriver) AddTXT(ctx context.Context, zone, name, value string) (string, error) {
	return "", d.change(ctx, zone, name, value, true, func(ctx context.Context) error {
		_, err := d.Driver.AddTXT(ctx, zone, name, value)
		return err
	})
}

func (d setDriver) RemoveTXT(ctx context.Context, zone, name, value, id string) (found bool, err error) {
	err = d.change(ctx, zone, name, value, false, func(ctx context.Context) error {
		found, err = d.Driver.RemoveTXT(ctx, zone, name, value, id)
		return err
	})
	return found, err
}

func (d setDriver) change(ctx context.Context, zone, name, value string, add bool, change func(context.Context) error) error {
	guarded := d.provider.Writes == "guarded-set"
	// Only unguarded sets need a readback from the provider.
	reader, ok := d.Driver.(interface {
		hasTXT(context.Context, string, string, string) (bool, error)
	})
	if !guarded && !ok {
		return ErrUnavailable
	}
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	key := "dns-txt:" + d.provider.ID + "/" + zone + "/" + strings.ToLower(strings.TrimSuffix(name, "."))
	_, err := d.db.WithAdvisoryLockSession(ctx, key, false, func(lock pgdoc.LockSession) error {
		// A request can outlive this session. A hand edit can look just like
		// its result, so only the sender can clear the marker before expiry.
		ctx, cancel := context.WithTimeout(ctx, checkLimit)
		defer cancel()
		var last struct {
			Until time.Time `json:"until"`
		}
		found, err := d.db.C("dnsTXTChange").Get(ctx, key, &last)
		if err != nil {
			return err
		}
		var now time.Time
		if err := lock.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return err
		}
		if found && now.Before(last.Until) {
			return ErrTXTSettling
		}
		// The driver can send as late as checkLimit after the call began.
		// Allow the full settlement window after that, even if this session dies.
		if _, err := lock.Exec(ctx, `INSERT INTO "dnsTXTChange" (id, doc) VALUES ($1, $2)
			ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc`, key, pgdoc.M{"until": now.Add(checkLimit + arrives)}); err != nil {
			return err
		}
		for range 4 { // retry only a confirmed rejection of the entire guarded batch
			err = change(ctx)
			if !guarded || !errors.Is(err, errSetChanged) {
				break
			}
		}
		var no *refusal
		var slow *throttled
		switch {
		case guarded && errors.Is(err, errSetChanged):
			err = ErrUnavailable // all attempts were rejected, nothing is pending
		case err != nil && !errors.As(err, &no) && !errors.As(err, &slow):
			return err // no definite answer: leave the marker for the next writer
		case err == nil && !guarded:
			present, rerr := reader.hasTXT(ctx, zone, name, value)
			if errors.As(rerr, &slow) { // the change was answered, so it is not on its way any more
				err = &throttled{after: slow.after, wrote: true}
			} else if rerr != nil || present != add {
				return ErrUnavailable
			}
		}
		_, clearErr := lock.Exec(ctx, `DELETE FROM "dnsTXTChange" WHERE id = $1`, key)
		return errors.Join(err, clearErr)
	})
	if no := (*refusal)(nil); d.denied != nil && errors.As(err, &no) && no.recordDenied {
		d.denied(ctx, zone, name)
	}
	return err
}
