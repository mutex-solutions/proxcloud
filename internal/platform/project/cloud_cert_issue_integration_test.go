//go:build integration

package project

import (
	"context"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/letsencrypt/pebble/v2/ca"
	pebbledb "github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/acme/acmetest"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The renewal of certificates against Pebble, Let's Encrypt's test authority, which takes every proof here (that a proof is looked
// at is internal/acme's to test), and a fake of Cloudflare. Time goes by when a test moves what is stored back.

const certTestToken = "good0123456789good0123456789good01234567"

// certAuthorityFake is Pebble behind a handler, and Cloudflare with the one domain example.org.
type certAuthorityFake struct {
	x    *certFixture
	e    *acme.Engine
	mail *certMailFake

	mu      sync.Mutex
	down    bool // the authority answers nothing
	window  func() (start, end time.Time)
	windows int                  // questions about a renewal
	records map[string][2]string // of example.org
	wrote   int
	revoked bool   // Cloudflare refuses the token
	posted  func() // once, while Cloudflare writes a record
}

type certMailFake struct {
	mu   sync.Mutex
	sent []map[string]any
	to   []string
	fail error
	none bool   // no mail server
	then func() // after a mail went out
}

func (m *certMailFake) TrySendTemplate(_ context.Context, key string, to []string, vars map[string]any) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key != certAlarmTemplate {
		return false, fmt.Errorf("template %q", key)
	}
	if m.fail != nil || m.none {
		return false, m.fail
	}
	m.sent, m.to = append(m.sent, vars), append(m.to, to...)
	if m.then != nil {
		m.then()
	}
	return true, nil
}

func (m *certMailFake) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sent)
}

