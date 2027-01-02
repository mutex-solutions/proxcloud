package project

// cloud_cert_revoke.go: a certificate whose key somebody else may have is replaced, and its authority declares it invalid.
//
//	POST /api/v1/project/{id}/certificates/{certId}/renew   {revokeOld}: get a new one, revoke the old one when nothing serves it
//	                                                        {revokeNow}: get a new one, and do not wait with the old one
//
// Only what the portal got can be revoked by it: who uploads a certificate asks the issuer.
//
// The request marks the certificate (RevokeUpTo: the content of now is due, whatever its dates say) and opens a receipt for each
// certificate that was got for it so far (acme.Revocation), in one transaction. The loop does the rest, once a minute. A receipt
// waits until the new one is there, every place of the certificate is CURRENT and every other balancer of the project is settled:
// one that was not seen with its configuration of now may still serve anything its listeners named before. A place that is
// PARTIAL or BEHIND is waited for and is on the page. After a day nothing is waited for any more: a key in somebody else's
// hands is worse than a site that breaks.
//
// What the receipt says is on the row of the order, so neither newer content nor the deletion of the certificate or of its project
// loses it. The account at the authority signs the request, and stays while one of its receipts is open (certDropAccounts).
//
// A certificate that is known to be revoked goes into service nowhere any more (certWatch.refuses), as one that has ended. A
// restored database that is older than the receipt knows nothing of it: there the authority says so (certWatch.holds).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	// certRevokeWait is how long a revocation waits for the places at most.
	certRevokeWait = 24 * time.Hour

	// The state of a revocation, as the API answers it.
	certRevokeWaiting = "WAITING"  // for the places it names
	certRevokeAsking  = "REVOKING" // the authority is asked until it has done it
	certRevokeDone    = "REVOKED"
)

// certRevocationView is the last revocation of a certificate that has not ended yet.
type certRevocationView struct {
	State string `json:"state"`
	// Generation is the last one that is revoked: while it is the one of now, what is in use is revoked itself.
	Generation int           `json:"generation"`
	AskedAt    time.Time     `json:"askedAt"`
	RevokeAt   time.Time     `json:"revokeAt"` // at the latest
	RevokedAt  *time.Time    `json:"revokedAt,omitempty"`
	WaitsFor   []lbCertPlace `json:"waitsFor,omitempty"`
	Message    string        `json:"message,omitempty"` // why the last try did not do it
	NextTryAt  *time.Time    `json:"nextTryAt,omitempty"`
}

// certRevoke asks for the revocation of all that the portal got for a certificate up to generation, 0 for the one of now, and for a
// new certificate in place of the one of now. now: without a wait for the places. Asked again it changes nothing, but that now ends
// the wait. A generation that has a successor already gets no other one: a request that comes twice revokes no new certificate.
func (h *Handler) certRevoke(ctx context.Context, p *Project, u *user.User, id string, generation int, now bool) error {
	if h.certOrders == nil {
		return certConflict(certNoAuthority)
	}
	c, renew := &lbCertificate{}, false
	var open []acme.Order
	err := h.certLocked(ctx, p.ID, id, func(tc context.Context) error {
		// p is of before the lock. A deletion that began since may be past the certificates, and then deletes the account
		// that has to sign this (certDropAccounts); one that comes later waits for the lock and finds the receipt.
		if err := h.projectTakesUsage(tc, p.ID); err != nil {
			return err
		}
		found, err := h.lbCerts.FindOne(tc, pgdoc.M{"_id": id, "projectId": p.ID}, c)
		if err != nil {
			return err
		}
		if generation == 0 {
			generation = c.generation()
		}
		renew = generation == c.generation()
		switch {
		case !found || c.forFunctionDomain():
			return httpx.NotFound("Certificate not found")
		case generation < 0 || generation > c.generation():
			return httpx.BadRequest("This certificate has no such generation")
		case c.waits():
			return certConflict("This certificate was not issued yet, so there is nothing to revoke")
		case renew && c.Issued == nil:
			return certConflict("This certificate was uploaded, so the portal cannot revoke it. Ask its issuer (" + c.Issuer + ") to do that, and replace it here with a new one")
		case renew && (!h.certAuthority(c.Issued.Authority) || !h.certAuthority(c.ACME.Authority)):
			return certConflict(certAuthorityUp)
		}
		wait := certRevokeWait
		if now {
			wait = 0
		}
		if open, err = h.certOrders.AskRevocation(tc, id, p.ID, int64(generation), wait); err != nil {
			return err
		}
		if len(open) == 0 {
			return certConflict("Nothing is left to revoke: the certificate is revoked already, or it has ended")
		}
		if !renew || c.RevokeUpTo >= generation {
			return nil
		}
		// Not held up by certRenewWeekly, but it counts as one: the engine keeps the authority's own limits.
		clock, err := h.certClock(tc)
		if err != nil {
			return err
		}
		_, err = h.lbCerts.SetByID(tc, id, pgdoc.M{"revokeUpTo": generation, "renewAsked": append(c.RenewAsked, clock)}, nil)
		return err
	})
	if err != nil {
		return err
	}
	newest := slices.MaxFunc(open, func(a, b acme.Order) int { return int(a.BaseGeneration - b.BaseGeneration) })
	asked := *c // what is asked for by now may be other names, or files of the customer's own
	asked.ACME, asked.Fingerprint = certOrdered(&newest), certFingerprint(&newest)
	h.lbCertAudit(u, p, "REVOKE", &asked)
	if renew {
		h.certOrderSoon(ctx, id)
		if err := h.certOrders.Hurry(context.WithoutCancel(ctx), pgdoc.M{"certificateId": id}); err != nil {
			slog.Warn("certificates: the order goes on when its next try is due", "certificate", id, "err", err)
		}
	}
	return nil
}

