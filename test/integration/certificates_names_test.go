//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/letsencrypt/pebble/v2/ca"
	pebbledb "github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/acme/acmetest"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames/cftest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// certNamesFixture is a site that gives out names below apps.example.net, in its domain example.net at Cloudflare. Project pa has the zone
// example.com on a real PowerDNS and has connected example.org at Cloudflare. Pebble, the test authority, looks at every proof in a public
// DNS that shows what stands in those zones and what test puts elsewhere (public). Server s1 is pa's and s2 is pb's.
type certNamesFixture struct {
	*hostedFixture
	pdns   *powerdns.Service
	engine *acme.Engine
	zone   string // the row of example.org

	mu     sync.Mutex
	public map[string]string // name → where its CNAME record leads
	ns     map[string]string // domain → its name server; one that is not here has none
	asked  func(name string) // a TXT question of the authority or the portal

	questions atomic.Int32
}

const (
	certHere   = "example.com"
	certHosted = "shop.example.org"
	certGiven  = "shop-3f9a1c.az1.apps.example.net"
	certOther  = "web-a1b2c3.az1.apps.example.net" // of pb
	certAway   = "www.example.edu"
)

func (f *certNamesFixture) texts(name string) (out []string) {
	f.cf.Set(func(s *cftest.Server) {
		for _, zone := range []string{"z1", "z2", "z3"} {
			for _, r := range s.Records[zone] {
				if r.Type == "TXT" && r.Name == name {
					out = append(out, powerdns.Canonical("TXT", r.Content))
				}
			}
		}
	})
	if strings.HasSuffix(name, "."+certHere) {
		sets, err := f.pdns.Records(context.Background(), "pa", certHere+".")
		if err != nil {
			f.t.Error(err)
		}
		set, _ := powerdns.Find(sets, name+".", "TXT")
		for _, r := range set.Records {
			out = append(out, powerdns.Canonical("TXT", r.Content))
		}
	}
	return out
}

func (f *certNamesFixture) answer(c net.Conn) {
	defer c.Close()
	var size [2]byte
	if _, err := io.ReadFull(c, size[:]); err != nil {
		return
	}
	wire := make([]byte, binary.BigEndian.Uint16(size[:]))
	var m dnsmessage.Message
	if _, err := io.ReadFull(c, wire); err != nil || m.Unpack(wire) != nil {
		return
	}
	f.questions.Add(1)
	q := m.Questions[0]
	at := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
	f.mu.Lock()
	to, ns, asked := f.public[at], f.ns[at], f.asked
	f.mu.Unlock()
	if asked != nil && q.Type == dnsmessage.TypeTXT {
		asked(at)
	}
	header := func(name string, typ dnsmessage.Type) dnsmessage.ResourceHeader {
		return dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(name + "."), Type: typ, Class: dnsmessage.ClassINET, TTL: 60}
	}
	m.Response, m.RecursionAvailable = true, true
	if to != "" {
		m.Answers = append(m.Answers, dnsmessage.Resource{Header: header(at, dnsmessage.TypeCNAME), Body: &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(to + ".")}})
		at = to
	}
	if q.Type == dnsmessage.TypeNS && ns == "SERVFAIL" {
		m.RCode = dnsmessage.RCodeServerFailure
	} else if q.Type == dnsmessage.TypeNS && ns != "" {
		m.Answers = append(m.Answers, dnsmessage.Resource{Header: header(at, q.Type), Body: &dnsmessage.NSResource{NS: dnsmessage.MustNewName(ns + ".")}})
	}
	if q.Type == dnsmessage.TypeTXT {
		for _, v := range f.texts(at) {
			m.Answers = append(m.Answers, dnsmessage.Resource{Header: header(at, q.Type), Body: &dnsmessage.TXTResource{TXT: []string{v}}})
		}
	}
	if wire, err := m.Pack(); err == nil {
		_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(wire))), wire...))
	}
}

func newCertNamesFixture(t *testing.T) *certNamesFixture {
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	t.Setenv("PEBBLE_AUTHZREUSE", "100") // with acmetest.EveryProof, without which a renewal needs no proof
	f := &certNamesFixture{hostedFixture: newHostedFixture(t), public: map[string]string{}, ns: map[string]string{certHere: "ns.example.net", "part.example.org": "ns.example.net"}}
	ctx := t.Context()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f.answer(c)
		}
	}()
	resolvers := []string{l.Addr().String()}

	f.pdns, _ = startPowerDNS(t, powerDNSImages["4.9.18"])
	if _, err := f.pdns.Create(ctx, "pa", certHere); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "dns", "name": "dns", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "powerdns", "apiUrl": f.pdns.URL, "region": "az1", "nameservers": []string{"ns.example.net"}}, "secret": pgdoc.M{"apiKey": "test-key"}})
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "here", "projectId": "pa", "serviceId": "dns", "externalId": certHere + ".", "type": cloud.TypeDNSZone})
	for id, owner := range map[string]string{"s1": "pa", "s2": "pb"} {
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": id, "projectId": owner, "serviceId": "pve", "externalId": id, "type": cloud.TypeServer})
	}
	if _, err := f.db.C("project").PushToArray(ctx, pgdoc.M{"_id": "pa"}, "services", pgdoc.M{"serviceId": "dns", "provider": "powerdns", "region": "az1"}); err != nil {
		t.Fatal(err)
	}
	f.cf.Set(func(s *cftest.Server) { s.Zones[1].Status = "active" })
	code, out := f.connect(sbxA, "pa", "example.org", f.token(sbxA, "pa", "main", cfGood))
	f.zone = hostedData[cloud.CloudResource](t, code, out).ID
	code, out = f.admin(http.MethodPost, "/admin/dns-credentials", `{"name":"main","provider":"cloudflare","token":"`+cfNext+`"}`)
	site := hostedData[dnsCredView](t, code, out).ID
	if code, out := f.admin(http.MethodPut, "/admin/service/hosted", `{"config":{"siteZone":"apps.example.net","credentialId":"`+site+`"}}`); code != http.StatusOK {
		t.Fatalf("the site zone: %d %s", code, out)
	}
	names := f.h.DNSNames()
	names.Resolvers = func(context.Context, string) ([]string, error) { return resolvers, nil }
	names.Lately = 0 // the tests change the public DNS and look at once
	for owner, name := range map[string]string{"server/s1": certGiven, "server/s2": certOther} {
		if items, err := names.Ensure(ctx, dnsnames.Site, owner, []dnsnames.Want{{FQDN: name, Type: "A", Values: []string{"192.0.2.5"}, TTL: 60}}); err != nil || items[0].State != dnsnames.Ready {
			t.Fatalf("%+v %v", items, err)
		}
	}

	quiet := log.New(io.Discard, "", 0)
	db := pebbledb.NewMemoryStore()
	issuer := ca.New(quiet, db, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "test", ValidityPeriod: 90 * 24 * 3600}})
	front := wfe.New(quiet, db, va.New(quiet, 0, 0, true, resolvers[0], db), issuer, nil, true, false, 0, 0)
	srv := httptest.NewTLSServer(acmetest.EveryProof(front.Handler(), db))
	t.Cleanup(srv.Close)
	trust := x509.NewCertPool()
	trust.AddCert(srv.Certificate())
	keys, err := textcrypt.NewBlobKeys("default-v1", map[string]string{"default-v1": strings.Repeat("k", 32)})
	if err != nil {
		t.Fatal(err)
	}
	f.h.SetLBCertificates(f.db.C("lb_certificates"), keys)
	jobs := durablejobs.New(f.db)
	if err := jobs.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	// As cmd/api wires it.
	f.engine = &acme.Engine{DB: f.db, Jobs: jobs, Keys: keys, Resolvers: resolvers, TXT: project.CertificateDNS{Tokens: f.creds, Names: names}, Publish: f.h.PublishCertificate,
		Door: f.h.CertificateDoor, Site: f.h.CertificateSite, Lease: 30 * time.Second,
		Authorities: []acme.Authority{{ID: "test", Name: "Test authority", Directory: srv.URL + wfe.DirectoryPath, Roots: trust}}}
	if err := f.engine.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	f.h.SetCertificateOrders(f.engine)
	return f
}

func (f *certNamesFixture) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *certNamesFixture) drain() {
	f.t.Helper()
	for range 60 {
		did, err := f.engine.RunOnce(context.Background())
		if err != nil {
			f.t.Fatal(err)
		}
		if !did {
			return
		}
	}
	f.t.Fatal("the orders do not come to rest")
}

func (f *certNamesFixture) check(sub, proj string, names ...string) []dnsnames.Item {
	f.t.Helper()
	if _, err := f.db.C("dns_lookup").DeleteMany(f.t.Context(), pgdoc.M{}); err != nil { // no test asks as slowly as a person
		f.t.Fatal(err)
	}
	code, out := f.call(sub, http.MethodPost, "/project/"+proj+"/certificates/check", map[string]any{"names": names})
	return hostedData[[]dnsnames.Item](f.t, code, out)
}

func (f *certNamesFixture) order(name string, names ...string) certIssueView {
	f.t.Helper()
	code, out := f.call(sbxA, http.MethodPost, "/project/pa/certificates", map[string]any{"name": name, "acme": map[string]any{"names": names}})
	made := hostedData[certIssueView](f.t, code, out)
	f.drain()
	return f.view(made.ID)
}

func (f *certNamesFixture) view(id string) certIssueView {
	f.t.Helper()
	code, out := f.call(sbxA, http.MethodGet, "/project/pa/certificates/"+id, nil)
	return hostedData[certIssueView](f.t, code, out)
}