func (a *certAuthorityFake) set(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

func (a *certAuthorityFake) cloudflare(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	answer := func(result any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result, "result_info": map[string]any{"total_pages": 1}})
	}
	if a.revoked || r.Header.Get("Authorization") != "Bearer "+certTestToken {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"success":false,"errors":[{"code":9109}]}`)
		return
	}
	switch {
	case r.URL.Path == "/zones":
		answer([]map[string]string{{"id": "z1", "name": "example.org", "status": "active"}})
	case r.Method == http.MethodPost:
		var rec struct{ Name, Content string }
		_ = json.NewDecoder(r.Body).Decode(&rec)
		a.wrote++
		id := fmt.Sprintf("r%d", a.wrote)
		a.records[id] = [2]string{rec.Name, rec.Content}
		if posted := a.posted; posted != nil {
			a.posted = nil
			posted()
		}
		answer(map[string]string{"id": id})
	case r.Method == http.MethodDelete:
		delete(a.records, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
		answer(nil)
	default:
		recs := []map[string]string{}
		for id, rec := range a.records {
			if rec[0] == r.URL.Query().Get("name") {
				recs = append(recs, map[string]string{"id": id, "type": "TXT", "name": rec[0], "content": rec[1]})
			}
		}
		answer(recs)
	}
}

func (x *certFixture) authority() *certAuthorityFake {
	x.t.Helper()
	x.t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	x.t.Setenv("PEBBLE_VA_ALWAYS_VALID", "1")
	x.t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	x.t.Setenv("PEBBLE_AUTHZREUSE", "100") // with acmetest.EveryProof, without which a renewal needs no proof
	quiet := log.New(io.Discard, "", 0)
	db := pebbledb.NewMemoryStore()
	issuer := ca.New(quiet, db, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "test", ValidityPeriod: 90 * 24 * 3600}})
	front := wfe.New(quiet, db, va.New(quiet, 0, 0, true, "", db), issuer, nil, true, false, 0, 0)
	pebble := acmetest.EveryProof(front.Handler(), db)
	a := &certAuthorityFake{x: x, records: map[string][2]string{"theirs": {"_acme-challenge.example.org", `"somebody else's"`}}, mail: &certMailFake{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		down, window := a.down, a.window
		if strings.Contains(r.URL.Path, "/renewalInfo/") {
			a.windows++
		} else {
			window = nil
		}
		a.mu.Unlock()
		switch {
		case down:
			w.WriteHeader(http.StatusBadGateway)
		case window != nil:
			start, end := window()
			w.Header().Set("Retry-After", "21600")
			_ = json.NewEncoder(w).Encode(map[string]any{"suggestedWindow": map[string]any{"start": start, "end": end}})
		default:
			pebble.ServeHTTP(w, r)
		}
	}))
	x.t.Cleanup(srv.Close)
	cf := httptest.NewServer(http.HandlerFunc(a.cloudflare))
	x.t.Cleanup(cf.Close)

	ctx := context.Background()
	jobs := durablejobs.New(x.db)
	if err := jobs.Ensure(ctx); err != nil {
		x.t.Fatal(err)
	}
	trust := x509.NewCertPool()
	trust.AddCert(srv.Certificate())
	creds := dnsnames.NewCredentials(x.db.C("dnsCredential"), x.h.lbCertKeys)
	creds.Endpoint = cf.URL
	if err := creds.Store.Ensure(ctx); err != nil {
		x.t.Fatal(err)
	}
	a.e = &acme.Engine{DB: x.db, Jobs: jobs, Keys: x.h.lbCertKeys, TXT: CertificateDNS{Tokens: creds}, Lease: 30 * time.Second,
		Site:        func(context.Context) (acme.Site, error) { return acme.Site{}, nil },
		Authorities: []acme.Authority{{ID: "test", Name: "Test authority", Directory: srv.URL + wfe.DirectoryPath, Roots: trust}}}
	if err := a.e.Ensure(ctx); err != nil {
		x.t.Fatal(err)
	}
	a.wire(x.h)
	return a
}

// wire gives the engine to a replica of the API.
func (a *certAuthorityFake) wire(h *Handler) {
	creds := dnsnames.NewCredentials(a.x.db.C("dnsCredential"), h.lbCertKeys)
	creds.Endpoint = a.e.TXT.(CertificateDNS).Tokens.Endpoint
	h.SetDNSCredentials(creds)
	h.SetCertificateOrders(a.e)
	h.SetCertificateMail(a.mail)
	a.e.Publish, a.e.Door = h.PublishCertificate, h.CertificateDoor
}

// token stores the DNS token, checked for example.org.
func (a *certAuthorityFake) token() string {
	a.x.t.Helper()
	ctx, yes := context.Background(), func(context.Context) error { return nil }
	c, err := a.x.h.dnsCreds.Create(ctx, "p1", "sub", "main", "cloudflare", certTestToken, yes)
	if err != nil {
		a.x.t.Fatal(err)
	}
	if _, res, err := a.x.h.dnsCreds.Check(ctx, "p1", c.ID, "example.org"); err != nil || !res.OK {
		a.x.t.Fatalf("the token: %+v %v", res, err)
	}
	return c.ID
}

// drain works on the orders until none is due.
func (a *certAuthorityFake) drain() {
	a.x.t.Helper()
	for range 60 {
		did, err := a.e.RunOnce(context.Background())
		if err != nil {
			a.x.t.Fatal(err)
		}
		if !did {
			return
		}
	}
	a.x.t.Fatal("the orders do not come to rest")
}

// pass is a pass of the loop, and all orders after it.
func (a *certAuthorityFake) pass() {
	a.x.t.Helper()
	a.x.h.RenewCertificates(context.Background())
	a.drain()
}

func (x *certFixture) cert(id string) *lbCertificate {
	x.t.Helper()
	c := &lbCertificate{}
	if found, err := x.h.lbCerts.Get(context.Background(), id, c); err != nil || !found {
		x.t.Fatalf("certificate %s: %v %v", id, found, err)
	}
	return c
}

func (x *certFixture) view(id string) *lbCertView {
	x.t.Helper()
	p, err := x.h.svc.GetProjectByID(context.Background(), "p1")
	if err != nil {
		x.t.Fatal(err)
	}
	v, err := x.h.lbCertAnswer(context.Background(), p, id)
	if err != nil {
		x.t.Fatal(err)
	}
	return v
}

func (x *certFixture) exec(sql string, args ...any) {
	x.t.Helper()
	if _, err := x.db.Pool.Exec(context.Background(), sql, args...); err != nil {
		x.t.Fatal(err)
	}
}

func (x *certFixture) count(sql string, args ...any) (n int) {
	x.t.Helper()
	if err := x.db.Pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		x.t.Fatal(err)
	}
	return n
}

// owners makes these the owners of the project, each with the address <name>@example.org.
func (x *certFixture) owners(names ...string) {
	x.t.Helper()
	members := []any{}
	for _, name := range names {
		members = append(members, pgdoc.M{"sub": name, "role": RoleOwner})
		if err := x.db.C("users").Upsert(context.Background(), "u-"+name, pgdoc.M{"sub": name, "email": name + "@example.org"}); err != nil {
			x.t.Fatal(err)
		}
	}
	if _, err := x.db.C("project").SetByID(context.Background(), "p1", pgdoc.M{"memberships": members}, nil); err != nil {
		x.t.Fatal(err)
	}
}

// owner gives the project's owner a mail address.
func (x *certFixture) owner() {
	x.t.Helper()
	if _, err := x.db.C("users").InsertOne(context.Background(), pgdoc.M{"_id": "u1", "sub": "owner", "email": "owner@example.org"}); err != nil {
		x.t.Fatal(err)
	}
}

// issue gives a certificate content as the engine does.
func (x *certFixture) issue(id string, content lbcerttest.Cert) *lbCertificate {
	x.t.Helper()
	ctx := context.Background()
	if _, _, err := x.h.certWatchPass(ctx); err != nil { // the portal is up
		x.t.Fatal(err)
	}
	c := x.cert(id)
	o := &acme.Order{CertificateID: id, Owner: c.ProjectID, Names: c.ACME.Names, Authority: c.ACME.Authority, KeyType: c.ACME.KeyType, BaseGeneration: int64(c.generation())}
	if err := x.h.PublishCertificate(ctx, o, content.Chain, content.Key); err != nil {
		x.t.Fatal(err)
	}
	return x.cert(id)
}

// later lets d go by for the orders and the certificates; the portal was up all the while.
func (x *certFixture) later(d time.Duration) {
	x.t.Helper()
	ago := d.Microseconds()
	for table, fields := range map[string][]string{
		"certificateOrder": {"createdAt", "nextTryAt", "startedAt", "finalizingAt", "endedAt", "windowEnd", "since", "triedAt"},
		"lb_certificates":  {"createdAt", "updatedAt", "notBefore", "notAfter", "checkedAt"},
		"certificateAlarm": {"since", "raisedAt"},
		"certificateWatch": {"heldSince"},
	} {
		for _, f := range fields {
			x.exec(`UPDATE "`+table+`" SET doc=jsonb_set(doc, $1, to_jsonb((doc->>$2)::timestamptz - $3*interval '1 microsecond')) WHERE doc ? $2`, []string{f}, f, ago)
		}
	}
	x.exec(`UPDATE lb_certificates SET doc=jsonb_set(jsonb_set(jsonb_set(jsonb_set(doc, '{window,start}', to_jsonb((doc#>>'{window,start}')::timestamptz - $1*interval '1 microsecond')),
	 '{window,end}', to_jsonb((doc#>>'{window,end}')::timestamptz - $1*interval '1 microsecond')), '{window,pick}', to_jsonb((doc#>>'{window,pick}')::timestamptz - $1*interval '1 microsecond')),
	 '{window,askAgain}', to_jsonb((doc#>>'{window,askAgain}')::timestamptz - $1*interval '1 microsecond')) WHERE doc->'window' ? 'pick'`, ago)
	x.exec(`UPDATE lb_certificates SET doc=jsonb_set(doc, '{window,answeredAt}', to_jsonb((doc#>>'{window,answeredAt}')::timestamptz - $1*interval '1 microsecond')) WHERE doc->'window' ? 'answeredAt'`, ago)
	for _, f := range []string{"askedAt", "at", "nextTryAt", "endedAt"} {
		x.exec(`UPDATE "certificateOrder" SET doc=jsonb_set(doc, ARRAY['revocation',$1], to_jsonb((doc->'revocation'->>$1)::timestamptz - $2*interval '1 microsecond')) WHERE doc->'revocation' ? $1`, f, ago)
	}
	x.exec(`UPDATE "certificateAlarm" SET doc=doc-'mails' || jsonb_build_object('mails', (SELECT jsonb_agg(m || jsonb_build_object('at', (m->>'at')::timestamptz - $1*interval '1 microsecond')) FROM jsonb_array_elements(doc->'mails') m)) WHERE doc ? 'mails'`, ago)
	x.exec(`UPDATE durable_job SET next_at=next_at-$1*interval '1 microsecond' WHERE state='pending'`, ago)
	// What the places were seen with names heldSince.
	if x.count(`SELECT count(*) FROM pg_tables WHERE tablename='certificatePlace'`) > 0 {
		x.exec(`UPDATE "certificatePlace" SET doc=jsonb_set(doc, '{since}', to_jsonb((doc->>'since')::bigint-$1)) WHERE (doc->>'since')::bigint>0`, ago)
	}
	rows, err := x.h.cloud.FindByType(context.Background(), cloud.TypeLoadBalancer)
	if err != nil {
		x.t.Fatal(err)
	}
	for i := range rows {
		lb, err := lbOfRow(&rows[i])
		if err != nil {
			x.t.Fatal(err)
		}
		for _, a := range lb.Appliances {
			if a.CertGenerations[certSinceKey] > 0 {
				a.CertGenerations[certSinceKey] -= int(ago)
			}
		}
		at := rows[i].UpdatedAt
		if err := setLBRow(&rows[i], lb); err != nil {
			x.t.Fatal(err)
		}
		rows[i].UpdatedAt = at
		if _, err := x.h.cloud.Update(context.Background(), &rows[i]); err != nil {
			x.t.Fatal(err)
		}
	}
}

// away is a database whose last pass was so long ago.
func (x *certFixture) away(d time.Duration) {
	x.exec(`UPDATE "certificateWatch" SET doc=jsonb_set(doc, '{seenAt}', to_jsonb(clock_timestamp()-$1*interval '1 microsecond'))`, d.Microseconds())
}

func TestCertificateDNSProviderMessages(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	x.authority()
	before := dnsnames.Providers
	t.Cleanup(func() { dnsnames.Providers = before })
	dnsnames.Providers = append(slices.Clone(before), dnsnames.Provider{ID: "example", Name: "Example DNS", Levels: []string{"certificates"}})
	way := func() dnsnames.Item {
		item, err := x.h.certDoor(ctx, "p1", "example.org", false, dnsnames.Door{})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	if msg := way().Message; !strings.Contains(msg, "Cloudflare") || !strings.Contains(msg, "Example DNS") {
		t.Errorf("missing providers: %s", msg)
	}
	_, err := x.h.dnsCreds.Store.InsertOne(ctx, &dnsnames.Credential{ID: "example", Name: "main", ProjectID: "p1", Provider: "example",
		Problem: "refused", Zones: []dnsnames.Zone{{Name: "example.org"}}})
	if err != nil {
		t.Fatal(err)
	}
	if title := way().Title; !strings.Contains(title, "Example DNS refused DNS token main") {
		t.Errorf("wrong provider: %s", title)
	}
	item, err := x.h.certDoor(ctx, "p1", "example.org", false, dnsnames.Door{Target: "proof.example.net"})
	if err != nil || !strings.HasPrefix(item.Message, "Add the CNAME") || len(item.Values) == 0 {
		t.Errorf("a token was offered before the CNAME: %+v, %v", item, err)
	}
}

func TestCertificateDNSProofByName(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	x.authority()
	_, err := x.h.dnsCreds.Store.InsertOne(ctx, &dnsnames.Credential{ID: "token", Name: "main", ProjectID: "p1", Provider: "cloudflare",
		Zones: []dnsnames.Zone{
			{Name: "example.org", Editable: true, ProvedFor: "_acme-challenge.first.example.org"},
			{Name: "example.net", Editable: true}, // older check without a name
		}})
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"*.first.example.org", "second.example.org", "old.example.net"}
	items, err := x.h.certDoors(ctx, "p1", names, true)
	if err != nil || len(items) != 3 || items[0].State != dnsnames.Ready {
		t.Fatalf("exact proof: %+v, %v", items, err)
	}
	for _, item := range items[1:] {
		if item.State != dnsnames.Waiting || item.Required || !strings.Contains(item.Title, item.ID) || strings.Contains(item.Message, "Prove writing") {
			t.Errorf("unverified name: %+v", item)
		}
	}
	if blocked, err := x.h.certInTheWay(ctx, "p1", names); err != nil || len(blocked) != 0 {
		t.Errorf("an unverified name blocked the order: %+v, %v", blocked, err)
	}
}

// A certificate from the form to its renewal on a site whose scheduler is off: a listener names it before it exists, a missing
// token is a thing to do and no failure, and the token alone sets it going. Every record of the portal goes, no other does. The
// renewal starts in the authority's window, has another key and arrives without a change of a listener.
func TestCertificateIssuedAndRenewed(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"*.example.org", "Example.org."}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.h.certCreate(ctx, "p1", "sub", "other", &lbCertACME{Names: []string{"example.org", "*.example.org"}}); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "shop") {
		t.Errorf("a second one for the same names: %v", err)
	}
	if _, err := x.h.certCreate(ctx, "p1", "sub", "other", &lbCertACME{Names: []string{"example.org", "*.example.org"}, KeyType: acme.KeyRSA}); statusOf(err) != http.StatusConflict {
		t.Errorf("another key, and the authority counts by the names: %v", err)
	}
	x.h.certOrderSoon(ctx, made.ID)
	row := x.balancer("abc", "203.0.113.10")
	if err := x.save(row, tlsListener(443, made.ID)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	a.pass()
	v := x.view(made.ID)
	if v.Status != lbCertWaiting || v.Generation != 0 || len(v.Items) != 1 || v.Items[0].Kind != "dns-credential" || !v.Items[0].Required || v.Items[0].ID != "_acme-challenge.example.org" ||
		!strings.Contains(v.Reason, "No DNS token") || v.Source != "acme" || !slices.Equal(v.Names, []string{"*.example.org", "example.org"}) || a.wrote != 0 {
		t.Fatalf("without a token: %+v", v)
	}
	token := a.token()
	a.wrote = 0
	x.h.certHurry(ctx, "p1") // as the route of the tokens does
	a.drain()
	c := x.cert(made.ID)
	if v = x.view(made.ID); v.Status != lbCertActive || v.Generation != 1 || v.RenewAt == nil || len(v.Items) != 0 || v.Reason != "" || a.wrote != 2 ||
		!slices.Equal(slices.Collect(maps.Keys(a.records)), []string{"theirs"}) {
		t.Fatalf("issued: %+v, %d records written, left %v", v, a.wrote, a.records)
	}
	x.h.DeliverCertificates(ctx)
	if p := x.place(made.ID); p.State != lbPlaceCurrent || !x.serves("301", c) || !x.serves("302", c) {
		t.Fatalf("the listener that waited: %+v", p)
	}
	if err := x.h.certTokenInUse("p1")(ctx, token); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "shop") {
		t.Errorf("the token of a certificate can go: %v", err)
	}
	// One of a function's custom domain is under no Certificates page, so it is not named and not to be deleted there.
	owned := func(set pgdoc.M, unset []string) {
		t.Helper()
		if _, err := x.h.lbCerts.SetByID(ctx, made.ID, set, unset); err != nil {
			t.Fatal(err)
		}
	}
	owned(pgdoc.M{"madeFor": functionDomainCertOwner + "b"}, nil)
	if err := x.h.certTokenInUse("p1")(ctx, token); statusOf(err) != http.StatusConflict || strings.Contains(err.Error(), "shop") || strings.Contains(err.Error(), "delete the certificate") ||
		!strings.Contains(err.Error(), "custom domain") || !strings.Contains(err.Error(), "remove the domain from the function") {
		t.Errorf("the token of a function's custom domain: %v", err)
	}
	owned(nil, []string{"madeFor"})

	// The authority is asked when it wants the renewal, once in six hours, and nothing is renewed before.
	a.windows = 0 // the library asks once itself when it gets a certificate
	soon := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
	a.set(func() { a.window = func() (time.Time, time.Time) { return soon, soon.Add(48 * time.Hour) } })
	a.pass()
	a.pass()
	c = x.cert(made.ID)
	if a.windows != 1 || c.Window == nil || c.Window.Pick.Before(soon) || c.Window.Pick.After(soon.Add(48*time.Hour)) || c.Generation != 1 {
		t.Fatalf("%d questions, window %+v, generation %d", a.windows, c.Window, c.Generation)
	}
	pick := c.Window.Pick
	x.later(7 * time.Hour)
	soon = soon.Add(-7 * time.Hour)
	a.pass()
	if c = x.cert(made.ID); a.windows != 2 || c.Window.Pick.Sub(pick.Add(-7*time.Hour)).Abs() > time.Millisecond {
		t.Errorf("the same window gave another moment: %v, was %v; %d questions", c.Window.Pick, pick, a.windows)
	}
	// In the window. Before the sixth of a lifetime has gone by an open window alone renews nothing: no loop.
	x.later(65 * time.Hour)
	soon = soon.Add(-65 * time.Hour)
	x.exec(`UPDATE lb_certificates SET doc=jsonb_set(doc, '{window,pick}', to_jsonb(clock_timestamp()-interval '1 minute'))`)
	if a.pass(); x.cert(made.ID).Generation != 1 {
		t.Fatal("renewed again within a sixth of the lifetime")
	}
	x.exec(`UPDATE lb_certificates SET doc=jsonb_set(doc, '{updatedAt}', to_jsonb(clock_timestamp()-interval '20 days'))`)
	reloads := x.reloads()
	a.pass()
	next := x.cert(made.ID)
	var o acme.Order
	if _, err := a.e.DB.C("certificateOrder").FindOne(ctx, pgdoc.M{"certificateId": made.ID, "baseGeneration": 1}, &o); err != nil || !o.Exempt || o.Replaces == "" {
		t.Errorf("the renewal's order: %+v %v", o, err)
	}
	if next.Generation != 2 || next.File == c.File || next.Window != nil {
		t.Fatalf("the renewal: %+v", next)
	}
	x.h.certTried = nil // the balancer was tried a moment ago
	x.h.DeliverCertificates(ctx)
	if p := x.place(made.ID); p.State != lbPlaceCurrent || !x.serves("302", next) || x.reloads() != reloads+2 {
		t.Errorf("the renewed one: %+v, %d reloads", p, x.reloads()-reloads)
	}
}

// The portal takes over an upload that two listeners name: neither is edited, a failure changes nothing, a name that would be
// lost needs a yes, and the way back to an upload is open.
func TestCertificateUploadBecomesManaged(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	own0 := lbcerttest.New(t, key, until, "www.example.org", "*.example.org", "192.0.2.1")
	cert := x.upload("web", own0)
	row := x.balancer("abc", "203.0.113.10")
	second := x.balancer("def", "203.0.113.11")
	for _, lb := range []*cloud.CloudResource{row, second} {
		if err := x.save(lb, tlsListener(443, cert.ID)); err != nil {
			t.Fatal(err)
		}
	}
	listeners := func() string {
		raw, _ := json.Marshal([]any{x.row("abc").Listeners, x.row("def").Listeners})
		return string(raw)
	}
	before := listeners()

	var he *httpx.HTTPError
	if _, err := x.h.certManage(ctx, "p1", cert.ID, &lbCertACME{}, 0); !errors.As(err, &he) || he.Status != http.StatusConflict || fmt.Sprint(he.Details) != "map[generation:1 lostNames:[192.0.2.1]]" {
		t.Fatalf("an address the authority takes none of: %v %+v", err, he)
	}
	if _, err := x.h.certManage(ctx, "p1", cert.ID, &lbCertACME{Names: []string{"www.example.org"}}, 0); statusOf(err) != http.StatusConflict {
		t.Errorf("a lost wildcard: %v", err)
	}
	if v := x.view(cert.ID); v.ACME != nil || v.Status != lbCertActive || v.Source != "upload" {
		t.Errorf("after a refusal: %+v", v)
	}
	// No token: the try cannot begin. A token that Cloudflare refuses: it fails, and says which.
	got, err := x.h.certManage(ctx, "p1", cert.ID, &lbCertACME{}, 1)
	if err != nil || !slices.Equal(got.ACME.Names, []string{"*.example.org"}) {
		t.Fatalf("names filled in: %+v %v", got.ACME, err)
	}
	a.token()
	a.set(func() { a.revoked = true })
	a.pass()
	if v := x.view(cert.ID); v.Generation != 1 || v.File != cert.File || v.Status == lbCertActive || len(v.Items) != 1 || !strings.Contains(v.Items[0].Title, "refused DNS token main") || v.Source != "upload" {
		t.Fatalf("a try that failed: %+v", v)
	}
	if listeners() != before {
		t.Error("a listener was edited")
	}
	// The customer thinks better of it, with the files that are in service already, and then asks once more.
	if _, changed, _, err := x.h.lbCertNewContent(ctx, "p1", cert.ID, own0.Chain, own0.Key, 0); err != nil || !changed {
		t.Fatalf("the way back: %v %v", changed, err)
	}
	a.pass()
	if v := x.view(cert.ID); v.ACME != nil || v.Status != lbCertActive || v.File != cert.File || x.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`) != 0 {
		t.Errorf("after the way back: %+v", v)
	}
	if _, err := x.h.certManage(ctx, "p1", cert.ID, &lbCertACME{}, 2); err != nil {
		t.Fatal(err)
	}
	a.pass()
	// The token works again. What the last failure had put off for an hour goes on at once.
	a.set(func() { a.revoked = false })
	if _, _, err := x.h.dnsCreds.Check(ctx, "p1", x.credential().ID, ""); err != nil {
		t.Fatal(err)
	}
	x.h.certHurry(ctx, "p1")
	a.drain()
	next := x.cert(cert.ID)
	if v := x.view(cert.ID); next.Generation != 3 || v.Source != "acme" || v.Status != lbCertActive || !slices.Equal(v.DNSNames, []string{"*.example.org"}) || v.RenewAt == nil {
		t.Fatalf("taken over: %+v", v)
	}
	if listeners() != before {
		t.Error("a listener was edited")
	}

	// Other names under the same id, and back before they came: the order for them is worth nothing.
	if _, err := x.h.certManage(ctx, "p1", cert.ID, &lbCertACME{Names: []string{"*.example.org", "example.org"}}, 0); err != nil {
		t.Fatal(err)
	}
	x.h.certOrderSoon(ctx, cert.ID)
	if v := x.view(cert.ID); v.Status != lbCertIssuing || v.Generation != 3 {
		t.Errorf("other names: %+v", v)
	}
	if _, err := x.h.certManage(ctx, "p1", cert.ID, &lbCertACME{Names: []string{"*.example.org"}}, 0); err != nil {
		t.Fatal(err)
	}
	if a.pass(); x.cert(cert.ID).Generation != 3 || x.view(cert.ID).Status != lbCertActive {
		t.Errorf("back to the names it has: %+v", x.view(cert.ID))
	}
	if n := x.count(`SELECT count(*) FROM "certificateOrder" WHERE (doc->>'baseGeneration')::int=3 AND doc ? 'finalizingAt'`); n != 0 {
		t.Errorf("%d certificates were made for names nobody wants any more", n)
	}

	// Files of the customer's end it.
	own := lbcerttest.New(t, key, until, "*.example.org")
	if _, _, _, err := x.h.lbCertNewContent(ctx, "p1", cert.ID, own.Chain, own.Key, 0); err != nil {
		t.Fatal(err)
	}
	a.pass()
	if v := x.view(cert.ID); v.Generation != 4 || v.Source != "upload" || v.ACME != nil || v.RenewAt != nil || x.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`) != 0 {
		t.Errorf("an upload again: %+v", v)
	}
}

func (x *certFixture) credential() (c dnsnames.Credential) {
	x.t.Helper()
	if found, err := x.db.C("dnsCredential").FindOne(context.Background(), pgdoc.M{"projectId": "p1"}, &c); err != nil || !found {
		x.t.Fatalf("no token: %v", err)
	}
	return c
}

// A database whose last pass is more than an hour old is a restored one, or the portal was away. Nothing the portal got goes
// anywhere before the authority was asked: neither with the loop nor with a listener that is saved. One that is due is renewed
// first. An authority that is down costs one try, and what has ended is never written.
func TestCertificateHoldAfterARestore(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	apps := newFakeApps(x.h)
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	a.pass()
	row := x.balancer("abc", "203.0.113.10")
	if err := x.save(row, tlsListener(443, made.ID)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	x.ensure("app/a", made.ID, "example.org")
	x.h.DeliverCertificates(ctx)
	old := x.cert(made.ID)
	if apps.run("app/a") != old.version() || x.view(made.ID).Places[0].State != lbPlaceCurrent {
		t.Fatal("not in service")
	}
	// The places run something newer than this database knows of.
	newer := CertificateVersion{CertificateID: made.ID, Generation: 9, File: "newer"}
	restored := func(ago time.Duration) {
		apps.set(func() { apps.runs["app/a"] = newer })
		if _, err := x.h.certPlaces().SetFields(ctx, pgdoc.M{"owner": "app/a"}, nil, []string{"applied"}); err != nil {
			t.Fatal(err)
		}
		x.away(ago)
	}
	quiet := func(what string) {
		t.Helper()
		calls, writes := apps.called("app/a"), x.writes()
		x.h.certTried = nil
		x.h.DeliverCertificates(ctx)
		if err := x.save(row, tlsListener(443, made.ID), tlsListener(8443, made.ID)); err != nil {
			t.Fatal(err)
		}
		x.apply(lbStatusActive)
		if apps.called("app/a") != calls || apps.run("app/a") != newer || x.writes() != writes {
			t.Errorf("%s: %d deliveries, %d writes to an appliance", what, apps.called("app/a")-calls, x.writes()-writes)
		}
		if lb := x.row("abc"); !lb.CertsHeld || lb.StatusMessage == "" {
			t.Errorf("%s: the balancer does not say why: %+v", what, lb.StatusMessage)
		}
		if _, err := x.h.CertificateMaterial(ctx, "p1", "app/a"); statusOf(err) != http.StatusConflict {
			t.Errorf("%s: the content is handed out: %v", what, err)
		}
	}

	// Half an hour is a restart. (The control: the same steps then bring the older content.)
	restored(30 * time.Minute)
	x.h.DeliverCertificates(ctx)
	if apps.run("app/a") != old.version() {
		t.Fatal("the control: without the hold nothing would have been delivered either")
	}

	restored(2 * time.Hour)
	quiet("before the first pass")
	if p := x.view(made.ID); p.Reason != certHeldMsg || p.Places[0].State != lbPlaceWaiting {
		t.Errorf("what the page says: %+v", p)
	}
	// The first pass asks about it. It is not due, so it is free, and what waited goes on.
	asked := a.windows
	a.pass()
	if a.windows != asked+1 {
		t.Errorf("%d questions to the authority", a.windows-asked)
	}
	x.h.certTried = nil
	x.h.DeliverCertificates(ctx)
	if lb := x.row("abc"); apps.run("app/a") != old.version() || lb.CertsHeld || len(lb.Listeners) != 2 || x.view(made.ID).Places[0].State != lbPlaceCurrent {
		t.Errorf("after the pass: the app runs %+v, the balancer %+v %s", apps.run("app/a"), lb.CertsHeld, lb.StatusMessage)
	}

	// Revoked: the authority's window is past. It is renewed first, and the older one goes nowhere in between.
	past := time.Now().Add(-time.Hour)
	a.set(func() { a.window = func() (time.Time, time.Time) { return past, past.Add(time.Second) } })
	restored(2 * time.Hour)
	x.h.RenewCertificates(ctx)
	quiet("while the renewal runs")
	a.drain()
	x.h.certTried = nil
	x.h.DeliverCertificates(ctx)
	next := x.cert(made.ID)
	if next.Generation != 2 || apps.run("app/a") != next.version() || !x.serves("301", next) {
		t.Fatalf("renewed first: generation %d, the app runs %+v", next.Generation, apps.run("app/a"))
	}

	// The authority is down and the certificate is due: one try, and then on with what there is.
	x.owner()
	x.later(85 * 24 * time.Hour)
	a.set(func() { a.down = true })
	restored(2 * time.Hour)
	x.h.RenewCertificates(ctx)
	quiet("before the one try has ended")
	if n := a.mail.count(); n != 0 {
		t.Errorf("%d mails about a certificate that is only old in this database", n)
	}
	a.drain()
	x.h.RenewCertificates(ctx)
	x.h.certTried = nil
	x.h.DeliverCertificates(ctx)
	if v := x.view(made.ID); apps.run("app/a").Generation != 2 || v.Status != certRenewFailed || v.NextTryAt == nil || !strings.Contains(v.Reason, "could not be asked") {
		t.Fatalf("an authority that is down holds it up: %+v", v)
	}

	if n := a.mail.count(); n != 1 {
		t.Errorf("%d mails once the renewal failed", n)
	}

	// A copy in which that order waits for its next try, which may be a day away, does not wait for it.
	a.set(func() { a.down = false })
	restored(2 * time.Hour)
	if a.pass(); x.cert(made.ID).Generation != 3 {
		t.Fatalf("the order of before the restore: %+v", x.view(made.ID))
	}

	// Its end is past: never, whatever else is asked for.
	a.set(func() { a.down = true })
	x.later(95 * 24 * time.Hour)
	apps.set(func() { apps.runs["app/a"] = newer })
	if _, err := x.h.certPlaces().SetFields(ctx, pgdoc.M{"owner": "app/a"}, nil, []string{"applied"}); err != nil {
		t.Fatal(err)
	}
	x.h.RenewCertificates(ctx)
	quiet("ended")
	if msg := x.row("abc").StatusMessage; !strings.Contains(msg, "ended on") {
		t.Errorf("the balancer says %q", msg)
	}
	a.set(func() { a.down = false })
	if err := a.e.Hurry(ctx, pgdoc.M{"certificateId": made.ID}); err != nil {
		t.Fatal(err)
	}
	a.drain()
	x.h.certTried = nil
	x.h.DeliverCertificates(ctx)
	if c := x.cert(made.ID); c.Generation != 4 || apps.run("app/a") != c.version() || !x.serves("302", c) {
		t.Errorf("after the end: generation %d", c.Generation)
	}
}

// Two replicas make one order and one mail of what is due, also at the same moment.
func TestCertificateLoopTwice(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	a.pass()
	x.owner()
	x.later(84 * 24 * time.Hour) // 6 days left
	other := x.handler()
	a.wire(other)
	var both sync.WaitGroup
	for _, h := range []*Handler{x.h, other} {
		both.Go(func() { h.RenewCertificates(ctx) })
	}
	both.Wait()
	if n := x.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`); n != 1 {
		t.Errorf("%d open orders", n)
	}
	if n := a.mail.count(); n != 1 {
		t.Errorf("%d mails", n)
	}
	if a.drain(); x.cert(made.ID).Generation != 2 {
		t.Error("not renewed")
	}
}

// A renewal that fails: tried again and again, an alarm after three days and near the end, one mail for each, tried again when it
// did not go out and marked where there is no mail server. The alarms go when it is mended.
func TestCertificateAlarms(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	x.owner()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	a.pass()
	key := lbcerttest.EC(t, elliptic.P256())
	upload := x.upload("old", lbcerttest.New(t, key, time.Now().Add(200*24*time.Hour), "old.example.org"))
	row := x.balancer("abc", "203.0.113.10")
	if err := x.save(row, tlsListener(443, made.ID)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	if a.pass(); a.mail.count() != 0 || len(x.view(made.ID).Alarms)+len(x.view(upload.ID).Alarms) != 0 {
		t.Fatal("alarms about nothing")
	}
	x.later(61 * 24 * time.Hour)
	a.set(func() { a.down = true })
	a.pass()
	tries := func() int { return x.cert(made.ID).tries(a) }
	if v := x.view(made.ID); v.Status != certRenewFailed || len(v.Alarms) != 0 || tries() != 1 {
		t.Fatalf("the first failure: %+v, %d tries", v, tries())
	}
	x.later(73 * time.Hour)
	a.mail.none = true
	a.pass()
	if v := x.view(made.ID); len(v.Alarms) != 1 || v.Alarms[0].Mail != "skipped" || !strings.Contains(v.Alarms[0].Message, "trying to renew") || strings.Contains(v.Alarms[0].Message, "owner@") || tries() != 2 {
		t.Fatalf("after three days: %+v, %d tries", v.Alarms, tries())
	}
	// A mail server comes: the mail goes within an hour, once.
	a.mail.none = false
	if a.pass(); a.mail.count() != 0 {
		t.Error("tried again in the same hour")
	}
	x.later(61 * time.Minute)
	a.mail.fail = errors.New("mail server words")
	a.pass()
	if v := x.view(made.ID); v.Alarms[0].Mail != "failed" {
		t.Errorf("a mail that failed: %+v", v.Alarms)
	}
	x.later(61 * time.Minute)
	a.mail.fail = nil
	a.pass()
	a.pass()
	if v := x.view(made.ID); v.Alarms[0].Mail != "sent" || a.mail.count() != 1 || a.mail.to[0] != "owner@example.org" || a.mail.sent[0]["certificateName"] != "shop" {
		t.Errorf("the mail: %+v, %d sent to %v", v.Alarms, a.mail.count(), a.mail.to)
	}
	// Six days left: another alarm, and at two days another in its place.
	x.later(20 * 24 * time.Hour)
	a.pass()
	if v := x.view(made.ID); len(v.Alarms) != 2 || a.mail.count() != 2 {
		t.Fatalf("near its end: %+v, %d mails", v.Alarms, a.mail.count())
	}
	x.later(4 * 24 * time.Hour)
	a.pass()
	if v := x.view(made.ID); len(v.Alarms) != 2 || a.mail.count() != 3 || x.count(`SELECT count(*) FROM "certificateAlarm" WHERE id LIKE '%/ends/%'`) != 1 {
		t.Fatalf("nearer: %+v, %d mails", v.Alarms, a.mail.count())
	}
	a.set(func() { a.down = false })
	x.later(24 * time.Hour)
	a.pass()
	a.pass()
	if v := x.view(made.ID); v.Generation != 2 || len(v.Alarms) != 0 || x.count(`SELECT count(*) FROM "certificateAlarm"`) != 1 {
		t.Fatalf("mended: %+v", v)
	}

	// The balancer does not take it: watched for a day, then an alarm. That one row is what was watched just now.
	if v := x.view(made.ID); v.Places[0].State == lbPlaceCurrent {
		t.Fatal("the place is not behind")
	}
	x.later(25 * time.Hour)
	mails := a.mail.count()
	a.pass()
	if v := x.view(made.ID); len(v.Alarms) != 1 || !strings.Contains(v.Alarms[0].Message, "web-abc") || a.mail.count() != mails+1 {
		t.Fatalf("a place that is behind: %+v", v.Alarms)
	}
	x.h.certTried = nil
	x.h.DeliverCertificates(ctx)
	if a.pass(); len(x.view(made.ID).Alarms) != 0 {
		t.Errorf("a place that took it: %+v", x.view(made.ID).Alarms)
	}

	// An upload says it at 30, 14, 7 and 1 days.
	x.later(88 * 24 * time.Hour)
	a.pass()
	if v := x.view(upload.ID); len(v.Alarms) != 1 || !strings.Contains(v.Alarms[0].Message, "Nothing renews it") {
		t.Errorf("an upload that ends in %s: %+v", time.Until(v.NotAfter), v.Alarms)
	}
}

// tries counts the tries of the certificate's last renewal.
func (c *lbCertificate) tries(a *certAuthorityFake) int {
	return a.x.count(`SELECT coalesce(max((doc->>'failures')::int), 0) FROM "certificateOrder" WHERE doc->>'certificateId'=$1 AND (doc->>'baseGeneration')::int=$2`, c.ID, c.Generation)
}

// A site without an authority is as it was: the loop writes nothing, no certificate can be asked for, and an upload is served from
// a database of any age.
func TestCertificatesWithoutAnAuthority(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.e.Authorities = nil
	key := lbcerttest.EC(t, elliptic.P256())
	cert := x.upload("web", lbcerttest.New(t, key, time.Now().Add(72*time.Hour), "www.example.org"))
	a.pass()
	if n := x.count(`SELECT count(*) FROM pg_tables WHERE tablename IN ('certificateWatch','certificateAlarm')`); n != 0 {
		t.Errorf("the loop made %d tables", n)
	}
	if _, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}}); statusOf(err) != http.StatusConflict {
		t.Errorf("a certificate was ordered: %v", err)
	}
	if _, err := x.h.certManage(ctx, "p1", cert.ID, &lbCertACME{}, 0); statusOf(err) != http.StatusConflict {
		t.Errorf("an upload was taken over: %v", err)
	}
	if v := x.view(cert.ID); len(v.Alarms) != 0 || v.Status != lbCertActive || v.Reason != "" {
		t.Errorf("the view: %+v", v)
	}
	row := x.balancer("abc", "203.0.113.10")
	if err := x.save(row, tlsListener(443, cert.ID)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	if p := x.place(cert.ID); p.State != lbPlaceCurrent {
		t.Errorf("an upload: %+v", p)
	}
}

// A suspended project has its certificate renewed and gets nothing of it; one that is deleted has its orders ended and its
// records removed before its tokens go.
func TestCertificateOfAProjectThatStops(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	a.pass()
	row := x.balancer("abc", "203.0.113.10")
	if err := x.save(row, tlsListener(443, made.ID)); err != nil {
		t.Fatal(err)
	}
	x.apply(lbStatusActive)
	x.status(StatusDisabled)
	x.later(61 * 24 * time.Hour)
	a.pass()
	writes := x.writes()
	x.h.DeliverCertificates(ctx)
	if c := x.cert(made.ID); c.Generation != 2 || x.writes() != writes {
		t.Errorf("suspended: generation %d, %d writes", c.Generation, x.writes()-writes)
	}
	// The next renewal is due when the deletion begins, and its last try left a record.
	x.later(61 * 24 * time.Hour)
	x.h.RenewCertificates(ctx)
	x.exec(`UPDATE "certificateOrder" SET doc=doc || jsonb_build_object('txt', jsonb_build_array(jsonb_build_object('fqdn','_acme-challenge.example.org','value','v','by',(SELECT id FROM "dnsCredential"),'landsUntil',clock_timestamp()))) WHERE NOT doc ? 'result'`)
	a.set(func() { a.records["left"] = [2]string{"_acme-challenge.example.org", `"v"`} })
	if _, err := x.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{}); err != nil {
		t.Fatal(err)
	}
	x.status(StatusDeleteInProgress)
	if err := x.h.TeardownProject(ctx, "p1"); !deletionWaits(err) || !strings.Contains(err.Error(), "certificate orders") || x.credential().ID == "" {
		t.Fatalf("the deletion did not wait for the record: %v", err)
	}
	x.exec(`UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`)
	a.pass()
	if n := x.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`); n != 0 || x.cert(made.ID).Generation != 2 {
		t.Errorf("%d orders in a project that is being deleted", n)
	}
	for owner, names := range map[string][]string{"p1": {"example.org"}, "gone": {"example.org"}} {
		if why, err := x.h.CertificateDoor(ctx, &acme.Order{Owner: owner, Names: names}); err != nil || !strings.Contains(why, "deleted") {
			t.Errorf("an order of %s: %q %v", owner, why, err)
		}
	}
	if err := x.h.TeardownProject(ctx, "p1"); err != nil || len(a.records) != 1 {
		t.Fatalf("the next pass: %v, left %v", err, a.records)
	}
	for table, want := range map[string]int{"dnsCredential": 0, "lb_certificates": 0, "acmeAccount": 0, "certificateAlarm": 0} {
		if n := x.count(`SELECT count(*) FROM "` + table + `"`); n != want {
			t.Errorf("%d rows of %s", n, table)
		}
	}
	if x.count(`SELECT count(*) FROM "certificateOrder"`) == 0 {
		t.Error("the orders went, and with them what the authority counts by")
	}
}

// The user's own renewals: three in seven days, not of an upload.
func TestCertificateRenewNow(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}, KeyType: acme.KeyRSA})
	if err != nil {
		t.Fatal(err)
	}
	a.pass()
	for range certRenewWeekly + 1 { // it waits for a token, and the authority hears nothing of this
		if _, err := x.h.certRenewNow(ctx, "p1", made.ID); err != nil {
			t.Fatalf("look again: %v", err)
		}
		a.drain()
	}
	a.token()
	x.h.certHurry(ctx, "p1")
	if a.pass(); x.cert(made.ID).Generation != 1 {
		t.Fatalf("%+v", x.view(made.ID))
	}
	upload := x.upload("old", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour), "old.example.org"))
	if _, err := x.h.certRenewNow(ctx, "p1", upload.ID); statusOf(err) != http.StatusConflict {
		t.Errorf("an upload: %v", err)
	}
	// A try that failed waits for an hour; the user does not.
	a.set(func() { a.down = true })
	if _, err := x.h.certRenewNow(ctx, "p1", made.ID); err != nil {
		t.Fatal(err)
	}
	a.drain()
	a.set(func() { a.down = false })
	if a.pass(); x.cert(made.ID).Generation != 1 {
		t.Fatal("tried again before its time")
	}
	if _, err := x.h.certRenewNow(ctx, "p1", made.ID); err != nil {
		t.Fatal(err)
	}
	if a.drain(); x.cert(made.ID).Generation != 2 || x.cert(made.ID).KeyType != "RSA 2048" {
		t.Fatalf("%+v", x.view(made.ID))
	}
	if _, err := x.h.certRenewNow(ctx, "p1", made.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.h.certRenewNow(ctx, "p1", made.ID); statusOf(err) != http.StatusTooManyRequests {
		t.Errorf("the fourth: %v", err)
	}
}

// Somebody reads a certificate whose DNS access is there now: its order looks again at once. Every other order of the project
// goes on waiting, one that still has no access and one whose record the DNS refused. A token that came wakes them all.
func TestCertificateReadHurriesOnlyItsOwn(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	ids := map[string]string{} // by name
	for name, reason := range map[string]string{"shop.example.org": acme.ReasonDoor, "blog.example.org": acme.ReasonWrite, "example.com": acme.ReasonDoor} {
		c, err := x.h.certCreate(ctx, "p1", "sub", strings.ReplaceAll(name, ".", "-"), &lbCertACME{Names: []string{name}})
		if err != nil {
			t.Fatal(err)
		}
		x.h.certOrderSoon(ctx, c.ID)
		ids[name] = c.ID
		x.exec(`UPDATE "certificateOrder" SET doc=doc||jsonb_build_object('reason',$2::text,'triedAt',clock_timestamp()-interval '10 minutes','nextTryAt',clock_timestamp()+interval '1 hour') WHERE doc->>'certificateId'=$1`, c.ID, reason)
	}
	x.exec(`UPDATE durable_job SET next_at=clock_timestamp()+interval '1 hour' WHERE state='pending'`)
	due := func() (names []string) {
		t.Helper()
		for name, id := range ids {
			if x.count(`SELECT count(*) FROM durable_job j JOIN "certificateOrder" o ON j.key=o.id WHERE o.doc->>'certificateId'=$1 AND j.next_at<=clock_timestamp() AND NOT o.doc ? 'nextTryAt'`, id) == 1 {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		return names
	}
	if got := due(); len(got) != 0 {
		t.Fatalf("due before anybody looked: %v", got)
	}
	x.view(ids["shop.example.org"])
	if got := due(); !slices.Equal(got, []string{"shop.example.org"}) {
		t.Errorf("due after a read of one: %v", got)
	}
	x.h.certHurry(ctx, "p1") // as the route of the tokens does
	if got := due(); len(got) != 3 {
		t.Errorf("due after a token came: %v", got)
	}
}

// A certificate is stored only while the row still asks for exactly it, and one that came between the look at the row and the
// order is not ordered once more.
func TestCertificateChangesUnderAnOrder(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	a.pass()
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	content := lbcerttest.New(t, key, until, "example.org", "www.example.org")
	good := acme.Order{CertificateID: made.ID, Owner: "p1", Names: []string{"example.org"}, Authority: "test", KeyType: acme.KeyECDSA, BaseGeneration: 1}
	for what, change := range map[string]func(*acme.Order){
		"other names":       func(o *acme.Order) { o.Names = []string{"www.example.org"} },
		"another authority": func(o *acme.Order) { o.Authority = "other" },
		"another key":       func(o *acme.Order) { o.KeyType = acme.KeyRSA },
		"older content":     func(o *acme.Order) { o.BaseGeneration = 0 },
		"another project":   func(o *acme.Order) { o.Owner = "p2" },
		"one that is gone":  func(o *acme.Order) { o.CertificateID = "gone" },
	} {
		o := good
		change(&o)
		if err := x.h.PublishCertificate(ctx, &o, content.Chain, content.Key); !errors.Is(err, acme.ErrSuperseded) {
			t.Errorf("%s: %v", what, err)
		}
	}
	expired := lbcerttest.New(t, key, time.Now().Add(-time.Hour), "example.org")
	if err := x.h.PublishCertificate(ctx, &good, expired.Chain, expired.Key); err == nil || errors.Is(err, acme.ErrSuperseded) || x.cert(made.ID).Generation != 1 {
		t.Errorf("one that has ended: %v", err)
	}

	ordered := make(chan error, 1)
	if err := x.db.WithTx(ctx, func(tc context.Context) error {
		if err := x.db.LockXact(tc, "acme-certificate:"+made.ID); err != nil { // as the engine has it when it stores a certificate
			return err
		}
		go func() { ordered <- x.h.certOrder(ctx, made.ID, true) }()
		time.Sleep(500 * time.Millisecond)
		return x.h.PublishCertificate(tc, &good, content.Chain, content.Key)
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-ordered; !errors.Is(err, errCertMoved) || x.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`) != 0 || x.cert(made.ID).Generation != 2 {
		t.Errorf("an order for content that is replaced already: %v", err)
	}
}

// An order ends with what it is for, in the same moment: nothing is written into the DNS and no certificate is made for one that is
// deleted, uploaded again, asked for under other names or needed by no app any more. What an order had written goes all the same.
func TestCertificateOrderEndsWithIt(t *testing.T) {
	ctx := context.Background()
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	own := lbcerttest.New(t, key, until, "example.org")
	for what, end := range map[string]func(t *testing.T, x *certFixture, id string) error{
		"deleted": func(_ *testing.T, x *certFixture, id string) error {
			_, err := x.h.lbCertRemove(ctx, "p1", id)
			return err
		},
		"uploaded again": func(_ *testing.T, x *certFixture, id string) error {
			_, _, _, err := x.h.lbCertNewContent(ctx, "p1", id, own.Chain, own.Key, 0)
			return err
		},
		"other names": func(_ *testing.T, x *certFixture, id string) error {
			_, err := x.h.certManage(ctx, "p1", id, &lbCertACME{Names: []string{"www.example.com"}}, 0)
			return err
		},
		"gone, and nobody ended the order": func(_ *testing.T, x *certFixture, id string) error {
			_, err := x.h.lbCerts.DeleteByID(ctx, id)
			return err
		},
	} {
		t.Run(what, func(t *testing.T) {
			x := newCertFixture(t)
			a := x.authority()
			a.token()
			made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
			if err != nil {
				t.Fatal(err)
			}
			x.h.certOrderSoon(ctx, made.ID)
			x.exec(`UPDATE "certificateOrder" SET doc=doc || jsonb_build_object('txt', jsonb_build_array(jsonb_build_object('fqdn','_acme-challenge.example.org','value','v','by',(SELECT id FROM "dnsCredential"),'landsUntil',clock_timestamp())))`)
			a.set(func() { a.records["left"], a.wrote = [2]string{"_acme-challenge.example.org", `"v"`}, 0 })
			if err := end(t, x, made.ID); err != nil {
				t.Fatal(err)
			}
			a.drain() // before the loop looks at it
			if n := x.count(`SELECT count(*) FROM "certificateOrder" WHERE doc ? 'startedAt'`); n != 0 || a.wrote != 0 {
				t.Errorf("%d tries began, %d records written", n, a.wrote)
			}
			if n := x.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`); n != 0 {
				t.Errorf("%d orders are open", n)
			}
			if len(a.records) != 1 {
				t.Errorf("left in the DNS: %v", a.records)
			}
		})
	}
	t.Run("deleted while the proof is written", func(t *testing.T) {
		x := newCertFixture(t)
		a := x.authority()
		a.token()
		made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
		if err != nil {
			t.Fatal(err)
		}
		x.h.certOrderSoon(ctx, made.ID)
		a.set(func() { a.posted = func() { _, err = x.h.lbCertRemove(ctx, "p1", made.ID) } })
		a.drain()
		if n := x.count(`SELECT count(*) FROM "certificateOrder" WHERE doc ? 'finalizingAt' OR NOT doc ? 'result'`); err != nil || n != 0 || len(a.records) != 1 {
			t.Errorf("%v: %d certificates were made for it, left in the DNS: %v", err, n, a.records)
		}
	})
	t.Run("made for an app", func(t *testing.T) {
		x := newCertFixture(t)
		a := x.authority()
		a.token()
		newFakeApps(x.h)
		first := x.ensure("app/a", "", "example.org")
		if _, err := x.h.certManage(ctx, "p1", first, &lbCertACME{Names: []string{"example.org", "www.example.org"}}, 0); statusOf(err) != http.StatusConflict {
			t.Errorf("a customer changed the names of an app's: %v", err)
		}
		other := x.upload("own", own)
		x.ensure("app/a", other.ID, "example.org") // the app takes another one
		second := x.ensure("app/b", "", "example.org")
		if err := x.h.CertificateRelease(ctx, "p1", "app/b"); err != nil {
			t.Fatal(err)
		}
		a.set(func() { a.wrote = 0 })
		a.drain()
		if n := x.count(`SELECT count(*) FROM "certificateOrder" WHERE doc ? 'startedAt'`); x.holds(first) || x.holds(second) || n != 0 || a.wrote != 0 {
			t.Errorf("kept %v %v, %d tries began, %d records written", x.holds(first), x.holds(second), n, a.wrote)
		}
		a.e.Authorities = nil
		if _, _, err := x.h.CertificateEnsure(ctx, "p1", "app/c", CertificateAsk{Names: []string{"example.org"}}); statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), certNoAuthority) {
			t.Errorf("one of its own where the site gets none: %v", err)
		}
	})
}

