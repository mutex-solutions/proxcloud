//go:build integration

package project

import (
	"context"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// The revocation of certificates (cloud_cert_revoke.go) against Pebble, for a certificate in service on a pair of balancers and in an
// app (newHeld).

func (x *certFixture) revoke(id string, generation int, now bool) error {
	x.t.Helper()
	p, err := x.h.svc.GetProjectByID(context.Background(), "p1")
	if err != nil {
		x.t.Fatal(err)
	}
	return x.h.certRevoke(context.Background(), p, &user.User{Sub: "sub"}, id, generation, now)
}

func (x *certFixture) rowOf(id string) *cloud.CloudResource {
	x.t.Helper()
	row, err := x.h.cloud.FindByServiceIDAndExternalID(context.Background(), "svc", "lb-"+id)
	if err != nil || row == nil {
		x.t.Fatalf("row of %s: %v", id, err)
	}
	return row
}

// receipts are the revocations of a certificate by the generation they are for.
func (x *certFixture) receipts(id string) map[int]acme.Revocation {
	x.t.Helper()
	rows, err := x.h.certOrders.Revocations(context.Background(), "", true)
	if err != nil {
		x.t.Fatal(err)
	}
	out := map[int]acme.Revocation{}
	for _, o := range rows {
		if o.CertificateID == id {
			out[certGenerationOf(&o)] = *o.Revocation
		}
	}
	return out
}

func (x *certFixture) revoked(id string, generation int) bool {
	x.t.Helper()
	r := x.receipts(id)[generation]
	return r.Result == acme.Revoked
}

// audited waits until there are want events REVOKE with these fields.
func (x *certFixture) audited(want int, fields pgdoc.M) {
	x.t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		x.t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n := x.count(`SELECT count(*) FROM "auditEvent" WHERE doc->>'action'='REVOKE' AND doc->'resourceMetadata' @> $1::jsonb`, string(raw))
		if n == want {
			return
		}
		if time.Now().After(end) {
			x.t.Fatalf("%d audit events with %s, want %d", n, raw, want)
		}
	}
}

// waits are the names and states of what a revocation waits for, as the page has it.
func (x *certFixture) waits(id string) string {
	x.t.Helper()
	v := x.view(id).Revocation
	if v == nil {
		return "no revocation"
	}
	out := []string{v.State}
	for _, p := range v.WaitsFor {
		out = append(out, p.Name+" "+p.State)
	}
	return strings.Join(out, ", ")
}

// "Renew and revoke the old one": the new certificate first, then every place, seen with it and not told. What is waited for is on the
// page all the while. Asked twice, it orders and revokes nothing more.
func TestCertificateRevokedWhenNothingServesIt(t *testing.T) {
	k := newHeld(t)
	k.f.set("302", func(g *lbGuest) { g.upgrading = true })
	k.apps.set(func() { k.apps.why = "It is off" })
	old := k.cert(k.id)
	if err := k.revoke(k.id, 1, false); err != nil {
		t.Fatal(err)
	}
	if got := k.waits(k.id); got != "WAITING, The new certificate WAITING" || k.view(k.id).Status != lbCertIssuing {
		t.Fatalf("asked: %s, %+v", got, k.view(k.id))
	}
	k.a.pass()
	if c := k.cert(k.id); c.Generation != 2 || c.Fingerprint == old.Fingerprint || k.revoked(k.id, 1) {
		t.Fatalf("the new one: %+v", c)
	}
	k.deliver()
	if k.a.pass(); k.revoked(k.id, 1) || k.waits(k.id) != "WAITING, web-abc PARTIAL, app a BEHIND" {
		t.Fatalf("one appliance and the app are behind: %s", k.waits(k.id))
	}
	if err := k.revoke(k.id, 1, false); err != nil { // the request comes once more
		t.Fatal(err)
	}
	k.f.set("302", func(g *lbGuest) { g.upgrading = false })
	k.deliver()
	if k.a.pass(); k.revoked(k.id, 1) || k.waits(k.id) != "WAITING, app a BEHIND" {
		t.Fatalf("the app is behind: %s", k.waits(k.id))
	}
	k.apps.set(func() { k.apps.why = "" })
	k.deliver()
	k.a.pass()
	v := k.view(k.id)
	if !k.revoked(k.id, 1) || v.Revocation.State != certRevokeDone || v.Revocation.RevokedAt == nil || v.Revocation.Generation != 1 || v.Generation != 2 || v.Status != lbCertActive || v.Reason != "" {
		t.Fatalf("done: %+v, %+v", v, v.Revocation)
	}
	k.passes(2)
	if k.cert(k.id).Generation != 2 || len(k.receipts(k.id)) != 1 {
		t.Errorf("afterwards: generation %d, %d receipts", k.cert(k.id).Generation, len(k.receipts(k.id)))
	}
	if err := k.revoke(k.id, 1, true); statusOf(err) != http.StatusConflict {
		t.Errorf("one that is revoked already: %v", err)
	}
	// Who asked, twice, and that it was done, each with the fingerprint of the old one.
	k.audited(3, pgdoc.M{"fingerprint": old.Fingerprint, "name": "shop"})
}