// renew has the portal look at a certificate so long after it came that it is due.
func (f *certNamesFixture) renew(id string) {
	f.t.Helper()
	if _, err := f.db.C("lb_certificates").SetByID(f.t.Context(), id, pgdoc.M{"notBefore": time.Now().Add(-70 * 24 * time.Hour), "notAfter": time.Now().Add(20 * 24 * time.Hour), "updatedAt": time.Now().Add(-70 * 24 * time.Hour)}, nil); err != nil {
		f.t.Fatal(err)
	}
	f.h.RenewCertificates(f.t.Context())
	f.drain()
}

// again is what the customer's Renew now does.
func (f *certNamesFixture) again(id string) {
	f.t.Helper()
	if code, out := f.call(sbxA, http.MethodPost, "/project/pa/certificates/"+id+"/renew", map[string]any{}); code != http.StatusOK {
		f.t.Fatalf("another look: %d %s", code, out)
	}
	f.drain()
}

// started counts how often the authority was asked for the next content of a certificate.
func (f *certNamesFixture) started(id string, generation int) int {
	f.t.Helper()
	n, err := f.db.C("certificateOrder").Count(f.t.Context(), pgdoc.M{"certificateId": id, "baseGeneration": generation, "startedAt": pgdoc.M{"$exists": true}})
	if err != nil {
		f.t.Fatal(err)
	}
	return int(n)
}

func (f *certNamesFixture) here() string {
	f.t.Helper()
	rows, err := f.pdns.Records(f.t.Context(), "pa", certHere+".")
	if err != nil {
		f.t.Fatal(err)
	}
	out, _ := json.Marshal(slices.DeleteFunc(rows, func(r powerdns.RRSet) bool { return r.Type == "NS" }))
	return string(out)
}

// clean: nothing of an order stands in any zone, and no row says that something might.
func (f *certNamesFixture) clean(what, here, hosted, site string) {
	f.t.Helper()
	if a, b, c := f.here(), f.cf.Dump("z1"), f.cf.Dump("z2"); a != here || b != hosted || c != site {
		f.t.Errorf("%s: the zones have\n%s\n%s\n%s", what, a, b, c)
	}
	n, err := f.db.C("dns_name").Count(f.t.Context(), pgdoc.M{"type": "TXT"})
	m, merr := f.db.C("certificateOrder").Count(f.t.Context(), pgdoc.M{"txt": pgdoc.M{"$exists": true}})
	if n+m != 0 || err != nil || merr != nil {
		f.t.Errorf("%s: %d records and %d orders with a value are left, %v %v", what, n, m, err, merr)
	}
}

// Certificates over each way into the DNS that needs no stored token, with an authority that looks at every proof: from the check of the
// form to the certificate, and to a renewal after the way was closed.
func TestCertificatesThroughTheNamesEngine(t *testing.T) {
	f := newCertNamesFixture(t)
	ctx := t.Context()
	edit := func(sub string, ttl int, texts ...string) {
		t.Helper()
		if code, out := f.call(sub, http.MethodPost, "/project/pa/cloud/here/action", map[string]any{"action": "SET_RECORD",
			"data": map[string]any{"name": "_acme-challenge", "type": "TXT", "ttl": ttl, "records": texts}}); code != http.StatusOK {
			t.Errorf("edit: %d %s", code, out)
		}
	}
	edit(sbxA, 600, `"his"`)
	here, hosted, site := f.here(), f.cf.Dump("z1"), f.cf.Dump("z2")

	// The form: what is to be done for each domain, and the record ready to copy.
	items := f.check(sbxA, "pa", "*."+certHere, certHere, certHosted, certGiven, "*."+certAway, certAway)
	target := ""
	for i, want := range []string{"example.com is a DNS zone of this project", "This cloud gave the name to this project", certAway, "example.org is a DNS zone of this project"} {
		// in the order of the names: *.example.com, *.www.example.edu, example.com, shop-…, shop.example.org, www.…
		it := items[[]int{0, 2, 1, 3}[i]]
		if want != certAway {
			if it.State != dnsnames.Ready || !strings.Contains(it.Message, want) || len(it.Values) != 0 {
				t.Errorf("%s: %+v", want, it)
			}
			continue
		}
		if it.State != dnsnames.Waiting || !it.Required || it.Kind != "cname" || len(it.Values) != 3 || it.Values[0].Value != "_acme-challenge."+certAway || it.Values[1].Value != "CNAME" || !strings.HasSuffix(it.Values[2].Value, ".acme.apps.example.net") {
			t.Fatalf("%s: %+v", want, it)
		}
		target = it.Values[2].Value
	}
	if len(items) != 4 {
		t.Errorf("%d items: %+v", len(items), items)
	}
	f.clean("after the check", here, hosted, site)

	// What the project has no right to is said in the same words as what nobody has.
	same := func(what string, a, b dnsnames.Item, hostA, hostB string) {
		t.Helper()
		words := func(it dnsnames.Item, host string) string {
			it.CheckedAt = nil
			for i := range it.Values {
				if it.Values[i].Label == "Target" {
					it.Values[i].Value = ""
				}
			}
			out, _ := json.Marshal(it)
			return strings.ReplaceAll(string(out), host, "HOST")
		}
		if x, y := words(a, hostA), words(b, hostB); x != y || a.State == dnsnames.Ready {
			t.Errorf("%s:\n%s\n%s", what, x, y)
		}
	}
	const nobody = "nobody-000000.az1.apps.example.net"
	same("a zone of another project", f.check(sbxB, "pb", certHere)[0], f.check(sbxB, "pb", certAway)[0], certHere, certAway)
	same("the name of another project", f.check(sbxA, "pa", certOther)[0], f.check(sbxA, "pa", nobody)[0], certOther, nobody)
	refused := func(name string) string {
		t.Helper()
		code, out := f.call(sbxA, http.MethodPost, "/project/pa/certificates", map[string]any{"name": "x", "acme": map[string]any{"names": []string{name}}})
		if code != http.StatusBadRequest {
			t.Errorf("%s was ordered: %d %s", name, code, out)
		}
		return strings.Replace(out, strings.TrimPrefix(name, "*."), "HOST", 1)
	}
	unknown := refused(nobody)
	// A name of the site for something else than a server or a load balancer, although its id is that of one.
	const elsewise = "status.apps.example.net"
	if items, err := f.h.DNSNames().Ensure(ctx, dnsnames.Site, "page/s1", []dnsnames.Want{{FQDN: elsewise, Type: "A", Values: []string{"192.0.2.7"}, TTL: 60}}); err != nil || items[0].State != dnsnames.Ready {
		t.Fatalf("%+v %v", items, err)
	}
	site = f.cf.Dump("z2")
	for _, name := range []string{certOther, elsewise, "x." + certGiven, "az1.apps.example.net", "apps.example.net"} {
		if got := refused(name); got != unknown {
			t.Errorf("%s: %s, want %s", name, got, unknown)
		}
	}
	if a, b := refused("*."+certOther), refused("*."+nobody); a != b {
		t.Errorf("a wildcard below a name of another project: %s, %s", a, b)
	}
	if got := refused("*." + certGiven); !strings.Contains(got, "good for itself alone") {
		t.Errorf("a wildcard below the project's own name: %s", got)
	}

	// The same for other names of a certificate that is there.
	code, out := f.call(sbxA, http.MethodPost, "/project/pa/certificates", map[string]any{"name": "changes", "acme": map[string]any{"names": []string{"changes." + certHere}}})
	changes := hostedData[certIssueView](t, code, out)
	if code, out := f.call(sbxA, http.MethodPut, "/project/pa/certificates/"+changes.ID, map[string]any{"acme": map[string]any{"names": []string{"changes." + certHere, certOther}}}); code != http.StatusBadRequest || !strings.Contains(out, certOther+" is not the name") {
		t.Errorf("other names: %d %s", code, out)
	}
	if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/certificates/"+changes.ID, nil); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, out)
	}
	f.drain()

	// While the authority looks at the proofs, the customer saves his own list at the same name, with another TTL.
	var once sync.Once
	f.set(func() {
		f.asked = func(name string) {
			if name == "_acme-challenge."+certHere && len(f.texts(name)) == 3 {
				once.Do(func() { edit(sbxA, 900, `"his"`, `"another"`) })
			}
		}
	})
	zone := f.order("zone", "*."+certHere, certHere)
	f.set(func() { f.asked = nil })
	if zone.Status != "ACTIVE" || zone.Generation != 1 || len(zone.Items) != 0 {
		t.Fatalf("a zone here: %+v", zone)
	}
	if got := f.here(); !strings.Contains(got, `"ttl":900`) || !strings.Contains(got, "his") || !strings.Contains(got, "another") || strings.Count(got, `"content"`) != 2 {
		t.Errorf("the customer's edit during the order: %s", got)
	}
	here = f.here()
	f.clean("a zone here", here, hosted, site)

	at := f.order("hosted", certHosted)
	given := f.order("given", certGiven)
	if at.Status != "ACTIVE" || given.Status != "ACTIVE" {
		t.Fatalf("at Cloudflare: %+v\nan automatic name: %+v", at, given)
	}
	f.clean("at Cloudflare", here, hosted, site)

	// Elsewhere: the order waits for the one record, and for none but the right one.
	away := f.order("away", certAway, "*."+certAway)
	waits := func(what, leads string) {
		t.Helper()
		v := f.view(away.ID)
		if v.Status != "WAITING" || v.Generation != 0 || !strings.Contains(v.Reason, "Add one CNAME record for "+certAway) || len(v.Items) != 1 || v.Items[0].Kind != "cname" ||
			v.Items[0].Values[2].Value != target || strings.Contains(v.Items[0].Message, "leads to") != (leads != "") || !strings.Contains(v.Items[0].Message, leads) {
			t.Errorf("%s: %+v", what, v)
		}
		if n, err := f.db.C("certificateOrder").Count(ctx, pgdoc.M{"certificateId": away.ID, "startedAt": pgdoc.M{"$exists": true}}); err != nil || n != 0 {
			t.Errorf("%s: the authority was asked %d times, %v", what, n, err)
		}
		f.clean(what, here, hosted, site)
	}
	waits("without the record", "")
	theirs := f.check(sbxB, "pb", certAway)[0].Values[2].Value
	for _, to := range []string{theirs, "proofs.example.edu"} {
		f.set(func() { f.public["_acme-challenge."+certAway] = to })
		f.again(away.ID)
		waits("a record that leads to "+to, to)
	}
	if theirs == target {
		t.Error("two projects have one label")
	}
	f.set(func() { f.public["_acme-challenge."+certAway] = target })
	if it := f.check(sbxA, "pa", certAway)[0]; it.State != dnsnames.Ready || it.Kind != "dns" {
		t.Errorf("the right record: %+v", it)
	}
	f.again(away.ID)
	if away = f.view(away.ID); away.Status != "ACTIVE" || away.Generation != 1 {
		t.Fatalf("elsewhere: %+v", away)
	}
	f.clean("elsewhere", here, hosted, site)

	// Each way is closed before the renewal: no order, the reason is there, and the certificate of now stays. It is opened again, and the
	// renewal comes.
	row := f.row("s1")
	for _, c := range []struct {
		cert, reason string
		close, open  func()
	}{
		{at.ID, "Cloudflare refused DNS token main, and no other reaches the domain of " + certHosted, func() {
			if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/cloud/"+f.zone, nil); code != http.StatusOK && code != http.StatusAccepted {
				t.Fatalf("disconnect: %d %s", code, out)
			}
			code, out := f.call(sbxA, http.MethodGet, "/project/pa/dns-credentials", nil)
			for _, c := range hostedData[[]dnsCredView](t, code, out) {
				if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+c.ID, nil); code == http.StatusOK {
					t.Errorf("the token goes although a certificate is renewed with it from now on: %s", out)
				}
				f.cf.Set(func(s *cftest.Server) { delete(s.Tokens, cfGood) })
				f.call(sbxA, http.MethodPost, "/project/pa/dns-credentials/"+c.ID+"/check", map[string]string{}) // it is refused from now on
			}
		}, func() {
			f.cf.Set(func(s *cftest.Server) { s.Tokens[cfGood] = cftest.Token{Zones: []string{"z1"}} })
			code, out := f.connect(sbxA, "pa", "example.org", f.token(sbxA, "pa", "second", cfGood))
			hostedData[cloud.CloudResource](t, code, out)
		}},
		{given.ID, certGiven + " is not the name of a server, load balancer or app of this project", func() {
			if err := f.rows.DeleteAndArchive(ctx, row, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, func() {
			mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "s1", "projectId": "pa", "serviceId": "pve", "externalId": "s1", "type": cloud.TypeServer})
		}},
		{away.ID, "Add one CNAME record for " + certAway, func() { f.set(func() { delete(f.public, "_acme-challenge."+certAway) }) },
			func() { f.set(func() { f.public["_acme-challenge."+certAway] = target }) }},
	} {
		c.close()
		f.renew(c.cert)
		v := f.view(c.cert)
		if n := f.started(c.cert, 1); v.Status != "WAITING" || !strings.Contains(v.Reason, c.reason) || len(v.Items) != 1 || !strings.Contains(v.Items[0].Title, c.reason) || v.Generation != 1 || n != 0 {
			t.Errorf("closed: %+v, asked %d times", v, n)
		}
		f.clean("closed", here, hosted, site)
		c.open()
		f.again(c.cert)
		if v := f.view(c.cert); v.Status != "ACTIVE" || v.Generation != 2 {
			t.Errorf("opened again: %+v", v)
		}
		f.clean("opened again", here, hosted, site)
	}

	if s, err := f.h.CertificateSite(ctx); err != nil || !slices.Equal(s.Zones, []string{"apps.example.net"}) {
		t.Errorf("a project's share of the weekly limit: %+v %v", s, err)
	}
}

