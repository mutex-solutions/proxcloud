package project

// cloud_cert_issue.go: certificates the portal gets and renews by itself.
//
//	POST /api/v1/project/{id}/certificates                  {name, acme: {names, authority, keyType}}: order one
//	PUT  /api/v1/project/{id}/certificates/{certId}         {acme}: other names, or "let the portal renew this" of an upload
//	POST /api/v1/project/{id}/certificates/{certId}/renew   now, with a new key; {revokeOld} and {revokeNow}: cloud_cert_revoke.go
//	POST /api/v1/project/{id}/certificates/check            {names}: what stands in the way of them. Changes nothing
//
// What is asked for is on the certificate's row (acme), and so is what the content of now was ordered as (issued): a row where
// the two differ needs an order, whatever happened to the last one. Nothing of the content changes until the new one is there.
//
// RenewCertificates is the loop, once a minute with the scheduler off too: it orders what is due and ends orders nobody wants.
// It also writes the time into the database. When that time is old, the portal was away, or the database is a restored one that
// knows nothing of the certificates made since. Then no certificate it got goes to any place before it was looked at once
// (certContent): the older one would take the place of the newer one that is in service there, and may be revoked.
//
// How a name is proved is certDoor's to say and CertificateDNS's to do, and nobody else's.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	// certAway is how old the time in the database is when the portal was away. A restart and an upgrade take less.
	certAway = time.Hour
	// certWindowEvery is how often the authority is asked at least when it wants a certificate renewed, and
	// certWindowAgain when it did not answer.
	certWindowEvery = 6 * time.Hour
	certWindowAgain = time.Hour
	certRenewWeekly = 3 // renewals the customer asks for, in 7 days

	certRenewFailed  = "RENEW_FAILED"
	certActionNeeded = "ACTION_NEEDED"

	certNoAuthority = "This site does not get certificates by itself. Upload one with its key"
	certAuthorityUp = "The portal gets no certificates from this authority now. Ask your operator"
)

// certWindow is when the authority asks for the renewal of the content of now, and the moment in it that was picked, once.
type certWindow struct {
	Start      time.Time `json:"start,omitzero"`
	End        time.Time `json:"end,omitzero"`
	Pick       time.Time `json:"pick,omitzero"`
	AnsweredAt time.Time `json:"answeredAt,omitzero"` // when the authority last said this
	AskAgain   time.Time `json:"askAgain"`
}

// past says that the authority wants the certificate replaced at once: it answers such a window for one it revoked.
func (w *certWindow) past(now time.Time) bool {
	return w != nil && !w.End.IsZero() && !now.Before(w.End)
}

func (w *certWindow) answered(since time.Time) bool { return w != nil && !w.AnsweredAt.Before(since) }

func (a *lbCertACME) same(b *lbCertACME) bool {
	return a != nil && b != nil && slices.Equal(a.Names, b.Names) && a.Authority == b.Authority && a.KeyType == b.KeyType
}

func certOrdered(o *acme.Order) *lbCertACME {
	return &lbCertACME{Names: o.Names, Authority: o.Authority, KeyType: o.KeyType}
}

// wants says that o is an order for what the row asks for, in place of the content it has now.
func (c *lbCertificate) wants(o *acme.Order) bool {
	return c.ProjectID == o.Owner && c.ACME.same(certOrdered(o)) && int64(c.generation()) == o.BaseGeneration
}

// certRenewAt is when the content of now is renewed: at the moment picked in the authority's window, and never later than one
// third of its lifetime before its end, whatever that lifetime is.
func certRenewAt(c *lbCertificate) time.Time {
	at := c.NotAfter.Add(-c.NotAfter.Sub(c.NotBefore) / 3)
	if c.Window != nil && !c.Window.Pick.IsZero() && c.Window.Pick.Before(at) {
		at = c.Window.Pick
	}
	return at
}

// certDue says that the certificate is to be renewed now. One that was got within the last sixth of a lifetime is not, so that
// no answer of an authority makes a loop; only a window that is past lets it, twice in 24 hours. renewed counts those.
func certDue(c *lbCertificate, now time.Time, renewed func() (int, error)) (bool, error) {
	if c.RevokeUpTo >= c.generation() { // somebody asked to have this one revoked
		return true, nil
	}
	if now.Before(certRenewAt(c)) {
		return false, nil
	}
	if c.UpdatedAt == nil || now.Sub(*c.UpdatedAt) >= c.NotAfter.Sub(c.NotBefore)/6 {
		return true, nil
	}
	if !c.Window.past(now) {
		return false, nil
	}
	n, err := renewed()
	return err == nil && n < 2, err
}

func (h *Handler) certAuthorities() []acme.Authority {
	if h.certOrders == nil {
		return nil
	}
	return h.certOrders.Authorities
}

func (h *Handler) certAuthority(id string) bool {
	return slices.ContainsFunc(h.certAuthorities(), func(a acme.Authority) bool { return a.ID == id })
}

// certTrusted says whether every client trusts what the authority makes. One that is not offered any more was for tests, unless
// it is Let's Encrypt.
func (h *Handler) certTrusted(id string) bool {
	return id == acme.LetsEncrypt.ID || slices.ContainsFunc(h.certAuthorities(), func(a acme.Authority) bool { return a.ID == id && a.Public })
}

// certDefaultAuthority is the one an ask without an authority gets.
func (h *Handler) certDefaultAuthority() string {
	if a := h.certAuthorities(); len(a) > 0 {
		return a[0].ID
	}
	return acme.LetsEncrypt.ID
}

