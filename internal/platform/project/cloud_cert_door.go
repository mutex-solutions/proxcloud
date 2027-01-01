package project

// cloud_cert_door.go: how the portal proves the names of a certificate, and what somebody has to do before it can. The names engine
// (dnsnames.Engine.Doors) knows the ways that need no stored token: a zone of the project, a name this cloud gave to something in it, and a
// CNAME record to the project's own label. A DNS token of the project is the way for a domain that is not connected here.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// CertificateDNS writes proofs through the names engine or directly with a project token.
type CertificateDNS struct {
	Tokens *dnsnames.Credentials
	Names  *dnsnames.Engine
}

// doors is Names.Doors, and none is open without an engine.
func (d CertificateDNS) doors(ctx context.Context, projectID string, names []string, look dnsnames.Look) (map[string]dnsnames.Door, error) {
	if d.Names == nil {
		return nil, nil
	}
	doors, err := d.Names.Doors(ctx, projectID, names, look)
	if err == nil && d.Tokens != nil && (look == dnsnames.AtLately || look == dnsnames.AtZones) {
		err = d.Tokens.LookTokens(ctx, projectID, d.Names, doors, look)
	}
	return doors, err
}

// Writer returns the proof's writer and propagation times, or defaults for the names engine.
func (d CertificateDNS) Writer(ctx context.Context, projectID, fqdn string) (string, time.Duration, time.Duration, error) {
	doors, err := d.doors(ctx, projectID, []string{fqdn}, dnsnames.AtZones)
	if err != nil {
		return "", 0, 0, err
	}
	door := doors[fqdn]
	c, z, err := d.Tokens.For(ctx, projectID, fqdn, door)
	if err == nil && c == nil && z != nil {
		return "", 0, 0, errors.New("no single DNS provider matches the public delegation for " + fqdn)
	}
	if err != nil || c == nil {
		return "", 0, 0, err
	}
	return c.Writer(z)
}

func (d CertificateDNS) Settlement(by string) time.Duration { return dnsnames.ProofSettlement(by) }

func (d CertificateDNS) AddTXT(ctx context.Context, projectID, owner, by, fqdn, value string) error {
	if by != "" {
		return d.Tokens.AddTXT(ctx, projectID, by, fqdn, value)
	}
	doors, err := d.doors(ctx, projectID, []string{fqdn}, dnsnames.AtPublic)
	if err != nil {
		return err
	}
	return d.Names.Prove(ctx, projectID, doors[fqdn], owner, value)
}

// RemoveTXT leaves alone what by did not write: the same text may stand there as somebody's own record.
func (d CertificateDNS) RemoveTXT(ctx context.Context, projectID, owner, by, fqdn, value string) error {
	var err error
	if by != "" {
		err = d.Tokens.RemoveTXT(ctx, projectID, by, fqdn, value)
	} else if d.Names != nil {
		err = d.Names.Unprove(ctx, projectID, owner, fqdn, value)
	}
	if errors.Is(err, dnsnames.ErrStillWanted) || errors.Is(err, dnsnames.ErrTXTSettling) {
		err = fmt.Errorf("%w: %w", acme.ErrNotBegun, err)
	}
	return err
}

func (h *Handler) certDNS() CertificateDNS {
	return CertificateDNS{Tokens: h.dnsCreds, Names: h.dnsNames}
}

// CertificateSite is acme.Engine.Site: a project gets a few certificates in a week for the names this cloud gives out.
func (h *Handler) CertificateSite(ctx context.Context) (acme.Site, error) {
	_, endings, err := h.siteZones(ctx)
	return acme.Site{Zones: endings}, err
}

// dnsNameHolder is dnsnames.Engine.Holder: the project whose resource has this automatic name.
// The site owns the record as server/<id>, lb/<id> or app/<id>, using the resource row's id.
func (h *Handler) dnsNameHolder(ctx context.Context, owner string) (string, error) {
	kind, id, _ := strings.Cut(owner, "/")
	if kind != "server" && kind != "lb" && kind != "app" {
		return "", nil
	}
	cr, err := h.cloud.FindByID(ctx, id)
	if err != nil || cr == nil {
		return "", err
	}
	return cr.ProjectID, nil
}

// certNotGiven words the refusal of a name below the site's own ending. It is the same whether the name is another project's, was this
// one's before, or nobody has it.
func certNotGiven(name, ending string) string {
	return name + " is not the name of a server, load balancer or app of this project. Names below " + ending + " are given out by this cloud, and a certificate is for exactly the name that one of yours has"
}