// A token is needed only where nothing else proves the name. A zone on the DNS server here does not, while Cloudflare says that it serves
// the domain itself.
func TestATokenBesideTheNamesEngine(t *testing.T) {
	f := newCertNamesFixture(t)
	cred := f.token(sbxB, "pb", "main", cfNext)
	dns := project.CertificateDNS{Tokens: f.creds, Names: f.h.DNSNames()}
	const proof = "_acme-challenge." + certHosted
	// A custom assignment must not close an existing Cloudflare door.
	f.set(func() { f.ns["example.org"] = "custom.example.org" })
	if it := f.check(sbxB, "pb", certHosted)[0]; it.Kind != "dns-token" {
		t.Fatalf("custom name servers blocked the token: %+v", it)
	}
	if by, wait, poll, err := dns.Writer(t.Context(), "pb", proof); err != nil || by != cred || wait != 0 || poll != 5*time.Second || dns.Settlement(by) != 0 {
		t.Fatalf("writer: %q %v %v %v", by, wait, poll, err)
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "stale", "projectId": "pb", "serviceId": "dns", "externalId": "example.org.", "type": cloud.TypeDNSZone})
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "part", "projectId": "pb", "serviceId": "dns", "externalId": "part.example.org.", "type": cloud.TypeDNSZone})
	by := func(name string) string {
		t.Helper()
		doors, err := f.h.DNSNames().Doors(t.Context(), "pb", []string{"_acme-challenge." + name}, dnsnames.AtRows)
		if err != nil {
			t.Fatal(err)
		}
		it := f.check(sbxB, "pb", name)[0]
		if strings.Contains(it.Title+it.Message, "DNS token main") {
			return "token"
		}
		return doors["_acme-challenge."+name].Way
	}
	if got := by(certHosted) + " " + by("www.part.example.org"); got != "token zone" {
		t.Errorf("%s", got)
	}
	// The site's names are out of reach for a token that sees the whole domain.
	if it := f.check(sbxB, "pb", certGiven)[0]; it.State != dnsnames.Conflict || !strings.Contains(it.Title, "is not the name of a server") {
		t.Errorf("a token reaches the name of another project: %+v", it)
	}
	if by, _, _, err := dns.Writer(t.Context(), "pb", "_acme-challenge."+certGiven); by != "" || err != nil {
		t.Errorf("and is to write there: %q %v", by, err)
	}
	if err := dns.AddTXT(t.Context(), "pb", "cert/x", "", "_acme-challenge."+certGiven, "v"); err == nil {
		t.Error("and it is written")
	}

	code, out := f.call(sbxB, http.MethodPost, "/project/pb/certificates", map[string]any{"name": "shop", "acme": map[string]any{"names": []string{certHosted}}})
	hostedData[certIssueView](t, code, out)
	remove := func() (int, string) { return f.call(sbxB, http.MethodDelete, "/project/pb/dns-credentials/"+cred, nil) }
	// The way from the token to a record, by what a customer sees: the refusal and the form name the record.
	it := f.check(sbxB, "pb", certHosted)[0]
	if it.Kind != "dns-token" || len(it.Values) != 3 || !strings.Contains(it.Message, "To do without the token") {
		t.Fatalf("no other way is offered: %+v", it)
	}
	target := it.Values[2].Value
	code, out = remove()
	if code != http.StatusConflict || !strings.Contains(out, "is renewed with this token") || !strings.Contains(out, "_acme-challenge."+certHosted+" CNAME "+target) {
		t.Fatalf("the token goes: %d %s", code, out)
	}
	for _, msg := range []string{it.Message, out} {
		if !strings.Contains(msg, "this name no longer needs the token") || !strings.Contains(msg, "only if no other name or connected zone uses it") {
			t.Errorf("a CNAME frees only this name: %s", msg)
		}
	}

	// Both checks succeed, but the token keeps only the last proof in this zone.
	const other = "other.example.org"
	for _, name := range []string{other, certHosted} {
		if _, check, err := f.creds.Check(t.Context(), "pb", cred, name); err != nil || !check.OK {
			t.Fatalf("proof for %s: %+v %v", name, check, err)
		}
	}
	if first := f.check(sbxB, "pb", other)[0]; first.State != dnsnames.Waiting || first.Required || !strings.Contains(first.Title, "No saved proof that DNS token main can write to _acme-challenge."+other) {
		t.Errorf("earlier successful check: %+v", first)
	}

	// A record conflict disproves a previous check at that name alone, not the token's right to write in the zone.
	for _, tc := range []struct{ name, want string }{{other, dnsnames.Ready}, {certHosted, dnsnames.Waiting}} {
		f.cf.Set(func(s *cftest.Server) {
			s.Records["z1"] = append(s.Records["z1"], cftest.Record{ID: tc.name, Type: "CNAME", Name: "_acme-challenge." + tc.name, Content: "proofs.example.edu", TTL: 60})
		})
		c, check, err := f.creds.Check(t.Context(), "pb", cred, tc.name)
		if err != nil || check.OK || !strings.Contains(check.Message, "CNAME") || !c.Holding(certHosted).Editable {
			t.Fatalf("conflict at %s: %+v %v", tc.name, check, err)
		}
		it := f.check(sbxB, "pb", certHosted)[0]
		if it.State != tc.want || it.State == dnsnames.Waiting && it.Required {
			t.Errorf("proof after conflict at %s: %+v", tc.name, it)
		}
	}

	f.set(func() { f.public["_acme-challenge."+certHosted] = "proofs.example.edu" })
	if it := f.check(sbxB, "pb", certHosted)[0]; it.Kind != "dns-token" || !strings.Contains(it.Message, "leads to proofs.example.edu") || it.Values[2].Value != target {
		t.Errorf("another record: %+v", it)
	}
	if code, out := remove(); code != http.StatusConflict {
		t.Fatalf("the token goes for a record that leads elsewhere: %d %s", code, out)
	}
	f.set(func() { f.public["_acme-challenge."+certHosted] = target })
	if it := f.check(sbxB, "pb", certHosted)[0]; it.State != dnsnames.Ready || !strings.Contains(it.Message, "The CNAME record is right") {
		t.Errorf("the record is there: %+v", it)
	}
	if code, out := remove(); code != http.StatusOK {
		t.Errorf("the CNAME record stands in for the token: %d %s", code, out)
	}
}

