package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/reversedns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const reverseSentinel = "S3CRET-XYZ"

// reverseSite is two projects with public addresses on a real PostgreSQL (TEMPLATEUPDATES_TEST_POSTGRES, which the unit test job of CI
// sets) and a DNS in memory.
type reverseSite struct {
	*testing.T
	h       *Handler
	db      *pgdoc.DB
	routes  http.Handler
	asked   int      // questions to the DNS
	forward bool     // every name points at the address
	public  []string // what the public DNS shows
}

func newReverseSite(t *testing.T) *reverseSite {
	t.Helper()
	dsn := os.Getenv("TEMPLATEUPDATES_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("set TEMPLATEUPDATES_TEST_POSTGRES to a disposable loopback PostgreSQL DSN")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		t.Fatal("TEMPLATEUPDATES_TEST_POSTGRES must be an explicit loopback PostgreSQL URL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := "reverse_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	u.Path = "/" + name
	db, err := pgdoc.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Close(ctx)
		_, _ = admin.Exec(ctx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		admin.Close()
	})
	s := &reverseSite{T: t, db: db}
	orgs, users := org.NewRepo(db), user.NewRepo(db)
	s.h = NewHandler(NewService(NewRepo(db), orgs, nil, users, nil), NewPolicy(org.NewPolicy(orgs)), nil, users, audit.NewService(audit.NewRepo(db), slog.Default()),
		nil, cloud.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key")), nil, nil, "r1")
	s.h.SetPublicIPs(NewPublicIPRepo(db))
	names := reversedns.New(db)
	s.must(names.EnsureTables(ctx))
	for _, table := range []string{"auditEvent", "users", "cloudResource", "pvePublicIp"} {
		s.must(db.C(table).Ensure(ctx))
	}
	names.Addresses, names.Held = s.h.publicIPs.HeldAddresses, s.h.publicIPs.HoldsAddress
	names.Resolvers = func(context.Context, string) ([]string, error) { return []string{"resolver"}, nil }
	names.Points = func(context.Context, []string, string, netip.Addr) (bool, error) { s.asked++; return s.forward, nil }
	names.Look = func(context.Context, []string, netip.Addr) (dnsnames.Reverse, error) {
		s.asked++
		return dnsnames.Reverse{Pointers: s.public, Confirmed: true}, nil
	}
	s.h.SetReverseDNS(names)
	r := chi.NewRouter()
	s.h.Routes(r)
	s.routes = r

	s.must(db.C("externalService").Upsert(ctx, "svc", externalservice.ExternalService{Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
		Config: map[string]any{"provider": "proxmox", "network": map[string]any{"publicNetworks": []any{
			map[string]any{"id": "wan", "name": "WAN", "cidr": "203.0.113.0/24"},
			map[string]any{"id": "wan2", "name": "WAN 2", "cidr": "203.0.113.128/25"},
			map[string]any{"id": "low", "name": "Low", "cidr": "192.0.2.0/24", "ranges": []any{"192.0.2.2-192.0.2.90"}},
			map[string]any{"id": "high", "name": "High", "cidr": "192.0.2.0/24", "ranges": []any{"192.0.2.80-192.0.2.250"}, "exclude": []any{"192.0.2.85"}},
			map[string]any{"id": "off", "name": "Off", "cidr": "198.51.100.0/24"},
			map[string]any{"id": "lan", "name": "LAN", "cidr": "10.1.0.0/24"},
			map[string]any{"id": "cgn", "name": "CGN", "cidr": "100.64.0.0/24"}}}}}))
	for _, id := range []string{"wan", "wan2", "low", "high", "lan", "cgn"} {
		s.must(names.Networks.Upsert(ctx, "svc/"+id, reversedns.Network{ServiceID: "svc", NetworkID: id, On: true, DNSServiceID: "dns"}))
	}
	services := []any{map[string]any{"serviceId": "svc"}}
	s.must(db.C("project").Upsert(ctx, "p1", Project{Name: "p1", Status: StatusEnabled, Services: services,
		Memberships: []Membership{{Sub: "alice", Role: "OWNER"}, {Sub: "viewer", Role: "MEMBER"}}}))
	s.must(db.C("project").Upsert(ctx, "p2", Project{Name: "p2", Status: StatusEnabled, Services: services, Memberships: []Membership{{Sub: "bob", Role: "OWNER"}}}))
	s.holds("p1", "wan", "203.0.113.7", "101")
	s.holds("p2", "wan", "203.0.113.9", "201")
	return s
}

func (s *reverseSite) must(err error) {
	s.Helper()
	if err != nil {
		s.Fatal(err)
	}
}

func (s *reverseSite) holds(project, network, ip, owner string) {
	s.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	s.must(s.db.C("pvePublicIp").Upsert(context.Background(), "svc/"+network+"/"+ip, PublicIP{ServiceID: "svc", NetworkID: network, IP: ip, Prefix: 24,
		ProjectID: project, ServerID: owner, NIC: publicNIC, CreatedAt: &now}))
}

func (s *reverseSite) status(project, status string) {
	s.Helper()
	_, err := s.db.C("project").SetByID(s.Context(), project, pgdoc.M{"status": status}, nil)
	s.must(err)
}

func (s *reverseSite) call(rc *httpx.RequestContext, method, path, body string) (int, string) {
	s.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(method, "/project/"+path, strings.NewReader(body))
	s.routes.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), rc)))
	return w.Code, w.Body.String()
}