// certClock is the database's time, as the orders use it: the clocks of the replicas may differ.
func (h *Handler) certClock(ctx context.Context) (now time.Time, err error) {
	const q = "SELECT clock_timestamp()"
	if tx, terr := h.lbCerts.DB().Tx(ctx); terr == nil {
		err = tx.QueryRow(ctx, q).Scan(&now)
	} else {
		err = h.lbCerts.DB().Pool.QueryRow(ctx, q).Scan(&now)
	}
	return now.UTC(), err
}

// --- The way into the DNS of a name -------------------------------------------

// CertificateDNS writes the proofs of the orders (acme.TXTWriter).
type CertificateDNS struct{ Tokens *dnsnames.Credentials }

func (d CertificateDNS) AddTXT(ctx context.Context, projectID, _, fqdn, value string) error {
	return d.Tokens.AddTXT(ctx, projectID, fqdn, value)
}

func (d CertificateDNS) RemoveTXT(ctx context.Context, projectID, _, fqdn, value string) error {
	return d.Tokens.RemoveTXT(ctx, projectID, fqdn, value)
}

// certHosts are what has to be proved for names: a name and the wildcard below it are proved at one place.
func certHosts(names []string) (hosts []string) {
	for _, n := range names {
		if host := strings.TrimPrefix(n, "*."); !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

func certChallenge(host string) string { return "_acme-challenge." + host }

// certDoor is how the portal proves host for a project, or what somebody has to do before it can. Today there is one way, a DNS
// token of the project that reaches the domain.
func (h *Handler) certDoor(ctx context.Context, projectID, host string) (dnsnames.Item, error) {
	record := certChallenge(host)
	item := dnsnames.Item{ID: record, Kind: "dns", Required: true, State: dnsnames.Ready, Title: host + ": nothing to do", Values: []dnsnames.LabelValue{}}
	token, zone, err := h.dnsCreds.For(ctx, projectID, record, "")
	if err != nil {
		return item, err
	}
	switch {
	case token == nil:
		item.Kind, item.State = "dns-credential", dnsnames.Waiting
		item.Title = "No DNS token of this project reaches the domain of " + host
		item.Message = "If the domain is at Cloudflare, connect it once with an API token, and the portal proves the name itself, at each renewal too. A certificate for a domain at another DNS host has to be uploaded"
		if refused, err := h.dnsCreds.Refused(ctx, projectID, record); err != nil {
			return item, err
		} else if refused != nil {
			item.Title = "Cloudflare refused DNS token " + refused.Name + ", and no other reaches the domain of " + host
			item.Message = "Replace that token, or connect the domain with another one. The portal then goes on by itself"
		}
	case !zone.Editable:
		item.State, item.Required = dnsnames.Waiting, false
		item.Title = "Whether DNS token " + token.Name + " may write for " + host + " was not proved"
		item.Message = "It sees " + zone.Name + ". Choose Prove writing beside the token to know it now. The order tries it as well"
	default:
		item.Message = "The portal writes the record with DNS token " + token.Name
	}
	return item, nil
}

// certDoors are the items of certDoor for names. all: also the ones where nothing is to be done.
func (h *Handler) certDoors(ctx context.Context, projectID string, names []string, all bool) (items []dnsnames.Item, err error) {
	if h.dnsCreds == nil {
		return nil, nil
	}
	for _, host := range certHosts(names) {
		item, err := h.certDoor(ctx, projectID, host)
		if err != nil {
			return nil, err
		}
		if all || item.State != dnsnames.Ready && item.Required {
			items = append(items, item)
		}
	}
	return items, nil
}

// CertificateDoor is acme.Engine.Door: what has to be done before a try of o can start. The row is asked first: no work begins
// for a certificate that is gone, asks for something else or got other content.
func (h *Handler) CertificateDoor(ctx context.Context, o *acme.Order) (string, error) {
	p, err := h.svc.GetProjectByID(ctx, o.Owner)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound || err == nil && p.Deleting() {
		return "The project is being deleted", nil
	}
	if err != nil {
		return "", err
	}
	if wanted, err := h.certWanted(ctx, o); err != nil {
		return "", err
	} else if !wanted {
		return "", acme.ErrSuperseded
	}
	items, err := h.certDoors(ctx, o.Owner, o.Names, false)
	titles := make([]string, len(items))
	for i := range items {
		titles[i] = items[i].Title
	}
	return strings.Join(titles, ". "), err
}

// certHurry has the orders of a project that waited for its DNS look again: a token came or was mended.
func (h *Handler) certHurry(ctx context.Context, projectID string) {
	if h.certOrders == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := h.certOrders.Hurry(ctx, pgdoc.M{"projectId": projectID, "reason": pgdoc.M{"$in": []string{acme.ReasonDoor, acme.ReasonWrite}}}); err != nil {
		slog.Warn("certificates: the orders that wait for a DNS token look again in some minutes only", "project", projectID, "err", err)
	}
}

// certTokenInUse refuses the deletion of a DNS token that a certificate is renewed with and that no other token stands in for
// (dnsnames.Access.InUse). It looks under the lock of the project's certificates, which the transaction of a deletion keeps to
// its end: the deletion of the other token, and a certificate that begins to need this one, come before it or after it.
func (h *Handler) certTokenInUse(ctx context.Context, projectID, tokenID string) error {
	if h.lbCerts == nil {
		return nil
	}
	return h.lbCertsLocked(ctx, projectID, func(ctx context.Context) error { return h.certTokenNeeded(ctx, projectID, tokenID) })
}

func (h *Handler) certTokenNeeded(ctx context.Context, projectID, tokenID string) error {
	var rows []lbCertificate
	if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": projectID, "acme": pgdoc.M{"$exists": true}}, &rows); err != nil {
		return err
	}
	for _, c := range rows {
		for _, host := range certHosts(c.ACME.Names) {
			token, _, err := h.dnsCreds.For(ctx, projectID, certChallenge(host), "")
			if err != nil {
				return err
			}
			if token == nil || token.ID != tokenID {
				continue
			}
			if other, _, err := h.dnsCreds.For(ctx, projectID, certChallenge(host), tokenID); err != nil {
				return err
			} else if other == nil {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, "Certificate "+c.Name+" is renewed with this token, and no other reaches the domain of "+host+". Replace the token, or delete the certificate first")
			}
		}
	}
	return nil
}

