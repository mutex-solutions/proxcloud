package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const reverseBase = "/admin/reverse-dns"

var reverseRoutes = []struct{ method, path string }{
	{"GET", "/networks"}, {"PUT", "/networks/svc/wan"},
	{"GET", "/requests"}, {"POST", "/requests/asked"},
	{"GET", "/zones"}, {"POST", "/zones"}, {"POST", "/zones/check"},
	{"POST", "/zones/id/check"}, {"DELETE", "/zones/id"},
}

func TestReverseDNSAccess(t *testing.T) {
	h := &Handler{adminIssuer: "operator"}
	r := chi.NewRouter()
	h.Routes(r)
	for _, route := range reverseRoutes {
		for _, tc := range []struct {
			rc   *httpx.RequestContext
			want int
		}{
			{&httpx.RequestContext{Sub: "customer", Issuer: "tenant"}, http.StatusForbidden},
			{&httpx.RequestContext{ProjectToken: &httpx.ProjectToken{}}, http.StatusForbidden},
			{&httpx.RequestContext{SigV4KeyID: "operator"}, http.StatusServiceUnavailable},
		} {
			w := tuDo(r, route.method, reverseBase+route.path, "{}", tc.rc)
			if w.Code != tc.want {
				t.Errorf("%s %s: got %d, want %d", route.method, route.path, w.Code, tc.want)
			}
		}
	}
}

const (
	wan         = reverseBase + "/networks/svc/wan"
	withDNS     = `{"on":true,"dnsServiceId":"dns"}`
	requestsURL = reverseBase + "/requests"
	askedURL    = requestsURL + "/asked"
	ptrZone     = "2.0.192.in-addr.arpa"
)

type reverseAdminSite struct {
	*testing.T
	*Handler
	r *chi.Mux
}

func (s *reverseAdminSite) must(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

func newReverseAdmin(t *testing.T) *reverseAdminSite {
	db, ctx := templateUpdatesDB(t), t.Context()
	h := &Handler{repo: NewRepo(db), adminIssuer: "operator", audit: audit.NewService(audit.NewRepo(db), slog.Default()),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))}
	s := &reverseAdminSite{t, h, chi.NewRouter()}
	h.SetReverseDNS(reversedns.New(db))
	s.must(h.reverseDNS.EnsureTables(ctx))
	for _, table := range []string{"users", "project", "pvePublicIp", "cloudResource", "auditEvent"} {
		s.must(db.C(table).Ensure(ctx))
	}
	s.must(db.C("adminPermission").Upsert(ctx, "billing", AdminPermission{Role: "BILLING_ADMIN"}))
	s.must(db.C("externalService").Upsert(ctx, "svc", externalservice.ExternalService{Name: "Compute", Type: externalservice.TypeCloud,
		Config: pgdoc.M{"provider": "proxmox", "network": pgdoc.M{"publicNetworks": []externalservice.PVEPublicNetwork{
			{ID: "wan", CIDR: "192.0.2.0/24", Ranges: []string{"192.0.2.1-192.0.2.100"}},
			{ID: "other", CIDR: "192.0.2.0/24", Ranges: []string{"192.0.2.100-192.0.2.200"}},
			{ID: "disjoint", CIDR: "192.0.2.0/24", Ranges: []string{"192.0.2.100-192.0.2.200"}, Exclude: []string{"192.0.2.100"}},
			{ID: "private", CIDR: "10.1.0.0/24"}, {ID: "shared", CIDR: "100.64.0.0/10"},
		}}}}))
	s.must(db.C("externalService").Upsert(ctx, "dns", externalservice.ExternalService{Name: "DNS", Type: externalservice.TypeCloud, Config: pgdoc.M{"provider": "powerdns"}}))
	h.Routes(s.r)
	return s
}

func (s *reverseAdminSite) call(method, path, body string, want int) string {
	s.Helper()
	rc := &httpx.RequestContext{SigV4KeyID: "op"}
	if strings.HasPrefix(path, "/project/") {
		rc = &httpx.RequestContext{Sub: "owner"}
	}
	w := tuDo(s.r, method, path, body, rc)
	if w.Code != want {
		s.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body.String(), want)
	}
	return w.Body.String()
}