// send is a call that must answer code. It answers data of the envelope.
func (s *reverseSite) send(sub string, code int, method, path, body string) json.RawMessage {
	s.Helper()
	got, text := s.call(&httpx.RequestContext{Sub: sub}, method, path, body)
	if got != code {
		s.Fatalf("%s %s %s as %s: %d %s, want %d", method, path, body, sub, got, text, code)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	s.must(json.Unmarshal([]byte(text), &env))
	return env.Data
}

func (s *reverseSite) one(raw json.RawMessage) PublicAddress {
	s.Helper()
	var v PublicAddress
	s.must(json.Unmarshal(raw, &v))
	return v
}

func (s *reverseSite) list(sub, project string) map[string]PublicAddress {
	s.Helper()
	var all []PublicAddress
	s.must(json.Unmarshal(s.send(sub, 200, "GET", project+"/public-addresses", ""), &all))
	out := map[string]PublicAddress{}
	for _, v := range all {
		out[v.IP] = v
	}
	return out
}

const reverseMine = "p1/public-addresses/svc/203.0.113.7/reverse"

func TestReverseNameOfACustomer(t *testing.T) {
	s := newReverseSite(t)
	if got := s.list("alice", "p1"); len(got) != 1 || !got["203.0.113.7"].Reverse.Offered || got["203.0.113.7"].Reverse.State != "" || s.asked != 0 {
		t.Fatalf("%+v after %d questions to the DNS", got, s.asked)
	}
	v := s.one(s.send("alice", 200, "PUT", reverseMine, `{"name":"Mail.Bücher.example."}`))
	if r := v.Reverse; r.Name != "mail.xn--bcher-kva.example" || r.State != reversedns.WaitingForward || len(r.Todo) != 1 || r.Todo[0].Values[2].Value != "203.0.113.7" {
		t.Fatalf("%+v", r)
	}
	s.forward, s.public = true, []string{"mail.xn--bcher-kva.example"}
	if v = s.one(s.send("alice", 200, "PUT", reverseMine, `{"name":"mail.bücher.example"}`)); v.Reverse.State != reversedns.Active || len(v.Reverse.Todo) != 0 || v.Reverse.Current != "" {
		t.Fatalf("%+v", v.Reverse)
	}
	asked := s.asked
	if got := s.list("alice", "p1")["203.0.113.7"].Reverse; got.State != reversedns.Active || s.asked != asked {
		t.Errorf("%+v, and the list asked the DNS %d times", got, s.asked-asked)
	}
	if v = s.one(s.send("alice", 200, "DELETE", reverseMine, "")); v.Reverse.State != reversedns.Removing || v.Reverse.Name != "" || v.Reverse.Warning != "" || v.Reverse.Current != "mail.xn--bcher-kva.example" {
		t.Errorf("%+v", v.Reverse)
	}
	s.public = nil
	for range 2 { // the second finds nothing to take out
		if v = s.one(s.send("alice", 200, "DELETE", reverseMine, "")); v.Reverse.State != "" || v.Reverse.Current != "" {
			t.Errorf("%+v", v.Reverse)
		}
	}

	var events []audit.AuditEvent
	for range 100 { // they are written behind the answer
		events = nil
		s.must(s.db.C("auditEvent").Find(t.Context(), pgdoc.M{"resourceType": "REVERSE_NAME"}, &events))
		if len(events) >= 3 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	done := map[string]int{}
	for _, ev := range events {
		done[ev.Action]++
		if ev.ProjectID != "p1" || len(ev.ResourceMetadata) != 3 || ev.ResourceMetadata["ip"] != "203.0.113.7" || ev.ResourceMetadata["name"] != "mail.xn--bcher-kva.example" {
			t.Errorf("%+v", ev)
		}
	}
	if done["SET"] != 2 || done["REMOVE"] != 1 {
		t.Errorf("audit: %v", done)
	}
}

// A removal that waits for another change of the name is logged with the name that it took out.
func TestReverseNameRemovedAfterAnotherChange(t *testing.T) {
	s := newReverseSite(t)
	names := s.h.reverseDNS
	names.Points = func(context.Context, []string, string, netip.Addr) (bool, error) { return false, nil }
	names.Look = func(context.Context, []string, netip.Addr) (dnsnames.Reverse, error) {
		return dnsnames.Reverse{Confirmed: true}, nil
	}
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	held, removed := names.Held, make(chan int, 1)
	names.Held = func(ctx context.Context, a reversedns.Address) (bool, error) { // the PUT has the lock of the address
		names.Held = held
		go func() {
			code, _ := s.call(&httpx.RequestContext{Sub: "alice"}, "DELETE", reverseMine, "")
			removed <- code
		}()
		for range 500 {
			tx, err := s.db.Tx(ctx)
			if err != nil {
				return false, err
			}
			var waits bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))").Scan(&waits); err != nil {
				return false, err
			}
			if waits {
				return held(ctx, a)
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false, errors.New("the DELETE does not wait")
	}
	// The DELETE may be done before the PUT reads the address for its answer.
	s.send("alice", 200, "PUT", reverseMine, `{"name":"b.example.org"}`)
	if code := <-removed; code != 200 {
		t.Fatalf("DELETE: %d", code)
	}
	var events []audit.AuditEvent
	for range 100 { // they are written behind the answer
		s.must(s.db.C("auditEvent").Find(t.Context(), pgdoc.M{"resourceType": "REVERSE_NAME", "action": "REMOVE"}, &events))
		if len(events) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(events) != 1 || events[0].ResourceMetadata["name"] != "b.example.org" {
		t.Errorf("%+v", events)
	}
}

// Every way to an address of another project ends like one to an address that is not there.
func TestReverseNameAccess(t *testing.T) {
	s := newReverseSite(t)
	const body = `{"name":"a.example.org"}`
	for _, method := range []string{"PUT", "DELETE"} {
		unknown, theirs := "", ""
		for _, ip := range []string{"203.0.113.9", "203.0.113.99", "nonsense"} {
			code, text := s.call(&httpx.RequestContext{Sub: "alice"}, method, "p1/public-addresses/svc/"+ip+"/reverse", body)
			if code != 404 {
				t.Errorf("%s of %s: %d %s", method, ip, code, text)
			}
			if unknown, theirs = theirs, text; unknown != "" && unknown != theirs {
				t.Errorf("%s tells addresses apart: %s, %s", method, unknown, theirs)
			}
		}
		s.send("alice", 404, method, "p1/public-addresses/other/203.0.113.7/reverse", body)
		s.send("bob", 404, method, reverseMine, body)
		s.send("bob", 404, method, "p1/public-addresses/svc/203.0.113.9/reverse", body)
	}
	s.send("bob", 404, "GET", "p1/public-addresses", "")

	token := func(project, level string, read bool) *httpx.RequestContext {
		return &httpx.RequestContext{Sub: "alice", ProjectToken: &httpx.ProjectToken{ProjectID: project, Level: level, ReadRequest: read}}
	}
	for _, tc := range []struct {
		rc     *httpx.RequestContext
		method string
		path   string
		code   int
	}{
		{&httpx.RequestContext{Sub: "viewer"}, "GET", "p1/public-addresses", 403},
		{&httpx.RequestContext{Sub: "viewer"}, "PUT", reverseMine, 403},
		{&httpx.RequestContext{Sub: "viewer"}, "DELETE", reverseMine, 403},
		{token("p1", "metrics", true), "GET", "p1/public-addresses", 403},
		{token("p1", "read", true), "GET", "p1/public-addresses", 200},
		{token("p1", "read", false), "PUT", reverseMine, 403},
		{token("p1", "read", false), "DELETE", reverseMine, 403},
		{token("p2", "manage", true), "GET", "p1/public-addresses", 404},
		{token("p2", "manage", false), "PUT", reverseMine, 404},
		{token("p1", "manage", false), "PUT", "p1/public-addresses/svc/203.0.113.9/reverse", 404},
		{token("p1", "manage", false), "PUT", reverseMine, 200},
		{token("p1", "manage", false), "DELETE", reverseMine, 200},
	} {
		if code, text := s.call(tc.rc, tc.method, tc.path, body); code != tc.code {
			t.Errorf("%s %s as %s %+v: %d %s, want %d", tc.method, tc.path, tc.rc.Sub, tc.rc.ProjectToken, code, text, tc.code)
		}
	}
}

func TestReverseNameAcrossOrganizations(t *testing.T) {
	s := newReverseSite(t)
	for id, sub := range map[string]string{"p1": "alice", "p2": "bob"} {
		_, err := s.db.C("project").SetByID(t.Context(), id, pgdoc.M{"organizationId": "org-" + id}, nil)
		s.must(err)
		s.must(s.db.C("organization_members").Upsert(t.Context(), sub, org.Member{OrganizationID: "org-" + id, Sub: sub, Roles: []string{"OWNER"}}))
	}
	s.send("alice", 200, "PUT", reverseMine, `{"name":"mail.example.org"}`)
	s.send("bob", 404, "GET", "p1/public-addresses", "")
	if _, found := s.list("bob", "p2")[reverseIP]; found {
		t.Fatal("another organization's address was listed")
	}
	for _, method := range []string{"PUT", "DELETE"} {
		for _, project := range []string{"p1", "p2"} {
			s.send("bob", 404, method, project+"/public-addresses/svc/"+reverseIP+"/reverse", `{"name":"other.example.org"}`)
		}
	}
	if got := s.list("alice", "p1")[reverseIP].Reverse.Name; got != "mail.example.org" {
		t.Fatalf("name changed: %q", got)
	}
}

func TestReverseNameAfterNetworkChange(t *testing.T) {
	s := newReverseSite(t)
	s.send("alice", 200, "PUT", reverseMine, `{"name":"mail.example.org"}`)
	for _, networks := range [][]externalservice.PVEPublicNetwork{
		{{ID: "wan", CIDR: "10.0.0.0/24"}}, nil,
	} {
		_, err := s.db.C("externalService").SetByID(t.Context(), "svc", pgdoc.M{"config.network.publicNetworks": networks}, nil)
		s.must(err)
		if r := s.list("alice", "p1")[reverseIP].Reverse; r.Offered || r.Name != "mail.example.org" {
			t.Errorf("after changing the public pool: %+v", r)
		}
		s.send("alice", 409, "PUT", reverseMine, `{"name":"other.example.org"}`)
	}
	s.send("alice", 200, "DELETE", reverseMine, "")
}

func TestReverseNameRefused(t *testing.T) {
	s := newReverseSite(t)
	s.holds("p1", "off", "198.51.100.7", "101")
	s.holds("p1", "lan", "10.1.0.7", "101")
	s.holds("p1", "cgn", "100.64.0.7", "101")
	s.holds("p1", "wan", "203.0.113.200", "101") // wan2 has it too
	s.holds("p1", "low", "192.0.2.7", "101")
	s.holds("p1", "low", "192.0.2.85", "101") // left out of the other one
	s.holds("p1", "low", "192.0.2.88", "101") // both hand it out
	list := s.list("alice", "p1")
	for ip, want := range map[string]bool{"203.0.113.7": true, "198.51.100.7": false, "10.1.0.7": false, "100.64.0.7": false, "203.0.113.200": false,
		"192.0.2.7": true, "192.0.2.85": true, "192.0.2.88": false} {
		if v, ok := list[ip]; !ok || v.Reverse.Offered != want {
			t.Errorf("%s is offered: %t, want %t", ip, v.Reverse.Offered, want)
		}
		if !want {
			s.send("alice", 409, "PUT", "p1/public-addresses/svc/"+ip+"/reverse", `{"name":"a.example.org"}`)
			s.send("alice", 200, "DELETE", "p1/public-addresses/svc/"+ip+"/reverse", "")
		}
	}
	for _, body := range []string{``, `{`, `{"name":1}`, `{"name":""}`, `{"name":"nodots"}`, `{"name":"*.example.org"}`, `{"name":"a b.example.org"}`, `{"name":"203.0.113.7"}`,
		`{"name":"` + strings.Repeat("a", 5000) + `.example.org"}`} {
		s.send("alice", 400, "PUT", reverseMine, body)
	}
	if n, err := s.h.reverseDNS.Names.Count(t.Context(), pgdoc.M{}); err != nil || n != 0 || s.asked != 0 {
		t.Errorf("%d rows (%v) and %d questions to the DNS after refused names", n, err, s.asked)
	}

	s.must(s.db.C("dns_lookup").Upsert(t.Context(), "p1/reverse", map[string]any{"projectId": "p1", "minute": time.Now().Unix()/60 + 5, "count": dnsLookupsPerMinute - 1}))
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	s.send("alice", 429, "PUT", reverseMine, `{"name":"b.example.org"}`)
	if got := s.list("alice", "p1")["203.0.113.7"].Reverse.Name; got != "a.example.org" {
		t.Errorf("the refused change was stored: %s", got)
	}

	s.status("p1", StatusDisabled)
	s.send("alice", 409, "PUT", reverseMine, `{"name":"a.example.org"}`)
	s.send("alice", 200, "DELETE", reverseMine, "")
	s.status("p1", StatusScheduledForDeletion)
	s.send("alice", 409, "PUT", reverseMine, `{"name":"a.example.org"}`)

	s.status("p1", StatusEnabled)
	s.h.SetReverseDNS(nil)
	s.send("alice", 503, "GET", "p1/public-addresses", "")
	s.send("alice", 503, "PUT", reverseMine, `{"name":"a.example.org"}`)
	s.send("alice", 503, "DELETE", reverseMine, "")
}

// The address says what holds it: a server, a balancer on one machine, or a pair.
func TestReverseNameResources(t *testing.T) {
	s := newReverseSite(t)
	s.holds("p1", "wan", "203.0.113.10", "102")
	s.holds("p1", "wan", "203.0.113.11", LBAddressOwner("pair"))
	for _, row := range []cloud.CloudResource{
		{ExternalID: "101", Type: cloud.TypeServer, Data: map[string]any{"server": map[string]any{"name": "web"}}},
		{ExternalID: "lb-1", Type: cloud.TypeLoadBalancer, Data: map[string]any{lbDataKey: map[string]any{"id": "one", "name": "front", "serverId": "102"}}},
		{ExternalID: "lb-2", Type: cloud.TypeLoadBalancer, Data: map[string]any{lbDataKey: map[string]any{"id": "pair", "name": "back", "ha": true}}},
	} {
		row.ProjectID, row.ServiceID = "p1", "svc"
		s.must(s.db.C("cloudResource").Upsert(t.Context(), row.ExternalID, row))
	}
	list := s.list("alice", "p1")
	for ip, want := range map[string]PublicAddressResource{"203.0.113.7": {"101", "server", "web"}, "203.0.113.10": {"lb-1", "loadBalancer", "front"}, "203.0.113.11": {"lb-2", "loadBalancer", "back"}} {
		if got := list[ip].Resource; got != want {
			t.Errorf("%s: %+v, want %+v", ip, got, want)
		}
		s.send("alice", 200, "PUT", "p1/public-addresses/svc/"+ip+"/reverse", `{"name":"a.example.org"}`)
	}
}

// A rollback left another address on the card. The DNS pass can read the name before the repair and the allocation after it.
func TestReverseNameOnPublicNetworkRepair(t *testing.T) {
	vm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch {
		case strings.HasSuffix(r.URL.Path, "/cluster/resources"):
			data = []pve.ClusterResource{{Type: "qemu", Node: "n", Pool: "pc-p1", VMID: 101}}
		case strings.HasSuffix(r.URL.Path, "/status/current"):
			data = pgdoc.M{"status": "stopped"}
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/config"):
			data = pgdoc.M{"net1": "virtio,bridge=wan", "ipconfig1": "ip=203.0.113.8/24"}
		case r.Method == http.MethodGet:
			data = []any{}
		}
		_ = json.NewEncoder(w).Encode(pgdoc.M{"data": data})
	}))
	defer vm.Close()
	ps, err := pve.NewService(pve.Config{APIURL: vm.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		bound bool
		want  string
	}{
		{"server row", true, "mail.example.org"},
		{"legacy", false, "mail.example.org"},
		{"legacy with a previous holder's name", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := newReverseSite(t)
			es, err := s.h.esSvc.Get(ctx, "svc")
			s.must(err)
			server, err := s.h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "svc", ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101"})
			s.must(err)
			const id = "svc/wan/203.0.113.7"
			if tc.bound {
				_, err := s.h.publicIPs.col.SetByID(ctx, id, pgdoc.M{"rowId": server.ID}, nil)
				s.must(err)
			}
			s.forward, s.public = true, []string{"mail.example.org"}
			s.send("alice", 200, "PUT", reverseMine, `{"name":"mail.example.org"}`)
			if tc.want == "" {
				s.holds("p1", "wan", "203.0.113.7", "101") // same project, different allocation
			}
			before, err := s.h.publicIPs.ForServer(ctx, "svc", "101")
			s.must(err)
			var ip *PublicIP
			names := s.h.reverseDNS
			names.Addresses = func(ctx context.Context) ([]reversedns.Address, error) {
				names.Addresses = s.h.publicIPs.HeldAddresses
				ip, _, err = s.h.pvePlugPublic(ctx, ps, es, &Project{ID: "p1"}, server, "wan", false)
				s.must(err)
				return names.Addresses(ctx)
			}
			names.Pass(ctx)
			names.Pass(ctx)
			if ip == nil || ip.ID != id || ip.CreatedAt.Equal(*before[0].CreatedAt) != tc.bound {
				t.Errorf("allocation after repair: %+v, was %+v", ip, before[0])
			}
			got := s.list("alice", "p1")["203.0.113.7"].Reverse
			if got.Name != tc.want || tc.want != "" && got.State != reversedns.Active {
				t.Fatalf("reverse name after repair: %+v, want %q", got, tc.want)
			}
		})
	}
}