func certFingerprint(o *acme.Order) string {
	leaf := o.Leaf()
	if leaf == nil {
		return ""
	}
	sum := sha256.Sum256(leaf.Raw)
	return hex.EncodeToString(sum[:])
}

// lbSettled says that every appliance of lb was seen with the HAProxy config lb renders to: that names every certificate an
// appliance can serve. One whose VM is gone serves nothing. The UDP listeners are files of their own (LVSHash), which hold no
// certificate, so an appliance that is behind with those alone holds up no revocation.
func lbSettled(lb *loadBalancer, gens map[string]int) bool {
	total, current, gone, _ := lbCertsSeen(lb, gens)
	return current+gone >= total
}

// certMayServe are the places of a project that may still serve a certificate they do not name any more: those that were not seen
// with what they are to serve now. Compare the config of every surviving appliance, not the pair's last applied hash.
func (h *Handler) certMayServe(ctx context.Context, projectID string) (out []lbCertPlace, err error) {
	var certs []lbCertificate
	if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": projectID}, &certs); err != nil {
		return nil, err
	}
	byID, marked := map[string]*lbCertificate{}, []*lbCertificate{}
	for i := range certs {
		byID[certs[i].ID] = &certs[i]
		marked = append(marked, &certs[i])
	}
	if _, err := h.certMark(ctx, marked...); err != nil {
		return nil, err
	}
	rows, err := h.cloud.FindByProjectAndType(ctx, projectID, cloud.TypeLoadBalancer)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		lb, err := lbOfRow(&rows[i])
		if err != nil {
			continue
		}
		// Secrets have neither project owners nor generations. Older uploads
		// have only the owners, even while an appliance still serves them.
		if lb.Cluster != nil && len(lbClusterCertUsers(lb)) == 0 && !slices.ContainsFunc(lb.Appliances, func(a lbAppliance) bool {
			return a.State != lbAppGone && len(a.CertGenerations) != 0
		}) {
			continue
		}
		lbNowFiles(lb, byID)
		gens := lbCertGens(lb, byID)
		if !lbSettled(lb, gens) {
			_, reason := lbCertStateOn(lb, gens, true, false, lbCertTrySave)
			out = append(out, lbCertPlace{Kind: "load-balancer", Ref: rows[i].ID, Name: lb.Name, State: lbPlaceBehind, Reason: "It may still serve a certificate that its listeners named before. " + reason})
		}
	}
	var places []CertificatePlace
	if err := h.certPlaces().Find(ctx, pgdoc.M{"projectId": projectID, "revision": pgdoc.M{"$gt": 0}}, &places); err != nil {
		return nil, err
	}
	for i := range places { // that had another certificate before
		c := byID[places[i].CertificateID]
		if c == nil {
			continue
		}
		if v := h.certPlaceView(ctx, &places[i], c, true); v.State != lbPlaceCurrent {
			v.State, v.Reason = lbPlaceBehind, "It may still serve the certificate that it had before"
			out = append(out, v)
		}
	}
	return out, nil
}

// certOthers is what others has beside places.
func certOthers(places, others []lbCertPlace) []lbCertPlace {
	return slices.DeleteFunc(slices.Clone(others), func(o lbCertPlace) bool {
		return slices.ContainsFunc(places, func(p lbCertPlace) bool { return p.Kind == o.Kind && p.Ref == o.Ref })
	})
}