// A pass that read a certificate before other names were asked for ends no order for those. (The control: one that nobody wants.)
func TestCertificatePassThatLookedEarly(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	a.pass()
	early := x.cert(made.ID)
	look := func() (n int) {
		t.Helper()
		open, err := a.e.Open(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		w, now, err := x.h.certWatchPass(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := x.h.certRenew(ctx, early, open[made.ID], w, now); err != nil {
			t.Fatal(err)
		}
		return x.count(`SELECT count(*) FROM "certificateOrder" WHERE NOT doc ? 'result'`)
	}
	if _, err := x.h.certManage(ctx, "p1", made.ID, &lbCertACME{Names: []string{"example.org", "www.example.org"}}, 0); err != nil {
		t.Fatal(err)
	}
	x.h.certOrderSoon(ctx, made.ID)
	if n := look(); n != 1 {
		t.Errorf("%d open orders: the one for the new names was ended", n)
	}
	x.exec(`UPDATE lb_certificates SET doc=doc||jsonb_build_object('acme', doc->'issued')`)
	if n := look(); n != 0 {
		t.Errorf("%d orders that nobody wants", n)
	}
}

func TestCertificateDeleteDeSECToken(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	x.authority()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dnsServer := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		m := new(dns.Msg).SetReply(q)
		if q.Question[0].Name == "example.org." && q.Question[0].Qtype == dns.TypeNS {
			rr, _ := dns.NewRR("example.org. 60 IN NS ns1.desec.io.")
			m.Answer = []dns.RR{rr}
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = dnsServer.ActivateAndServe() }()
	t.Cleanup(func() { _ = dnsServer.Shutdown() })
	x.h.dnsNames = dnsnames.NewEngine(x.db.C("dns_name"), func(context.Context, string) ([]dnsnames.Place, error) { return nil, nil },
		func(context.Context, string) ([]string, error) { return []string{listener.Addr().String()}, nil })

	const shop = "shop.example.org"
	var mu sync.Mutex
	records := map[string][]string{
		"_acme-challenge": {`"foreign"`}, "_acme-challenge.shop": {`"foreign"`}, "_acme-challenge.api": {`"foreign"`},
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		sub := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/domains/example.org/rrsets/"), "/TXT/")
		switch {
		case r.URL.Path == "/domains/" && r.Method == http.MethodGet:
			_, _ = io.WriteString(w, `[{"name":"example.org","published":"2018-09-18T17:21:38Z"}]`)
		case records[sub] == nil:
			http.NotFound(w, r)
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{"subname": sub, "type": "TXT", "records": records[sub]})
		case r.Header.Get("Authorization") == "Token fake-apex-token" && sub != "_acme-challenge":
			w.WriteHeader(http.StatusForbidden)
		case r.Method == http.MethodPatch:
			var patch struct{ Records []string }
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			records[sub] = patch.Records
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(provider.Close)
	x.h.dnsCreds.Endpoint = provider.URL
	if _, err := x.h.certCreate(ctx, "p1", "owner", "shop", &lbCertACME{Names: []string{shop}}); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	x.h.Routes(router)
	request := func(method, suffix, body string, status int) string {
		t.Helper()
		w := consoleSessionRequest(router, ctx, "owner", method, "/project/p1/dns-credentials"+suffix, body)
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, suffix, w.Code, status, w.Body)
		}
		return w.Body.String()
	}
	add := func(name string) string {
		t.Helper()
		body := fmt.Sprintf(`{"name":%q,"provider":"desec","fields":{"token":%q}}`, name, "fake-"+name+"-token")
		var credential httpx.Response[dnsnames.View]
		if err := json.Unmarshal([]byte(request(http.MethodPost, "", body, http.StatusOK)), &credential); err != nil || credential.Data == nil || credential.Data.ID == "" {
			t.Fatalf("missing credential: %v", err)
		}
		return credential.Data.ID
	}
	check := func(id, name string, ok bool) {
		t.Helper()
		var check httpx.Response[struct{ Check dnsnames.CheckResult }]
		got := request(http.MethodPost, "/"+id+"/check", fmt.Sprintf(`{"name":%q}`, name), http.StatusOK)
		if err := json.Unmarshal([]byte(got), &check); err != nil || check.Data == nil || check.Data.Check.OK != ok || check.Data.Check.Record != certChallenge(name) {
			t.Fatalf("unexpected check: %s, %v", got, err)
		}
	}
	primary := add("primary")
	check(primary, shop, true)
	request(http.MethodDelete, "/"+primary, "", http.StatusConflict)
	apex := add("apex")
	check(apex, "example.org", true)
	check(apex, shop, false)
	if got := request(http.MethodDelete, "/"+primary, "", http.StatusConflict); !strings.Contains(got, "Check the replacement token for "+shop) {
		t.Fatalf("missing advice to check the exact name: %s", got)
	}
	backup := add("backup")
	check(backup, shop, true)
	check(backup, "api.example.org", true)
	request(http.MethodDelete, "/"+primary, "", http.StatusOK)
	request(http.MethodDelete, "/"+backup, "", http.StatusConflict)
	if items, err := x.h.certDoors(ctx, "p1", []string{shop}, true); err != nil || len(items) != 1 || items[0].State != dnsnames.Ready {
		t.Fatalf("the earlier shop proof should still be ready: %+v, %v", items, err)
	}
}

// Of the last two tokens that a certificate can be renewed with, deleted at the same moment, one stays.
func TestCertificateLastTwoTokens(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	first := a.token()
	second, err := x.h.dnsCreds.Create(ctx, "p1", "sub", "second", "cloudflare", certTestToken, func(context.Context) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}}); err != nil {
		t.Fatal(err)
	}
	var looked, both sync.WaitGroup
	looked.Add(2)
	errs := make([]error, 2)
	for i, id := range []string{first, second.ID} {
		both.Go(func() {
			calls, inUse := 0, x.h.certTokenInUse("p1")
			_, _, errs[i] = x.h.dnsCreds.Delete(ctx, "p1", id, func(ctx context.Context, id string) error {
				err := inUse(ctx, id)
				if calls++; calls == 1 { // both are told that the other one is there
					looked.Done()
					looked.Wait()
				} else { // the look in the transaction: the other deletion gets all the time to come in between
					time.Sleep(500 * time.Millisecond)
				}
				return err
			})
		})
	}
	both.Wait()
	if errs[0] != nil {
		errs[0], errs[1] = errs[1], errs[0]
	}
	if errs[0] != nil || statusOf(errs[1]) != http.StatusConflict || !strings.Contains(errs[1].Error(), "is renewed with this token") {
		t.Fatalf("%v, %v", errs[0], errs[1])
	}
	if left := x.credential(); x.count(`SELECT count(*) FROM "dnsCredential"`) != 1 || left.BusyUntil != nil {
		t.Errorf("left: %+v", left)
	}
	if a.pass(); x.count(`SELECT count(*) FROM lb_certificates WHERE doc->>'generation'='1'`) != 1 {
		t.Error("the certificate cannot be got any more")
	}
}