func TestReverseNetworkSwitch(t *testing.T) {
	s := newReverseAdmin(t)
	db, ctx := s.repo.db, s.Context()
	for _, route := range reverseRoutes {
		if w := tuDo(s.r, route.method, reverseBase+route.path, "{}", &httpx.RequestContext{Issuer: "operator", Sub: "billing"}); w.Code != 403 {
			t.Errorf("%s %s without permission: %d", route.method, route.path, w.Code)
		}
	}
	list := func() map[string]reverseNetwork {
		var env struct {
			Data struct {
				Networks   []reverseNetwork
				DNSServers []pgdoc.M
			}
		}
		s.must(json.Unmarshal([]byte(s.call("GET", reverseBase+"/networks", "", 200)), &env))
		if len(env.Data.Networks) != 5 || len(env.Data.DNSServers) != 1 || len(env.Data.DNSServers[0]) != 2 || env.Data.DNSServers[0]["id"] != "dns" {
			t.Fatalf("networks: %+v", env)
		}
		out := map[string]reverseNetwork{}
		for _, n := range env.Data.Networks {
			out[n.NetworkID] = n
		}
		return out
	}
	s.must(s.reverseDNS.Networks.Upsert(ctx, "svc/removed", reversedns.Network{On: true, ServiceID: "svc", NetworkID: "removed"}))
	if n := list(); n["wan"].On || !n["wan"].Eligible || n["shared"].Eligible || n["private"].Eligible {
		t.Fatalf("defaults: %+v", n)
	}
	for _, path := range []string{"svc/removed", "missing/wan", "dns/wan"} {
		s.call("PUT", reverseBase+"/networks/"+path, withDNS, 404)
	}
	for _, id := range []string{"private", "shared"} {
		if !strings.Contains(s.call("PUT", reverseBase+"/networks/svc/"+id, withDNS, 400), "are private") {
			t.Errorf("missing reason for %s", id)
		}
	}
	for _, body := range []string{`{}`, `{"on":true,"dnsServiceId":"svc"}`, `{"on":true,"dnsServiceId":"missing"}`} {
		s.call("PUT", wan, body, 400)
	}
	_, err := db.C("externalService").SetByID(ctx, "dns", pgdoc.M{"config.ownershipResolvers": []string{"invalid"}}, nil)
	s.must(err)
	s.call("PUT", wan, withDNS, 400)
	_, err = db.C("externalService").SetByID(ctx, "dns", nil, []string{"config.ownershipResolvers"})
	s.must(err)

	orgs, users := org.NewRepo(db), user.NewRepo(db)
	p := project.NewHandler(project.NewService(project.NewRepo(db), orgs, nil, users, nil), project.NewPolicy(org.NewPolicy(orgs)), nil, users, s.audit, nil, cloud.NewRepo(db), s.esSvc, nil, nil, "r1")
	ips := project.NewPublicIPRepo(db)
	p.SetPublicIPs(ips)
	p.SetReverseDNS(s.reverseDNS)
	p.Routes(s.r)
	s.reverseDNS.Held = ips.HoldsAddress
	s.reverseDNS.Resolvers = func(context.Context, string) ([]string, error) { return nil, nil }
	s.reverseDNS.Look = func(context.Context, []string, netip.Addr) (dnsnames.Reverse, error) {
		return dnsnames.Reverse{Zone: ptrZone, Confirmed: true}, nil
	}
	s.reverseDNS.Points = func(context.Context, []string, string, netip.Addr) (bool, error) { return true, nil }
	s.must(db.C("project").Upsert(ctx, "p", project.Project{Name: "Shop", Status: project.StatusEnabled, Services: []any{pgdoc.M{"serviceId": "svc"}}, Memberships: []project.Membership{{Sub: "owner", Role: "OWNER"}}}))
	s.must(db.C("pvePublicIp").Upsert(ctx, "svc/wan/192.0.2.7", project.PublicIP{ServiceID: "svc", NetworkID: "wan", IP: "192.0.2.7", ProjectID: "p", ServerID: "101", NIC: "net1"}))
	const addresses = "/project/p/public-addresses"
	const address = addresses + "/svc/192.0.2.7/reverse"
	for range 2 {
		s.call("PUT", wan, withDNS, 200)
	}
	if !strings.Contains(s.call("GET", addresses, "", 200), `"offered":true`) {
		t.Fatal("not offered")
	}
	s.call("PUT", address, `{"name":"mail.example.org"}`, 200)
	if n := list(); !n["wan"].On || n["wan"].Names != 1 || n["other"].Eligible || !n["disjoint"].Eligible {
		t.Fatalf("switched: %+v", n)
	}
	s.call("PUT", reverseBase+"/networks/svc/other", `{"on":true}`, 400)
	s.call("PUT", wan, `{"on":false}`, 200)
	s.call("PUT", address, `{"name":"new.example.org"}`, 409)
	if got := s.call("GET", addresses, "", 200); !strings.Contains(got, `"offered":false`) || !strings.Contains(got, "mail.example.org") {
		t.Fatalf("disabled: %s", got)
	}
	s.call("DELETE", address, "", 200)
	s.call("PUT", reverseBase+"/networks/svc/other", `{"on":true}`, 200)
	for range 100 {
		n, err := db.C("auditEvent").Count(ctx, pgdoc.M{"resourceType": "REVERSE_NETWORK", "resourceId": "svc/wan"})
		s.must(err)
		if n == 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected only the on and off changes in the audit")
}

func TestReverseProviderRequests(t *testing.T) {
	s := newReverseAdmin(t)
	ctx := t.Context()
	now := time.Now().UTC()
	s.must(s.repo.c("project").Upsert(ctx, "p", pgdoc.M{"name": "Shop"}))
	store := func(n reversedns.Name) {
		n.ServiceID, n.NetworkID, n.ID = "svc", "wan", "svc/"+n.IP
		n.ObservedAt, n.CreatedAt = &now, now
		s.must(s.reverseDNS.Names.Upsert(ctx, n.ID, n))
	}
	const old = "old.example.net"
	store(reversedns.Name{IP: "192.0.2.9", Zone: ptrZone, Revision: 5, State: reversedns.Removing, Name: "never.example.org", Published: old, Observed: []string{old}, Listed: []string{old, "foreign.example.org"}, Pending: &reversedns.Pending{Name: "not-sent.example.org"}})
	wish := reversedns.Name{IP: "192.0.2.7", ProjectID: "p", Zone: ptrZone, Contact: "ops@example.org", NameServers: []string{"ns.example.org"}, Revision: 3, State: reversedns.Asked, Name: "mail.example.org"}
	store(wish)
	store(reversedns.Name{IP: "192.0.2.10", Zone: ptrZone, Revision: 4, State: reversedns.Active, Name: "live.example.org"})
	store(reversedns.Name{IP: "198.51.100.1", Zone: "100.51.198.in-addr.arpa", Revision: 7, State: reversedns.Asked, Name: "new.example.org", Remove: []string{old}, Listed: []string{old}})
	store(reversedns.Name{IP: "203.0.113.1", Revision: 8, State: reversedns.Removing, Pending: &reversedns.Pending{Name: "pending.example.org", SentAt: now}})
	const zone = "113.0.203.in-addr.arpa"
	store(reversedns.Name{IP: "203.0.113.2", Revision: 9, State: reversedns.Removing, Zone: zone, At: "2." + zone, NameServers: []string{"ns.site.example"}, Remove: []string{"ours.example.org"}})
	store(reversedns.Name{IP: "203.0.113.3", Revision: 10, State: reversedns.Checking, Zone: zone, At: "3." + zone, NameServers: []string{"ns.site.example"}, Name: "next.example.org", Remove: []string{old}})
	s.must(s.reverseDNS.Zones.Upsert(ctx, "live", reversedns.Zone{ServiceID: "svc", NetworkID: "wan", DNSServiceID: "dns", Block: "203.0.113.0/24", Zone: zone + ".", State: reversedns.Live, CopiedAt: &now}))
	zones := &reversedns.Zones{Service: s.reverseDNS, OpenPowerDNS: func(context.Context, string) (*powerdns.Service, string, error) {
		return &powerdns.Service{Nameservers: []string{"ns.site.example."}}, "DNS", nil
	}}
	s.reverseDNS.Writer = zones
	var env struct{ Data []reverseGroup }
	s.must(json.Unmarshal([]byte(s.call("GET", requestsURL, "", 200)), &env))
	if len(env.Data) != 3 {
		t.Fatalf("groups: %+v", env.Data)
	}
	blank, other, g := env.Data[0], env.Data[1], env.Data[2]
	const golden = "Hello,\n\nplease change the reverse DNS (PTR) of these addresses:\n\n192.0.2.7    set to    mail.example.org\n192.0.2.9    remove    old.example.net\n\nZone: 2.0.192.in-addr.arpa\n"
	if g.Text != golden || g.Contact != "ops@example.org" || !slices.Equal(g.NameServers, []string{"ns.example.org"}) || g.Requests[0].ProjectName != "Shop" || g.Requests[0].Revision != 3 || len(g.Requests[1].Current) != 2 {
		t.Fatalf("group: %+v", g)
	}
	if len(other.Requests) != 2 || other.Requests[0].Name != old || other.Requests[0].Action != "REMOVE" || other.Requests[1].Action != "SET" || other.Requests[1].Name != "new.example.org" {
		t.Fatalf("reallocated: %+v", other)
	}
	if blank.Zone != "" || !strings.Contains(blank.Text, "not delegated") || !strings.Contains(blank.Text, "pending.example.org") {
		t.Fatalf("no zone: %+v", blank)
	}
	for _, body := range []string{`{"ids":[]}`, `{"ids":["svc/192.0.2.7"]}`, `{"ids":[{"id":"svc/192.0.2.7"}]}`, `{"ids":[` + strings.Repeat(`{"id":"x","revision":2},`, 500) + `{"id":"y","revision":1}]}`} {
		s.call("POST", askedURL, body, 400)
	}
	wish.Name, wish.Revision = "changed.example.org", 4
	store(wish)
	got := s.call("POST", askedURL, `{"ids":[{"id":"missing","revision":1},{"id":"svc/192.0.2.7","revision":3},{"id":"svc/192.0.2.9","revision":5},{"id":"svc/192.0.2.10","revision":4}]}`, 200)
	if strings.Count(got, "askedAt") != 1 || !strings.Contains(got, "svc/192.0.2.9") {
		t.Fatalf("updated: %s", got)
	}
	var n reversedns.Name
	_, err := s.reverseDNS.Names.Get(ctx, "svc/192.0.2.7", &n)
	s.must(err)
	if n.AskedAt != nil || n.Name != wish.Name {
		t.Fatalf("marked changed wish: %+v", n)
	}

	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(before)
	zones.OpenPowerDNS = func(context.Context, string) (*powerdns.Service, string, error) {
		return nil, "", errors.New("sentinel-secret")
	}
	got = s.call("GET", requestsURL, "", 502)
	var events []pgdoc.M
	s.must(s.repo.c("auditEvent").Find(ctx, nil, &events))
	if strings.Contains(got+logs.String()+fmt.Sprint(events), "sentinel-secret") {
		t.Fatal("upstream message escaped")
	}
}

func TestReverseNetworkProviderGuards(t *testing.T) {
	s := newReverseAdmin(t)
	ctx := t.Context()
	const provider = "/admin/service/dns"
	s.call("PUT", wan, withDNS, 200)
	if got := s.call("DELETE", provider, "", 409); !strings.Contains(got, "wan") {
		t.Fatalf("missing network: %s", got)
	}
	s.must(s.reverseDNS.Zones.Upsert(ctx, "zone", reversedns.Zone{Zone: ptrZone + ".", DNSServiceID: "dns", ServiceID: "svc", NetworkID: "wan"}))
	if got := s.call("DELETE", provider, "", 409); !strings.Contains(got, ptrZone) {
		t.Fatalf("missing zone: %s", got)
	}
	s.call("PUT", wan, `{"on":true,"dnsServiceId":""}`, 409)
	s.call("PUT", wan, `{"on":false}`, 200)
	server := func(ns string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"name":"%s.","account":"proxcloud:site","rrsets":[{"name":"%s.","type":"SOA","ttl":300,"records":[{"content":"%s. hostmaster.example.org. 1 120 60 3600 300"}]}]}`, ptrZone, ptrZone, ns)
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	old := externalservice.ExternalService{ID: "dns", Config: pgdoc.M{"provider": "powerdns", "apiUrl": server("ns.example.org"), "nameservers": []any{"ns.example.org"}}, Secret: s.esSvc.EncryptSecret(pgdoc.M{"apiKey": "test"})}
	s.must(s.repo.c("externalService").Upsert(ctx, "dns", old))
	body := fmt.Sprintf(`{"config":{"provider":"powerdns","apiUrl":%q,"nameservers":["ns.other.example.org"]},"secret":{"apiKey":"new-test"}}`, server("ns.other.example.org"))
	if got := s.call("PUT", provider+"/update", body, 409); !strings.Contains(got, "same authoritative reverse zone") {
		t.Fatalf("repoint: %s", got)
	}
}

// A reverse zone serves one network. Another one that hands out addresses of the same block is neither switched on nor moved there, and
// the zone is not made when both are on already.
func TestReverseNetworkInTheZoneOfAnother(t *testing.T) {
	s := newReverseAdmin(t)
	ctx := t.Context()
	const disjoint = reverseBase + "/networks/svc/disjoint"
	s.call("PUT", wan, `{"on":true}`, 200)
	s.must(s.reverseDNS.Zones.Upsert(ctx, "zone", reversedns.Zone{Block: "192.0.2.0/24", Zone: ptrZone + ".", DNSServiceID: "dns", ServiceID: "svc", NetworkID: "wan"}))
	if got := s.call("PUT", disjoint, `{"on":true}`, 400); !strings.Contains(got, ptrZone+" of the public network wan") {
		t.Fatalf("refusal: %s", got)
	}
	s.call("PUT", wan, `{"on":true,"dnsServiceId":"dns"}`, 200) // its own zone is no problem

	edit := func(cidr, ranges string, want int) string {
		t.Helper()
		ctx := httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "op"})
		doc, err := s.repo.FindDoc(ctx, externalServiceCollection, "svc")
		s.must(err)
		was := readOf(doc)
		network := doc["config"].(map[string]any)["network"].(map[string]any)
		for _, n := range network["publicNetworks"].([]any) {
			if n := n.(map[string]any); n["id"] == "disjoint" {
				n["cidr"], n["ranges"] = cidr, []any{ranges}
			}
		}
		err = s.writeProvider(ctx, "svc", doc, was, func(ctx context.Context) error { return s.repo.ReplaceDoc(ctx, externalServiceCollection, "svc", doc) })
		if got := 200; err != nil {
			he := (*httpx.HTTPError)(nil)
			if !errors.As(err, &he) {
				t.Fatal(err)
			}
			if got = he.Status; got != want {
				t.Fatalf("%s: %d %s, want %d", ranges, got, he.Msg, want)
			}
			return he.Msg
		} else if got != want {
			t.Fatalf("%s: saved, want %d", ranges, want)
		}
		return ""
	}
	// The other order.
	s.must(s.reverseDNS.Networks.Upsert(ctx, "svc/disjoint", reversedns.Network{On: true, ServiceID: "svc", NetworkID: "disjoint"}))
	zones := &reversedns.Zones{Service: s.reverseDNS, Load: s.esSvc.Get}
	if _, err := zones.Check(ctx, reversedns.ZoneInput{Block: "192.0.2.0/24", Zone: ptrZone, DNSServiceID: "dns", ServiceID: "svc", NetworkID: "wan"}); err == nil || !strings.Contains(err.Error(), "another enabled network") {
		t.Fatalf("a zone over two networks: %v", err)
	}
	s.call("PUT", disjoint, `{"on":false}`, 200)

	edit("198.51.100.0/24", "198.51.100.1-198.51.100.9", 200)
	s.call("PUT", disjoint, `{"on":true}`, 200)
	if got := edit("192.0.2.0/24", "192.0.2.150-192.0.2.160", 409); !strings.Contains(got, ptrZone) {
		t.Fatalf("refusal: %s", got)
	}
	s.call("PUT", disjoint, `{"on":false}`, 200)
	edit("192.0.2.0/24", "192.0.2.150-192.0.2.160", 200)
	// A site that has both already keeps the addresses it has there, and gets no more of them, in this zone or in another one.
	s.must(s.reverseDNS.Networks.Upsert(ctx, "svc/disjoint", reversedns.Network{On: true, ServiceID: "svc", NetworkID: "disjoint"}))
	s.must(s.reverseDNS.Zones.Upsert(ctx, "zone2", reversedns.Zone{Block: "198.51.100.0/28", Zone: "0-28.100.51.198.in-addr.arpa.", DNSServiceID: "dns", ServiceID: "svc", NetworkID: "wan"}))
	edit("192.0.2.0/24", "192.0.2.150-192.0.2.170", 409)
	if got := edit("198.51.100.0/24", "198.51.100.1-198.51.100.9", 409); !strings.Contains(got, "0-28.100.51.198") {
		t.Fatalf("refusal: %s", got)
	}
	edit("192.0.2.0/24", "192.0.2.150-192.0.2.160", 200)
	edit("192.0.2.0/24", "192.0.2.152-192.0.2.158", 200)
	edit("198.51.100.0/24", "198.51.100.100-198.51.100.109", 200)
	edit("192.0.2.0/24", "192.0.2.152-192.0.2.158", 409) // it had left
	s.call("PUT", disjoint, `{"on":false}`, 200)
	s.must(s.reverseDNS.Zones.Upsert(ctx, "zone", reversedns.Zone{Block: "192.0.2.0/25", Zone: ptrZone + ".", DNSServiceID: "dns", ServiceID: "svc", NetworkID: "wan"}))
	s.call("PUT", disjoint, `{"on":true}`, 200)
}

// A check of a zone holds the zones for as long as the name servers take. A delete or a save does not wait for it under
// the lock that orders and network connections need, and a provider that no zone can name is not concerned.
func TestReverseZoneCheckHoldsNoProviderChange(t *testing.T) {
	s := newReverseAdmin(t)
	s.must(s.repo.c("externalService").Upsert(t.Context(), "store", externalservice.ExternalService{Name: "Store", Type: externalservice.TypeCloud, Config: pgdoc.M{"provider": "ceph-s3"}}))
	const save = `{"config":{"provider":"powerdns"}}`
	s.must(s.repo.db.WithAdvisoryLockWait(t.Context(), reversedns.ZonesLock, true, time.Second, func(context.Context) error {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for _, c := range []struct {
			method, path, body string
			want               int
		}{{"DELETE", "svc", "", 409}, {"DELETE", "dns", "", 409}, {"PUT", "dns/update", save, 409}, {"DELETE", "store", "", 200}} {
			req := httptest.NewRequest(c.method, "/admin/service/"+c.path, strings.NewReader(c.body))
			w := httptest.NewRecorder()
			s.r.ServeHTTP(w, req.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "op"})))
			if w.Code != c.want || c.want == 409 && !strings.Contains(w.Body.String(), "Try again in a minute") {
				t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
			}
		}
		doc, err := s.repo.FindDoc(ctx, externalServiceCollection, "svc")
		if err != nil {
			return err
		}
		was := readOf(doc)
		doc["config"].(map[string]any)["network"].(map[string]any)["publicNetworks"] = []any{}
		err = s.writeProvider(ctx, "svc", doc, was, func(context.Context) error { return nil })
		if he, ok := errors.AsType[*httpx.HTTPError](err); !ok || he.Status != 409 || !strings.Contains(he.Msg, "Try again in a minute") {
			t.Errorf("save of other public networks: %v", err)
		}
		return nil
	}))
	s.call("PUT", "/admin/service/dns/update", save, 200)
	s.call("DELETE", "/admin/service/dns", "", 200)
	s.call("DELETE", "/admin/service/svc", "", 200)
}

// A save makes the provider a PowerDNS one after the delete read its kind and went on without the lock of the zones. Both
// wait for the row, the save first.
func TestDeleteSeesAnotherKindOfProvider(t *testing.T) {
	s := newReverseAdmin(t)
	ctx, db := t.Context(), s.repo.db
	s.must(s.repo.c("externalService").Upsert(ctx, "store", externalservice.ExternalService{Name: "Store", Type: externalservice.TypeCloud, Config: pgdoc.M{"provider": "ceph-s3"}}))
	answers := make([]chan *httptest.ResponseRecorder, 2)
	s.must(db.WithTx(ctx, func(tx context.Context) error {
		if _, err := s.repo.c("externalService").GetForUpdate(tx, "store", &pgdoc.M{}); err != nil {
			return err
		}
		for i, c := range []struct{ method, path, body string }{{"PUT", "store/update", `{"config":{"provider":"powerdns"}}`}, {"DELETE", "store", ""}} {
			answers[i] = make(chan *httptest.ResponseRecorder, 1)
			go func() {
				answers[i] <- tuDo(s.r, c.method, "/admin/service/"+c.path, c.body, &httpx.RequestContext{SigV4KeyID: "op"})
			}()
			waiting := 0
			for deadline := time.Now().Add(10 * time.Second); waiting <= i; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					return fmt.Errorf("%s does not wait for the row", c.method)
				}
				if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
					return err
				}
			}
		}
		return nil
	}))
	if w := <-answers[0]; w.Code != 200 {
		t.Fatalf("save: %d %s", w.Code, w.Body)
	}
	if w := <-answers[1]; w.Code != 409 || !strings.Contains(w.Body.String(), "changed at the same time") {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	s.call("PUT", wan, `{"on":true,"dnsServiceId":"store"}`, 200)
	if got := s.call("DELETE", "/admin/service/store", "", 409); !strings.Contains(got, "wan") {
		t.Fatalf("delete of a provider in use: %s", got)
	}
}

func TestReverseNetworkRemoved(t *testing.T) {
	s := newReverseAdmin(t)
	s.call("PUT", wan, withDNS, 200)
	_, err := s.repo.c("externalService").SetByID(t.Context(), "svc", nil, []string{"config.network.publicNetworks"})
	s.must(err)
	s.call("PUT", wan, withDNS, 404)
	s.call("PUT", wan, `{"on":false}`, 200)
	if got := s.call("DELETE", "/admin/service/dns", "", 409); !strings.Contains(got, "svc/wan") {
		t.Fatalf("missing service and network IDs: %s", got)
	}
	s.call("PUT", wan, `{"on":false,"dnsServiceId":""}`, 200)
	s.call("DELETE", "/admin/service/dns", "", 200)
}

func TestReverseNetworkProxmoxDeleted(t *testing.T) {
	s := newReverseAdmin(t)
	s.call("PUT", wan, withDNS, 200)
	s.call("DELETE", "/admin/service/svc", "", 200)
	s.call("DELETE", "/admin/service/dns", "", 200)
	s.call("PUT", wan, `{"on":false}`, 404)
}

func TestReverseNetworkConcurrentProviderDelete(t *testing.T) {
	s := newReverseAdmin(t)
	start := make(chan struct{})
	switched := make(chan int)
	go func() {
		<-start
		switched <- tuDo(s.r, "PUT", wan, withDNS, &httpx.RequestContext{SigV4KeyID: "op"}).Code
	}()
	close(start)
	deleted := tuDo(s.r, "DELETE", "/admin/service/dns", "", &httpx.RequestContext{SigV4KeyID: "op"}).Code
	put := <-switched
	if !(deleted == 200 && put == 400 || deleted == 409 && put == 200) {
		t.Fatalf("delete %d, switch %d", deleted, put)
	}
}
