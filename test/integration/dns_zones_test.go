//go:build integration

package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/mcp"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The versions zones are proved on: that of Debian 13 and the release line before it.
var powerDNSImages = map[string]string{
	"4.9.18": "powerdns/pdns-auth-49:4.9.18@sha256:b2088f8bd0099a27a56b84837ae21ebbb45f83345bef34c55f63890148288f93",
	"4.8.5":  "powerdns/pdns-auth-48:4.8.5@sha256:fa976e8b0dd37ba07eb34c46303c35f7a85602255be7e239c49b3a494b9fefe3",
}

// startPowerDNS runs a real, empty server and returns a client of it whose only name server is that server, and a
// resolver that asks it over DNS.
func startPowerDNS(t *testing.T, image string, settings ...string) (*powerdns.Service, *net.Resolver) {
	t.Helper()
	pullImage(t, image)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image: image, ExposedPorts: []string{"8081/tcp", "53/tcp"},
		Cmd: append([]string{"--api=yes", "--api-key=test-key", "--webserver-address=0.0.0.0", "--webserver-allow-from=0.0.0.0/0"}, settings...),
		WaitingFor: wait.ForHTTP("/api/v1/servers/localhost").WithPort("8081/tcp").WithHeaders(map[string]string{"X-API-Key": "test-key"}).
			WithStartupTimeout(90 * time.Second),
	}})
	testcontainers.CleanupContainer(t, c)
	if err != nil {
		t.Fatal(err)
	}
	api, err := c.PortEndpoint(ctx, "8081/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	dns, err := c.PortEndpoint(ctx, "53/tcp", "")
	if err != nil {
		t.Fatal(err)
	}
	s, err := powerdns.New(api, "", "test-key", []string{"127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	_, s.DNSPort, _ = net.SplitHostPort(dns)
	return s, &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", dns)
	}}
}

// soaOf reads a zone's SOA through the server's own API: Records leaves it out.
func soaOf(t *testing.T, s *powerdns.Service, zone string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+"/api/v1/servers/localhost/zones/"+zone, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-API-Key", s.APIKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var z powerdns.Zone
	if err := json.NewDecoder(res.Body).Decode(&z); err != nil {
		t.Fatal(err)
	}
	for _, r := range z.RRSets {
		if r.Type == "SOA" {
			return r.Records[0].Content
		}
	}
	return ""
}