// A listener that named the certificate until a moment ago may still serve it on an appliance that did not take the change, and so may
// an app that was given another one. Nothing names the certificate any more then, and its revocation waits all the same. (The control:
// the same with nothing held up.)
func TestCertificateRevokedWaitsForWhatIsNotSettled(t *testing.T) {
	for _, held := range []bool{true, false} {
		k := newHeld(t)
		other := k.upload("other", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "example.org"))
		k.f.set("302", func(g *lbGuest) { g.upgrading = held })
		k.apps.set(func() { k.apps.lost = held })
		if err := k.save(k.rowOf("abc"), tlsListener(443, other.ID)); err != nil {
			t.Fatal(err)
		}
		k.ensure("app/a", other.ID, "example.org")
		k.apply(lbStatusActive)
		k.deliver()
		if err := k.revoke(k.id, 1, false); err != nil {
			t.Fatal(err)
		}
		k.a.pass()
		k.a.pass()
		if !held {
			if !k.revoked(k.id, 1) || len(k.view(k.id).MayServe) != 0 {
				t.Fatalf("nothing is held up: %s", k.waits(k.id))
			}
			continue
		}
		v := k.view(k.id)
		if k.revoked(k.id, 1) || len(v.Places) != 0 || len(v.MayServe) != 2 || k.waits(k.id) != "WAITING, web-abc BEHIND, app a BEHIND" || !strings.Contains(v.MayServe[0].Reason, "Seen on 1 of 2 appliances") {
			t.Fatalf("one appliance has the old listener: %s, %+v", k.waits(k.id), v.MayServe)
		}
		// Also when the certificate itself is deleted meanwhile, which nothing uses: the receipt goes on and waits for the same.
		if _, err := k.h.lbCertRemove(context.Background(), "p1", k.id); err != nil {
			t.Fatal(err)
		}
		if k.a.pass(); k.revoked(k.id, 1) {
			t.Fatal("revoked with the certificate deleted, while an appliance serves it")
		}
		k.f.set("302", func(g *lbGuest) { g.upgrading = false })
		k.apps.set(func() { k.apps.lost = false })
		k.apply(lbStatusActive)
		k.deliver()
		if k.a.pass(); !k.revoked(k.id, 1) {
			t.Fatalf("settled: %+v", k.receipts(k.id))
		}
	}
}