// The next holder of an address sees nothing of the last one but what the whole internet sees.
func TestReverseNameOfTheHolderBefore(t *testing.T) {
	s := newReverseSite(t)
	s.forward, s.public = true, []string{"old.example.net"}
	s.send("alice", 200, "PUT", reverseMine, `{"name":"old.example.net"}`)
	s.holds("p2", "wan", "203.0.113.7", "201")
	for range 2 { // before the pass that ends the name, and after it
		r := s.list("bob", "p2")["203.0.113.7"].Reverse
		if r.Name != "" || r.State != "" || r.CheckedAt != nil || r.Current != "old.example.net" || !strings.Contains(r.Warning, "old.example.net") {
			t.Errorf("%+v", r)
		}
		s.h.reverseDNS.Pass(t.Context())
	}
	if got := s.list("alice", "p1"); len(got) != 0 {
		t.Errorf("the last holder still sees it: %v", got)
	}
	s.send("alice", 404, "DELETE", reverseMine, "")
}

// slowBody is a request body that arrives after something else happened.
type slowBody struct {
	first func()
	io.Reader
}

func (b *slowBody) Read(p []byte) (int, error) {
	if b.first != nil {
		b.first()
		b.first = nil
	}
	return b.Reader.Read(p)
}

// The address goes to another project while the request of the last holder is still arriving.
func TestReverseNameOfAnAddressThatMoved(t *testing.T) {
	s := newReverseSite(t)
	body := &slowBody{Reader: strings.NewReader(`{"name":"a.example.org"}`), first: func() {
		s.must(s.h.publicIPs.ReleaseServer(t.Context(), "svc", "101"))
		s.holds("p2", "wan", "203.0.113.7", "201")
		s.send("bob", 200, "PUT", "p2/public-addresses/svc/203.0.113.7/reverse", `{"name":"b.example.org"}`)
	}}
	r := httptest.NewRequest("PUT", "/project/"+reverseMine, body)
	w := httptest.NewRecorder()
	s.routes.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: "alice"})))
	if w.Code != 404 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if r := s.list("bob", "p2")["203.0.113.7"].Reverse; r.Name != "b.example.org" || r.State != reversedns.WaitingForward {
		t.Errorf("%+v", r)
	}
}