func TestZonesOnARealPowerDNS(t *testing.T) {
	for version, image := range powerDNSImages {
		t.Run(version, func(t *testing.T) {
			s, resolver := startPowerDNS(t, image)
			ctx := t.Context()
			checks := func(want string) {
				t.Helper()
				got, rows, err := s.Test(ctx)
				var out []string
				for _, c := range rows {
					out = append(out, c.ID+"="+c.Status)
				}
				if err != nil || got != version || strings.Join(out, " ") != want {
					t.Errorf("connection test: %q %+v %v\nwant %s", got, rows, err, want)
				}
			}
			checks("api=ok soa-default=warn name-servers=warn")

			z, err := s.Create(ctx, "p1", "Shop.Example.org")
			if err != nil || z.Name != "shop.example.org." {
				t.Fatalf("create: %+v %v", z, err)
			}
			serial := time.Now().UTC().Format("20060102")
			soa := strings.Fields(soaOf(t, s, z.Name))
			if len(soa) != 7 || soa[0] != "127.0.0.1." || soa[1] != "hostmaster.shop.example.org." || len(soa[2]) != 10 || soa[2][:4] != serial[:4] ||
				!slices.Equal(soa[3:], []string{"10800", "3600", "604800", "3600"}) {
				t.Errorf("SOA %q", soa)
			}
			checks("api=ok soa-default=warn name-server:127.0.0.1=ok")

			// Every type a customer may write, as the server gives it back.
			dkim := "v=DKIM1; k=rsa; p=" + strings.Repeat("MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8A", 12)
			for _, r := range []struct {
				name, typ string
				in, out   []string // out: nil when it comes back as sent
			}{
				{"@", "A", []string{"192.0.2.10", "192.0.2.11"}, nil},
				{"@", "AAAA", []string{"2001:db8::1"}, nil},
				{"@", "CAA", []string{`0 issue "letsencrypt.org"`}, nil},
				{"www", "CNAME", []string{"shop.example.org."}, nil},
				{"@", "MX", []string{"10 mail.shop.example.org.", "20 mail2.shop.example.org."}, nil},
				{"sub", "NS", []string{"ns1.example.net.", "ns2.example.net."}, nil},
				{"10", "PTR", []string{"mail.shop.example.org."}, nil},
				{"_imaps._tcp", "SRV", []string{"0 1 993 mail.shop.example.org."}, nil},
				{"@", "TXT", []string{"v=spf1 mx -all", `"quoted by the user"`}, []string{`"v=spf1 mx -all"`, `"quoted by the user"`}},
				{"dkim._domainkey", "TXT", []string{dkim}, []string{`"` + dkim + `"`}},
				{"*", "A", []string{"192.0.2.12"}, nil},
			} {
				if err := s.SetRecord(ctx, "p1", z.Name, r.name, r.typ, 300, r.in, nil); err != nil {
					t.Errorf("%s %s: %v", r.name, r.typ, err)
					continue
				}
				full, want := r.name+"."+z.Name, r.out
				if r.name == "@" {
					full = z.Name
				}
				if want == nil {
					want = r.in
				}
				rows, err := s.Records(ctx, "p1", z.Name)
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(rows, func(x powerdns.RRSet) bool { return x.Name == full && x.Type == r.typ })
				if i < 0 {
					t.Errorf("%s %s is not in the zone: %+v", full, r.typ, rows)
					continue
				}
				var got []string
				for _, x := range rows[i].Records {
					got = append(got, x.Content)
				}
				slices.Sort(got)
				slices.Sort(want)
				if rows[i].TTL != 300 || !slices.Equal(got, want) {
					t.Errorf("%s %s: TTL %d, %q, want %q", full, r.typ, rows[i].TTL, got, want)
				}
			}
			// One string of a TXT record holds 255 bytes. The server splits a longer value itself, and a client joins it.
			if txt, err := resolver.LookupTXT(ctx, "dkim._domainkey."+z.Name); err != nil || !slices.Equal(txt, []string{dkim}) {
				t.Errorf("the long TXT over DNS: %q %v", txt, err)
			}
			checks("api=ok soa-default=warn name-server:127.0.0.1=ok") // the serial moved with the edits, in both places

			for what, err := range map[string]error{
				"a taken name":       second(s.Create(ctx, "p2", z.Name)),
				"a child of another": second(s.Create(ctx, "p2", "a."+z.Name)),
				"another's records":  second(s.Records(ctx, "p2", z.Name)),
				"a missing zone":     second(s.Records(ctx, "p1", "none.example.org.")),
				"bad content":        s.SetRecord(ctx, "p1", z.Name, "bad", "A", 60, []string{"not an address"}, nil),
				"beside a CNAME":     s.SetRecord(ctx, "p1", z.Name, "www", "A", 60, []string{"192.0.2.1"}, nil),
			} {
				if !errors.Is(err, powerdns.ErrZone) {
					t.Errorf("%s: %v", what, err)
				}
			}
			if err := s.DeleteRecord(ctx, "p1", z.Name, "@", "MX", nil); err != nil {
				t.Error(err)
			}
			if rows, _ := s.Records(ctx, "p1", z.Name); slices.ContainsFunc(rows, func(x powerdns.RRSet) bool { return x.Type == "MX" }) {
				t.Error("the MX set is still there")
			}
			if err := s.Delete(ctx, "p2", z.Name); err != nil {
				t.Error(err)
			}
			if list, err := s.List(ctx, "p1"); err != nil || len(list) != 1 {
				t.Errorf("after another project's delete: %v %v", list, err)
			}
			if err := s.Delete(ctx, "p1", z.Name); err != nil {
				t.Error(err)
			}
			if all, err := s.All(ctx); err != nil || len(all) != 0 {
				t.Errorf("after the delete: %v %v", all, err)
			}
			s.APIKey = "wrong"
			if _, _, err := s.Test(ctx); err == nil || !strings.Contains(err.Error(), "refuses the API key") {
				t.Errorf("a wrong key: %v", err)
			}
		})
	}
	// What an operator set for his zones is what a new zone gets.
	t.Run("default-soa-content", func(t *testing.T) {
		s, _ := startPowerDNS(t, powerDNSImages["4.9.18"], "--default-soa-content=ns9.example.net dns.example.net 0 7200 900 1209600 300")
		if _, err := s.Create(t.Context(), "p1", "example.org"); err != nil {
			t.Fatal(err)
		}
		if soa := soaOf(t, s, "example.org."); !strings.HasPrefix(soa, "ns9.example.net. dns.example.net. ") || !strings.HasSuffix(soa, " 7200 900 1209600 300") {
			t.Errorf("SOA %q", soa)
		}
		if _, rows, err := s.Test(t.Context()); err != nil || rows[1].Status != "ok" {
			t.Errorf("connection test: %+v %v", rows, err)
		}
	})
}