// certWaitsFor is what a revocation of generation waits for: the new certificate, each of places, where it is used, that is not
// CURRENT, and others (certMayServe). c is nil when the certificate was deleted: then nothing names it, and others are all.
func certWaitsFor(c *lbCertificate, generation int, places, others []lbCertPlace) (out []lbCertPlace) {
	if c != nil && c.generation() <= generation {
		out = append(out, lbCertPlace{Kind: "certificate", Ref: c.ID, Name: "The new certificate", State: lbPlaceWaiting, Reason: "It is not there yet"})
	}
	for _, p := range places {
		if p.State != lbPlaceCurrent {
			out = append(out, p)
		}
	}
	return append(out, certOthers(places, others)...)
}

// certServing is what is known of a project's places when a revocation of its certificates may be due.
type certServing struct {
	certs  []lbCertificate
	places map[string][]lbCertPlace
	others []lbCertPlace
}

func (h *Handler) certServingOf(ctx context.Context, projectID string) (s certServing, err error) {
	p, err := h.svc.GetProjectByID(ctx, projectID)
	var he *httpx.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return s, nil // deleted, and its load balancers before it
	}
	if err != nil {
		return s, err
	}
	if err := h.lbCerts.Find(ctx, pgdoc.M{"projectId": projectID}, &s.certs); err != nil {
		return s, err
	}
	if s.places, err = h.lbCertPlaces(ctx, p, s.certs); err != nil {
		return s, err
	}
	s.others, err = h.certMayServe(ctx, projectID)
	return s, err
}

func (s *certServing) waitsFor(o *acme.Order) []lbCertPlace {
	var c *lbCertificate
	if i := slices.IndexFunc(s.certs, func(c lbCertificate) bool { return c.ID == o.CertificateID }); i >= 0 {
		c = &s.certs[i]
	}
	return certWaitsFor(c, certGenerationOf(o), s.places[o.CertificateID], s.others)
}

// certGenerationOf is the generation of a certificate that the order made.
func certGenerationOf(o *acme.Order) int { return int(o.BaseGeneration) + 1 }