// After a day it is revoked all the same: a place that is behind breaks. An authority that is down then is asked until it answers, and
// what it revoked goes into service nowhere, also when there is nothing in its place yet.
func TestCertificateRevokedAfterADay(t *testing.T) {
	k := newHeld(t)
	k.noToken() // the new one waits
	if err := k.revoke(k.id, 0, false); err != nil {
		t.Fatal(err)
	}
	k.later(23 * time.Hour)
	if k.a.pass(); k.revoked(k.id, 1) || k.waits(k.id) != "WAITING, The new certificate WAITING" {
		t.Fatalf("before the day is over: %s", k.waits(k.id))
	}
	k.a.set(func() { k.a.down = true })
	k.later(2 * time.Hour)
	k.a.pass()
	r := k.receipts(k.id)[1]
	if v := k.view(k.id).Revocation; v.State != certRevokeAsking || v.Message == "" || v.NextTryAt == nil || r.Tries != 1 || len(v.WaitsFor) != 0 {
		t.Fatalf("the authority is down: %+v", v)
	}
	if k.a.pass(); k.receipts(k.id)[1].Tries != 1 {
		t.Error("asked again at once")
	}
	k.a.set(func() { k.a.down = false })
	k.later(2 * time.Minute)
	k.a.pass()
	v := k.view(k.id)
	if !k.revoked(k.id, 1) || v.Revocation.State != certRevokeDone || v.Revocation.Generation != v.Generation || !strings.Contains(v.Reason, "token") {
		t.Fatalf("the authority is back: %+v, %+v", v, v.Revocation)
	}
	// It stays where it is and is brought nowhere, not even to a place that asks for it now.
	writes := k.writes()
	if _, err := k.h.CertificateMaterial(context.Background(), "p1", "app/a"); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("handed out: %v", err)
	}
	row := k.balancer("def", "203.0.113.11")
	if err := k.save(row, tlsListener(443, k.id)); err != nil {
		t.Fatal(err)
	}
	k.deliver()
	if k.writes() != writes || !k.serves("302", k.cert(k.id)) {
		t.Errorf("%d writes", k.writes()-writes)
	}
	k.a.token()
	k.h.certHurry(context.Background(), "p1")
	k.a.drain()
	k.deliver()
	if c := k.cert(k.id); c.Generation != 2 || !k.serves("301", c) || !k.serves("302", c) {
		t.Errorf("the new one: %+v", c)
	}
}