func TestReverseZonesOnPowerDNS(t *testing.T) {
	for version, image := range powerDNSImages {
		t.Run(version, func(t *testing.T) {
			s, _ := startPowerDNS(t, image)
			ctx := t.Context()
			for _, zone := range []string{"2.0.192.in-addr.arpa.", "128/27.2.0.192.in-addr.arpa."} {
				owner := "130." + zone
				sets := []powerdns.RRSet{
					{Name: owner, Type: "PTR", Records: []powerdns.Record{{Content: "one.example.org."}, {Content: "two.example.org."}}},
					{Name: "131." + zone, Type: "PTR", Records: []powerdns.Record{{Content: "node.example.org."}}},
				}
				z, made, err := s.CreateReverse(ctx, "site", zone, sets)
				if err != nil || !made || z.Name != zone || z.Account != "proxcloud:site" {
					t.Fatalf("create %s: %+v, made=%t: %v", zone, z, made, err)
				}
				if soa := soaOf(t, s, z.ID); !strings.HasPrefix(soa, "127.0.0.1. hostmaster."+zone+" ") {
					t.Errorf("SOA %q", soa)
				}
				if err := s.AuthoritativeCheck(ctx, zone, []string{owner + " two.example.org one.example.org", "131." + zone + " node.example.org", "132." + zone}); err != nil {
					t.Errorf("seeded records of %s over DNS: %v", zone, err)
				}
				if _, err := s.Create(ctx, "p1", "child."+zone); !errors.Is(err, powerdns.ErrZone) {
					t.Errorf("child zone: %v", err)
				}
				if _, _, err := s.CreateReverse(ctx, "other", zone, nil); !errors.Is(err, powerdns.ErrZone) {
					t.Errorf("foreign owner: %v", err)
				}
				live, err := s.Records(ctx, "site", zone)
				ptr, _ := powerdns.Find(live, owner, "PTR")
				if err != nil || ptr.TTL != 300 || len(ptr.Records) != 2 {
					t.Fatalf("read %s: %+v %v", owner, ptr, err)
				}
				if err := s.SetRecord(ctx, "site", zone, owner, "PTR", 300, []string{"new.example.org."}, nil); err != nil {
					t.Fatal(err)
				}
				again, made, err := s.CreateReverse(ctx, "site", zone, sets)
				if err != nil || made {
					t.Fatalf("repeat: made=%t: %v", made, err)
				}
				if ptr, _ := powerdns.Find(again.RRSets, owner, "PTR"); len(ptr.Records) != 1 || ptr.Records[0].Content != "new.example.org." {
					t.Errorf("repeat replaced the live set: %+v", ptr)
				}
				if err := s.Delete(ctx, "site", zone); err != nil {
					t.Fatal(err)
				}
				if all, err := s.All(ctx); err != nil || len(all) != 0 {
					t.Fatalf("after delete: %+v %v", all, err)
				}
			}
			// A zone made by the operator without an account is not the site's to take.
			const zone = "2.0.192.in-addr.arpa."
			body := `{"name":"` + zone + `","kind":"Native","nameservers":["ns.example.org."]}`
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL+"/api/v1/servers/localhost/zones", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-API-Key", s.APIKey)
			req.Header.Set("Content-Type", "application/json")
			res, err := s.HTTP.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusCreated {
				t.Fatalf("operator create: %d", res.StatusCode)
			}
			if _, _, err := s.CreateReverse(ctx, "site", zone, nil); !errors.Is(err, powerdns.ErrZone) || !strings.Contains(err.Error(), "pdnsutil set-account "+zone+" proxcloud:site") {
				t.Errorf("unassigned zone: %v", err)
			}
		})
	}
}

func second[T any](_ T, err error) error { return err }

// A project has at most 50 zones. One that is over the limit keeps them and works with them; it only gets no new one.
func TestDNSZoneLimit(t *testing.T) {
	f := newDNSFixture(t)
	f.addProject(t, "p2")
	last := f.challenge(t, "p1", "dns", "last.example.org")
	over := f.challenge(t, "p1", "dns2", "over.example.org")
	for _, d := range []map[string]any{last, over} {
		f.publish(d)
	}
	f.verify(t, "p1", "dns", last)
	f.verify(t, "p1", "dns2", over)
	for i := range 49 {
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": fmt.Sprintf("z%d", i), "projectId": "p1", "serviceId": "dns", "externalId": fmt.Sprintf("z%d.example.com.", i), "type": cloud.TypeDNSZone})
	}
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "other", "projectId": "p1", "serviceId": "x", "externalId": "x", "type": cloud.TypeBucket})
	if code, body := f.create("p1", "dns", "last.example.org", last["id"].(string)); code != 200 {
		t.Fatalf("zone 50: %d %s", code, body)
	}
	if _, err := f.db.C("dns_ownership").DeleteByID(context.Background(), "create-budget:p1"); err != nil {
		t.Fatal(err)
	}
	// Counted over both providers, before the proof is spent and before the wait between two creates starts.
	if code, body := f.create("p1", "dns2", "over.example.org", over["id"].(string)); code != 409 || !strings.Contains(body, "50 is the most") {
		t.Fatalf("zone 51: %d %s", code, body)
	}
	if code, body := f.request(suspendedSub, "POST", "/project/p1/dns-ownership", map[string]string{"serviceId": "dns", "name": "more.example.org"}); code != 409 || !strings.Contains(body, "50 is the most") {
		t.Fatalf("a challenge at the limit: %d %s", code, body)
	}
	f.challenge(t, "p2", "dns", "free.example.org") // another project's count is its own
	if _, err := f.db.C("cloudResource").DeleteByID(context.Background(), "z0"); err != nil {
		t.Fatal(err)
	}
	if code, body := f.create("p1", "dns2", "over.example.org", over["id"].(string)); code != 200 {
		t.Fatalf("after one zone less, with the same proof: %d %s", code, body)
	}
}

