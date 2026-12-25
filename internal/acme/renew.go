package acme

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	proto "github.com/mholt/acmez/v3/acme"

	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// renew.go: what who keeps the certificates asks the engine beside an order: when the authority wants one renewed, how the
// orders stand, and to hurry or to end them.

// windowLimit bounds one question to the authority about a renewal: many certificates are asked about in one pass.
const windowLimit = 20 * time.Second

// Window is when the authority asks for a renewal (RFC 9773), and when it wants to be asked again (zero: it did not say). One
// that is past means now: Let's Encrypt answers that for a certificate it revoked.
type Window struct{ Start, End, AskAgain time.Time }

// RenewalWindow asks the authority about the certificate a row made: the one that gave its certificate this generation. An error
// says nothing about the certificate: the authority did not answer, or it has no such windows.
func (e *Engine) RenewalWindow(ctx context.Context, certificateID, owner, authority string, generation int64) (w Window, err error) {
	auth, ok := e.authority(authority)
	if !ok {
		return w, errors.New("this certificate authority is not set up here")
	}
	var o Order
	if _, err := e.orders().FindOne(ctx, pgdoc.M{"certificateId": certificateID, "projectId": owner, "authority": authority,
		"baseGeneration": generation - 1, "result": Issued}, &o); err != nil {
		return w, err
	}
	b, _ := pem.Decode([]byte(o.Chain))
	if b == nil {
		return w, errors.New("no order made this certificate")
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return w, err
	}
	ctx, cancel := context.WithTimeout(ctx, windowLimit)
	defer cancel()
	rt, done := auth.transport()
	defer done()
	// The library's own call waits between three tries, and takes a window of a second, which is how a test authority says "now",
	// for no answer.
	dir, err := auth.client(rt).GetDirectory(ctx)
	if err != nil {
		return w, err
	}
	id, err := proto.ARIUniqueIdentifier(leaf)
	if err != nil || dir.RenewalInfo == "" {
		return w, errors.Join(err, proto.ErrUnsupported)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dir.RenewalInfo+"/"+id, nil)
	if err != nil {
		return w, err
	}
	resp, err := (&http.Client{Transport: rt}).Do(req)
	if err != nil {
		return w, err
	}
	defer resp.Body.Close()
	var info proto.RenewalInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&info); err != nil || resp.StatusCode != http.StatusOK {
		return w, fmt.Errorf("the authority answered %d about a renewal", resp.StatusCode)
	}
	w = Window{Start: info.SuggestedWindow.Start.UTC(), End: info.SuggestedWindow.End.UTC()}
	if !info.HasWindow() || w.End.Before(w.Start) {
		return Window{}, errors.New("the authority answered with a window that is none")
	}
	if wait := retryAfter(resp.Header); wait > 0 {
		w.AskAgain = time.Now().UTC().Add(wait)
	}
	return w, nil
}

// Renewed counts the certificates that were made for a certificate since then.
func (e *Engine) Renewed(ctx context.Context, certificateID string, since time.Time) (int, error) {
	n, err := e.orders().Count(ctx, pgdoc.M{"certificateId": certificateID, "result": Issued, "endedAt": pgdoc.M{"$gt": since}})
	return int(n), err
}

// Open are the open orders by certificate, of one owner or, with "", of all.
func (e *Engine) Open(ctx context.Context, owner string) (map[string]Order, error) {
	f := pgdoc.M{"result": pgdoc.M{"$exists": false}}
	if owner != "" {
		f["projectId"] = owner
	}
	var rows []Order
	if err := e.orders().Find(ctx, f, &rows); err != nil {
		return nil, err
	}
	out := make(map[string]Order, len(rows))
	for _, o := range rows {
		out[o.CertificateID] = o
	}
	return out, nil
}

// Written are the orders of an owner that name a TXT value which is not known to be gone.
func (e *Engine) Written(ctx context.Context, owner string) (rows []Order, err error) {
	return rows, e.orders().Find(ctx, pgdoc.M{"projectId": owner, "txt": pgdoc.M{"$exists": true}}, &rows)
}

// Left are the values of an ended order that the engine gave up removing: only the owner of the domain can.
func (o *Order) Left() (left []TXTValue) {
	if o.Result == "" {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(o.TXT), func(v TXTValue) bool { return v.Tries < cleanTries })
}

// Hurry makes the open orders that match look again now: what held them may be mended. One that the authority asked to wait goes
// on waiting, and so does one that is at work.
func (e *Engine) Hurry(ctx context.Context, match pgdoc.M) error {
	return e.DB.WithTx(ctx, func(tc context.Context) error {
		var rows []Order
		f := pgdoc.M{"result": pgdoc.M{"$exists": false}, "startedAt": pgdoc.M{"$exists": false}}
		for k, v := range match {
			f[k] = v
		}
		if err := e.orders().Find(tc, f, &rows); err != nil {
			return err
		}
		tx, err := e.DB.Tx(tc)
		if err != nil {
			return err
		}
		for _, o := range rows {
			if o.Reason == reasonLimit { // whatever match says of the reason
				continue
			}
			// The job first: a run that has it locks it first too.
			tag, err := tx.Exec(tc, `UPDATE durable_job SET next_at=clock_timestamp() WHERE kind=$1 AND key=$2 AND state='pending'`, durablejobs.CertificateIssue, o.ID)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				continue
			}
			if _, err := e.orders().SetFieldsOne(tc, pgdoc.M{"_id": o.ID}, nil, []string{"nextTryAt"}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Close ends every order of an owner that goes away. done: what they wrote into the DNS is gone, or was given up; after a day it
// holds nothing up any more.
func (e *Engine) Close(ctx context.Context, owner string) (done bool, err error) {
	open, err := e.Open(ctx, owner)
	if err != nil {
		return false, err
	}
	for id := range open {
		if err := e.Cancel(ctx, id); err != nil {
			return false, err
		}
	}
	rows, err := e.Written(ctx, owner)
	if err != nil {
		return false, err
	}
	now, err := e.clock(ctx)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(rows, func(o Order) bool {
		return len(o.Left()) < len(o.TXT) && (o.EndedAt == nil || now.Sub(*o.EndedAt) < 24*time.Hour)
	}), nil
}