// --- Orders -------------------------------------------------------------------

var errCertMoved = errors.New("the certificate changed meanwhile")

// certWanted says that the certificate of o still asks for exactly o.
func (h *Handler) certWanted(ctx context.Context, o *acme.Order) (bool, error) {
	var c lbCertificate
	found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": o.CertificateID, "projectId": o.Owner}, &c)
	return err == nil && found && c.wants(o), err
}

// certLocked is lbCertsLocked for whoever deletes certificate id or changes what it asks for: he ends its open order in the same
// transaction (certEnd). The engine's lock comes first, as when it publishes, so it cannot be taken under lbCertsLocked.
func (h *Handler) certLocked(ctx context.Context, projectID, id string, fn func(ctx context.Context) error) error {
	if h.certOrders == nil {
		return h.lbCertsLocked(ctx, projectID, fn)
	}
	return h.certOrders.Locked(ctx, id, func(tc context.Context) error { return h.lbCertsLocked(tc, projectID, fn) })
}

// certEnd ends the open order of a certificate in the transaction of certLocked. What it wrote into the DNS is still removed.
func (h *Handler) certEnd(tc context.Context, id string) error {
	if h.certOrders == nil {
		return nil
	}
	return h.certOrders.Cancel(tc, id)
}

// certOrder brings the order of a certificate in line with its row: what is asked for and is not the content of now, or is due,
// is ordered, and an order nobody wants any more is ended. now: the content of now is renewed whether it is due or not.
//
// An order is asked for before the row is read again, under the lock the new content takes first too: a certificate that came
// in between is not ordered twice.
func (h *Handler) certOrder(ctx context.Context, id string, now bool) error {
	var c lbCertificate
	found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": id}, &c)
	if err != nil {
		return err
	}
	if !found || c.ACME == nil {
		return h.certOrders.CancelUnless(ctx, id, h.certWanted) // it may have begun to ask since
	}
	p, err := h.svc.GetProjectByID(ctx, c.ProjectID)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound || err == nil && p.Deleting() {
		return h.certOrders.Cancel(ctx, id)
	}
	if err != nil {
		return err
	}
	clock, err := h.certClock(ctx)
	if err != nil {
		return err
	}
	ask := acme.Ask{CertificateID: id, Owner: c.ProjectID, Authority: c.ACME.Authority, Names: c.ACME.Names, KeyType: c.ACME.KeyType, BaseGeneration: int64(c.generation())}
	if c.ACME.same(c.Issued) {
		due, err := certDue(&c, clock, func() (int, error) { return h.certOrders.Renewed(ctx, id, clock.Add(-24*time.Hour)) })
		if err != nil || !due && !now {
			return err
		}
		if w := c.Window; w != nil && !clock.Before(w.Start) {
			ask.WindowEnd = w.End // only a certificate that is renewed in its window is free of the authority's limits
		}
	}
	// Before there can be a certificate the portal got: a save of a listener that names one reads the watch in its transaction
	// (certMark), which may be before the first pass of the loop.
	if err := h.certWatches().Ensure(ctx); err != nil {
		return err
	}
	return h.lbCerts.DB().WithTx(ctx, func(tc context.Context) error {
		if _, err := h.certOrders.Start(tc, ask); err != nil {
			return err
		}
		var cur lbCertificate
		found, err := h.lbCerts.FindOne(tc, pgdoc.M{"_id": id}, &cur)
		if err == nil && (!found || cur.generation() != c.generation() || !cur.ACME.same(c.ACME)) {
			err = errCertMoved
		}
		return err
	})
}

// certOrderSoon is certOrder for a request that has stored what it wants: when it fails, the loop does it within a minute.
func (h *Handler) certOrderSoon(ctx context.Context, id string) {
	if h.certOrders == nil {
		return
	}
	if err := h.certOrder(context.WithoutCancel(ctx), id, false); err != nil {
		slog.Warn("certificates: the order starts with the next pass", "certificate", id, "err", err)
	}
}

// PublishCertificate is acme.Engine.Publish: the new content of a certificate, if it still is what the row asks for.
func (h *Handler) PublishCertificate(tc context.Context, o *acme.Order, chainPEM, keyPEM string) error {
	return h.lbCertsLocked(tc, o.Owner, func(tc context.Context) error {
		var c lbCertificate
		found, err := h.lbCerts.FindOne(tc, pgdoc.M{"_id": o.CertificateID, "projectId": o.Owner}, &c)
		if err != nil {
			return err
		}
		if !found || !c.wants(o) {
			return acme.ErrSuperseded
		}
		now, err := h.certClock(tc)
		if err != nil {
			return err
		}
		info, bundle, _, refused := pve.CheckLBCertificate(chainPEM, keyPEM, now)
		if refused == "" {
			refused = info.Unfit(now)
		}
		if refused != "" {
			return errors.New("the new certificate cannot be used: " + refused)
		}
		renewed := c.Issued != nil
		c.LBCertificate, c.Generation, c.UpdatedAt, c.Status = info, c.generation()+1, &now, ""
		c.Source, c.Issued, c.CheckedAt, c.Window = certSourceACME, certOrdered(o), &now, nil
		if err := h.lbCertSeal(&c, bundle); err != nil {
			return err
		}
		if _, err := h.lbCerts.Replace(tc, c.ID, &c); err != nil {
			return err
		}
		h.certAudit(tc, &c, map[bool]string{false: "ISSUE", true: "RENEW"}[renewed], audit.OutcomeSuccess)
		return nil
	})
}