// A create whose answer is lost counts from the moment it was sent, over all providers, and stops when its outcome is known.
func TestDNSZoneLimitCountsALostCreate(t *testing.T) {
	f := newDNSFixture(t)
	ctx := context.Background()
	proofs := map[string]map[string]any{}
	for name, svc := range map[string]string{"lost.example.org": "dns", "next.example.org": "dns2", "refused.example.org": "dns"} {
		proofs[name] = f.challenge(t, "p1", svc, name)
		f.publish(proofs[name])
		f.verify(t, "p1", svc, proofs[name])
	}
	for i := range 49 {
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": fmt.Sprintf("z%d", i), "projectId": "p1", "serviceId": "gone", "externalId": fmt.Sprintf("z%d.example.com.", i), "type": cloud.TypeDNSZone})
	}
	var answer atomic.Int32 // to a POST; a 504 comes after the server made the zone
	original := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status := int(answer.Load()); r.Method == http.MethodPost && status != 0 {
			if status == 504 {
				original.ServeHTTP(httptest.NewRecorder(), r)
			}
			w.WriteHeader(status)
			return
		}
		original.ServeHTTP(w, r)
	})
	create := func(svc, name string) (int, string) {
		t.Helper()
		if _, err := f.db.C("dns_ownership").DeleteByID(ctx, "create-budget:p1"); err != nil {
			t.Fatal(err)
		}
		return f.create("p1", svc, name, proofs[name]["id"].(string))
	}
	refused := func(when string) {
		t.Helper()
		if code, body := f.request(suspendedSub, "POST", "/project/p1/dns-ownership", map[string]string{"serviceId": "dns", "name": "more.example.org"}); code != 409 || !strings.Contains(body, "50 is the most") {
			t.Errorf("%s: a challenge: %d %s", when, code, body)
		}
		if code, body := create("dns2", "next.example.org"); code != 409 || !strings.Contains(body, "50 is the most") {
			t.Errorf("%s: a create: %d %s", when, code, body)
		}
	}
	age := func() {
		t.Helper()
		if _, err := f.db.C("dns_ownership").SetByID(ctx, proofs["lost.example.org"]["id"].(string), pgdoc.M{"unconfirmedAt": time.Now().Add(-25 * time.Hour), "createdAt": time.Now().Add(-25 * time.Hour)}, nil); err != nil {
			t.Fatal(err)
		}
	}

	// A refusal is an outcome: nothing is counted for it.
	answer.Store(422)
	if code, body := create("dns", "refused.example.org"); code != 409 || strings.Contains(body, "50 is the most") {
		t.Fatalf("a refused create: %d %s", code, body)
	}
	answer.Store(504)
	if code, body := create("dns", "lost.example.org"); code != 502 {
		t.Fatalf("a lost answer: %d %s", code, body)
	}
	answer.Store(0)
	refused("right after")
	age()
	refused("a day later, the zone is there")
	// Nor does it go with the history of old challenges, which the next challenge clears.
	z0 := pgdoc.M{"_id": "z0", "projectId": "p1", "serviceId": "gone", "externalId": "z0.example.com.", "type": cloud.TypeDNSZone}
	if _, err := f.db.C("cloudResource").DeleteByID(ctx, "z0"); err != nil {
		t.Fatal(err)
	}
	f.challenge(t, "p1", "dns", "more.example.org")
	mustInsert(t, f.db, "cloudResource", z0)
	refused("after the history is cleared")
	// A sync finds the zone: it counts once, by its row. One zone less makes room for one, not for two.
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "lost", "projectId": "p1", "serviceId": "dns", "externalId": "lost.example.org.", "type": cloud.TypeDNSZone})
	refused("after the sync")
	if _, err := f.db.C("cloudResource").DeleteByID(ctx, "z0"); err != nil {
		t.Fatal(err)
	}
	f.challenge(t, "p1", "dns", "more.example.org")
	mustInsert(t, f.db, "cloudResource", z0)
	// The zone is gone again, and the server says so.
	if _, err := f.db.C("cloudResource").DeleteByID(ctx, "lost"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	delete(f.zones, "lost.example.org.")
	f.mu.Unlock()
	if code, body := create("dns2", "next.example.org"); code != 200 {
		t.Fatalf("zone 50, after the lost one turned out not to exist: %d %s", code, body)
	}
	if n, err := f.db.C("dns_ownership").Count(ctx, pgdoc.M{"unconfirmedAt": pgdoc.M{"$exists": true}}); err != nil || n != 0 {
		t.Errorf("%d creates are still unconfirmed, %v", n, err)
	}
}