// A release waits for a wish that is being stored, so that the next pass finds the wish of an address that is gone.
func TestReleaseWaitsForAWish(t *testing.T) {
	s := newReverseSite(t)
	held, err := s.h.publicIPs.PublicForProject(t.Context(), "svc", "p1")
	s.must(err)
	released := make(chan error, 1)
	s.must(s.db.WithTx(t.Context(), func(ctx context.Context) error {
		if ok, err := s.h.publicIPs.HoldsAddress(ctx, held[0].reverseAddress()); !ok || err != nil {
			t.Errorf("%t, %v", ok, err)
		}
		go func() { released <- s.h.publicIPs.ReleaseServer(t.Context(), "svc", "101") }()
		select {
		case err := <-released:
			t.Errorf("released meanwhile (%v)", err)
			released <- err
		case <-time.After(200 * time.Millisecond):
		}
		return nil
	}))
	s.must(<-released)
	if ok, err := s.h.publicIPs.HoldsAddress(t.Context(), held[0].reverseAddress()); ok || err != nil {
		t.Errorf("after the release: %t, %v", ok, err)
	}
}

// failingZone is a PowerDNS server whose error has a secret in it.
type failingZone struct{}

func (failingZone) Zone(context.Context, string, netip.Addr) (*reversedns.Zone, error) {
	return &reversedns.Zone{ServiceID: "svc", NetworkID: "wan"}, nil
}
func (failingZone) Set(context.Context, *reversedns.Zone, netip.Addr, string, string, func(context.Context, int) (bool, error)) (int, error) {
	return 0, fmt.Errorf("%s: %w", reverseSentinel, errors.Join(errors.New(reverseSentinel), powerdns.Failure{Op: "PATCH", Status: 500, ProviderID: "dns"}))
}
func (failingZone) Here(*reversedns.Zone, netip.Addr, dnsnames.Reverse) bool { return true }
func (failingZone) Pass(context.Context)                                     {}

