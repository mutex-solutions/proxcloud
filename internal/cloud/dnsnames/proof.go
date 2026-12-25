package dnsnames

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// proof.go: the TXT values of a certificate's proof, written with a stored token. Which token is the one for a name is asked
// anew for each value: tokens and what they see change between a certificate and its renewal.

const refusedWriteMsg = "Cloudflare refused to change a record with this token. It may be expired or withdrawn, or lack a right. " + rightsMsg

func (s *Credentials) rows(ctx context.Context, owner string) (rows []Credential, err error) {
	return rows, s.Store.Find(ctx, pgdoc.M{"projectId": owner}, &rows, pgdoc.Sort(pgdoc.AscK("createdAt", pgdoc.KTime)))
}

// For is the owner's token that reaches the domain of name, and that domain: the longest that holds name, and of several tokens
// for it one whose domain is served there and where writing was proved. One the provider refused is passed over, and so are those
// with the ids without. nil: there is none.
func (s *Credentials) For(ctx context.Context, owner, name string, without ...string) (*Credential, *Zone, error) {
	rows, err := s.rows(ctx, owner)
	if err != nil {
		return nil, nil, err
	}
	c, z := reaching(slices.DeleteFunc(rows, func(c Credential) bool { return slices.Contains(without, c.ID) }), name)
	return c, z, nil
}

// reaching is the choice of For among rows.
func reaching(rows []Credential, name string) (*Credential, *Zone) {
	var c *Credential
	var best *Zone
	rank := func(z *Zone) int {
		n := 4 * len(z.Name)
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
		if z := zoneOf(rows[i].Zones, name); z != nil && (best == nil || rank(z) > rank(best)) {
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

// AddTXT writes one value with a token of the owner, beside those that stand at the name; one that stands there already is not written
// again. A token that the provider refuses is marked, so that nothing is tried with it until somebody replaces it or checks it again.
func (s *Credentials) AddTXT(ctx context.Context, owner, id, fqdn, value string) error {
	rows, err := s.rows(ctx, owner)
	if err != nil {
		return err
	}
	c, z := reaching(slices.DeleteFunc(rows, func(c Credential) bool { return c.ID != id }), fqdn)
	if c == nil {
		return errors.New("no DNS token reaches the domain of " + fqdn)
	}
	cf, err := s.client(c)
	if err != nil {
		return err
	}
	recs, err := cf.txt(ctx, z.ZoneID, fqdn, value)
	if err == nil && len(recs) == 0 {
		_, err = cf.addTXT(ctx, z.ZoneID, fqdn, value)
	}
	if no := (*refusal)(nil); errors.As(err, &no) && no.token() {
		// Not after somebody entered another token meanwhile.
		if _, serr := s.Store.SetFieldsOne(ctx, pgdoc.M{"_id": c.ID, "sealed": c.Sealed}, pgdoc.M{"problem": refusedWriteMsg}, nil); serr != nil {
			slog.Warn("DNS token: that it was refused is not stored", "credential", c.ID, "err", serr)
		}
	}
	return err
}

// RemoveTXT deletes this value at the name wherever a token of the owner sees the domain: the token that wrote it may be another
// by now. An error says that it may still stand somewhere.
func (s *Credentials) RemoveTXT(ctx context.Context, owner, fqdn, value string) error {
	rows, err := s.rows(ctx, owner)
	if err != nil {
		return err
	}
	seen, done := []string{}, map[string]error{}
	for i := range rows {
		for _, z := range rows[i].Zones {
			if !strings.HasSuffix(fqdn, "."+z.Name) {
				continue
			}
			if last, tried := done[z.ZoneID]; tried && last == nil {
				continue
			}
			cf, err := s.client(&rows[i])
			if err == nil {
				_, err = cf.removeTXT(ctx, z.ZoneID, fqdn, value)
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