// Two providers of one server show the same zones: each counts once. Two servers count apart.
func TestDNSZoneLimitCountsAZoneOnce(t *testing.T) {
	f := newDNSFixture(t)
	for i := range 25 {
		name := fmt.Sprintf("z%d.example.org.", i)
		f.zones[name] = powerdns.Zone{ID: name, Name: name, Account: "proxcloud:p1"}
	}
	repo := cloud.NewRepo(f.db)
	job := syncjob.New(project.NewRepo(f.db), externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("test-key")), repo, nil)
	sync := func() {
		t.Helper()
		if _, err := job.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
		if rows, err := repo.FindByProjectAndType(t.Context(), "p1", cloud.TypeDNSZone); err != nil || len(rows) != 50 {
			t.Fatalf("%d rows, want 50 (%v)", len(rows), err)
		}
	}
	sync()
	d := f.challenge(t, "p1", "dns", "zone26.example.com")
	f.publish(d)
	f.verify(t, "p1", "dns", d)
	if code, body := f.create("p1", "dns", "zone26.example.com", d["id"].(string)); code != 200 {
		t.Fatalf("zone 26: %d %s", code, body)
	}
	delete(f.zones, "zone26.example.com.")
	other := httptest.NewServer(f.server.Config.Handler)
	t.Cleanup(other.Close)
	if _, err := f.db.C("externalService").SetFields(t.Context(), pgdoc.M{"_id": "dns2"}, pgdoc.M{"config.apiUrl": other.URL}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.C("cloudResource").DeleteMany(t.Context(), pgdoc.M{"externalId": "zone26.example.com."}); err != nil {
		t.Fatal(err)
	}
	sync()
	if code, body := f.request(suspendedSub, "POST", "/project/p1/dns-ownership", map[string]string{"serviceId": "dns", "name": "more.example.org"}); code != 409 {
		t.Errorf("25 zones on each of two servers: %d %s", code, body)
	}
}

// Reading the records of a zone needs what reading the project needs; the actions stay with those who may change it.
func TestDNSRecordsForReaders(t *testing.T) {
	f := newDNSFixture(t)
	f.addProject(t, "p2")
	const viewer = "viewer-sub"
	mustInsert(t, f.db, "roleDefinition", pgdoc.M{"organizationId": "o1", "name": "VIEWER", "permissions": []string{"project:cloud_resource:read"}})
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": viewer, "roles": []string{"VIEWER"}})
	// The two permissions are independent: a role made by hand can hold the one to change without the one to read.
	const writer = "writer-sub"
	mustInsert(t, f.db, "roleDefinition", pgdoc.M{"organizationId": "o1", "name": "WRITER", "permissions": []string{"project:cloud_resource:manage"}})
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": writer, "roles": []string{"WRITER"}})
	const nobody = "nobody-sub"
	mustInsert(t, f.db, "roleDefinition", pgdoc.M{"organizationId": "o1", "name": "BILLS", "permissions": []string{"project:read"}})
	mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": nobody, "roles": []string{"BILLS"}})
	for _, sub := range []string{viewer, writer, nobody, "stranger"} {
		mustInsert(t, f.db, "users", pgdoc.M{"sub": sub, "email": sub + "@example.org"})
	}
	if _, err := f.db.C("project").SetFields(context.Background(), pgdoc.M{"_id": "p1"}, pgdoc.M{"memberships": []any{
		pgdoc.M{"sub": suspendedSub, "role": project.RoleOwner}, pgdoc.M{"sub": viewer, "role": "MEMBER"},
		pgdoc.M{"sub": writer, "role": "MEMBER"}, pgdoc.M{"sub": nobody, "role": "MEMBER"}}}, nil); err != nil {
		t.Fatal(err)
	}
	set := func(name, typ, content string) powerdns.RRSet {
		return powerdns.RRSet{Name: name, Type: typ, TTL: 60, Records: []powerdns.Record{{Content: content}}}
	}
	f.mu.Lock()
	f.zones["example.org."] = powerdns.Zone{Name: "example.org.", Account: "proxcloud:p1", RRSets: []powerdns.RRSet{
		set("example.org.", "SOA", "x"), set("www.example.org.", "A", "192.0.2.1")}}
	f.zones["foreign.org."] = powerdns.Zone{Name: "foreign.org.", Account: "proxcloud:p2", RRSets: []powerdns.RRSet{set("foreign.org.", "A", "192.0.2.2")}}
	f.mu.Unlock()
	for id, r := range map[string][3]string{
		"z1": {"p1", cloud.TypeDNSZone, "example.org."}, "z2": {"p2", cloud.TypeDNSZone, "foreign.org."},
		"stale": {"p1", cloud.TypeDNSZone, "foreign.org."}, // the row says p1, the server says p2: the server is right
		"b1":    {"p1", cloud.TypeBucket, "b"},
	} {
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": id, "projectId": r[0], "serviceId": "dns", "externalId": r[2], "type": r[1]})
	}
	for _, tc := range []struct {
		sub, method, path string
		body              any
		want              int
	}{
		{viewer, "GET", "/project/p1/cloud/z1/records", nil, 200},
		{suspendedSub, "GET", "/project/p1/cloud/z1/records", nil, 200},
		{writer, "GET", "/project/p1/cloud/z1/records", nil, 200},
		{writer, "POST", "/project/p1/cloud/z1/action", map[string]any{"action": "LIST_RECORDS"}, 200},
		{nobody, "GET", "/project/p1/cloud/z1/records", nil, 403},
		{viewer, "POST", "/project/p1/cloud/z1/action", map[string]any{"action": "LIST_RECORDS"}, 403},
		{viewer, "POST", "/project/p1/cloud/z1/action", map[string]any{"action": "SET_RECORD", "data": map[string]any{"name": "www", "type": "A", "records": []string{"192.0.2.9"}}}, 403},
		{suspendedSub, "POST", "/project/p1/cloud/z1/action", map[string]any{"action": "LIST_RECORDS"}, 200},
		{"stranger", "GET", "/project/p1/cloud/z1/records", nil, 404},
		{suspendedSub, "GET", "/project/p1/cloud/z2/records", nil, 404},
		{suspendedSub, "GET", "/project/p1/cloud/stale/records", nil, 409},
		{suspendedSub, "GET", "/project/p1/cloud/b1/records", nil, 404},
		{suspendedSub, "GET", "/project/p1/cloud/none/records", nil, 404},
	} {
		code, body := f.request(tc.sub, tc.method, tc.path, tc.body)
		if code != tc.want {
			t.Errorf("%s %s %s %v: %d %s, want %d", tc.sub, tc.method, tc.path, tc.body, code, body, tc.want)
		}
		if strings.Contains(body, "192.0.2.2") {
			t.Errorf("%s shows another project's record: %s", tc.path, body)
		}
		if tc.method == "GET" && code == 200 {
			var got struct {
				Data []powerdns.RRSet `json:"data"`
			}
			if err := json.Unmarshal([]byte(body), &got); err != nil || !reflect.DeepEqual(got.Data, []powerdns.RRSet{set("www.example.org.", "A", "192.0.2.1")}) {
				t.Errorf("%s: %s (%v)", tc.path, body, err)
			}
		}
	}
}