func TestReverseNameHidesTheServersText(t *testing.T) {
	var log bytes.Buffer
	was := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(was)
	s := newReverseSite(t)
	s.h.reverseDNS.Writer, s.forward = failingZone{}, true
	raw := s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	if v := s.one(raw); v.Reverse.State != reversedns.Failed || v.Reverse.Message == "" {
		t.Errorf("%+v", v.Reverse)
	}
	s.h.reverseDNS.Pass(t.Context())
	list := s.send("alice", 200, "GET", "p1/public-addresses", "")
	var events []map[string]any
	for range 100 {
		if s.must(s.db.C("auditEvent").Find(t.Context(), pgdoc.M{}, &events)); len(events) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if text := fmt.Sprint(string(raw), string(list), log.String(), events); strings.Contains(text, reverseSentinel) || len(events) == 0 || !strings.Contains(log.String(), `"op":"PATCH"`) {
		t.Error(text)
	}
}

func TestTeardownEndsReverseNames(t *testing.T) {
	s := newReverseSite(t)
	s.forward, s.public = true, []string{"a.example.org"}
	s.send("alice", 200, "PUT", reverseMine, `{"name":"a.example.org"}`)
	_, err := s.db.C("project").SetByID(t.Context(), "p1", pgdoc.M{"status": StatusDeleteInProgress, "services": []any{}}, nil)
	s.must(err)
	s.must(s.h.TeardownProject(t.Context(), "p1"))
	var n reversedns.Name
	if found, err := s.h.reverseDNS.Names.Get(t.Context(), "svc/203.0.113.7", &n); err != nil || !found || n.ProjectID != "" || n.Name != "" || len(n.Remove) != 1 {
		t.Errorf("%+v, %v", n, err)
	}
}

// countQueries keeps the statements that a database runs (countedDB).
type countQueries struct {
	mu   sync.Mutex
	sqls []string
}

func (c *countQueries) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sqls = append(c.sqls, q.SQL)
	return ctx
}

