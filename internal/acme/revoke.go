package acme

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"log/slog"
	"time"

	proto "github.com/mholt/acmez/v3/acme"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// revoke.go: the revocation of a certificate, and its receipt.
//
// The receipt is on the row of the order that made the certificate. That row has the certificate, which a revocation needs, and it
// outlives newer content, the certificate's own row and its project. A receipt is open until the authority said that the
// certificate is revoked, or until the certificate has ended: a try that fails, a stop of the portal and an answer that was lost
// leave it open, and the next try asks again. Who keeps the certificates decides when the first try comes.
//
// The request is signed with the account that got the certificate, so that account stays while one of its receipts is open.

// How a revocation ended.
const (
	Revoked = "REVOKED"
	Expired = "EXPIRED" // the certificate ended before the authority could be asked
)

// revokeLimit bounds one try: many may be due in one pass.
const revokeLimit = 20 * time.Second

// Revocation is the receipt of a revocation somebody asked for.
type Revocation struct {
	AskedAt time.Time `json:"askedAt"`
	At      time.Time `json:"at"` // the certificate is revoked then at the latest, whatever still serves it
	Tries   int       `json:"tries,omitempty"`
	// Message is why the last try did not do it, a fixed sentence, and NextTryAt when the next one comes.
	Message   string     `json:"message,omitempty"`
	NextTryAt *time.Time `json:"nextTryAt,omitempty"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	Result    string     `json:"result,omitempty"` // "" while the receipt is open
}

// openRevocation matches the rows whose receipt is open.
func openRevocation() pgdoc.M {
	return pgdoc.M{"revocation": pgdoc.M{"$exists": true}, "revocation.endedAt": pgdoc.M{"$exists": false}}
}

// Leaf is the certificate the order made, nil when it made none.
func (o *Order) Leaf() *x509.Certificate {
	b, _ := pem.Decode([]byte(o.Chain))
	if b == nil {
		return nil
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil
	}
	return leaf
}

// AskRevocation opens a receipt for every certificate that was got for certificateID up to generation and has not ended, to be
// revoked after wait at the latest. All of them, not the last one alone: a place may have kept one from before, and nobody knows
// which key is the one that leaked. A receipt that is open already keeps the earlier of the two moments. It answers the rows whose
// receipt is open now. It joins the caller's transaction, which has the certificate's lock (Locked).
func (e *Engine) AskRevocation(tc context.Context, certificateID, owner string, generation int64, wait time.Duration) (open []Order, err error) {
	now, err := e.clock(tc)
	if err != nil {
		return nil, err
	}
	var rows []Order
	if err := e.orders().Find(tc, pgdoc.M{"certificateId": certificateID, "projectId": owner, "result": Issued}, &rows, pgdoc.Sort(pgdoc.AscK("baseGeneration", pgdoc.KNum))); err != nil {
		return nil, err
	}
	for _, o := range rows {
		r := o.Revocation
		if o.BaseGeneration >= generation || o.NotAfter == nil || !now.Before(*o.NotAfter) || r != nil && r.EndedAt != nil {
			continue
		}
		at := now.Add(wait)
		switch {
		case r == nil:
			r = &Revocation{AskedAt: now, At: at}
		case at.Before(r.At):
			r.At, r.NextTryAt = at, nil
		}
		o.Revocation = r
		if _, err := e.orders().SetFieldsOne(tc, pgdoc.M{"_id": o.ID}, pgdoc.M{"revocation": r}, nil); err != nil {
			return nil, err
		}
		open = append(open, o)
	}
	return open, nil
}

// Revocations are the orders of an owner, or with "" of all, whose certificate somebody asked to have revoked; the open receipts
// alone, or the ended ones too.
func (e *Engine) Revocations(ctx context.Context, owner string, ended bool) (rows []Order, err error) {
	f := openRevocation()
	if ended {
		delete(f, "revocation.endedAt")
	}
	if owner != "" {
		f["projectId"] = owner
	}
	return rows, e.orders().Find(ctx, f, &rows)
}

// Revoke is one try of an open receipt. done runs in the transaction that ends it, with the certificate's lock, and not when
// another pass has ended it meanwhile.
func (e *Engine) Revoke(ctx context.Context, o *Order, done func(tc context.Context, o *Order) error) error {
	now, err := e.clock(ctx)
	if err != nil {
		return err
	}
	result, message := Expired, ""
	if o.NotAfter != nil && now.Before(*o.NotAfter) {
		if result, message = Revoked, e.revoke(ctx, o); message != "" {
			result = ""
		}
		if ctx.Err() != nil && result == "" {
			return ctx.Err() // the portal stops: that is no try
		}
	}
	dctx, cancel := detached(ctx) // the authority did it, and the process may stop now
	defer cancel()
	return e.Locked(dctx, o.CertificateID, func(tc context.Context) error {
		var row Order
		if found, err := e.orders().GetForUpdate(tc, o.ID, &row); err != nil || !found || row.Revocation == nil || row.Revocation.EndedAt != nil {
			return err
		}
		now, err := e.clock(tc)
		if err != nil {
			return err
		}
		r := row.Revocation
		r.Tries++
		if r.Message, r.NextTryAt, r.Result = message, nil, result; result == "" {
			next := now.Add(min(time.Minute<<min(r.Tries-1, 6), time.Hour)) // 1, 2, 4 minutes and so on, then every hour
			r.NextTryAt = &next
		} else {
			r.EndedAt = &now
		}
		if _, err := e.orders().SetFieldsOne(tc, pgdoc.M{"_id": row.ID}, pgdoc.M{"revocation": r}, nil); err != nil || result == "" {
			return err
		}
		return done(tc, &row)
	})
}

// revoke asks the authority, and answers why it is not done, "" when it is.
func (e *Engine) revoke(ctx context.Context, o *Order) string {
	auth, ok := e.authority(o.Authority)
	if !ok {
		return "This site gets no certificates from their authority any more, so it cannot ask it either"
	}
	leaf := o.Leaf()
	if leaf == nil {
		return "The portal does not have the certificate any more, which a revocation needs"
	}
	ctx, cancel := context.WithTimeout(ctx, revokeLimit)
	defer cancel()
	rt, done := auth.transport()
	defer done()
	client := auth.client(rt)
	acct, err := e.account(ctx, o.Owner, auth, client)
	if err == nil {
		// Its key may be known to somebody else, which is what the revocation is offered for. Some browsers act on this reason alone.
		err = client.RevokeCertificate(ctx, acct, leaf, nil, proto.ReasonKeyCompromise)
	}
	p := problem(err)
	if err == nil || p != nil && p.Type == proto.ProblemTypeAlreadyRevoked {
		return ""
	}
	slog.Warn("certificate revocation: tried again later", "order", o.ID, "certificate", o.CertificateID, "authority", o.Authority, "status", status(err))
	switch {
	case errors.Is(err, textcrypt.ErrBlobKey) || errors.Is(err, textcrypt.ErrBlob):
		return "The portal cannot open its key for the certificate authority: its encryption key is missing or was changed"
	case p == nil:
		return "The certificate authority could not be asked, or its answer did not come"
	case p.Type == proto.ProblemTypeRateLimited:
		return "The certificate authority takes no more requests for now"
	}
	return "The certificate authority refused the revocation"
}