// The tool list_dns_records reads with a GET since v0.18.0. Its answer keeps the form of the action it called before, and so do
// its callers: those who may change records, and now those who may read.
func TestDNSRecordsToolKeepsItsAnswer(t *testing.T) {
	f := newDNSFixture(t)
	for sub, perm := range map[string]string{"reader": "project:cloud_resource:read", "writer": "project:cloud_resource:manage", "nobody": "project:read"} {
		mustInsert(t, f.db, "roleDefinition", pgdoc.M{"organizationId": "o1", "name": sub, "permissions": []string{perm}})
		mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": "o1", "sub": sub, "roles": []string{sub}})
		mustInsert(t, f.db, "users", pgdoc.M{"sub": sub, "email": sub + "@example.org"})
	}
	if _, err := f.db.C("project").SetFields(t.Context(), pgdoc.M{"_id": "p1"}, pgdoc.M{"memberships": []any{
		pgdoc.M{"sub": "reader", "role": "MEMBER"}, pgdoc.M{"sub": "writer", "role": "MEMBER"}, pgdoc.M{"sub": "nobody", "role": "MEMBER"}}}, nil); err != nil {
		t.Fatal(err)
	}
	f.zones["full.example.org."] = powerdns.Zone{Name: "full.example.org.", Account: "proxcloud:p1", RRSets: []powerdns.RRSet{
		{Name: "full.example.org.", Type: "A", TTL: 60, Records: []powerdns.Record{{Content: "192.0.2.1"}}}}}
	f.zones["empty.example.org."] = powerdns.Zone{Name: "empty.example.org.", Account: "proxcloud:p1"}
	for id, name := range map[string]string{"full": "full.example.org.", "empty": "empty.example.org.", "none": "none.example.org."} {
		mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": id, "projectId": "p1", "serviceId": "dns", "externalId": name, "type": cloud.TypeDNSZone})
	}
	router := chi.NewRouter()
	router.Route("/api/v1", f.h.Routes)
	agent := mcp.New(slog.Default(), nil, "https://id.example.test/realms/clients", "https://id.example.test/realms/master", "https://api.example.test")
	agent.SetRoot(router)
	agent.Routes(router)
	for _, sub := range []string{"reader", "writer"} {
		for id, want := range map[string]string{
			"full":  `{"data":{"result":[{"name":"full.example.org.","type":"A","ttl":60,"records":[{"content":"192.0.2.1","disabled":false}]}]}}`,
			"empty": `{"data":{"result":[]}}`,
		} {
			if got := callBucketMCP(t, router, sub, "list_dns_records", map[string]any{"id": "p1", "resourceId": id}, false); got != want {
				t.Errorf("%s, %s:\n got %s\nwant %s", sub, id, got, want)
			}
		}
	}
	for sub, id := range map[string]string{"nobody": "full", "reader": "none"} {
		want := map[string]string{"nobody": "HTTP 403: ", "reader": "HTTP 409: "}[sub]
		if got := callBucketMCP(t, router, sub, "list_dns_records", map[string]any{"id": "p1", "resourceId": id}, true); !strings.HasPrefix(got, want) {
			t.Errorf("%s, %s: %s, want %s", sub, id, got, want)
		}
	}
}