func certBelowGiven(host string) string {
	return "A name this cloud gives is good for itself alone, so there is no certificate for *." + host + ". Take that one out"
}

// certRefused refuses names that no proof will ever be possible for: those below the site's own ending that the project was not given.
func (h *Handler) certRefused(ctx context.Context, projectID string, names []string) error {
	doors, err := h.certLook(ctx, projectID, names, dnsnames.AtRows)
	if err != nil {
		return err
	}
	for _, name := range names {
		host, below := strings.CutPrefix(name, "*.")
		if door := doors[certChallenge(host)]; door.Ending != "" && door.Way == "" {
			return httpx.BadRequest(certNotGiven(name, door.Ending))
		} else if door.Ending != "" && below {
			return httpx.BadRequest(certBelowGiven(host))
		}
	}
	return nil
}

// certLook asks once how each of names is proved, by its challenge name.
func (h *Handler) certLook(ctx context.Context, projectID string, names []string, look dnsnames.Look) (map[string]dnsnames.Door, error) {
	hosts := certHosts(names)
	for i := range hosts {
		hosts[i] = certChallenge(hosts[i])
	}
	return h.certDNS().doors(ctx, projectID, hosts, look)
}

const certTokenAfterAlias = ". Once the portal verifies the CNAME, this name no longer needs the token. Delete the token only if no other name or connected zone uses it"

// certDoor is how the portal proves host for a project, or what somebody has to do before it can. below: the wildcard below it is asked
// for too, which is proved at the same place. A name that will never be proved is a CONFLICT: waiting is no help.
func (h *Handler) certDoor(ctx context.Context, projectID, host string, below bool, door dnsnames.Door) (dnsnames.Item, error) {
	record := certChallenge(host)
	item := dnsnames.Item{ID: record, Kind: "dns", Required: true, State: dnsnames.Ready, Title: host + ": nothing to do", Values: []dnsnames.LabelValue{}}
	token, zone, err := h.dnsCreds.For(ctx, projectID, record, door)
	if err != nil {
		return item, err
	}
	switch {
	case token != nil:
		item.Kind, item.Values = "dns-token", certAlias(record, door)
		if !token.ProvedTXT(zone, record) {
			item.State, item.Required = dnsnames.Waiting, false
			item.Title = "No saved proof that DNS token " + token.Name + " can write to " + record
			item.Message = "The token sees " + zone.Name + ". The order will try to write this record"
		} else {
			item.Message = "The portal writes the record with DNS token " + token.Name
		}
		if door.Target != "" {
			item.Message += ". To do without the token, add the CNAME record shown here" + certTokenAfterAlias
		}
		if door.Leads != "" {
			item.Message += ". " + certLeads(door)
		}
	case zone != nil && door.Unserved == "":
		item.State, item.Kind = dnsnames.Waiting, "dns-credential"
		item.Title = "The public DNS does not identify one DNS provider for " + host
		item.Message = "No name servers were found for this domain"
		if door.TokenServers != "" {
			item.Message = door.TokenZone + " uses these name servers: " + door.TokenServers
		}
		if door.Target != "" {
			item.Kind, item.Values = "cname", certAlias(record, door)
			item.Message += ". Add the CNAME record shown here once to prove the name without a token"
		}
	case door.Ending != "" && door.Way == "":
		item.State, item.Title = dnsnames.Conflict, certNotGiven(host, door.Ending)
	case door.Ending != "" && below:
		item.State, item.Title = dnsnames.Conflict, certBelowGiven(host)
	case door.Problem != "" && door.As == dnsnames.Site && projectID != dnsnames.Site: // whose cause is the operator's to know
		item.State, item.Title = dnsnames.Waiting, "This cloud cannot write the record for "+host+" into its own DNS zone now"
		item.Message = "The portal looks again every few minutes. When this stays, ask your operator"
	case door.Problem != "":
		item.State, item.Title = dnsnames.Waiting, "The zone "+door.Zone+" takes no record for "+host+" now. "+door.Problem
	case door.Way == dnsnames.ByAlias:
		item.Message = "The CNAME record is right. Leave it there: the portal proves the name with it at each renewal too"
	case door.Way == dnsnames.ByZone:
		item.Message = door.Zone + " is a DNS zone of this project. The portal writes the record there and removes it again"
	case door.Way == dnsnames.ByName:
		item.Message = "This cloud gave the name to this project, and writes the record itself"
	default:
		return h.certWayIn(ctx, projectID, host, item, door)
	}
	return item, nil
}