// Every owner of now gets his mail about an alarm, once: also when a pass stops between two of them, an address changes before a mail
// went out, or an owner comes or goes. The page says "sent" when all have it.
func TestCertificateAlarmReachesEveryOwner(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	upload := x.upload("old", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(20*24*time.Hour), "old.example.org"))
	ended := x.upload("ended", lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(-100*24*time.Hour), "ended.example.org"))
	mail := func() string {
		t.Helper()
		v := x.view(upload.ID)
		if len(v.Alarms) != 1 || len(x.view(ended.ID).Alarms) != 0 {
			t.Fatalf("alarms: %+v, of one that ended long ago %+v", v.Alarms, x.view(ended.ID).Alarms)
		}
		return v.Alarms[0].Mail
	}
	got := func(what string, want ...string) {
		t.Helper()
		a.mail.mu.Lock()
		defer a.mail.mu.Unlock()
		to := slices.Sorted(slices.Values(a.mail.to))
		if !slices.Equal(to, want) {
			t.Errorf("%s: mails to %v, want %v", what, to, want)
		}
	}
	x.owners("ann", "bob")
	stopped, stop := context.WithCancel(ctx)
	a.mail.then = stop // the portal stops after the first mail
	x.h.RenewCertificates(stopped)
	a.mail.then = nil
	if got("one pass that stopped", "ann@example.org"); mail() == certMailSent {
		t.Error("the page says that all have it")
	}
	a.pass()
	if got("the next pass", "ann@example.org", "bob@example.org"); mail() != certMailSent {
		t.Errorf("the page says %q", mail())
	}
	a.pass()
	got("and no more", "ann@example.org", "bob@example.org")

	// Another alarm, at 14 days, on a site whose mail server is away. Meanwhile ann's address changes, bob goes and cat comes.
	x.later(7 * 24 * time.Hour)
	a.mail.to, a.mail.none = nil, true
	if a.pass(); mail() != certMailSkipped {
		t.Errorf("the page says %q", mail())
	}
	x.owners("ann", "cat")
	x.exec(`UPDATE users SET doc=doc||'{"email":"ann.new@example.org"}' WHERE id='u-ann'`)
	a.mail.none = false
	x.later(2 * time.Hour)
	a.pass()
	a.pass()
	if got("the owners of now", "ann.new@example.org", "cat@example.org"); mail() != certMailSent {
		t.Errorf("the page says %q", mail())
	}
	x.owners("ann", "cat", "bob")
	x.exec(`UPDATE users SET doc=doc||'{"email":"ann.new@example.org"}' WHERE id='u-ann'`)
	a.pass()
	got("one who came later", "ann.new@example.org", "bob@example.org", "cat@example.org")
}