// The API gives the zones of the whole server only. A run of the sync asks for them once, however many projects there
// are, and what changed after that read is not undone by it.
func TestZonesAreListedOnceInASync(t *testing.T) {
	f := newDNSFixture(t)
	ctx := context.Background()
	only := pgdoc.M{"services": []any{pgdoc.M{"serviceId": "dns", "provider": "powerdns", "region": "r1"}}}
	const projects = 5
	for i := 1; i <= projects; i++ {
		id := fmt.Sprintf("p%d", i)
		if i > 1 {
			f.addProject(t, id)
		}
		if _, err := f.db.C("project").SetFields(ctx, pgdoc.M{"_id": id}, only, nil); err != nil {
			t.Fatal(err)
		}
		f.zones[id+".example.org."] = powerdns.Zone{ID: id, Name: id + ".example.org.", Account: "proxcloud:" + id, Serial: 7}
	}
	repo := cloud.NewRepo(f.db)
	row := func(id, zone string, at time.Time) *cloud.CloudResource {
		t.Helper()
		cr, err := repo.Insert(ctx, &cloud.CloudResource{ServiceID: "dns", ProjectID: id, Region: "r1", Type: cloud.TypeDNSZone, ExternalID: zone, Data: map[string]any{}, CreatedAt: &at, UpdatedAt: &at})
		if err != nil {
			t.Error(err)
		}
		return cr
	}
	old := time.Now().UTC().Add(-time.Hour)
	row("p1", "gone.example.org.", old) // deleted on the server long ago
	deleted := map[string]*cloud.CloudResource{}
	for i := 1; i <= projects; i++ {
		id := fmt.Sprintf("p%d", i)
		deleted[id] = row(id, "deleted-"+id+".example.org.", old)
		f.zones["deleted-"+id+".example.org."] = powerdns.Zone{Name: "deleted-" + id + ".example.org.", Account: "proxcloud:" + id}
	}

	var lists atomic.Int32
	var fail atomic.Bool
	var empty atomic.Pointer[string]
	original := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/zones") {
			original.ServeHTTP(w, r)
			return
		}
		n := lists.Add(1)
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if body := empty.Load(); body != nil {
			_, _ = w.Write([]byte(*body))
			return
		}
		original.ServeHTTP(w, r)
		if n > 1 {
			return
		}
		// The list is read. Now every project makes a zone and deletes one, before the sync gets to the next project.
		for i := 1; i <= projects; i++ {
			id := fmt.Sprintf("p%d", i)
			row(id, "new-"+id+".example.org.", time.Now().UTC())
			if err := repo.DeleteAndArchive(ctx, deleted[id], time.Now().UTC()); err != nil {
				t.Error(err)
			}
		}
	})
	zones := func(id string) string {
		t.Helper()
		rows, err := repo.FindByProjectAndType(ctx, id, cloud.TypeDNSZone)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, strings.TrimSuffix(r.ExternalID, ".example.org."))
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}

	var logged bytes.Buffer
	job := syncjob.New(project.NewRepo(f.db), externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("test-key")), repo, slog.New(slog.NewTextHandler(&logged, nil))).
		WithNow(func() time.Time { // a long run: the clock is an hour on once the list is read
			if lists.Load() > 0 {
				return time.Now().UTC().Add(time.Hour)
			}
			return time.Now().UTC()
		})
	if _, err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n := lists.Load(); n != 1 {
		t.Errorf("the server's zones were listed %d times for %d projects", n, projects)
	}
	for i := 1; i <= projects; i++ {
		id := fmt.Sprintf("p%d", i)
		if got, want := zones(id), "new-"+id+" "+id; got != want {
			t.Errorf("%s has %q, want %q", id, got, want)
		}
	}

	// A server that fails is asked once too, said once, and no row goes on its word.
	fail.Store(true)
	lists.Store(1)
	logged.Reset()
	if _, err := job.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if n, said := lists.Load()-1, strings.Count(logged.String(), "does not list its zones"); n != 1 || said != 1 {
		t.Errorf("a failing server was asked %d times and reported %d times", n, said)
	}
	if got := zones("p3"); got != "new-p3 p3" {
		t.Errorf("after a failed list: %q", got)
	}
	// Nor on an answer that has no list.
	fail.Store(false)
	for _, body := range []string{"", "null", "{}"} {
		empty.Store(&body)
		lists.Store(1)
		if _, err := job.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if n, got := lists.Load()-1, zones("p3"); n != 1 || got != "new-p3 p3" {
			t.Errorf("answer %q: asked %d times, then %q", body, n, got)
		}
	}
	empty.Store(nil)
	lists.Store(2)
	// The next run asks again: nothing is remembered.
	if err := job.SyncOne(ctx, "p2", "dns"); err != nil || lists.Load() != 3 {
		t.Errorf("one project's sync: %d lists, %v", lists.Load()-1, err)
	}
}

// The wait for a slow server is the run's, not a project's: three projects with less time than it takes are all synced, from
// one list.
func TestASlowPowerDNSIsListedOnceInASync(t *testing.T) {
	f := newDNSFixture(t)
	ids := []string{"p1", "p2", "p3"}
	for i, id := range ids {
		if i > 0 {
			f.addProject(t, id)
		}
		if _, err := f.db.C("project").SetFields(t.Context(), pgdoc.M{"_id": id}, pgdoc.M{"services": []any{pgdoc.M{"serviceId": "dns", "provider": "powerdns", "region": "r1"}}}, nil); err != nil {
			t.Fatal(err)
		}
		f.zones[id+".example.org."] = powerdns.Zone{Name: id + ".example.org.", Account: "proxcloud:" + id}
	}
	const limit = 500 * time.Millisecond
	var lists atomic.Int32
	original := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lists.Add(1)
		time.Sleep(3 * limit)
		original.ServeHTTP(w, r)
	})
	repo := cloud.NewRepo(f.db)
	job := syncjob.New(project.NewRepo(f.db), externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("test-key")), repo, nil).WithProjectTimeout(limit)
	if _, err := job.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := lists.Load(); n != 1 {
		t.Errorf("the slow server was asked %d times", n)
	}
	for _, id := range ids {
		if rows, err := repo.FindByProjectAndType(t.Context(), id, cloud.TypeDNSZone); err != nil || len(rows) != 1 {
			t.Errorf("%s has %d rows (%v)", id, len(rows), err)
		}
	}
}