// certWayIn is what somebody has to do for a name that no way leads to yet.
func (h *Handler) certWayIn(ctx context.Context, projectID, host string, item dnsnames.Item, door dnsnames.Door) (dnsnames.Item, error) {
	item.State = dnsnames.Waiting
	refused, err := h.dnsCreds.Refused(ctx, projectID, item.ID)
	if err != nil {
		return item, err
	}
	item.Values = certAlias(item.ID, door)
	switch {
	case refused != nil:
		item.Kind, item.Title = "dns-credential", refused.ProviderName()+" refused DNS token "+refused.Name+", and no other reaches the domain of "+host
		item.Message = "Replace that token, or connect the domain with another one. The portal then goes on by itself"
		if door.Target != "" {
			item.Message = "Add the CNAME record shown here once to do without a token. Or replace the token or connect the domain with another one"
		}
	case door.Unserved != "":
		item.Title = door.Unserved + " is a DNS zone of this project, but the domain does not use its name servers"
		item.Message = "Where the domain is registered, set the name servers " + door.Servers
		if door.Shows != "" {
			item.Message += " in place of " + door.Shows
		}
		item.Message += ". The portal then goes on by itself"
		if door.Target != "" {
			item.Kind = "cname"
			item.Message += ". Or leave them, and add the record shown here once, where the DNS of the domain is now"
			if door.Leads != "" {
				item.Message += ". " + certLeads(door)
			}
		}
	case door.Target == "":
		item.Kind, item.Title = "dns-credential", "No DNS token of this project reaches the domain of "+host
		var providers []string
		for _, p := range dnsnames.Providers {
			if slices.Contains(p.Levels, "certificates") {
				providers = append(providers, p.Name)
			}
		}
		item.Message = "Upload a certificate if your DNS provider is not listed."
		if len(providers) > 0 {
			item.Message = "Connect the domain with a token from " + strings.Join(providers, " or ") + " and the portal proves the name at each renewal. " + item.Message
		}
	default:
		item.Kind, item.Title = "cname", "Add one CNAME record for "+host+", once"
		item.Message = "Add it where the DNS of the domain is. It is for the certificate alone: website and mail stay where they are, and the portal then proves the name itself, at each renewal too"
		switch {
		case door.Leads != "":
			item.Message += ". " + certLeads(door)
		case !door.Looked:
			item.Message += ". Whether it is there is not known: no DNS resolver answered the portal"
		}
	}
	return item, nil
}

// certAlias is the CNAME record that opens the way to the project's label, ready to copy; none where the site has no zone.
func certAlias(record string, door dnsnames.Door) []dnsnames.LabelValue {
	if door.Target == "" {
		return []dnsnames.LabelValue{}
	}
	return []dnsnames.LabelValue{{Label: "Name", Value: record}, {Label: "Type", Value: "CNAME"}, {Label: "Target", Value: door.Target}}
}

func certLeads(door dnsnames.Door) string {
	return "The name leads to " + door.Leads + " now, which is not the target for this project, so nothing is written there"
}

func (h *Handler) certDoorItems(ctx context.Context, projectID string, names []string, doors map[string]dnsnames.Door, all bool) (items []dnsnames.Item, err error) {
	for _, host := range certHosts(names) {
		item, err := h.certDoor(ctx, projectID, host, slices.Contains(names, "*."+host), doors[certChallenge(host)])
		if err != nil {
			return nil, err
		}
		if all || item.State != dnsnames.Ready && item.Required {
			items = append(items, item)
		}
	}
	return items, nil
}