// certRevokePass is the loop's work on revocations: it asks the authority for each one that waits for nothing any more, or whose
// time has come.
func (h *Handler) certRevokePass(ctx context.Context) {
	defer func() { // also in a pass without a receipt: the one that ended the last may have stopped there
		if err := h.certDropAccounts(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("certificates: the accounts of deleted projects", "err", err)
		}
	}()
	rows, err := h.certOrders.Revocations(ctx, "", false)
	if err != nil {
		slog.Error("certificates: revocations", "err", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	now, err := h.certClock(ctx)
	if err != nil {
		slog.Error("certificates: revocations", "err", err)
		return
	}
	serving := map[string]certServing{}
	var due []*acme.Order
	for i := range rows {
		o := &rows[i]
		if next := o.Revocation.NextTryAt; next != nil && now.Before(*next) {
			continue
		}
		if now.Before(o.Revocation.At) && (o.NotAfter == nil || now.Before(*o.NotAfter)) {
			s, known := serving[o.Owner]
			if !known {
				if s, err = h.certServingOf(ctx, o.Owner); err != nil {
					slog.Warn("certificates: what a revocation waits for is not known now; looked at again in a minute", "project", o.Owner, "certificate", o.CertificateID, "err", err)
					continue
				}
				serving[o.Owner] = s
			}
			if len(s.waitsFor(o)) > 0 {
				continue
			}
		}
		due = append(due, o)
	}
	certTries(ctx, len(due), func(i int) {
		o := due[i]
		defer lbRecover("certificate", o.CertificateID, nil)
		var ended *acme.Order
		if err := h.certOrders.Revoke(ctx, o, func(tc context.Context, o *acme.Order) error { ended = o; return h.certRevoked(tc, o) }); err != nil {
			if ctx.Err() == nil {
				slog.Warn("certificates: a revocation is tried again in a minute", "project", o.Owner, "certificate", o.CertificateID, "err", err)
			}
			return
		}
		if ended != nil {
			h.certRevokedAudit(ctx, ended)
		}
	})
}

// certRevoked notes on the certificate, if it is still there, that what the order made is revoked. It runs in the transaction that
// ends the receipt.
func (h *Handler) certRevoked(tc context.Context, o *acme.Order) error {
	var c lbCertificate
	found, err := h.lbCerts.FindOne(tc, pgdoc.M{"_id": o.CertificateID, "projectId": o.Owner}, &c)
	if err != nil || !found || o.Revocation.Result != acme.Revoked || c.Revoked >= certGenerationOf(o) {
		return err
	}
	_, err = h.lbCerts.SetByID(tc, c.ID, pgdoc.M{"revoked": certGenerationOf(o)}, nil)
	return err
}

// certRevokedAudit records the end of a receipt, also when the certificate and its project are gone by then.
func (h *Handler) certRevokedAudit(ctx context.Context, o *acme.Order) {
	c := &lbCertificate{ID: o.CertificateID, ProjectID: o.Owner, ACME: certOrdered(o), Generation: certGenerationOf(o)}
	if _, err := h.lbCerts.FindOne(ctx, pgdoc.M{"_id": c.ID, "projectId": c.ProjectID}, c); err != nil {
		slog.Warn("certificates: the name of a revoked one is not in its audit event", "certificate", c.ID, "err", err)
	}
	c.ACME, c.Generation, c.Fingerprint, c.Status, c.Sealed = certOrdered(o), certGenerationOf(o), certFingerprint(o), "", ""
	outcome := audit.OutcomeSuccess
	if o.Revocation.Result != acme.Revoked { // it ended first
		outcome = audit.OutcomeFailure
	}
	h.certAudit(ctx, c, "REVOKE", outcome)
}

// certDropAccounts deletes the accounts at the authorities of projects that are deleted, once none of their receipts is open.
func (h *Handler) certDropAccounts(ctx context.Context) error {
	if h.certOrders == nil {
		return nil
	}
	_, err := h.lbCerts.DB().Pool.Exec(ctx, `DELETE FROM "acmeAccount" a WHERE a.doc->>'projectId' <> $1
	 AND NOT EXISTS (SELECT 1 FROM "project" p WHERE p.id = a.doc->>'projectId' AND p.doc->>'status' IS DISTINCT FROM $2)
	 AND NOT EXISTS (SELECT 1 FROM "certificateOrder" o WHERE o.doc->>'projectId' = a.doc->>'projectId' AND o.doc ? 'revocation' AND NOT o.doc->'revocation' ? 'endedAt')`,
		dnsnames.Site, StatusDeleted)
	return err
}

// certFillRevocations adds to the views of a project's certificates how their revocations stand, and what beside their places a
// revocation would wait for. views[i] is of certs[i].
func (h *Handler) certFillRevocations(ctx context.Context, p *Project, certs []lbCertificate, views []lbCertView) error {
	rows, err := h.certOrders.Revocations(ctx, p.ID, true)
	if err != nil {
		return err
	}
	if len(rows) == 0 && !slices.ContainsFunc(certs, func(c lbCertificate) bool { return c.Issued != nil }) {
		return nil
	}
	others, err := h.certMayServe(ctx, p.ID)
	if err != nil {
		return err
	}
	now, err := h.certClock(ctx)
	if err != nil {
		return err
	}
	for i := range certs {
		c, v := &certs[i], &views[i]
		if c.Issued != nil {
			v.MayServe, v.Revoked = certOthers(v.Places, others), c.Revoked >= c.generation()
		}
		v.Revocation = certRevocationOf(c, rows, v.Places, others, now)
	}
	return nil
}

// certRevocationOf is what the page says of the revocations of c: of those that are open the newest, else the last one that was done,
// until the revoked certificate would have ended anyway.
func certRevocationOf(c *lbCertificate, rows []acme.Order, places, others []lbCertPlace, now time.Time) *certRevocationView {
	var last *acme.Order
	for i := range rows {
		o := &rows[i]
		if o.CertificateID != c.ID || o.NotAfter == nil || !now.Before(*o.NotAfter) || o.Revocation.Result == acme.Expired {
			continue
		}
		open := o.Revocation.EndedAt == nil
		if last == nil || open && last.Revocation.EndedAt != nil || open == (last.Revocation.EndedAt == nil) && o.BaseGeneration > last.BaseGeneration {
			last = o
		}
	}
	if last == nil {
		return nil
	}
	r := last.Revocation
	v := &certRevocationView{State: certRevokeDone, Generation: certGenerationOf(last), AskedAt: r.AskedAt, RevokeAt: r.At, RevokedAt: r.EndedAt}
	if r.EndedAt != nil {
		return v
	}
	v.State, v.Message, v.NextTryAt = certRevokeAsking, r.Message, r.NextTryAt
	if now.Before(r.At) {
		if v.WaitsFor = certWaitsFor(c, v.Generation, places, others); len(v.WaitsFor) > 0 {
			v.State = certRevokeWaiting
		}
	}
	return v
}