// A marker left by a different worker is not a failed cleanup attempt.
func TestCertificatePendingTXTChange(t *testing.T) {
	ctx := t.Context()
	f := newHostedFixture(t)
	original := dnsnames.Providers
	t.Cleanup(func() { dnsnames.Providers = original })
	p := original[0] // use the fake API for the zone list only
	p.ID, p.Writes = "guarded", "guarded-set"
	dnsnames.Providers = append(slices.Clone(original), p)
	code, out := f.call(sbxA, http.MethodPost, "/project/pa/dns-credentials", map[string]any{
		"name": "other", "provider": p.ID, "fields": map[string]string{"token": cfNext},
	})
	by := hostedData[dnsCredView](t, code, out).ID + "/guarded/z1"
	const name = "_acme-challenge." + certHosted
	if err := f.db.C("dnsTXTChange").Upsert(ctx, "dns-txt:guarded/z1/"+name, pgdoc.M{"until": time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	dns := project.CertificateDNS{Tokens: f.creds}
	if err := dns.RemoveTXT(ctx, "pa", "cert/x", by, name, "mine"); !errors.Is(err, acme.ErrNotBegun) || dns.Settlement(by) != 5*time.Minute {
		t.Fatalf("pending change: %v, window %v", err, dns.Settlement(by))
	}
}

// A connected zone competes on the same public delegation as other providers.
// Neither a tie nor a mismatch may start an order or probe the connected token.
func TestCertificateConnectedProviderChoice(t *testing.T) {
	f := newCertNamesFixture(t)
	f.proved(f.token0(), "10 minutes")
	original := dnsnames.Providers
	t.Cleanup(func() { dnsnames.Providers = original })
	p := original[0]
	p.ID = "other"
	dnsnames.Providers = append(slices.Clone(original), p)
	f.cf.Set(func(s *cftest.Server) {
		// Both tokens list an old assignment before the delegated one.
		s.Zones = slices.Insert(s.Zones, 0, cftest.Zone{ID: "old", Name: "example.org", Status: "active", NameServers: []string{"old.example.org"}})
		s.Zones = append(s.Zones, cftest.Zone{ID: "z3", Name: "example.org", Status: "active", NameServers: []string{"ada.ns.example.com", "other.example.org"}})
		s.Tokens[cfNext] = cftest.Token{Zones: []string{"old", "z2", "z3"}}
		s.Calls = nil
	})
	code, out := f.call(sbxA, http.MethodPost, "/project/pa/dns-credentials", map[string]any{
		"name": "other", "provider": p.ID, "fields": map[string]string{"token": cfNext},
	})
	other := hostedData[dnsCredView](t, code, out).ID
	dns := project.CertificateDNS{Tokens: f.creds, Names: f.h.DNSNames()}
	writer := func(host string) (string, error) {
		by, _, _, err := dns.Writer(t.Context(), "pa", "_acme-challenge."+host)
		return by, err
	}
	for _, tc := range []struct{ name, zone, ns string }{
		{"tie", "example.org", "ada.ns.example.com"},
		{"unknown", "example.org", ""},
		{"mismatch", "example.org", "elsewhere.example.org"},
		{"child", "child.example.org", "bob.ns.example.com"},
	} {
		f.set(func() { f.ns[tc.zone] = tc.ns })
		host := tc.name + ".example.org"
		if by, err := writer(host); err == nil {
			t.Errorf("%s: chose writer %q", tc.name, by)
			continue
		}
		v := f.order(tc.name, host)
		if v.Status != "WAITING" || f.started(v.ID, 0) != 0 || len(v.Items) != 1 || v.Items[0].Kind != "cname" || !strings.Contains(v.Items[0].Message, tc.ns) {
			t.Fatalf("%s: expected the CNAME to-do: %+v", tc.name, v)
		}
	}
	// A pending connection closes on an NS mismatch. A failed closer
	// question must not then send the proof to the active Cloudflare token.
	if _, err := f.db.C("cloudResource").SetByID(t.Context(), f.zone, pgdoc.M{"data.zone.status": "PENDING"}, nil); err != nil {
		t.Fatal(err)
	}
	const closed = "closed.example.org"
	f.set(func() {
		f.ns["example.org"] = "elsewhere.example.org"
		f.ns[closed] = "SERVFAIL"
	})
	proof := "_acme-challenge." + closed
	doors, err := dns.Names.Doors(t.Context(), "pa", []string{proof}, dnsnames.AtZones)
	if err != nil || doors[proof].Unserved != "example.org" {
		t.Fatalf("expected a closed connection: %+v, %v", doors[proof], err)
	}
	if by, err := writer(closed); err == nil {
		t.Errorf("chose %q without a delegation", by)
	}
	if v := f.order("closed", closed); v.Status != "WAITING" || f.started(v.ID, 0) != 0 || len(v.Items) != 1 || v.Items[0].Kind != "cname" {
		t.Errorf("closed connection: %+v", v)
	}
	if _, err := f.db.C("cloudResource").SetByID(t.Context(), f.zone, pgdoc.M{"data.zone.status": "ACTIVE"}, nil); err != nil {
		t.Fatal(err)
	}
	// Even the periodic recheck of a refused connection must not write
	// when there is no delegation to select it.
	cred := f.token0()
	if _, err := f.creds.Store.SetByID(t.Context(), cred, pgdoc.M{"problem": "refused", "checkedAt": time.Now().Add(-2 * time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	f.set(func() { f.ns["example.org"] = "" })
	if v := f.order("refused", "refused.example.org"); v.Status != "WAITING" || f.started(v.ID, 0) != 0 {
		t.Errorf("refused connection: %+v", v)
	}
	if _, err := f.creds.Store.SetByID(t.Context(), cred, nil, []string{"problem"}); err != nil {
		t.Fatal(err)
	}
	checkWrites := func(want ...string) {
		t.Helper()
		f.cf.Set(func(s *cftest.Server) {
			var writes []string
			for _, call := range s.Calls {
				if strings.HasPrefix(call, "DELETE ") {
					call = call[:strings.LastIndex(call, "/")]
				}
				if !strings.HasPrefix(call, "GET ") {
					writes = append(writes, call)
				}
			}
			if !slices.Equal(writes, want) {
				t.Errorf("writes %v, want %v", writes, want)
			}
			s.Calls = nil
		})
	}
	checkWrites()
	// The stale probe refreshes the list and discovers an undelegated child.
	// Both the probe and the actual proof belong in the connected parent.
	const probe = "probe.example.org"
	f.cf.Set(func(s *cftest.Server) {
		s.Zones = append(s.Zones, cftest.Zone{ID: "z4", Name: probe, Status: "active"})
		s.Tokens[cfGood] = cftest.Token{Zones: []string{"old", "z1", "z2", "z4"}}
	})
	f.set(func() { f.ns["example.org"] = "bob.ns.example.com" })
	if by, err := writer(probe); err != nil || by != "" {
		t.Errorf("expected the names engine, got %q, %v", by, err)
	}
	if v := f.order("probe", probe); v.Status != "ACTIVE" {
		t.Fatalf("connected parent: %+v", v)
	}
	checkWrites("POST /zones/z1/dns_records", "DELETE /zones/z1/dns_records", "POST /zones/z1/dns_records/batch", "POST /zones/z1/dns_records/batch")
	f.proved(f.token0(), "10 minutes")
	f.set(func() { f.ns["example.org"] = "other.example.org" })
	if by, err := writer(certHosted); err != nil || by != other+"/other/z3" {
		t.Fatalf("expected the other provider, got %q, %v", by, err)
	}
	if v := f.order("shop", certHosted); v.Status != "ACTIVE" {
		t.Fatalf("order: %+v", v)
	}
	checkWrites("POST /zones/z3/dns_records", "DELETE /zones/z3/dns_records")
	if left := f.cf.Dump("z3") + f.cf.Dump("z4"); left != "" {
		t.Fatalf("leftover records: %s", left)
	}
}

// What the names engine handled no token touches, however often an order asks and whatever stands there by then: a record of the customer's
// with the same text, before the order or after it.
func TestOnlyWhoWroteAProofTakesItOut(t *testing.T) {
	f := newCertNamesFixture(t)
	ctx := t.Context()
	dns := project.CertificateDNS{Tokens: f.creds, Names: f.h.DNSNames()}
	const name = "_acme-challenge." + certHosted
	his := func(id string) {
		f.cf.Set(func(s *cftest.Server) {
			s.Records["z1"] = append(s.Records["z1"], cftest.Record{ID: id, Type: "TXT", Name: name, Content: `"v"`, TTL: 60})
		})
	}
	remove := func(by, fqdn string) {
		t.Helper()
		for range 2 {
			if err := dns.RemoveTXT(ctx, "pa", "cert/x", by, fqdn, "v"); err != nil {
				t.Errorf("%s: %v", fqdn, err)
			}
		}
	}
	by, _, _, err := dns.Writer(ctx, "pa", name)
	if by != "" || err != nil {
		t.Fatalf("a connected zone is written by %q %v", by, err)
	}
	his("before")
	if err := dns.AddTXT(ctx, "pa", "cert/x", by, name, "v"); err != nil {
		t.Fatal(err)
	}
	if remove(by, name); !strings.Contains(f.cf.Dump("z1"), "before "+name) {
		t.Errorf("a record that stood there: %s", f.cf.Dump("z1"))
	}
	f.cf.Set(func(s *cftest.Server) { s.Records["z1"] = s.Records["z1"][:1] })
	if err := dns.AddTXT(ctx, "pa", "cert/x", by, name, "v"); err != nil {
		t.Fatal(err)
	}
	remove(by, name)
	his("after")
	if remove(by, name); !strings.Contains(f.cf.Dump("z1"), "after "+name) {
		t.Errorf("a record from after the order: %s", f.cf.Dump("z1"))
	}

	// Over a CNAME record that goes after the order, and at the name of a server that is gone: there is nothing left, and nothing to report.
	site := f.cf.Dump("z2")
	away := "_acme-challenge." + certAway
	target := f.check(sbxA, "pa", certAway)[0].Values[2].Value
	f.set(func() { f.public[away] = target })
	if err := dns.AddTXT(ctx, "pa", "cert/x", "", away, "v"); err != nil || f.cf.Dump("z2") == site {
		t.Fatalf("over the record: %v", err)
	}
	remove("", away)
	f.set(func() { delete(f.public, away) })
	remove("", away)
	if err := f.rows.DeleteAndArchive(ctx, f.row("s1"), time.Now()); err != nil {
		t.Fatal(err)
	}
	remove("", "_acme-challenge."+certGiven)
	if got := f.cf.Dump("z2"); got != site {
		t.Errorf("left in the site's zone: %s", got)
	}
}

// The token of a connected zone may still read it and write no more. No order begins, whether somebody has found that out or not, and
// the reason is shown. Another token of the project for the domain goes on in its place, and is needed from then on.
func TestAConnectedZoneThatTakesNoWrites(t *testing.T) {
	f := newCertNamesFixture(t)
	made := f.order("shop", certHosted)
	if made.Status != "ACTIVE" {
		t.Fatalf("%+v", made)
	}
	cred := f.token0()
	may := func(write bool) {
		f.cf.Set(func(s *cftest.Server) { s.Tokens[cfGood] = cftest.Token{Zones: []string{"z1"}, ReadOnly: !write} })
	}
	check := func(id, name string) {
		t.Helper()
		if code, out := f.call(sbxA, http.MethodPost, "/project/pa/dns-credentials/"+id+"/check", map[string]string{"name": name}); code != http.StatusOK {
			t.Fatalf("%d %s", code, out)
		}
	}
	const reason = "The zone example.org takes no record for " + certHosted + " now. DNS token main may not change its records"
	refused := func(what string) {
		t.Helper()
		f.renew(made.ID)
		if v := f.view(made.ID); v.Status != "WAITING" || !strings.Contains(v.Reason, reason) || v.Generation != 1 || f.started(made.ID, 1) != 0 || len(v.Items) != 1 {
			t.Errorf("%s: %+v, asked %d times", what, v, f.started(made.ID, 1))
		}
		if it := f.check(sbxA, "pa", certHosted)[0]; it.State != dnsnames.Waiting || !it.Required || !strings.Contains(it.Title, reason) {
			t.Errorf("%s: the form: %+v", what, it)
		}
	}
	may(false)
	f.proved(cred, "10 minutes") // the portal asks again before the order
	refused("nobody knows it")
	check(cred, certHosted)
	refused("somebody found it out")

	second := f.token(sbxA, "pa", "second", cfNext)
	check(second, certHosted)
	if it := f.check(sbxA, "pa", certHosted)[0]; it.State != dnsnames.Ready || !strings.Contains(it.Message, "DNS token second") {
		t.Errorf("another token for the domain: %+v", it)
	}
	f.drain()
	if v := f.view(made.ID); v.Status != "ACTIVE" || v.Generation != 2 {
		t.Errorf("with the other token: %+v", v)
	}
	if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+second, nil); code != http.StatusConflict {
		t.Errorf("the token that the renewals need goes: %d %s", code, out)
	}
	may(true)
	check(cred, certHosted)
	if it := f.check(sbxA, "pa", certHosted)[0]; it.State != dnsnames.Ready || !strings.Contains(it.Message, "is a DNS zone of this project") {
		t.Errorf("the right is back: %+v", it)
	}
	if code, out := f.call(sbxA, http.MethodDelete, "/project/pa/dns-credentials/"+second, nil); code != http.StatusOK {
		t.Errorf("the other token is not needed any more: %d %s", code, out)
	}
	// One name that takes no record says nothing of the token's right.
	f.cf.Set(func(s *cftest.Server) {
		s.Records["z1"] = append(s.Records["z1"], cftest.Record{ID: "c1", Type: "CNAME", Name: "_acme-challenge.other.example.org", Content: "x.example.edu", TTL: 60})
	})
	check(cred, "other.example.org")
	if it := f.check(sbxA, "pa", certHosted)[0]; it.State != dnsnames.Ready {
		t.Errorf("another name is taken: %+v", it)
	}
}

// proved has the portal believe that a token proved so long ago that it may write its zones.
func (f *certNamesFixture) proved(cred, ago string) {
	f.t.Helper()
	if _, err := f.db.Pool.Exec(f.t.Context(), `UPDATE "dnsCredential" SET doc=jsonb_set(doc, '{zones}', (SELECT jsonb_agg(z || jsonb_build_object('editable', true, 'checkedAt', now()-$2::text::interval))
	 FROM jsonb_array_elements(doc->'zones') z)) WHERE id=$1`, cred, ago); err != nil {
		f.t.Fatal(err)
	}
}

// The right to write goes from a token, the project's or the site's, which one renewal finds out in the end: before the order when the last
// proof is some minutes old, and else by the write that is refused. From then on nothing is ordered, and the form does not say that all is well.
func TestARightToWriteThatWent(t *testing.T) {
	f := newCertNamesFixture(t)
	ctx := t.Context()
	code, out := f.admin(http.MethodGet, "/admin/dns-credentials", "")
	site := hostedData[[]dnsCredView](t, code, out)[0].ID
	target := f.check(sbxA, "pa", certAway)[0].Values[2].Value
	f.set(func() { f.public["_acme-challenge."+certAway] = target })
	for _, c := range []struct{ name, cred, token, zone, reason string }{
		{certHosted, f.token0(), cfGood, "z1", "The zone example.org takes no record for " + certHosted + " now. DNS token main may not change its records"},
		{certAway, site, cfNext, "z2", "This cloud cannot write the record for " + certAway + " into its own DNS zone now"},
	} {
		made := f.order("at-"+c.zone, c.name)
		if made.Status != "ACTIVE" {
			t.Fatalf("%s: %+v", c.name, made)
		}
		may := func(write bool) {
			f.cf.Set(func(s *cftest.Server) { s.Tokens[c.token] = cftest.Token{Zones: []string{c.zone}, ReadOnly: !write} })
		}
		held := func(what string, generation, started int) {
			t.Helper()
			v := f.view(made.ID)
			if n := f.started(made.ID, generation); v.Status != "WAITING" || !strings.Contains(v.Reason, c.reason) || v.Generation != generation || n != started {
				t.Errorf("%s, %s: %+v, %d orders began", c.name, what, v, n)
			}
			if it := f.check(sbxA, "pa", c.name)[0]; it.State != dnsnames.Waiting || !strings.Contains(it.Title, c.reason) {
				t.Errorf("%s, %s: the form: %+v", c.name, what, it)
			}
		}

		// The last proof is of this moment, so the order begins. The refused write is the last one.
		may(false)
		f.proved(c.cred, "1 second")
		f.renew(made.ID)
		if v := f.view(made.ID); v.Status != "RENEW_FAILED" || f.started(made.ID, 1) != 1 || len(v.Items) != 1 || !strings.Contains(v.Items[0].Title, c.reason) {
			t.Errorf("%s, a write was refused: %+v, %d orders began", c.name, v, f.started(made.ID, 1))
		}
		if it := f.check(sbxA, "pa", c.name)[0]; it.State != dnsnames.Waiting || !strings.Contains(it.Title, c.reason) {
			t.Errorf("%s, a write was refused: the form: %+v", c.name, it)
		}
		for range 2 {
			f.again(made.ID)
			held("after the refused write", 1, 1)
		}
		may(true)
		f.proved(c.cred, "1 second")
		f.again(made.ID)
		if v := f.view(made.ID); v.Status != "ACTIVE" || v.Generation != 2 {
			t.Fatalf("%s, the right is back: %+v", c.name, v)
		}
		may(false)
		f.proved(c.cred, "10 minutes")
		f.renew(made.ID)
		held("the last proof is some minutes old", 2, 0)
		may(true)
		f.proved(c.cred, "1 second")
		f.again(made.ID)
		if v := f.view(made.ID); v.Status != "ACTIVE" || v.Generation != 3 {
			t.Fatalf("%s, the right is back again: %+v", c.name, v)
		}
	}

	// Another order asks the same token at this moment: this one waits for the answer.
	f.proved(site, "10 minutes")
	if _, err := f.db.C("dnsCredential").SetByID(ctx, site, pgdoc.M{"busyUntil": time.Now().Add(time.Minute), "claim": "another"}, nil); err != nil {
		t.Fatal(err)
	}
	code, out = f.call(sbxA, http.MethodPost, "/project/pa/certificates", map[string]any{"name": "given", "acme": map[string]any{"names": []string{certGiven}}})
	given := hostedData[certIssueView](t, code, out)
	if did, err := f.engine.RunOnce(ctx); !did || err == nil || f.started(given.ID, 0) != 0 {
		t.Errorf("an order began while its token was asked: %v %v", did, err)
	}
	for _, q := range []string{`UPDATE "dnsCredential" SET doc=doc-'busyUntil'-'claim'`, `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`} {
		if _, err := f.db.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if f.drain(); f.view(given.ID).Status != "ACTIVE" {
		t.Errorf("the token is free: %+v", f.view(given.ID))
	}

	// An order that waits for something else does not start, and writes no test record each time it looks.
	f.proved(f.token0(), "10 minutes")
	writes := func() (n int) {
		f.cf.Set(func(s *cftest.Server) {
			for _, call := range s.Calls {
				if strings.HasPrefix(call, http.MethodPost) {
					n++
				}
			}
		})
		return n
	}
	before := writes()
	if v := f.order("waits", certHosted, "mail.example.edu"); v.Status != "WAITING" || writes() != before {
		t.Errorf("%d writes at Cloudflare: %+v", writes()-before, v)
	}

	// One token opens two domains: each of them is asked about.
	f.cf.Set(func(s *cftest.Server) {
		s.Zones = append(s.Zones, cftest.Zone{ID: "z3", Name: "example.info", Status: "active"})
		s.Tokens[cfGood] = cftest.Token{Zones: []string{"z1", "z3"}}
	})
	code, out = f.connect(sbxA, "pa", "example.info", f.token0())
	hostedData[cloud.CloudResource](t, code, out)
	f.proved(f.token0(), "10 minutes")
	if v := f.order("two", certHosted, "shop.example.info"); v.Status != "ACTIVE" {
		t.Errorf("two domains: %+v", v)
	}
	var n int
	if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM "dnsCredential", jsonb_array_elements(doc->'zones') z WHERE id=$1 AND (z->>'checkedAt')::timestamptz > now()-interval '5 minutes'`, f.token0()).Scan(&n); err != nil || n != 2 {
		t.Errorf("%d of two domains were asked about, %v", n, err)
	}
}

// token0 is the id of the token that example.org is connected with.
func (f *certNamesFixture) token0() string {
	return f.hostedFixture.zone(f.zone)["credentialId"].(string)
}

// A zone that the domain does not ask is no way: no order begins, and the page says what to do, with the CNAME record as the other way.
func TestAZoneThatIsNotServed(t *testing.T) {
	f := newCertNamesFixture(t)
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "idle", "projectId": "pa", "serviceId": "dns", "externalId": "example.io.", "type": cloud.TypeDNSZone})
	if _, err := f.pdns.Create(t.Context(), "pa", "example.io"); err != nil {
		t.Fatal(err)
	}
	const name = "shop.example.io"
	f.set(func() { f.ns["example.io"] = "ns.elsewhere.example.com" })
	made := f.order("idle", name)
	if made.Status != "WAITING" || f.started(made.ID, 0) != 0 || !strings.Contains(made.Reason, "example.io is a DNS zone of this project, but the domain does not use its name servers") || len(made.Items) != 1 {
		t.Fatalf("%+v", made)
	}
	it := made.Items[0]
	if it.Kind != "cname" || !strings.Contains(it.Message, "set the name servers ns.example.net in place of ns.elsewhere.example.com") || len(it.Values) != 3 || !strings.HasSuffix(it.Values[2].Value, ".acme.apps.example.net") {
		t.Errorf("what is to do: %+v", it)
	}
	// Each of the two makes it a way, and the page that sees it has the order go on.
	for what, done := range map[string]func(){"the name servers": func() { f.ns["example.io"] = "ns.example.net" }, "the record": func() { f.public["_acme-challenge."+name] = it.Values[2].Value }} {
		f.set(done)
		if it := f.check(sbxA, "pa", name)[0]; it.State != dnsnames.Ready {
			t.Errorf("%s: %+v", what, it)
		}
		f.set(func() { f.ns["example.io"] = ""; delete(f.public, "_acme-challenge."+name) })
	}
	f.set(func() { f.public["_acme-challenge."+name] = it.Values[2].Value })
	if _, err := f.db.Pool.Exec(t.Context(), `UPDATE "certificateOrder" SET doc=jsonb_set(doc, '{triedAt}', to_jsonb(now()-interval '1 minute')) WHERE doc->>'certificateId'=$1`, made.ID); err != nil {
		t.Fatal(err)
	}
	if v := f.view(made.ID); v.Status != "WAITING" || len(v.Items) != 0 {
		t.Errorf("the record was just added: %+v", v)
	}
	if f.drain(); f.view(made.ID).Status != "ACTIVE" {
		t.Errorf("nobody told the order: %+v", f.view(made.ID))
	}

	// A connected domain whose name servers were not changed yet.
	f.cf.Set(func(s *cftest.Server) { s.Zones[0].Status = "pending" })
	code, out := f.connect(sbxA, "pa", "example.org", f.token0())
	hostedData[cloud.CloudResource](t, code, out)
	if it := f.check(sbxA, "pa", certHosted)[0]; it.State != dnsnames.Waiting || !strings.Contains(it.Message, "set the name servers ada.ns.example.com, bob.ns.example.com") {
		t.Errorf("a domain that Cloudflare does not serve yet: %+v", it)
	}
	f.set(func() { f.ns["example.org"] = "bob.ns.example.com" })
	if it := f.check(sbxA, "pa", certHosted)[0]; it.State != dnsnames.Ready {
		t.Errorf("the name servers are changed, and Cloudflare has not looked yet: %+v", it)
	}
}

// Neither the check of a certificate's names nor its page lets a project have the public resolvers, and Cloudflare with the site's token, asked
// as often as it likes.
func TestAProjectAsksThePublicDNSWithinLimits(t *testing.T) {
	f := newCertNamesFixture(t)
	path := func(proj string) string { return "/project/" + proj + "/certificates/check" }
	ask := map[string]any{"names": []string{certAway}}
	for {
		if _, err := f.db.C("dns_lookup").DeleteMany(t.Context(), pgdoc.M{}); err != nil {
			t.Fatal(err)
		}
		minute, allowed := time.Now().Unix()/60, 0
		f.questions.Store(0)
		f.cf.Set(func(s *cftest.Server) { s.Calls = nil })
		for range 30 {
			switch code, out := f.call(sbxA, http.MethodPost, path("pa"), ask); code {
			case http.StatusOK:
				allowed++
			case http.StatusTooManyRequests:
			default:
				t.Fatalf("%d %s", code, out)
			}
		}
		asked, calls := f.questions.Load(), 0
		f.cf.Set(func(s *cftest.Server) { calls = len(s.Calls); s.Calls = nil })
		other, out := f.call(sbxB, http.MethodPost, path("pb"), ask)
		lookup, body := f.call(sbxA, http.MethodPost, "/project/pa/dns-lookup", map[string]string{"name": certAway})
		if time.Now().Unix()/60 != minute { // a new minute, and a new count
			continue
		}
		if allowed != 20 || asked != 20 {
			t.Errorf("%d checks and %d questions in a minute, with %d calls of Cloudflare", allowed, asked, calls)
		}
		if other != http.StatusOK || lookup == http.StatusTooManyRequests {
			t.Errorf("another project: %d %s; a lookup of the same one: %d %s", other, out, lookup, body)
		}
		break
	}

	// The page of three certificates of twenty names each that wait for a record.
	ids := []string{}
	for i := range 3 {
		var names []string
		for n := range 20 {
			names = append(names, fmt.Sprintf("n%d.c%d.example.edu", n, i))
		}
		made := f.order(fmt.Sprint("many-", i), names...)
		if made.Status != "WAITING" || len(made.Items) != 20 {
			t.Fatalf("%s with %d items", made.Status, len(made.Items))
		}
		ids = append(ids, made.ID)
	}
	f.h.DNSNames().Lately = time.Hour
	f.questions.Store(0)
	for range 30 {
		code, out := f.call(sbxA, http.MethodGet, "/project/pa/certificates", nil)
		for _, c := range hostedData[[]certIssueView](t, code, out) {
			if len(c.Items) != 20 || strings.Contains(c.Items[0].Message, "no DNS resolver answered") {
				t.Fatalf("%s: %+v", c.Name, c.Items)
			}
		}
	}
	f.view(ids[0])
	if n := f.questions.Load(); n > 60 {
		t.Errorf("30 reads of the page made %d questions", n)
	}
}

// The operator gives up the site's zone, or names another, while a proof stands in it: that waits for the minutes of the order. A proof that
// cannot be taken out does not hold him for longer.
func TestTheSiteZoneIsKeptWhileAProofStandsInIt(t *testing.T) {
	f := newCertNamesFixture(t)
	ctx := t.Context()
	site := f.cf.Dump("z2")
	dns := project.CertificateDNS{Tokens: f.creds, Names: f.h.DNSNames()}
	name := "_acme-challenge." + certGiven
	save := func(config string) int {
		code, _ := f.admin(http.MethodPut, "/admin/service/hosted", `{"config":`+config+`}`)
		return code
	}
	code, out := f.admin(http.MethodGet, "/admin/dns-credentials", "")
	cred := hostedData[[]dnsCredView](t, code, out)[0].ID
	other := `{"siteZone":"apps.example.org","credentialId":"` + cred + `"}`
	f.cf.Set(func(s *cftest.Server) { s.Tokens[cfNext] = cftest.Token{Zones: []string{"z1", "z2"}} })
	if code, out := f.admin(http.MethodPost, "/admin/dns-credentials/"+cred+"/check", "{}"); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	if err := dns.AddTXT(ctx, "pa", "cert/x", "", name, "v"); err != nil {
		t.Fatal(err)
	}
	if a, b := save(`{"siteZone":"","credentialId":""}`), save(other); a != http.StatusConflict || b != http.StatusConflict {
		t.Errorf("given up while a proof stands there: %d, changed: %d", a, b)
	}
	if code := save(`{"siteZone":"app2.example.net","credentialId":"` + cred + `"}`); code != http.StatusOK {
		t.Errorf("another ending in the same zone: %d", code)
	}
	if err := dns.RemoveTXT(ctx, "pa", "cert/x", "", name, "v"); err != nil || f.cf.Dump("z2") != site {
		t.Errorf("%v, the zone has %s", err, f.cf.Dump("z2"))
	}
	if code := save(other); code != http.StatusOK {
		t.Errorf("changed after it: %d", code)
	}
	if code := save(`{"siteZone":"apps.example.net","credentialId":"` + cred + `"}`); code != http.StatusOK {
		t.Fatalf("back: %d", code)
	}

	if err := dns.AddTXT(ctx, "pa", "cert/x", "", name, "v"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("dns_name").SetFields(ctx, pgdoc.M{"type": "TXT"}, pgdoc.M{"createdAt": time.Now().Add(-2 * time.Hour)}, nil); err != nil {
		t.Fatal(err)
	}
	if code := save(`{"siteZone":"","credentialId":""}`); code != http.StatusOK {
		t.Errorf("a proof that is stuck keeps him for good: %d", code)
	}

	// The zone goes with its provider too.
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "names", "name": "names", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dns-hosted", "siteZone": "apps.example.net", "credentialId": cred, "siteDomain": pgdoc.M{"zoneId": "z2", "name": "example.net"}}})
	if err := dns.AddTXT(ctx, "pa", "cert/y", "", name, "w"); err != nil {
		t.Fatal(err)
	}
	if code, out := f.admin(http.MethodDelete, "/admin/service/names", ""); code != http.StatusConflict {
		t.Errorf("the provider goes with a proof in its zone: %d %s", code, out)
	}
	if err := dns.RemoveTXT(ctx, "pa", "cert/y", "", name, "w"); err != nil {
		t.Fatal(err)
	}
	if code, out := f.admin(http.MethodDelete, "/admin/service/names", ""); code != http.StatusOK {
		t.Errorf("the provider: %d %s", code, out)
	}
}

// An app keeps the site's zone for as long as its name is there, also while the name is being taken out: nobody could do that afterwards, and
// the name would go on leading to an address that somebody else gets.
func TestTheSiteZoneIsKeptWhileAnAppHasANameInIt(t *testing.T) {
	f := newCertNamesFixture(t)
	ctx := t.Context()
	before := f.cf.Dump("z2")
	code, out := f.admin(http.MethodGet, "/admin/dns-credentials", "")
	cred := hostedData[[]dnsCredView](t, code, out)[0].ID
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "names", "name": "names", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dns-hosted"}})
	set := func(id, config string) (int, string) {
		return f.admin(http.MethodPut, "/admin/service/"+id, `{"config":`+config+`}`)
	}
	const none = `{"siteZone":"","credentialId":""}`
	same := `{"siteZone":"apps.example.net","credentialId":"` + cred + `"}`
	const name = "blog.apps.example.net"
	names := f.h.DNSNames()
	if items, err := names.Ensure(ctx, dnsnames.Site, "app/row", []dnsnames.Want{{FQDN: name, Type: "A", Values: []string{"192.0.2.9"}}}); err != nil || items[0].State != dnsnames.Ready {
		t.Fatalf("%+v %v", items, err)
	}
	refused := func(what string) {
		t.Helper()
		if code, out := set("hosted", none); code != http.StatusConflict || !strings.Contains(out, name) {
			t.Errorf("%s: the zone is cleared: %d %s", what, code, out)
		}
	}
	refused("installed")
	// Another provider opens the zone too: then it can be left here, and not there.
	if code, out := set("names", same); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	// It does not count when the names engine has no use for it.
	providers := f.db.C("externalService")
	for field, v := range map[string][2]any{"type": {"OTHER", externalservice.TypeCloud}, "config.siteZone": {"", "apps.example.net"}, "config.credentialId": {"gone", cred}} {
		if _, err := providers.SetByID(ctx, "names", pgdoc.M{field: v[0]}, nil); err != nil {
			t.Fatal(err)
		}
		refused("beside one without its " + field)
		if _, err := providers.SetByID(ctx, "names", pgdoc.M{field: v[1]}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var token dnsnames.Credential
	if _, err := f.creds.Store.Get(ctx, cred, &token); err != nil {
		t.Fatal(err)
	}
	readOnly := token
	readOnly.Zones = slices.Clone(token.Zones)
	for i := range readOnly.Zones {
		readOnly.Zones[i].Editable = false
	}
	if _, err := f.creds.Store.Replace(ctx, cred, &readOnly); err != nil {
		t.Fatal(err)
	}
	refused("beside one that may not write")
	if _, err := f.creds.Store.Replace(ctx, cred, &token); err != nil {
		t.Fatal(err)
	}
	// Its token is replaced: the new one counts once it has proved that it writes this zone, not one that sees another domain alone.
	const other = "othr0123456789othr0123456789othr01234567"
	f.cf.Set(func(s *cftest.Server) { s.Tokens[other] = cftest.Token{Zones: []string{"z1", "z2"}} })
	code, out = f.admin(http.MethodPost, "/admin/dns-credentials", `{"name":"second","provider":"cloudflare","token":"`+other+`"}`)
	secondID := hostedData[dnsCredView](t, code, out).ID
	if code, out := set("names", `{"siteZone":"apps.example.net","credentialId":"`+secondID+`"}`); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	for _, zones := range [][]string{{"z1"}, {"z1", "z2"}} {
		f.cf.Set(func(s *cftest.Server) { s.Tokens[other] = cftest.Token{Zones: zones} })
		if code, out := f.admin(http.MethodPut, "/admin/dns-credentials/"+secondID, `{"token":"`+other+`"}`); code != http.StatusOK {
			t.Fatalf("%d %s", code, out)
		}
		refused(fmt.Sprintf("beside one with a new token for %v", zones))
	}
	if code, out := f.admin(http.MethodPost, "/admin/dns-credentials/"+secondID+"/check", `{"name":"apps.example.net"}`); code != http.StatusOK || !strings.Contains(out, `"ok":true`) {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := set("hosted", none); code != http.StatusOK {
		t.Errorf("beside one that proved it: %d %s", code, out)
	}
	if code, out := set("hosted", same); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	if code, out := set("names", none); code != http.StatusOK {
		t.Errorf("one of two providers: %d %s", code, out)
	}
	// The app is deleted while Cloudflare does not answer.
	f.cf.Set(func(s *cftest.Server) { s.Down = true })
	_ = names.Release(ctx, dnsnames.Site, "app/row")
	f.cf.Set(func(s *cftest.Server) { s.Down = false })
	if held, err := names.Held(ctx, dnsnames.Site, "app/row"); err != nil || len(held) != 1 {
		t.Fatalf("%+v %v", held, err)
	}
	refused("being taken out")
	if err := names.Release(ctx, dnsnames.Site, "app/row"); err != nil || f.cf.Dump("z2") != before {
		t.Fatalf("%v, the zone has %s", err, f.cf.Dump("z2"))
	}
	// The domain has left Cloudflare for good: the documented way, for each name by itself and once its record is gone.
	const second = "shop.apps.example.net"
	for owner, n := range map[string]string{"app/row": name, "app/row2": second} {
		if _, err := names.Ensure(ctx, dnsnames.Site, owner, []dnsnames.Want{{FQDN: n, Type: "A", Values: []string{"192.0.2.9"}}}); err != nil {
			t.Fatal(err)
		}
	}
	docs, err := os.ReadFile("../../docs/cloud-integration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, steps, _ := strings.Cut(string(docs), "**If the domain is gone from Cloudflare for good,**")
	var sql []string // list, stop the DNS work, forget
	for range 3 {
		var block string
		_, steps, _ = strings.Cut(steps, "```sql\n")
		block, steps, _ = strings.Cut(steps, "```")
		sql = append(sql, strings.ReplaceAll(block, "ZONE", "z2"))
	}
	left := func() map[string]string { // name → id
		t.Helper()
		rows, err := f.db.Pool.Query(ctx, sql[0])
		if err != nil {
			t.Fatalf("%s: %v", sql[0], err)
		}
		found, err := pgx.CollectRows(rows, pgx.RowToMap)
		if err != nil {
			t.Fatalf("%s: %v", sql[0], err)
		}
		out := map[string]string{}
		for _, r := range found {
			if !strings.Contains(fmt.Sprint(r["written"]), "192.0.2.9") {
				t.Errorf("without its address: %v", r)
			}
			out[r["name"].(string)] = r["id"].(string)
		}
		return out
	}
	if got := left(); len(got) != 2 || got[name] == "" || got[second] == "" {
		t.Fatalf("listed: %v", got)
	}
	session, err := f.db.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release()
	free := func() (ok bool) { // for the DNS work of the portal
		t.Helper()
		if err := f.db.Pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock_shared(hashtext($1))`, dnsnames.SiteNames).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for i, n := range []string{name, second} {
		if code, out := set("hosted", none); code != http.StatusConflict {
			t.Errorf("%d names forgotten: %d %s", i, code, out)
		}
		f.cf.Set(func(s *cftest.Server) { // the operator, where the domain is served now
			s.Records["z2"] = slices.DeleteFunc(s.Records["z2"], func(r cftest.Record) bool { return r.Name == n })
		})
		if strings.Contains(f.cf.Dump("z2"), n) {
			t.Fatalf("%s still stands: %s", n, f.cf.Dump("z2"))
		}
		id := left()[n]
		for step, block := range sql[1:] {
			if _, err := session.Exec(ctx, strings.ReplaceAll(block, "'ID'", "'"+id+"'"), pgx.QueryExecModeSimpleProtocol); err != nil {
				t.Fatalf("%s: %v", block, err)
			}
			if free() != (step == 1) {
				t.Errorf("%s: step %d, the DNS work can run: %t", n, step, step == 0)
			}
		}
		if got := left(); len(got) != 1-i || got[n] != "" {
			t.Fatalf("after %s: %v", n, got)
		}
	}
	if f.cf.Dump("z2") != before {
		t.Errorf("the zone has %s", f.cf.Dump("z2"))
	}
	if code, out := set("hosted", none); code != http.StatusOK {
		t.Errorf("after the apps: %d %s", code, out)
	}
}

// A save moves the site zone while the provider is being deleted: the delete goes by the zone that the save stored.
func TestTheDeleteOfAProviderSeesASiteZoneThatIsBeingSaved(t *testing.T) {
	f := newCertNamesFixture(t)
	ctx := t.Context()
	providers := f.db.C("externalService")
	// No project has this one.
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "names", "name": "names", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "dns-hosted", "siteZone": "apps.example.com", "credentialId": "c", "siteDomain": pgdoc.M{"zoneId": "z8", "name": "example.com"}}})
	type answer struct {
		code int
		out  string
	}
	done := make(chan answer, 1)
	if err := f.db.WithTx(ctx, func(tx context.Context) error {
		if found, err := providers.GetForUpdate(tx, "names", new(pgdoc.M)); err != nil || !found {
			return fmt.Errorf("%t %w", found, err)
		}
		go func() {
			code, out := f.admin(http.MethodDelete, "/admin/service/names", "")
			done <- answer{code, out}
		}()
		waitFor(t, "the delete to wait for the row", func() bool {
			var n int
			err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%externalService%'`).Scan(&n)
			return err == nil && n > 0
		})
		if _, err := providers.SetByID(tx, "names", pgdoc.M{"config.siteDomain": pgdoc.M{"zoneId": "z9", "name": "example.com"}}, nil); err != nil {
			return err
		}
		_, err := f.db.C("dns_name").InsertOne(tx, dnsnames.Name{ID: "blog", Zone: dnsnames.HostedKey("z9"), ProjectID: dnsnames.Site, Owner: "app/row",
			FQDN: "blog.example.com", Type: "A", Want: []string{"192.0.2.9"}, State: dnsnames.Ready})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.code != http.StatusConflict || !strings.Contains(got.out, "blog.example.com") {
		t.Errorf("the delete: %d %s", got.code, got.out)
	}
}

// What was sent to a real server arrives after the portal gave up waiting for the answer, as it was sent: the whole set.
func TestALateWriteAtARealPowerDNS(t *testing.T) {
	f := newCertNamesFixture(t)
	ctx := t.Context()
	real, err := url.Parse(f.pdns.URL)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	hold, held := false, []func(){}
	proxy := httputil.NewSingleHostReverseProxy(real)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodPatch || !hold {
			proxy.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		held = append(held, func() {
			late := httptest.NewRequest(http.MethodPatch, r.URL.String(), bytes.NewReader(body))
			late.Header = r.Header.Clone()
			got := httptest.NewRecorder()
			if proxy.ServeHTTP(got, late); got.Code != http.StatusNoContent {
				t.Errorf("the late write: %d %s", got.Code, got.Body)
			}
		})
		panic(http.ErrAbortHandler) // no answer
	}))
	defer front.Close()
	if _, err := f.db.C("externalService").SetByID(ctx, "dns", pgdoc.M{"config.apiUrl": front.URL}, nil); err != nil {
		t.Fatal(err)
	}
	dns := project.CertificateDNS{Tokens: f.creds, Names: f.h.DNSNames()}
	name := "_acme-challenge." + certHere
	silent := func(on bool) { mu.Lock(); defer mu.Unlock(); hold = on }
	edit := func(ttl int, texts ...string) (int, string) {
		return f.call(sbxA, http.MethodPost, "/project/pa/cloud/here/action", map[string]any{"action": "SET_RECORD",
			"data": map[string]any{"name": "_acme-challenge", "type": "TXT", "ttl": ttl, "records": texts}})
	}
	if code, out := edit(600, `"his"`); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	before := f.here()
	// The two proofs of a domain and the wildcard below it. The second has no answer.
	if err := dns.AddTXT(ctx, "pa", "cert/x", "", name, "one"); err != nil {
		t.Fatal(err)
	}
	silent(true)
	if err := dns.AddTXT(ctx, "pa", "cert/x", "", name, "two"); err == nil {
		t.Fatal("no error")
	}
	silent(false)
	for _, v := range []string{"one", "two"} {
		_ = dns.RemoveTXT(ctx, "pa", "cert/x", "", name, v)
	}
	if code, out := edit(900, `"new"`); code != http.StatusConflict || !strings.Contains(out, "may still arrive") {
		t.Errorf("an edit that would be taken back: %d %s", code, out)
	}
	for _, arrive := range held {
		arrive()
	}
	if got := f.here(); len(held) != 1 || !strings.Contains(got, "one") || !strings.Contains(got, "two") {
		t.Fatalf("%d writes were held; the zone has %s", len(held), got)
	}
	for _, v := range []string{"one", "two"} {
		if err := dns.RemoveTXT(ctx, "pa", "cert/x", "", name, v); err != nil {
			t.Error(err)
		}
	}
	if got := f.here(); got != before {
		t.Errorf("left: %s", got)
	}
	if code, out := edit(900, `"new"`); code != http.StatusOK {
		t.Errorf("the edit: %d %s", code, out)
	}
	if n, err := f.db.C("dns_name").Count(ctx, pgdoc.M{"type": "TXT"}); err != nil || n != 0 {
		t.Errorf("%d rows are left, %v", n, err)
	}
}