// certTokenInUse refuses the deletion of a DNS token that a certificate is renewed with and that no other way stands in for
// (dnsnames.Access.InUse). It looks under the lock of the project's certificates, which the transaction of a deletion keeps to
// its end: the deletion of the other token, and a certificate that begins to need this one, come before it or after it. Only which
// ways there are is asked before that transaction, at the first of the two calls: it is a question to the public DNS and to the zones.
func (h *Handler) certTokenInUse(projectID string) func(ctx context.Context, tokenID string) error {
	var doors map[string]dnsnames.Door
	return func(ctx context.Context, tokenID string) error {
		if h.lbCerts == nil {
			return nil
		}
		if pgdoc.RejectInheritedTransaction(ctx) == nil {
			hosts, err := h.certManagedHosts(ctx, projectID)
			if err != nil || len(hosts) == 0 {
				return err
			}
			if doors, err = h.certLook(ctx, projectID, slices.Collect(maps.Keys(hosts)), dnsnames.AtZones); err != nil {
				return err
			}
		}
		return h.lbCertsLocked(ctx, projectID, func(ctx context.Context) error {
			hosts, err := h.certManagedHosts(ctx, projectID)
			if err != nil {
				return err
			}
			for host, c := range hosts {
				record := certChallenge(host)
				door := doors[record]
				token, _, err := h.dnsCreds.For(ctx, projectID, record, door)
				if err != nil {
					return err
				}
				if token == nil || token.ID != tokenID {
					continue
				}
				other, zone, err := h.dnsCreds.For(ctx, projectID, record, door, tokenID)
				if err != nil {
					return err
				}
				if other != nil && (other.Provider != "desec" || other.ProvedTXT(zone, record)) {
					continue
				}
				called, drop := c.called(), "delete the certificate first"
				if c.forFunctionDomain() {
					drop = "remove the domain from the function first and wait until the removal has ended"
				}
				msg := strings.ToUpper(called[:1]) + called[1:] + " is renewed with this token"
				if other != nil {
					msg += ". Check the replacement token for " + host + ", or " + drop
				} else {
					msg += ", and no other reaches the domain of " + host + ". Replace the token, or " + drop
				}
				if door.Target != "" {
					msg += ". Or add the record " + record + " CNAME " + door.Target + " at your DNS provider" + certTokenAfterAlias
				}
				return certConflict(msg)
			}
			return nil
		})
	}
}

// certManagedHosts are the domains that the certificates of a project are proved for, each with one of them.
func (h *Handler) certManagedHosts(ctx context.Context, projectID string) (map[string]lbCertificate, error) {
	var rows []lbCertificate
	if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": projectID, "acme": pgdoc.M{"$exists": true}}, &rows); err != nil {
		return nil, err
	}
	hosts := map[string]lbCertificate{}
	for _, c := range rows {
		for _, host := range certHosts(c.ACME.Names) {
			hosts[host] = c
		}
	}
	return hosts, nil
}

// certInTheWay is what stands in the way of an order now, once the tokens that would write its proofs were asked whether they may.
func (h *Handler) certInTheWay(ctx context.Context, projectID string, names []string) ([]dnsnames.Item, error) {
	look := func() (doors map[string]dnsnames.Door, items []dnsnames.Item, err error) {
		if doors, err = h.certLook(ctx, projectID, names, dnsnames.AtZones); err == nil {
			items, err = h.certDoorItems(ctx, projectID, names, doors, false)
		}
		return doors, items, err
	}
	doors, items, err := look()
	if err != nil {
		return nil, err
	}
	asked, err := h.certProveWriting(ctx, projectID, doors, len(items) == 0)
	if err == nil && asked {
		_, items, err = look()
	}
	return items, err
}

const (
	certProofOld   = 5 * time.Minute // a right to write that was proved so long ago is proved again before an order starts
	certRefusedOld = time.Hour       // and one that was refused is looked at again, since it may have been given back
)

// certProveWriting asks Cloudflare again whether the tokens that open the zones of doors may still write there: that a zone can be read says
// nothing about it. A right that goes after this shows at the first write that is refused, which the token's row keeps. starts: nothing else is
// in the way of the order, so all of them count; else only those that were refused are asked. asked: the tokens may say something else now, so
// the doors have to be looked at again. What cannot be asked holds nothing up, with one exception: while somebody else asks the same token,
// no order starts, and the job comes again.
func (h *Handler) certProveWriting(ctx context.Context, projectID string, doors map[string]dnsnames.Door, starts bool) (asked bool, err error) {
	type zone struct{ token, key string } // a token may have the right in one zone and not in another
	seen := map[zone]bool{}
	for _, d := range doors {
		old, z := certRefusedOld, zone{d.Token, d.Place}
		if !d.OfToken {
			old = certProofOld
		}
		if d.Token == "" || seen[z] || !starts && !d.OfToken || time.Since(d.CheckedAt) < old {
			continue
		}
		var place string
		if d.NeedsDelegation {
			// Probe only the selected connection, never a different zone on the same token.
			_, zone, err := h.dnsCreds.For(ctx, projectID, d.At, d)
			if err != nil {
				return asked, err
			}
			if zone != nil {
				continue
			}
			place = d.Place
		}
		seen[z], asked = true, true
		_, _, err := h.dnsCreds.CheckZone(ctx, d.As, d.Token, strings.TrimPrefix(d.At, certChallenge("")), place)
		if he := (*httpx.HTTPError)(nil); starts && errors.As(err, &he) && he.Status == http.StatusConflict {
			return asked, err
		} else if err != nil {
			slog.Warn("certificates: whether a DNS token may write was not found out", "project", projectID, "token", d.Token, "err", err)
		}
	}
	return asked, nil
}