// certAudit records what the portal itself did with a certificate.
func (h *Handler) certAudit(ctx context.Context, c *lbCertificate, action, outcome string) {
	ev := audit.SystemEvent()
	if p, err := h.svc.GetProjectByID(ctx, c.ProjectID); err == nil {
		ev.OrganizationID, ev.ResourceDisplayName = p.OrganizationID, p.Name
	}
	ev.EventContext, ev.Action, ev.Outcome, ev.ResourceType = audit.ContextProject, action, outcome, audit.ResourceProject
	ev.ResourceID, ev.ProjectID = c.ProjectID, c.ProjectID
	ev.ResourceMetadata = map[string]any{"field": "lbCertificate", "certificateId": c.ID, "name": c.Name, "names": c.ACME.Names, "fingerprint": c.Fingerprint, "generation": c.generation()}
	h.audit.LogAsync(ev)
}

// --- The hold after the portal was away ---------------------------------------

// certWatch is the one row of certificateWatch.
type certWatch struct {
	SeenAt time.Time `json:"seenAt"` // the last pass of the loop
	// HeldSince is when the loop found that the portal had been away. A certificate that was looked at after it is free.
	HeldSince time.Time `json:"heldSince,omitzero"`
	idle      bool      // this portal offers no authority: with the maintenance jobs off nothing here ever looks at one
}

func (w certWatch) holds(c *lbCertificate) bool {
	return c.Issued != nil && (c.CheckedAt == nil || c.CheckedAt.Before(w.HeldSince))
}

const certWatchID = "watch"

// since is when a place has to have been seen with c to count: what the row says of it from before the portal was away may be of
// a restored copy, whose places run something newer. 0 for an upload. It changes with each time the portal was away, and only then.
func (w certWatch) since(c *lbCertificate) int {
	if c.Issued == nil {
		return 0
	}
	return int(w.HeldSince.UnixMicro())
}

// certMark reads the watch when the portal got one of certs, and notes on each what since says of it.
func (h *Handler) certMark(ctx context.Context, certs ...*lbCertificate) (w certWatch, err error) {
	if !slices.ContainsFunc(certs, func(c *lbCertificate) bool { return c.Issued != nil }) {
		return w, nil
	}
	if w, _, err = h.certWatchNow(ctx); err != nil {
		return w, err
	}
	for _, c := range certs {
		c.since = w.since(c)
	}
	return w, nil
}

func (h *Handler) certWatches() *pgdoc.Store { return h.lbCerts.DB().C("certificateWatch") }

// certWatchNow is the watch as of now: when no pass has written the time for too long, everything is held from now on.
func (h *Handler) certWatchNow(ctx context.Context) (w certWatch, now time.Time, err error) {
	if now, err = h.certClock(ctx); err != nil {
		return w, now, err
	}
	w.idle = len(h.certAuthorities()) == 0
	found, err := h.certWatches().Get(ctx, certWatchID, &w)
	if err == nil && (!found || now.Sub(w.SeenAt) > certAway) {
		w.HeldSince = now
	}
	return w, now, err
}

// certWatchPass is certWatchNow of the loop, which writes the time.
func (h *Handler) certWatchPass(ctx context.Context) (w certWatch, now time.Time, err error) {
	if err := h.certWatches().Ensure(ctx); err != nil {
		return w, now, err
	}
	err = h.lbCerts.DB().WithTx(ctx, func(tc context.Context) error {
		if err := h.lbCerts.DB().LockXact(tc, "certificate-watch"); err != nil {
			return err
		}
		if w, now, err = h.certWatchNow(tc); err != nil {
			return err
		}
		w.SeenAt = now
		return h.certWatches().Upsert(tc, certWatchID, &w)
	})
	return w, now, err
}

// certNotNow is why a certificate that the portal got goes to no place now. It is a sentence for the customer.
type certNotNow string

func (n certNotNow) Error() string { return string(n) }

const (
	certHeldMsg = "The portal was away for more than an hour, or its database is a restored copy. It asks the authority about this certificate before it brings it anywhere, and what is in service stays until then"
	certIdleMsg = "The portal was away for more than an hour, or its database is a restored copy. Its maintenance jobs look at this certificate before it is brought anywhere, and what is in service stays until then. When this stays for more than some minutes, ask your operator whether those jobs are off"
	certDueMsg  = "The portal was away for more than an hour, or its database is a restored copy. This certificate is due, so the portal renews it before it brings it anywhere, and what is in service stays until then"
	certPastMsg = "The certificate authority wants this certificate replaced at once, as one that it revoked. The portal brings it nowhere before the new one is there, and what is in service stays until then"
)

// heldMsg is why c, which w holds, is held.
func (w certWatch) heldMsg(c *lbCertificate, now time.Time) string {
	asked := c.Window.answered(w.HeldSince)
	switch {
	case asked && c.Window.past(now):
		return certPastMsg
	case w.idle:
		return certIdleMsg
	case asked || c.RevokeUpTo >= c.generation():
		return certDueMsg
	}
	return certHeldMsg
}

