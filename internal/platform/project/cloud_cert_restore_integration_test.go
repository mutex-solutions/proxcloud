//go:build integration

package project

import (
	"context"
	"crypto/elliptic"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// What the hold after a restore lets go and when, and what is known of the places after it (cloud_cert_issue.go).

// held is certificate shop for example.org, in service on a pair of balancers and in an app, and what a test does with it.
type held struct {
	*certFixture
	a    *certAuthorityFake
	apps *fakeApps
	id   string
}

func newHeld(t *testing.T) *held {
	t.Helper()
	x := newCertFixture(t)
	k := &held{certFixture: x, a: x.authority()}
	k.a.token()
	k.apps = newFakeApps(x.h)
	made, err := x.h.certCreate(t.Context(), "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	k.id = made.ID
	k.a.pass()
	if err := x.save(x.balancer("abc", "203.0.113.10"), tlsListener(443, k.id)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	x.ensure("app/a", k.id, "example.org")
	k.deliver()
	if k.apps.run("app/a") != k.cert(k.id).version() || k.state("load-balancer") != lbPlaceCurrent || k.state("app") != lbPlaceCurrent {
		t.Fatalf("not in service: %+v", k.view(k.id))
	}
	return k
}

func (k *held) deliver() {
	k.h.certTried = nil // a balancer that was tried a moment ago is tried again
	k.h.DeliverCertificates(context.Background())
}

func (k *held) state(kind string) string {
	k.t.Helper()
	for _, p := range k.view(k.id).Places {
		if p.Kind == kind {
			return p.State
		}
	}
	k.t.Fatalf("no place of the kind %s", kind)
	return ""
}

// noToken takes the project's DNS token away.
func (k *held) noToken() { k.exec(`DELETE FROM "dnsCredential"`) }

// past makes the authority want every certificate replaced at once.
func (k *held) past() {
	at := time.Now().Add(-time.Hour)
	k.a.set(func() { k.a.window = func() (time.Time, time.Time) { return at, at.Add(time.Second) } })
}

// passes runs the loop n times, a few minutes apart, and delivers after each.
func (k *held) passes(n int) {
	k.t.Helper()
	for range n {
		k.a.pass()
		k.deliver()
		k.later(10 * time.Minute)
	}
}

// goes says whether the app is asked to take the certificate again.
func (k *held) goes() bool {
	before := k.apps.called("app/a")
	k.deliver()
	return k.apps.called("app/a") > before
}

// One that the authority wants replaced at once may be revoked: it goes nowhere until the new one is there, whatever holds that up.
// Only an authority that answers nobody ends the hold after one try. (The controls: the same with a window that is not past.)
func TestCertificateHoldUntilReplaced(t *testing.T) {
	ctx := context.Background()
	stays := func(t *testing.T, k *held, why string) {
		t.Helper()
		calls, writes := k.apps.called("app/a"), k.writes()
		k.passes(3)
		v := k.view(k.id)
		if k.apps.called("app/a") != calls || k.writes() != writes || k.state("load-balancer") != lbPlaceWaiting || v.Generation != k.cert(k.id).Generation {
			t.Errorf("%s: %d deliveries, %d writes, %+v", why, k.apps.called("app/a")-calls, k.writes()-writes, v.Places)
		}
		if v.Places[0].Reason != certPastMsg || !k.row("abc").CertsHeld || !strings.Contains(k.row("abc").StatusMessage, certPastMsg) {
			t.Errorf("%s: the page says %q, the balancer %q", why, v.Places[0].Reason, k.row("abc").StatusMessage)
		}
		if _, err := k.h.CertificateMaterial(ctx, "p1", "app/a"); statusOf(err) != http.StatusConflict {
			t.Errorf("%s: the content is handed out: %v", why, err)
		}
	}
	t.Run("a DNS token is missing", func(t *testing.T) {
		k := newHeld(t)
		k.noToken()
		k.past()
		k.away(2 * time.Hour)
		stays(t, k, "the order waits for a token")
		if v := k.view(k.id); v.Status != lbCertWaiting || len(v.Items) == 0 {
			t.Errorf("what is to be done: %+v", v)
		}
		k.a.token()
		k.h.certHurry(ctx, "p1")
		k.a.drain()
		if k.deliver(); k.cert(k.id).Generation != 2 || k.apps.run("app/a") != k.cert(k.id).version() {
			t.Errorf("after the token came: %+v", k.view(k.id))
		}
	})
	t.Run("renewed twice today", func(t *testing.T) {
		k := newHeld(t)
		k.past()
		k.passes(2)
		if c := k.cert(k.id); c.Generation != 2 {
			t.Fatalf("generation %d: the second renewal of a day is the last", c.Generation)
		}
		k.away(2 * time.Hour)
		stays(t, k, "no third renewal in a day")
		k.later(25 * time.Hour)
		k.a.pass()
		k.deliver()
		if c := k.cert(k.id); c.Generation != 3 || k.apps.run("app/a") != c.version() || !k.serves("301", c) || k.state("load-balancer") != lbPlaceCurrent {
			t.Errorf("the next day: generation %d, the app runs %+v, %+v", c.Generation, k.apps.run("app/a"), k.view(k.id).Places)
		}
	})
	t.Run("a proof that fails", func(t *testing.T) {
		k := newHeld(t)
		k.a.set(func() { k.a.revoked = true })
		k.past()
		k.away(2 * time.Hour)
		stays(t, k, "Cloudflare refuses the token")
	})
	t.Run("a name that cannot be proved was added", func(t *testing.T) {
		k := newHeld(t)
		if _, err := k.h.certManage(ctx, "p1", k.id, &lbCertACME{Names: []string{"example.org", "example.com"}}, 0); err != nil {
			t.Fatal(err)
		}
		k.past()
		k.away(2 * time.Hour)
		asked := k.a.windows
		stays(t, k, "an order for other names")
		if k.a.windows == asked {
			t.Error("the authority was not asked about the one that is in service")
		}
	})
	t.Run("such a name, and nothing is wrong with the one in service", func(t *testing.T) {
		k := newHeld(t)
		if _, err := k.h.certManage(ctx, "p1", k.id, &lbCertACME{Names: []string{"example.org", "example.com"}}, 0); err != nil {
			t.Fatal(err)
		}
		k.away(2 * time.Hour)
		k.h.RenewCertificates(ctx)
		if !k.goes() {
			t.Errorf("still held after the authority was asked: %+v", k.view(k.id))
		}
	})
	t.Run("due, a token is missing, and the authority does not want it gone", func(t *testing.T) {
		k := newHeld(t)
		k.noToken()
		start := time.Now().Add(-time.Hour)
		k.a.set(func() { k.a.window = func() (time.Time, time.Time) { return start, start.Add(48 * time.Hour) } })
		k.later(61 * 24 * time.Hour)
		k.away(2 * time.Hour)
		k.h.RenewCertificates(ctx)
		if k.goes() || k.view(k.id).Places[0].Reason != certDueMsg {
			t.Errorf("not renewed first: %+v", k.view(k.id).Places)
		}
		k.a.drain()
		k.h.RenewCertificates(ctx)
		if !k.goes() {
			t.Errorf("held after its one try: %+v", k.view(k.id))
		}
	})
	t.Run("what the authority said before, and now it is down", func(t *testing.T) {
		k := newHeld(t)
		k.past()
		k.noToken()
		k.a.pass() // the word is on the row
		if !k.cert(k.id).Window.past(time.Now()) {
			t.Fatal("no word of the authority")
		}
		k.a.set(func() { k.a.down = true })
		k.away(2 * time.Hour)
		k.passes(3) // the order waits for a token and never comes to the authority
		if k.goes() {
			t.Error("a wait for a token let it go")
		}
		k.a.set(func() { k.a.down = false })
		k.a.token()
		k.a.set(func() { k.a.down = true })
		k.h.certHurry(ctx, "p1")
		k.a.drain()
		k.h.RenewCertificates(ctx)
		if !k.goes() {
			t.Errorf("an authority that is down holds it for ever: %+v", k.view(k.id))
		}
	})
	t.Run("the authority says so after the restore, and is down for the order", func(t *testing.T) {
		k := newHeld(t)
		k.past()
		k.away(2 * time.Hour)
		k.h.RenewCertificates(ctx) // asked, and the order waits for its first try
		k.a.set(func() { k.a.down = true })
		k.a.drain()
		if v := k.view(k.id); v.Status != certRenewFailed || !strings.Contains(v.Reason, "could not be asked") {
			t.Fatalf("the try: %+v", v)
		}
		stays(t, k, "its word of now counts")
	})
	// Its authority is offered no more and another one is asked for the next one: that gets its one try first.
	moved := func(t *testing.T) *held {
		k := newHeld(t)
		k.noToken()
		k.past()
		k.a.pass() // the word is on the row
		k.exec(`UPDATE lb_certificates SET doc=jsonb_set(doc, '{issued,authority}', '"gone"')`)
		if c := k.cert(k.id); !c.Window.past(time.Now()) || c.Issued.Authority != "gone" || c.Generation != 1 {
			t.Fatalf("no word of the authority of before: %+v", c)
		}
		return k
	}
	t.Run("another authority is asked, and gives one", func(t *testing.T) {
		k := moved(t)
		k.a.token()
		k.away(2 * time.Hour)
		k.h.RenewCertificates(ctx)
		if k.goes() {
			t.Error("it went to its place before the first try for the next one")
		}
		k.a.drain()
		if k.deliver(); k.cert(k.id).Generation != 2 || k.apps.run("app/a") != k.cert(k.id).version() {
			t.Errorf("after the try: %+v", k.view(k.id))
		}
	})
	t.Run("another authority is asked, and gives none", func(t *testing.T) {
		k := moved(t)
		k.away(2 * time.Hour)
		k.a.pass()
		k.h.RenewCertificates(ctx)
		if !k.goes() {
			t.Errorf("held after the one try: %+v", k.view(k.id))
		}
	})
	t.Run("no authority is offered any more", func(t *testing.T) {
		k := moved(t)
		k.a.e.Authorities = nil
		k.away(2 * time.Hour)
		k.h.RenewCertificates(ctx)
		if !k.goes() {
			t.Errorf("held for a try that nobody can make: %+v", k.view(k.id))
		}
	})
}

// A listener may name a certificate that came before the first pass of the loop, which is within a minute of the start: nothing
// is brought anywhere until that pass, and the save is taken.
func TestCertificateBeforeTheFirstPass(t *testing.T) {
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	made, err := x.h.certCreate(t.Context(), "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	x.h.certOrderSoon(t.Context(), made.ID)
	a.drain()
	if x.cert(made.ID).Generation != 1 {
		t.Fatal("not issued")
	}
	if err := x.save(x.balancer("abc", "203.0.113.10"), tlsListener(443, made.ID)); err != nil {
		t.Fatalf("before the first pass: %v", err)
	}
	a.pass()
	x.h.certTried = nil
	x.h.DeliverCertificates(t.Context())
	if p := x.place(made.ID); p.State != lbPlaceCurrent || !x.serves("301", x.cert(made.ID)) {
		t.Errorf("after it: %+v", p)
	}
}

// An order from before the restore that the authority asked to wait goes on waiting; any other is tried at once.
func TestCertificateHoldKeepsTheAuthoritysWait(t *testing.T) {
	k := newHeld(t)
	for reason, tried := range map[string]bool{"authority_limit": false, "not_proved": true} {
		k.a.set(func() { k.a.down = true })
		if _, err := k.h.certRenewNow(t.Context(), "p1", k.id); err != nil {
			t.Fatal(err)
		}
		k.a.drain()
		k.a.set(func() { k.a.down = false })
		k.exec(`UPDATE "certificateOrder" SET doc=doc||jsonb_build_object('reason',$1::text,'nextTryAt',clock_timestamp()+interval '5 hours') WHERE NOT doc ? 'result'`, reason)
		k.exec(`UPDATE durable_job SET next_at=clock_timestamp()+interval '50 minutes' WHERE state='pending'`)
		k.exec(`UPDATE lb_certificates SET doc=jsonb_set(doc, '{notBefore}', to_jsonb(clock_timestamp()-interval '80 days')) || jsonb_build_object('updatedAt', clock_timestamp()-interval '80 days', 'notAfter', clock_timestamp()+interval '10 days')`)
		k.away(2 * time.Hour)
		before := k.cert(k.id).Generation
		k.h.RenewCertificates(t.Context())
		waits := k.count(`SELECT count(*) FROM "certificateOrder" o JOIN durable_job j ON j.key=o.id WHERE NOT o.doc ? 'result' AND o.doc ? 'nextTryAt' AND j.next_at>clock_timestamp()+interval '40 minutes'`)
		if (waits == 0) != tried {
			t.Errorf("%s: %d orders wait", reason, waits)
		}
		if k.a.drain(); (k.cert(k.id).Generation > before) != tried {
			t.Errorf("%s: generation %d, was %d", reason, k.cert(k.id).Generation, before)
		}
		k.exec(`UPDATE "certificateOrder" SET doc=doc||jsonb_build_object('result','CANCELLED','endedAt',clock_timestamp()) WHERE NOT doc ? 'result'`)
	}
}

// What the rows of a restored database say of the places is of before. No place reads CURRENT until every appliance was looked at
// again, and one that serves what the portal has gets no push for that.
func TestCertificatePlacesAfterARestore(t *testing.T) {
	ctx := context.Background()
	k := newHeld(t)
	tables := []string{"lb_certificates", "cloudResource", "certificatePlace", "certificateOrder", "certificateWatch"}
	old := k.cert(k.id)
	honest := func(when string) {
		t.Helper()
		c := k.cert(k.id)
		if k.state("load-balancer") == lbPlaceCurrent && (!k.serves("301", c) || !k.serves("302", c)) {
			t.Errorf("%s: the page says that both appliances serve generation %d", when, c.Generation)
		}
		if k.state("app") == lbPlaceCurrent && k.apps.run("app/a") != c.version() {
			t.Errorf("%s: the page says that the app runs generation %d", when, c.Generation)
		}
	}

	// The portal was only away: everything is looked at once more, and nothing is written.
	k.away(2 * time.Hour)
	k.h.RenewCertificates(ctx)
	if k.state("load-balancer") == lbPlaceCurrent || k.state("app") == lbPlaceCurrent {
		t.Errorf("nobody has looked yet: %+v", k.view(k.id).Places)
	}
	k.f.set("302", func(g *lbGuest) { g.agentDown = true })
	writes := k.writes()
	k.deliver()
	// What the customer can do about it is no upload: nobody has its files, and they would end its renewals.
	if p := k.view(k.id).Places[0]; p.State == lbPlaceCurrent || k.state("app") != lbPlaceCurrent || !strings.Contains(p.Reason, lbCertTrySave) || strings.Contains(p.Reason, "Replace") {
		t.Errorf("one appliance does not answer: %+v", k.view(k.id).Places)
	}
	k.f.set("302", func(g *lbGuest) { g.agentDown = false })
	k.deliver()
	if k.state("load-balancer") != lbPlaceCurrent || k.writes() != writes {
		t.Errorf("both were looked at: %+v, %d writes", k.view(k.id).Places, k.writes()-writes)
	}
	reads := k.f.reads
	if k.deliver(); k.f.reads != reads {
		t.Error("looked at once more, with each pass")
	}

	// An older copy: the places run a generation it knows nothing of.
	for _, table := range tables {
		k.exec(`CREATE TABLE "copy-` + table + `" AS TABLE "` + table + `"`)
	}
	if _, err := k.h.certRenewNow(ctx, "p1", k.id); err != nil {
		t.Fatal(err)
	}
	k.a.drain()
	k.deliver()
	next := k.cert(k.id)
	if next.Generation != 2 || !k.serves("301", next) || !k.serves("302", next) || k.apps.run("app/a") != next.version() {
		t.Fatal("generation 2 is not in service")
	}
	for _, table := range tables {
		k.exec(`DELETE FROM "` + table + `"`)
		k.exec(`INSERT INTO "` + table + `" SELECT * FROM "copy-` + table + `"`)
	}
	k.away(2 * time.Hour)
	if c := k.cert(k.id); c.Generation != 1 || c.File != old.File {
		t.Fatal("not restored")
	}
	honest("before the first pass")
	k.h.RenewCertificates(ctx)
	honest("after the authority was asked")
	if k.state("load-balancer") == lbPlaceCurrent {
		t.Error("nobody has looked yet")
	}
	k.f.set("302", func(g *lbGuest) { g.agentDown = true })
	k.deliver()
	honest("with one appliance that does not answer")
	k.f.set("302", func(g *lbGuest) { g.agentDown = false })
	k.deliver()
	honest("after the delivery")
	if k.state("load-balancer") != lbPlaceCurrent || k.state("app") != lbPlaceCurrent {
		t.Errorf("the places do not settle: %+v", k.view(k.id).Places)
	}
}

// An upload beside a certificate of the portal's on the same balancer is no matter of a restore.
func TestCertificateUploadIsNotHeld(t *testing.T) {
	k := newHeld(t)
	upload := k.upload("own", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "own.example.org"))
	cr, err := k.h.cloud.FindByServiceIDAndExternalID(t.Context(), "svc", "lb-abc")
	if err != nil {
		t.Fatal(err)
	}
	if err := k.save(cr, tlsListener(443, k.id, upload.ID)); err != nil {
		t.Fatal(err)
	}
	k.apply(lbStatusActive)
	k.past()
	k.noToken()
	k.away(2 * time.Hour)
	k.passes(2)
	if own, shop := k.view(upload.ID).Places[0], k.state("load-balancer"); own.State != lbPlaceCurrent || shop != lbPlaceWaiting {
		t.Errorf("the upload %+v, the other %s", own, shop)
	}
	if gens := k.row("abc").Appliances[0].CertGenerations; len(gens) != 3 || gens[upload.ID] != 1 || gens[certSinceKey] == 0 {
		t.Errorf("what is noted of an appliance: %v", gens)
	}
	// With the maintenance jobs off nobody asks the authority, and the page does not say that somebody does.
	k.a.e.Authorities = nil
	k.exec(`UPDATE lb_certificates SET doc=doc-'window'`)
	k.away(2 * time.Hour)
	if v := k.view(k.id); v.Places[0].Reason != certIdleMsg || strings.Contains(v.Places[0].Reason, "asks the authority") {
		t.Errorf("without an authority: %+v", v.Places)
	}
	// Taken off the listener, it frees the balancer.
	if _, err := k.db.C("certificatePlace").DeleteMany(t.Context(), pgdoc.M{}); err != nil {
		t.Fatal(err)
	}
	if err := k.save(cr, tlsListener(443, upload.ID)); err != nil {
		t.Fatal(err)
	}
	k.apply(lbStatusActive)
	if k.row("abc").CertsHeld {
		t.Error("the balancer is still held")
	}
}