// The API is killed while the authority looks at a proof in the site's zone. The next process ends that try, and nothing of either is left.
func TestCertificateOrderKilledInTheSitesZone(t *testing.T) {
	f := newCertNamesFixture(t)
	here, hosted, site := f.here(), f.cf.Dump("z1"), f.cf.Dump("z2")
	reached, goOn := make(chan struct{}), make(chan struct{})
	var froze atomic.Bool
	f.set(func() {
		f.asked = func(name string) {
			if name == "_acme-challenge."+certGiven && !froze.Swap(true) {
				close(reached)
				<-goOn
			}
		}
	})
	code, out := f.call(sbxA, http.MethodPost, "/project/pa/certificates", map[string]any{"name": "given", "acme": map[string]any{"names": []string{certGiven}}})
	made := hostedData[certIssueView](t, code, out)
	frozen := make(chan error, 1)
	go func() { _, err := f.engine.RunOnce(context.Background()); frozen <- err }()
	<-reached
	if f.cf.Dump("z2") == site {
		t.Fatal("no value stands there")
	}
	if _, err := f.db.Pool.Exec(t.Context(), `UPDATE durable_job SET lease_until=clock_timestamp()-interval '1 second' WHERE state='running'`); err != nil {
		t.Fatal(err)
	}
	f.drain()
	if v := f.view(made.ID); v.Generation != 1 {
		t.Errorf("the next process: %+v", v)
	}
	close(goOn)
	<-frozen
	// The order looks once more when the write can arrive no more. The names engine may have forgotten it by then, and that is no failure.
	for _, q := range []string{`DELETE FROM dns_name WHERE doc->>'type'='TXT'`, `UPDATE durable_job SET next_at=clock_timestamp() WHERE state='pending'`,
		`UPDATE "certificateOrder" SET doc=jsonb_set(doc, '{txt,0,landsUntil}', to_jsonb(clock_timestamp()-interval '1 second')) WHERE doc ? 'txt'`} {
		if _, err := f.db.Pool.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	f.drain()
	if n, err := f.db.C("certificateOrder").Count(t.Context(), pgdoc.M{"txt": pgdoc.M{"$exists": true}}); err != nil || n != 0 {
		t.Errorf("%d orders still name a value, %v", n, err)
	}
	if a, b, c := f.here(), f.cf.Dump("z1"), f.cf.Dump("z2"); a != here || b != hosted || c != site {
		t.Errorf("left:\n%s\n%s\n%s", a, b, c)
	}
}