func (*countQueries) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *countQueries) of(text string) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, sql := range c.sqls {
		if strings.Contains(sql, text) {
			n++
		}
	}
	return n
}

func countedDB(t *testing.T, db *pgdoc.DB) (*pgdoc.DB, *countQueries) {
	t.Helper()
	cfg, count := db.Pool.Config(), &countQueries{}
	cfg.ConnConfig.Tracer = count
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &pgdoc.DB{Pool: pool}, count
}

// The list reads the names and the zones once, however many addresses the project has.
func TestPublicAddressesReadOnce(t *testing.T) {
	s := newReverseSite(t)
	ctx := t.Context()
	for i := range 5 {
		s.holds("p1", "wan", fmt.Sprintf("203.0.113.%d", i+20), "101")
	}
	s.send("alice", 200, "PUT", reverseMine, `{"name":"mail.example.org"}`)
	for id, block := range map[string]string{"a": "203.0.113.0/25", "b": "203.0.113.24/31"} { // .24 is in two zones
		s.must(s.h.reverseDNS.Zones.Upsert(ctx, id, reversedns.Zone{ServiceID: "svc", NetworkID: "wan", Block: block, Zone: id}))
	}
	db, count := countedDB(t, s.db)
	s.h.SetReverseDNS(reversedns.New(db))
	got := s.list("alice", "p1")
	if len(got) != 6 || got["203.0.113.7"].Reverse.Name != "mail.example.org" || got["203.0.113.20"].Reverse.Name != "" ||
		!got["203.0.113.20"].Reverse.Offered || got["203.0.113.24"].Reverse.Offered {
		t.Errorf("%+v", got)
	}
	if names, zones := count.of(`FROM "dns_ptr"`), count.of(`FROM "dns_reverse_zone"`); names != 1 || zones != 1 {
		t.Errorf("names read %d times, zones %d times", names, zones)
	}
}