// The portal still has the row of a zone that is gone from the server. The zone is made again after the sync read the list
// and before it compares: the new zone keeps its row.
func TestAZoneMadeAgainDuringASyncKeepsItsRow(t *testing.T) {
	f := newDNSFixture(t)
	if _, err := f.db.C("project").SetFields(t.Context(), pgdoc.M{"_id": "p1"}, pgdoc.M{"services": []any{pgdoc.M{"serviceId": "dns", "provider": "powerdns", "region": "r1"}}}, nil); err != nil {
		t.Fatal(err)
	}
	repo := cloud.NewRepo(f.db)
	old := time.Now().UTC().Add(-time.Hour)
	for _, name := range []string{"again.example.org.", "gone.example.org."} {
		if _, err := repo.Insert(t.Context(), &cloud.CloudResource{ServiceID: "dns", ProjectID: "p1", Region: "r1", Type: cloud.TypeDNSZone, ExternalID: name, Data: map[string]any{}, CreatedAt: &old, UpdatedAt: &old}); err != nil {
			t.Fatal(err)
		}
	}
	d := f.challenge(t, "p1", "dns", "again.example.org")
	f.publish(d)
	f.verify(t, "p1", "dns", d)
	original := f.server.Config.Handler
	var once atomic.Bool
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		original.ServeHTTP(w, r)
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/zones") && once.CompareAndSwap(false, true) {
			if code, body := f.create("p1", "dns", "again.example.org", d["id"].(string)); code != 200 {
				t.Errorf("the create: %d %s", code, body)
			}
		}
	})
	job := syncjob.New(project.NewRepo(f.db), externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("test-key")), repo, nil)
	if _, err := job.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.FindByProjectAndType(t.Context(), "p1", cloud.TypeDNSZone)
	if err != nil || !once.Load() || len(rows) != 1 || rows[0].ExternalID != "again.example.org." || rows[0].CreatedAt.Before(old.Add(time.Minute)) {
		t.Errorf("rows %+v, %v", rows, err)
	}
}

// Test connection of the operator console, with the stored key.
func TestAdminTestsAPowerDNSProvider(t *testing.T) {
	f := newDNSFixture(t)
	original := f.server.Config.Handler
	f.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/servers/localhost" && r.Header.Get("X-API-Key") == "test-key" {
			_, _ = w.Write([]byte(`{"version":"4.9.18"}`))
			return
		}
		original.ServeHTTP(w, r)
	})
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": "nas", "name": "nas", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{"provider": "truenas"}})
	const iss, cid = "test-iss", "test-cid"
	es := externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("test-key"))
	h := admin.NewHandler(admin.NewRepo(f.db), nil, nil, nil, nil, nil, nil, nil, nil, es, "", iss, cid)
	router := chi.NewRouter()
	h.Routes(router)
	post := func(rc *httpx.RequestContext, id string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/admin/service/"+id+"/test-dns", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), rc)))
		return w.Code, w.Body.String()
	}
	operator := &httpx.RequestContext{Sub: "admin-sub", Issuer: iss, Azp: cid}
	code, body := post(operator, "dns")
	if code != 200 || !strings.Contains(body, `"version":"4.9.18"`) || !strings.Contains(body, `"id":"name-servers","status":"warn"`) {
		t.Errorf("%d %s", code, body)
	}
	// Its resolver has no answer for a public name, which breaks no other check.
	if !strings.Contains(body, `"id":"resolver:`+f.resolver+`","status":"warn"`) {
		t.Errorf("the resolver: %s", body)
	}
	if code, body := post(operator, "nas"); code != 400 {
		t.Errorf("another kind of provider: %d %s", code, body)
	}
	if code, body := post(operator, "none"); code != 404 {
		t.Errorf("no provider: %d %s", code, body)
	}
	if code, body := post(&httpx.RequestContext{Sub: suspendedSub}, "dns"); code != 403 && code != 401 {
		t.Errorf("a customer: %d %s", code, body)
	}
	if _, err := f.db.C("externalService").SetFields(context.Background(), pgdoc.M{"_id": "dns"}, pgdoc.M{"secret": pgdoc.M{"apiKey": "old-key"}}, nil); err != nil {
		t.Fatal(err)
	}
	if code, body := post(operator, "dns"); code != 400 || !strings.Contains(body, "refuses the API key") || strings.Contains(body, "old-key") {
		t.Errorf("a key the server refuses: %d %s", code, body)
	}
}