// Whether clients trust a certificate is said of the one in service, not of what is asked for.
func TestCertificateTrust(t *testing.T) {
	ctx := context.Background()
	x := newCertFixture(t)
	a := x.authority()
	a.token()
	made, err := x.h.certCreate(ctx, "p1", "sub", "shop", &lbCertACME{Names: []string{"example.org"}})
	if err != nil {
		t.Fatal(err)
	}
	says := func(what string, want string) {
		t.Helper()
		got := "nothing"
		if v := x.view(made.ID); v.Public != nil {
			got = fmt.Sprint(*v.Public)
		}
		if got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	says("without content", "nothing")
	a.pass()
	says("of the test authority", "false")
	a.e.Authorities = append(a.e.Authorities, acme.LetsEncrypt)
	if _, err := x.h.certManage(ctx, "p1", made.ID, &lbCertACME{Names: []string{"example.org"}, Authority: acme.LetsEncrypt.ID}, 0); err != nil {
		t.Fatal(err)
	}
	says("another one is on its way", "false")
	a.e.Authorities = a.e.Authorities[1:]
	says("the test authority is taken away", "false")
	key, until := lbcerttest.EC(t, elliptic.P256()), time.Now().Add(72*time.Hour)
	x.issue(made.ID, lbcerttest.New(t, key, until, "example.org"))
	says("the public one is there", "true")
	x.replace(made.ID, lbcerttest.New(t, key, until, "example.org"), 0)
	says("an upload", "nothing")
}