func (w certWatch) refuses(c *lbCertificate, now time.Time) certNotNow {
	switch {
	case c.Issued == nil: // an upload is the customer's own word
		return ""
	case now.After(c.NotAfter):
		return certNotNow("Certificate " + c.Name + " ended on " + c.NotAfter.UTC().Format("2 January 2006") + " and goes into service nowhere any more. Renew it, or use another one")
	case c.Revoked >= c.generation():
		return certNotNow("Certificate " + c.Name + " was revoked and goes into service nowhere any more. What is in service stays until the new one is there, or until another one takes its place")
	case w.holds(c):
		return certNotNow(w.heldMsg(c, now))
	}
	return ""
}

// certContent is the one way to a certificate's content for a place, whoever asks: a listener that is saved comes through here
// as well as a renewal.
func (h *Handler) certContent(ctx context.Context, c *lbCertificate) (pve.LBCertFile, error) {
	if c.Issued != nil {
		w, now, err := h.certWatchNow(ctx)
		if err != nil {
			return pve.LBCertFile{}, err
		}
		if why := w.refuses(c, now); why != "" {
			return pve.LBCertFile{}, why
		}
	}
	return h.lbCertOpen(c)
}

// --- The loop -----------------------------------------------------------------

// certRows are the certificates of all projects without their content: Sealed says only whether there is one.
func (h *Handler) certRows(ctx context.Context) (out []lbCertificate, err error) {
	if err := h.lbCerts.Ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := h.lbCerts.DB().Pool.Query(ctx, `SELECT id, doc || jsonb_build_object('sealed', CASE WHEN coalesce(doc->>'sealed','')='' THEN '' ELSE 'yes' END)
	 FROM "`+h.lbCerts.Name()+`" WHERE NOT doc ? 'secretHash' ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var body []byte
		var c lbCertificate
		if err := rows.Scan(&id, &body); err != nil {
			return nil, err
		}
		if err := pgdoc.Unmarshal(body, id, &c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// RenewCertificates is one pass of the loop, a maintenance job. On a site that gets no certificates and has none it got before
// it only looks for revocations that are open.
func (h *Handler) RenewCertificates(ctx context.Context) {
	if h.lbCerts == nil || h.certOrders == nil {
		return
	}
	h.certRevokePass(ctx) // first: what it finds revoked is due below
	certs, err := h.certRows(ctx)
	if err != nil {
		slog.Error("certificates: read", "err", err)
		return
	}
	var managed []*lbCertificate
	for i := range certs {
		if certs[i].ACME != nil {
			managed = append(managed, &certs[i])
		}
	}
	if len(h.certAuthorities()) == 0 && len(managed) == 0 {
		return
	}
	w, now, err := h.certWatchPass(ctx)
	if err != nil {
		slog.Error("certificates: the time of this pass is not stored", "err", err)
		return
	}
	open, err := h.certOrders.Open(ctx, "")
	if err != nil {
		slog.Error("certificates: orders", "err", err)
		return
	}
	for id := range open {
		if !slices.ContainsFunc(managed, func(c *lbCertificate) bool { return c.ID == id }) {
			if err := h.certOrder(ctx, id, false); err != nil {
				slog.Warn("certificates: an order nobody wants is not ended yet", "certificate", id, "err", err)
			}
		}
	}
	// Those the authority was not asked about for longest come first: when time is short, one that does not answer waits.
	slices.SortStableFunc(managed, func(a, b *lbCertificate) int { return a.askAgain().Compare(b.askAgain()) })
	certTries(ctx, len(managed), func(i int) {
		c := managed[i]
		defer lbRecover("certificate", c.ID, nil)
		o, ordered := open[c.ID]
		if !ordered {
			o = acme.Order{}
		}
		if err := h.certRenew(ctx, c, o, w, now); err != nil && ctx.Err() == nil && !errors.Is(err, errCertMoved) {
			slog.Warn("certificates: tried again in a minute", "project", c.ProjectID, "certificate", c.ID, "err", err)
		}
	})
	if err := h.certAlarmPass(ctx, certs, open, w, now); err != nil && ctx.Err() == nil {
		slog.Error("certificates: alarms", "err", err)
	}
}

func (c *lbCertificate) askAgain() time.Time {
	if c.Window == nil {
		return time.Time{}
	}
	return c.Window.AskAgain
}

// certRenew is the loop's work on one certificate. o is its open order, without an ID when it has none.
func (h *Handler) certRenew(ctx context.Context, c *lbCertificate, o acme.Order, w certWatch, now time.Time) error {
	held, orders := w.holds(c), h.certAuthority(c.ACME.Authority)
	if o.ID != "" && !c.wants(&o) { // of names that were asked for in between, unless the row was read before they were
		if err := h.certOrders.CancelUnless(ctx, c.ID, h.certWanted); err != nil {
			return err
		}
		o = acme.Order{}
	}
	// What is there and what is asked for are two things: the authority that made the content of now is asked about that, also
	// while the order is for other names or for another authority.
	due, asks := false, c.Issued != nil && h.certAuthority(c.Issued.Authority)
	if asks && (held && !c.Window.answered(w.HeldSince) || !now.Before(c.askAgain())) {
		if err := h.certAskWindow(ctx, c, now); err != nil {
			return err
		}
	}
	if c.Issued != nil {
		var err error
		if due, err = certDue(c, now, func() (int, error) { return h.certOrders.Renewed(ctx, c.ID, now.Add(-24*time.Hour)) }); err != nil {
			return err
		}
	}
	if orders && (due || !c.ACME.same(c.Issued)) {
		if err := h.certOrder(ctx, c.ID, false); err != nil {
			return err
		}
	}
	if !held {
		return nil
	}
	// Whether it may go to its places, which is not whether another one may be ordered now. It is good, or one try to renew it came
	// to its end since: an authority that is down holds up nothing for ever.
	tried := o.TriedAt != nil && !o.TriedAt.Before(w.HeldSince)
	free := !due || !orders || tried
	if c.Window.past(now) {
		// It may be revoked, so neither a limit nor a proof that fails nor another wait lets it go: only the new one ends that.
		// The word of before counts less where nobody can be asked: one try is enough when its authority did not answer that, or
		// is offered no more, and none can be made when no authority is offered for the next one.
		free = !c.Window.answered(w.HeldSince) && (!asks && (!orders || tried) || tried && o.Reason == acme.ReasonUnreachable)
	}
	if c.RevokeUpTo >= c.generation() { // somebody asked to have it revoked, and a copy does not know whether that was done since
		free = false
	}
	switch {
	case free:
		c.CheckedAt = &now
		_, err := h.lbCerts.SetFieldsOne(ctx, pgdoc.M{"_id": c.ID, "generation": c.Generation}, pgdoc.M{"checkedAt": now}, nil)
		return err
	case o.NextTryAt != nil && !tried:
		// The order is from before, and its next try may be a day away. Where the authority had asked to wait it waits.
		return h.certOrders.Hurry(ctx, pgdoc.M{"certificateId": c.ID, "reason": pgdoc.M{"$exists": true}})
	}
	return nil
}

// certAskWindow asks the authority when it wants the content of now renewed, and stores that. The moment is picked once for each
// window. No answer is no error: the time without a window counts then.
func (h *Handler) certAskWindow(ctx context.Context, c *lbCertificate, now time.Time) error {
	next := certWindow{}
	if c.Window != nil {
		next = *c.Window
	}
	got, err := h.certOrders.RenewalWindow(ctx, c.ID, c.ProjectID, c.Issued.Authority, int64(c.Generation))
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		slog.Info("certificates: the authority said nothing about a renewal", "certificate", c.ID, "authority", c.Issued.Authority)
		next.AskAgain = now.Add(certWindowAgain)
	default:
		if !got.Start.Equal(next.Start) || !got.End.Equal(next.End) {
			next = certWindow{Start: got.Start, End: got.End, Pick: got.Start.Add(rand.N(max(got.End.Sub(got.Start), 1)))}
		}
		next.AnsweredAt = now
		if next.AskAgain = got.AskAgain; next.AskAgain.IsZero() || next.AskAgain.After(now.Add(certWindowEvery)) {
			next.AskAgain = now.Add(certWindowEvery)
		} else if next.AskAgain.Before(now.Add(time.Minute)) {
			next.AskAgain = now.Add(time.Minute)
		}
	}
	c.Window = &next
	_, err = h.lbCerts.SetFieldsOne(ctx, pgdoc.M{"_id": c.ID, "generation": c.Generation}, pgdoc.M{"window": next}, nil)
	return err
}

// --- What the API says --------------------------------------------------------

// certStatus is the status of a certificate the portal gets, and why it is not ACTIVE. o is its open order, if it has one.
func (h *Handler) certStatus(c *lbCertificate, o *acme.Order) (status, reason string) {
	switch {
	case !h.certAuthority(c.ACME.Authority):
		return certActionNeeded, certAuthorityUp
	case o == nil && c.ACME.same(c.Issued):
		return lbCertActive, ""
	case o == nil || o.Reason == "":
		return lbCertIssuing, ""
	case o.Waits():
		return lbCertWaiting, o.Message
	case c.Issued != nil:
		return certRenewFailed, o.Message
	}
	return certActionNeeded, o.Message
}

// certOrderItem is what an order waits for, unless it is a door (certDoors).
func certOrderItem(o *acme.Order, names []string) (item dnsnames.Item, waits bool) {
	if o.Message == "" || !o.Waits() || o.Reason == acme.ReasonDoor {
		return item, false
	}
	item = dnsnames.Item{ID: "certificate/" + o.Reason, Kind: "certificate", Title: "Certificate for " + strings.Join(names, ", "),
		State: dnsnames.Waiting, Message: o.Message, Required: true, Values: []dnsnames.LabelValue{}}
	if o.NextTryAt != nil && len(o.Records) == 0 {
		item.Message += ". The next try is expected on " + o.NextTryAt.UTC().Format("2 January 2006, 15:04") + " UTC"
	}
	for _, line := range o.Records {
		item.Values = append(item.Values, dnsnames.LabelValue{Label: "DNS record", Value: line})
	}
	return item, true
}

// certFill adds to the views of a project's certificates what the portal does with them by itself. views[i] is of certs[i].
func (h *Handler) certFill(ctx context.Context, p *Project, certs []lbCertificate, views []lbCertView) error {
	managed := false
	for i := range certs {
		c, v := &certs[i], &views[i]
		if v.Source, v.Names, v.ACME = "upload", v.DNSNames, c.ACME; c.Source != "" {
			v.Source = c.Source
		}
		if c.ACME != nil {
			managed, v.Names = true, c.ACME.Names
		}
		if c.Issued != nil {
			trusted := h.certTrusted(c.Issued.Authority)
			v.Public = &trusted
		}
	}
	if h.certOrders == nil || !managed && len(h.certAuthorities()) == 0 {
		return nil
	}
	alarms, err := h.certAlarmViews(ctx, p.ID)
	if err != nil {
		return err
	}
	for i := range certs {
		views[i].Alarms = alarms[certAlarmKey(certs[i].ID, certs[i].generation())]
	}
	if err := h.certFillRevocations(ctx, p, certs, views); err != nil {
		return err
	}
	if !managed {
		return nil
	}
	open, err := h.certOrders.Open(ctx, p.ID)
	if err != nil {
		return err
	}
	written, err := h.certOrders.Written(ctx, p.ID)
	if err != nil {
		return err
	}
	w, now, err := h.certWatchNow(ctx)
	if err != nil {
		return err
	}
	for i := range certs {
		c, v := &certs[i], &views[i]
		if c.ACME == nil {
			continue
		}
		var o *acme.Order
		if row, ok := open[c.ID]; ok {
			o = &row
			v.NextTryAt = row.NextTryAt
		}
		if v.Status, v.Reason = h.certStatus(c, o); v.Reason == "" {
			v.Reason = string(w.refuses(c, now))
		}
		if c.ACME.same(c.Issued) {
			at := certRenewAt(c)
			v.RenewAt = &at
		}
		if o != nil {
			if o.Reason == acme.ReasonDoor || o.Reason == acme.ReasonWrite {
				if v.Items, err = h.certDoors(ctx, p.ID, c.ACME.Names, false); err != nil {
					return err
				}
			}
			if item, waits := certOrderItem(o, c.ACME.Names); waits {
				v.Items = append(v.Items, item)
			}
		}
		for _, row := range written {
			for _, t := range row.Left() {
				if row.CertificateID == c.ID {
					v.Items = append(v.Items, dnsnames.Item{ID: "left/" + t.Value, Kind: "dns", State: dnsnames.Waiting, Title: "A record of the portal is left at " + t.FQDN,
						Message: "The portal could not remove it. It does no harm; delete it at your DNS host", Values: []dnsnames.LabelValue{{Label: "TXT record", Value: t.Value}}})
				}
			}
		}
	}
	return nil
}

// --- Requests -----------------------------------------------------------------

func certConflict(msg string) error {
	return httpx.NewError(http.StatusConflict, http.StatusConflict, msg)
}

// certAskOf checks what a request asks the portal to get and puts it into the form of the row.
func (h *Handler) certAskOf(req *lbCertACME) (*lbCertACME, error) {
	if len(h.certAuthorities()) == 0 {
		return nil, certConflict(certNoAuthority)
	}
	ask := *req
	if ask.Authority == "" {
		ask.Authority = h.certDefaultAuthority()
	}
	if !h.certAuthority(ask.Authority) {
		return nil, httpx.BadRequest("Unknown certificate authority")
	}
	if ask.KeyType == "" {
		ask.KeyType = acme.KeyECDSA
	}
	if ask.KeyType != acme.KeyECDSA && ask.KeyType != acme.KeyRSA {
		return nil, httpx.BadRequest("Keys are " + acme.KeyECDSA + " or " + acme.KeyRSA)
	}
	var err error
	ask.Names, _, err = acme.CleanNames(ask.Names)
	return &ask, err
}

// certCreate stores a certificate the portal is to get. It has no content yet, and a listener may name it already.
func (h *Handler) certCreate(ctx context.Context, projectID, sub, name string, req *lbCertACME) (*lbCertificate, error) {
	ask, err := h.certAskOf(req)
	if err != nil {
		return nil, err
	}
	c, err := newACMECertificate(projectID, strings.TrimSpace(name), ask)
	if err != nil {
		return nil, err
	}
	if c.CreatedBy = sub; !pve.LBNameOK(c.Name) {
		return nil, httpx.BadRequest("Certificate names " + pve.LBNameRule)
	}
	return c, h.lbCertsLocked(ctx, projectID, func(ctx context.Context) error {
		var have []lbCertificate
		if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": projectID}, &have); err != nil {
			return err
		}
		if err := h.lbCertRoom(ctx, projectID); err != nil {
			return err
		}
		for _, o := range have {
			switch {
			case o.Name == c.Name:
				return certConflict("This project already has a certificate named " + c.Name)
			case o.MadeFor == "" && o.ACME != nil && o.ACME.Authority == ask.Authority && slices.Equal(o.ACME.Names, ask.Names): // whatever its key: the authority counts by the names
				return certConflict("The portal gets certificate " + o.Name + " for exactly these names already. Use that one: it can be in many places")
			}
		}
		_, err := h.lbCerts.InsertOne(ctx, c)
		return err
	})
}

// certManage has the portal get the content of an existing certificate from now on: other names of one it gets already, or an
// upload that it takes over. What is in service stays until the new content is there.
func (h *Handler) certManage(ctx context.Context, projectID, id string, req *lbCertACME, lossAcceptedOf int) (*lbCertificate, error) {
	c := &lbCertificate{}
	return c, h.certLocked(ctx, projectID, id, func(ctx context.Context) error {
		found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": id, "projectId": projectID}, c)
		if err != nil {
			return err
		}
		if !found {
			return httpx.NotFound("Certificate not found")
		}
		if err := certNotOwned(c); err != nil {
			return err
		}
		if len(req.Names) == 0 {
			req.Names = certNamesOf(c)
		}
		if c.ACME != nil { // what is left out stays, but for an authority that is offered no more
			if req.KeyType = cmp.Or(req.KeyType, c.ACME.KeyType); h.certAuthority(c.ACME.Authority) {
				req.Authority = cmp.Or(req.Authority, c.ACME.Authority)
			}
		}
		ask, err := h.certAskOf(req)
		if err != nil {
			return err
		}
		if err := h.certLoses(ctx, c, pve.LBCertificate{DNSNames: ask.Names}, lossAcceptedOf); err != nil {
			return err
		}
		if c.ACME.same(ask) {
			return nil
		}
		c.ACME = ask
		if _, err = h.lbCerts.SetByID(ctx, id, pgdoc.M{"acme": ask}, nil); err != nil {
			return err
		}
		return h.certEnd(ctx, id) // for what it asked for before
	})
}

// certNamesOf are the names the portal asks for when it takes over c and nobody named any: those it has, without addresses, which
// the authority takes none of, and without what a wildcard of it covers, which the authority refuses beside it.
func certNamesOf(c *lbCertificate) (names []string) {
	if c.ACME != nil {
		return c.ACME.Names
	}
	for _, n := range c.DNSNames {
		_, parent, _ := strings.Cut(n, ".")
		if _, _, err := acme.CleanNames([]string{n}); err == nil && (strings.HasPrefix(n, "*.") || !slices.Contains(c.DNSNames, "*."+parent)) {
			names = append(names, n)
		}
	}
	return names
}

// certNotOwned refuses to a customer a change of a certificate that was made for one owner, such as an app: that one decides.
func certNotOwned(c *lbCertificate) error {
	if c.MadeFor == "" {
		return nil
	}
	return certConflict("The portal gets this certificate for " + c.MadeFor + ", whose names it has. Change them there")
}

// certRenewNow is a renewal the customer asks for, or another try of an order that failed.
func (h *Handler) certRenewNow(ctx context.Context, projectID, id string) (*lbCertificate, error) {
	c := &lbCertificate{}
	if err := h.lbCertsLocked(ctx, projectID, func(ctx context.Context) error {
		found, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": id, "projectId": projectID}, c)
		switch {
		case err != nil:
			return err
		case !found:
			return httpx.NotFound("Certificate not found")
		case c.ACME == nil:
			return certConflict("This certificate was uploaded. Replace it, or let the portal renew it")
		case !h.certAuthority(c.ACME.Authority):
			return certConflict(certAuthorityUp)
		}
		// One that waits, for a DNS token or a limit, has not come to the authority: it only looks again.
		if open, err := h.certOrders.Open(ctx, projectID); err != nil {
			return err
		} else if o := open[id]; o.Waits() {
			return nil
		}
		now, err := h.certClock(ctx)
		if err != nil {
			return err
		}
		c.RenewAsked = slices.DeleteFunc(c.RenewAsked, func(at time.Time) bool { return now.Sub(at) >= 7*24*time.Hour })
		if len(c.RenewAsked) >= certRenewWeekly {
			return httpx.NewError(http.StatusTooManyRequests, http.StatusTooManyRequests, fmt.Sprintf("A renewal can be asked for %d times in 7 days, since the authority takes few more. The next one is possible on %s UTC",
				certRenewWeekly, c.RenewAsked[len(c.RenewAsked)-certRenewWeekly].Add(7*24*time.Hour).UTC().Format("2 January 2006, 15:04")))
		}
		c.RenewAsked = append(c.RenewAsked, now)
		_, err = h.lbCerts.SetByID(ctx, id, pgdoc.M{"renewAsked": c.RenewAsked}, nil)
		return err
	}); err != nil {
		return nil, err
	}
	if err := h.certOrder(ctx, id, true); err != nil {
		if errors.Is(err, errCertMoved) {
			err = certConflict("The certificate was just changed. Look at it again")
		}
		return nil, err
	}
	return c, h.certOrders.Hurry(ctx, pgdoc.M{"certificateId": id})
}

func (h *Handler) certRenewRoute(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.lbCertProject(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if err := refuseNewUsage(p); err != nil {
		h.fail(w, err)
		return
	}
	var req struct {
		RevokeOld  bool `json:"revokeOld"`
		RevokeNow  bool `json:"revokeNow"`
		Generation int  `json:"generation"` // of the certificate that is to be revoked, 0: the one of now
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("Send a JSON object"))
		return
	}
	id := chi.URLParam(r, "certId")
	if req.RevokeOld || req.RevokeNow {
		if err := h.certRevoke(r.Context(), p, u, id, req.Generation, req.RevokeNow); err != nil {
			h.fail(w, err)
			return
		}
		h.certAnswer(w, r, p, id)
		return
	}
	c, err := h.certRenewNow(r.Context(), p.ID, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.lbCertAudit(u, p, "RENEW", c)
	h.certAnswer(w, r, p, id)
}

func (h *Handler) certAnswer(w http.ResponseWriter, r *http.Request, p *Project, id string) {
	view, err := h.lbCertAnswer(r.Context(), p, id)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, view)
}

// certCheck says how each domain of names is proved, and what a limit says to an order for them now.
func (h *Handler) certCheck(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.lbCertProject(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	var req lbCertACME
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("Send the names as a JSON list"))
		return
	}
	ask, err := h.certAskOf(&req)
	if err != nil {
		h.fail(w, err)
		return
	}
	items, err := h.certDoors(r.Context(), p.ID, ask.Names, true)
	if err != nil {
		h.fail(w, err)
		return
	}
	o, err := h.certOrders.Look(r.Context(), acme.Ask{Owner: p.ID, Authority: ask.Authority, Names: ask.Names, KeyType: ask.KeyType})
	if err != nil {
		h.fail(w, err)
		return
	}
	if item, waits := certOrderItem(o, ask.Names); waits {
		items = append(items, item)
	}
	httpx.OK(w, append([]dnsnames.Item{}, items...))
}