// "Revoke now" waits for nothing. Pressed on a revocation that waits, it ends that wait, and neither the new certificate nor another
// order is touched; the limit of renewals does not stand in its way.
func TestCertificateRevokedNow(t *testing.T) {
	k := newHeld(t)
	k.exec(`UPDATE lb_certificates SET doc=jsonb_set(doc, '{renewAsked}', jsonb_build_array(clock_timestamp()-interval '6 days', clock_timestamp()-interval '5 days', clock_timestamp()-interval '4 days'))`)
	if err := k.revoke(k.id, 1, true); err != nil {
		t.Fatal(err)
	}
	k.a.pass()
	if v := k.view(k.id); !k.revoked(k.id, 1) || v.Generation != 2 || v.Revocation.Generation != 1 {
		t.Fatalf("at once: %+v", v)
	}
	k.f.set("302", func(g *lbGuest) { g.upgrading = true })
	k.deliver()
	if err := k.revoke(k.id, 2, false); err != nil {
		t.Fatal(err)
	}
	k.a.pass()
	if k.waits(k.id); k.cert(k.id).Generation != 3 || k.revoked(k.id, 2) {
		t.Fatalf("the second one: %+v", k.view(k.id))
	}
	if err := k.revoke(k.id, k.view(k.id).Revocation.Generation, true); err != nil {
		t.Fatal(err)
	}
	k.a.pass()
	if c := k.cert(k.id); !k.revoked(k.id, 2) || c.Generation != 3 || c.RevokeUpTo != 2 || k.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`) != 0 {
		t.Fatalf("the wait ended: %+v, %+v", c, k.receipts(k.id))
	}
	// The two count beside the three from before: a renewal is possible when the last of those is a week old.
	next := time.Now().UTC().Add(3 * 24 * time.Hour)
	if _, err := k.h.certRenewNow(context.Background(), "p1", k.id); statusOf(err) != http.StatusTooManyRequests || !strings.Contains(err.Error(), next.Format("January 2006")) || !strings.Contains(err.Error(), "possible on "+next.Add(-time.Hour).Format("2 ")) && !strings.Contains(err.Error(), "possible on "+next.Format("2 ")) {
		t.Errorf("renewals of the week: %v", err)
	}
}

// What cannot be revoked is refused, and nothing is ordered for it.
func TestCertificateRevocationRefused(t *testing.T) {
	ctx := context.Background()
	k := newHeld(t)
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	upload := k.upload("old", lbcerttest.New(t, key, until, "old.example.org"))
	taken := k.upload("taken", lbcerttest.New(t, key, until, "www.example.org"))
	if _, err := k.h.certManage(ctx, "p1", taken.ID, &lbCertACME{}, 0); err != nil {
		t.Fatal(err)
	}
	fresh, err := k.h.certCreate(ctx, "p1", "sub", "fresh", &lbCertACME{Names: []string{"b.example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	refused := func(what, id string, generation, status int, want string) {
		t.Helper()
		for _, now := range []bool{false, true} {
			if err := k.revoke(id, generation, now); statusOf(err) != status || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v", what, err)
			}
		}
	}
	refused("an upload", upload.ID, 1, http.StatusConflict, "Ask its issuer ("+upload.Issuer+")")
	refused("an upload the portal is to renew", taken.ID, 0, http.StatusConflict, "Ask its issuer")
	refused("one that was not issued yet", fresh.ID, 0, http.StatusConflict, "not issued yet")
	refused("a generation that is not there", k.id, 2, http.StatusBadRequest, "no such generation")
	refused("one that is gone", "nope", 0, http.StatusNotFound, "not found")
	offered := k.a.e.Authorities
	k.a.e.Authorities = nil
	refused("an authority that is offered no more", k.id, 1, http.StatusConflict, "from this authority")
	k.a.e.Authorities = offered
	if n := k.count(`SELECT count(*) FROM "certificateOrder" WHERE doc ? 'revocation'`) + k.count(`SELECT count(*) FROM lb_certificates WHERE doc ? 'revokeUpTo' OR doc ? 'renewAsked'`); n != 0 {
		t.Errorf("%d rows were changed", n)
	}
	// Files of the customer's own take its place, and what the portal got before is revoked by its generation. The audit event says
	// what that was, not what is asked for by now.
	before := k.cert(k.id)
	k.replace(k.id, lbcerttest.New(t, key, until, "example.org"), 0)
	refused("the upload in its place", k.id, 0, http.StatusConflict, "Ask its issuer")
	if err := k.revoke(k.id, 1, false); err != nil {
		t.Fatal(err)
	}
	k.deliver()
	if k.a.pass(); !k.revoked(k.id, 1) || k.cert(k.id).Generation != 2 || k.cert(k.id).ACME != nil {
		t.Errorf("what was got before the upload: %+v, %s", k.receipts(k.id), k.waits(k.id))
	}
	k.audited(1, pgdoc.M{"fingerprint": before.Fingerprint, "names": []string{"example.org"}, "authority": "test"})
}

// The certificate in use is revoked, one of before is not yet, and nothing takes its place: the page says both, and the reason why the
// next one does not come does not hide the first.
func TestCertificateRevokedInUseWhileAnOlderOneIsOpen(t *testing.T) {
	ctx := context.Background()
	k := newHeld(t)
	if _, err := k.h.certRenewNow(ctx, "p1", k.id); err != nil {
		t.Fatal(err)
	}
	k.a.drain()
	k.deliver()
	k.noToken()
	k.exec(`UPDATE "certificateOrder" SET doc=doc-'chain' WHERE doc->>'baseGeneration'='0'`) // that one cannot be asked for
	if v := k.view(k.id); v.Revoked || v.Generation != 2 {
		t.Fatalf("before: %+v", v)
	}
	if err := k.revoke(k.id, 2, true); err != nil {
		t.Fatal(err)
	}
	k.a.pass()
	v := k.view(k.id)
	if !k.revoked(k.id, 2) || k.revoked(k.id, 1) || !v.Revoked || v.Revocation.State != certRevokeAsking || v.Revocation.Generation != 1 || v.Revocation.Message == "" || !strings.Contains(v.Reason, "token") {
		t.Fatalf("the one in use is revoked, and the one before is open: %+v, %+v", v, v.Revocation)
	}
	k.a.token()
	k.h.certHurry(ctx, "p1")
	k.a.drain()
	if v := k.view(k.id); v.Revoked || v.Generation != 3 || v.Revocation.Generation != 1 {
		t.Errorf("the new one is there: %+v, %+v", v, v.Revocation)
	}
}

// A request that was let in before its project was deleted, and comes to the lock when the deletion is past the certificates, is
// refused: the account that signs it goes with the project, since no receipt is open. (A receipt of before stays, and its account:
// TestCertificateRevokedAfterItsProjectIsGone.)
func TestCertificateRevocationTooLateForItsProject(t *testing.T) {
	ctx := context.Background()
	k := newHeld(t)
	let, err := k.h.svc.GetProjectByID(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	k.status(StatusDeleteInProgress)
	if err := k.h.teardownCertPlaces(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if err := k.h.certRevoke(ctx, let, &user.User{Sub: "sub"}, k.id, 1, true); !errors.Is(err, ErrProjectDeleting) || len(k.receipts(k.id)) != 0 || k.cert(k.id).RevokeUpTo != 0 {
		t.Errorf("%v, %+v", err, k.receipts(k.id))
	}
}

// A project that is deleted, with its certificate, its load balancers and its document, loses no revocation that was asked for: the
// account that signs it stays until the authority has done it, and goes then. (The control: an account nobody needs goes at once.)
func TestCertificateRevokedAfterItsProjectIsGone(t *testing.T) {
	ctx := context.Background()
	for _, asked := range []bool{true, false} {
		k := newHeld(t)
		if asked {
			if err := k.revoke(k.id, 1, false); err != nil {
				t.Fatal(err)
			}
		}
		k.a.set(func() { k.a.down = true })
		if _, err := k.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{}); err != nil {
			t.Fatal(err)
		}
		k.status(StatusDeleteInProgress)
		if err := k.h.TeardownProject(ctx, "p1"); err != nil {
			t.Fatal(err)
		}
		if _, err := k.db.C("project").DeleteByID(ctx, "p1"); err != nil {
			t.Fatal(err)
		}
		accounts := func() int { return k.count(`SELECT count(*) FROM "acmeAccount"`) }
		// What docs/certificates.md tells an operator to look at: no page shows this one any more.
		if open := k.count(`SELECT count(*) FROM "certificateOrder" WHERE doc ? 'revocation' AND NOT doc->'revocation' ? 'endedAt'`); (open == 1) != asked {
			t.Errorf("%d open revocations are listed", open)
		}
		k.a.pass()
		if !asked {
			if accounts() != 0 {
				t.Error("the account of a deleted project stays")
			}
			continue
		}
		if r := k.receipts(k.id)[1]; r.Tries != 1 || r.EndedAt != nil || accounts() != 1 || k.count(`SELECT count(*) FROM lb_certificates`) != 0 {
			t.Fatalf("deleted while the authority is down: %+v, %d accounts", r, accounts())
		}
		k.a.set(func() { k.a.down = false })
		k.later(2 * time.Minute)
		if k.a.pass(); !k.revoked(k.id, 1) || accounts() != 0 {
			t.Errorf("the authority is back: %+v, %d accounts", k.receipts(k.id), accounts())
		}
	}
}

// copyOf keeps every table as it is now, and answers what puts all of them back: a restore of that copy.
func (x *certFixture) copyOf() (restore func()) {
	x.t.Helper()
	ctx := context.Background()
	var raw string
	if err := x.db.Pool.QueryRow(ctx, `SELECT json_agg(tablename)::text FROM pg_tables WHERE schemaname='public'`).Scan(&raw); err != nil {
		x.t.Fatal(err)
	}
	var tables []string
	if err := json.Unmarshal([]byte(raw), &tables); err != nil {
		x.t.Fatal(err)
	}
	x.exec(`CREATE SCHEMA kept`)
	for _, table := range tables {
		x.exec(`CREATE TABLE kept."` + table + `" AS TABLE public."` + table + `"`)
	}
	return func() {
		x.t.Helper()
		x.exec(`TRUNCATE public."` + strings.Join(tables, `", public."`) + `"`)
		for _, table := range tables {
			x.exec(`INSERT INTO public."` + table + `" SELECT * FROM kept."` + table + `"`)
		}
	}
}

// A copy of the database from before a revocation is restored. It has the revoked certificate and, when it was taken before somebody
// asked, no word of that: no place gets it again, whether the copy knows of the receipt or the authority says it, and the next one is
// ordered by itself. With the receipt in the copy that holds also where the authority says nothing of it, and before the receipt is due.
func TestCertificateRevokedAndRestored(t *testing.T) {
	for _, c := range []struct{ asked, due bool }{{false, false}, {true, false}, {true, true}} {
		asked := c.asked
		k := newHeld(t)
		old := k.cert(k.id)
		var restore func()
		if !asked {
			restore = k.copyOf()
		}
		if err := k.revoke(k.id, 1, false); err != nil {
			t.Fatal(err)
		}
		if asked {
			restore = k.copyOf()
		}
		k.a.pass()
		k.deliver()
		k.a.pass()
		second := k.cert(k.id)
		if !k.revoked(k.id, 1) || second.Generation != 2 || !k.serves("302", second) {
			t.Fatalf("before the restore: %+v", k.view(k.id))
		}

		restore()
		k.away(2 * time.Hour)
		k.noToken() // the next one is held up, so that what is in between can be seen
		if c.due {
			k.later(25 * time.Hour)
		}
		if asked {
			// An authority that says nothing of a revocation: what the copy knows is all there is.
			k.a.set(func() {
				k.a.window = func() (time.Time, time.Time) {
					return time.Now().Add(60 * 24 * time.Hour), time.Now().Add(61 * 24 * time.Hour)
				}
			})
		}
		writes, ran := k.writes(), k.apps.run("app/a")
		check := func(when string) {
			t.Helper()
			if k.writes() != writes || k.serves("301", old) || k.serves("302", old) || !k.serves("302", second) || k.apps.run("app/a") != ran {
				t.Fatalf("%s: %d writes, the old one is served %v %v", when, k.writes()-writes, k.serves("301", old), k.serves("302", old))
			}
		}
		k.deliver()
		check("before the first pass")
		if err := k.save(k.rowOf("abc"), tlsListener(443, k.id), tlsListener(8443, k.id)); err != nil {
			t.Fatal(err)
		}
		k.passes(3)
		check("after some passes")
		if k.revoked(k.id, 1) != c.due || k.cert(k.id).Generation != 1 {
			t.Fatalf("the receipt: %+v", k.receipts(k.id))
		}
		k.a.token()
		k.h.certHurry(context.Background(), "p1")
		k.passes(2)
		if c := k.cert(k.id); c.Generation != 2 || c.File == second.File || !k.serves("301", c) || !k.serves("302", c) || k.apps.run("app/a") != c.version() {
			t.Errorf("renewed after the restore: %+v", k.view(k.id))
		}
	}
}
