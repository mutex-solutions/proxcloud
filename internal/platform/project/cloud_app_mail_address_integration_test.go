//go:build integration

package project

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMailAddressHolds(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 6, "p2": 6})
	pve := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api2/json/pools/"):
			_, _ = w.Write([]byte(`{"data":{"members":[]}}`))
		case r.Method == "DELETE":
			_, _ = w.Write([]byte(`{"data":null}`))
		default:
			_, _ = w.Write([]byte(`{"data":[]}`))
		}
	}))
	t.Cleanup(pve.Close)
	h := serverJobHandler(ctx, t, db, jobs, pve.URL)
	h.sdnLock = lock.New(db)
	must(h.SetApps(ctx, nil, db, nil))
	h.SetPublicIPs(h.publicIPs)
	pn := externalservice.PVEPublicNetwork{ID: "pub", CIDR: "203.0.113.0/24", Gateway: "203.0.113.1", Ranges: []string{"203.0.113.5"}}
	_, err := db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.network": pgdoc.M{"publicNetworks": []externalservice.PVEPublicNetwork{pn}}}, nil)
	must(err)
	const domain, mx, web = "example.org", "mx.example.org", "mail.example.org"
	var zone atomic.Bool
	var mode atomic.Int32
	var queries atomic.Int32
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	server := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		queries.Add(1)
		m := new(dns.Msg).SetReply(q)
		question := q.Question[0]
		answer := func(value string) {
			rr, err := dns.NewRR(question.Name + " 60 IN " + value)
			if err != nil {
				t.Error(err)
			}
			m.Answer = append(m.Answer, rr)
		}
		switch mode.Load() {
		case 1: // webmail A only
			if question.Name == web+"." && question.Qtype == dns.TypeA {
				answer("A 203.0.113.5")
			}
		case 2: // MX to a different name
			if question.Name == domain+"." && question.Qtype == dns.TypeMX {
				answer("MX 10 Else.Example.org.")
			} else if question.Name == "else.example.org." && question.Qtype == dns.TypeA {
				answer("A 203.0.113.5")
			}
		case 3:
			m.Rcode = dns.RcodeServerFailure
		case 4:
			if question.Name == domain+"." && question.Qtype == dns.TypeMX {
				answer("MX 10 MAIL.Example.org.")
			} else if question.Name == web+"." && question.Qtype == dns.TypeA {
				answer("A 203.0.113.8")
			}
		}
		_ = w.WriteMsg(m)
	})}
	go func() { _ = server.ActivateAndServe() }()
	t.Cleanup(func() { _ = server.Shutdown() })
	h.dnsNames = dnsnames.NewEngine(db.C("dns_name"), func(context.Context, string) ([]dnsnames.Place, error) {
		if zone.Load() {
			return []dnsnames.Place{{Name: "example.org.", Key: "zone", Backend: appZone{}}}, nil
		}
		return nil, nil
	}, func(context.Context, string) ([]string, error) { return []string{listener.Addr().String()}, nil })
	col := h.publicIPs.col
	at := time.Now().UTC().Add(-time.Hour)
	base := PublicIP{ID: "svc/pub/203.0.113.5", ServiceID: "svc", ProjectID: "p1", ServerID: "100", NetworkID: "pub", IP: "203.0.113.5", NIC: publicNIC, Prefix: 24, CreatedAt: &at}
	save := func(row PublicIP) { _, err := col.InsertOne(ctx, row); must(err) }
	app := appRow{ID: "mailapp", PublicNetworkID: "pub", Values: map[string]any{"domain": domain, "mxHost": mx, "webHost": web},
		Roles: []appRole{{Name: "gateway", ServerID: base.ServerID, PublicIP: base.IP, Addresses: []appAddress{{ID: base.ID, CreatedAt: at}}}}}
	const noteID = "mailapp-gateway"
	note := func() { must(h.noteMailAddresses(ctx, &app, "p1", "svc")) }
	lookup := func(id string) (a mailAddress) {
		t.Helper()
		found, err := h.mailAddresses.Get(ctx, id, &a)
		if err != nil || !found {
			t.Fatalf("mail note %s: found = %t, error = %v", id, found, err)
		}
		return a
	}
	list := func() []HeldAddressView { rows, err := h.HeldAddresses(ctx); must(err); return rows }
	set := func(s *pgdoc.Store, id string, p pgdoc.M) { _, err := s.SetByID(ctx, id, p, nil); must(err) }
	reset := func() {
		_, err := col.DeleteMany(ctx, pgdoc.M{})
		must(err)
		_, err = h.mailAddresses.DeleteMany(ctx, pgdoc.M{})
		must(err)
	}
	assertHeld := func() {
		t.Helper()
		got, err := h.publicIPs.PublicOfService(ctx, "svc")
		if err != nil || len(got) != 1 || got[0].ID != base.ID || got[0].NIC != mailHoldNIC || got[0].ProjectID != "" || got[0].ServerID != "mail:mailapp" || got[0].IsPublic() {
			t.Fatalf("pool allocations: %+v, %v", got, err)
		}
		if held := list(); len(held) != 1 || held[0].ID != noteID || held[0].HeldSince == nil {
			t.Fatalf("held list: %+v", held)
		}
		if _, err := h.publicIPs.Allocate(ctx, "svc", "p2", "200", publicNIC, pn); err == nil || !strings.Contains(err.Error(), "no free IP address") {
			t.Fatalf("next tenant should have no free address, got %v", err)
		}
	}
	for _, how := range []string{"server", "nic", "project", "inventory"} {
		t.Run(how, func(t *testing.T) {
			reset()
			save(base)
			note()
			note()
			other := base
			other.ID, other.IP = "svc/pub/203.0.113.6", "203.0.113.6"
			if how != "inventory" {
				save(other)
			}
			before := queries.Load()
			switch how {
			case "server":
				must(h.publicIPs.ReleaseServer(ctx, "svc", base.ServerID))
			case "nic":
				must(h.publicIPs.ReleaseNIC(ctx, "svc", base.ServerID, publicNIC))
			case "project":
				must(h.publicIPs.ReleaseProject(ctx, "svc", "p1"))
			case "inventory":
				row, err := h.cloud.Insert(ctx, &cloud.CloudResource{Type: cloud.TypeServer, ServiceID: "svc", ProjectID: "p1", ExternalID: base.ServerID, CreatedAt: &at})
				must(err)
				archived, err := h.cloud.DeleteAndArchiveIfUnchanged(ctx, row, time.Now().UTC())
				if err != nil || !archived {
					t.Fatalf("archive: %t %v", archived, err)
				}
				changed, err := h.publicIPs.ReleaseIfUnchanged(ctx, base, row)
				if err != nil || !changed {
					t.Fatalf("inventory release: %t %v", changed, err)
				}
			}
			if queries.Load() != before {
				t.Fatal("release queried DNS")
			}
			assertHeld()
			// Even a broad release cannot delete the now-projectless hold.
			must(h.publicIPs.release(ctx, pgdoc.M{"serviceId": "svc"}))
			assertHeld()
		})
	}

	t.Run("sweep and quota", func(t *testing.T) {
		proj := &Project{ID: "p1", Quota: map[string]any{"floatingIps": 1}}
		es := &externalservice.ExternalService{ID: "svc"}
		quota := func(project string, want int) {
			t.Helper()
			n, err := h.pveNetworkQuota(ctx, project, "svc", proj.Quota, nil)
			if err != nil || n.FloatingIPs.Used != want || len(n.Addresses) != want || want == 1 && n.Addresses[0].Kind != "held" {
				t.Fatalf("quota for %s: %+v, %v", project, n, err)
			}
		}
		quota("p1", 1)
		quota("p2", 0)
		if err := h.enforcePVEQuota(ctx, proj, es, pveQuotaDemand{FloatingIPs: 1}); err == nil || err.Status != 409 {
			t.Fatalf("held address did not count at quota gate: %v", err)
		}
		due := func() { set(h.mailAddresses, noteID, pgdoc.M{"checkedAt": time.Now().UTC().Add(-61 * time.Minute)}) }
		sweep := func() { due(); must(h.sweepHeldAddresses(ctx)) }
		for answer, points := range map[int32]string{1: web + " leads here", 2: "else.example.org leads here", 3: "no answer"} {
			set(h.mailAddresses, noteID, pgdoc.M{"clearSince": time.Now().UTC().Add(-25 * time.Hour)})
			mode.Store(answer)
			sweep()
			if row := lookup(noteID); row.Points != points || row.ClearSince != nil {
				t.Fatalf("DNS answer %d: points %q, clear since %v", answer, row.Points, row.ClearSince)
			}
		}
		mode.Store(0)
		due()
		before := queries.Load()
		errs := make(chan error, 2)
		var start sync.WaitGroup
		start.Add(1)
		for range 2 {
			go func() { start.Wait(); errs <- h.sweepHeldAddresses(ctx) }()
		}
		start.Done()
		must(<-errs)
		must(<-errs)
		if delta := queries.Load() - before; delta != 3 {
			t.Fatalf("two replicas made %d DNS queries; want one MX and two A", delta)
		}
		first := lookup(noteID).ClearSince
		if first == nil {
			t.Fatal("clear window did not start")
		}
		set(h.mailAddresses, noteID, pgdoc.M{"clearSince": first.Add(-23 * time.Hour)})
		sweep()
		if row := lookup(noteID); !row.ClearSince.Equal(first.Add(-23 * time.Hour)) {
			t.Fatalf("23 hours clear should not free or restart the hold: %+v", row)
		}
		mode.Store(1)
		sweep()
		mode.Store(0)
		sweep()
		if row := lookup(noteID); row.ClearSince == nil || row.ClearSince.Before(*first) {
			t.Fatalf("record did not restart the clear window: %+v", row)
		}
		set(h.mailAddresses, noteID, pgdoc.M{"clearSince": time.Now().UTC().Add(-24 * time.Hour)})
		sweep()
		if got := list(); len(got) != 0 {
			t.Fatalf("sweep left holds: %+v", got)
		}
		quota("p1", 0)
		if err := h.enforcePVEQuota(ctx, proj, es, pveQuotaDemand{FloatingIPs: 1}); err != nil {
			t.Fatalf("quota still charged after freeing: %v", err)
		}
		got, err := h.publicIPs.Allocate(ctx, "svc", "p2", "200", publicNIC, pn)
		if err != nil || got.IP != base.IP {
			t.Fatalf("next allocation: %+v, %v", got, err)
		}
	})

	t.Run("release rereads after the share guard", func(t *testing.T) {
		reset()
		save(base)
		note()
		late := base
		late.ID, late.IP = "svc/pub/203.0.113.6", "203.0.113.6"
		guard := h.publicIPs.guard
		defer func() { h.publicIPs.guard = guard }()
		first := true
		h.publicIPs.guard = func(ctx context.Context, projectID string, rows []PublicIP, release func() error) error {
			return guard(ctx, projectID, rows, func() error {
				if first {
					first = false
					set(col, base.ID, pgdoc.M{"serverId": "101"})
					save(late)
				} else {
					set(col, base.ID, pgdoc.M{"serverId": "102"})
				}
				return release()
			})
		}
		if err := h.publicIPs.ReleaseProject(ctx, "svc", "p1"); !errors.Is(err, errAddressReleaseChanged) {
			t.Fatalf("release should retry when the share guard missed an allocation: %v", err)
		}
		if rows, err := h.publicIPs.PublicForProject(ctx, "svc", "p1"); err != nil || len(rows) != 2 || len(list()) != 0 {
			t.Fatalf("release changed allocations before retry: %+v, %v", rows, err)
		}
		must(h.publicIPs.ReleaseProject(ctx, "svc", "p1"))
		assertHeld()
	})

	t.Run("release rolls back a match added after locking", func(t *testing.T) {
		reset()
		save(base)
		note()
		hold := h.publicIPs.hold
		defer func() { h.publicIPs.hold = hold }()
		h.publicIPs.hold = func(tc context.Context, row PublicIP) (bool, error) {
			late := base
			late.ID, late.IP = "svc/pub/203.0.113.6", "203.0.113.6"
			save(late)
			return hold(tc, row)
		}
		if err := h.publicIPs.ReleaseProject(ctx, "svc", "p1"); !errors.Is(err, errAddressReleaseChanged) {
			t.Fatalf("release should retry when another allocation matches after locking: %v", err)
		}
		if rows, err := h.publicIPs.PublicForProject(ctx, "svc", "p1"); err != nil || len(rows) != 2 || len(list()) != 0 {
			t.Fatalf("release did not roll back delete and hold: %+v, %v", rows, err)
		}
	})

	t.Run("operator and allocation generation", func(t *testing.T) {
		reset()
		save(base)
		note()
		var notFound *httpx.HTTPError
		if err := h.FreeHeldAddress(ctx, noteID); !errors.As(err, &notFound) || notFound.Status != 404 {
			t.Fatalf("operator can free a live address: %v", err)
		}
		newTime := at.Add(time.Nanosecond)
		set(col, base.ID, pgdoc.M{"createdAt": newTime})
		must(h.publicIPs.ReleaseServer(ctx, "svc", base.ServerID))
		if got, err := h.publicIPs.PublicOfService(ctx, "svc"); err != nil || len(got) != 0 {
			t.Fatalf("stale note held a different generation: %+v, %v", got, err)
		}
		must(h.sweepHeldAddresses(ctx))
		if found, err := h.mailAddresses.Exists(ctx, pgdoc.M{"_id": noteID}); err != nil || found {
			t.Fatalf("stale note was not pruned: %t %v", found, err)
		}
		save(base)
		note()
		must(h.publicIPs.ReleaseServer(ctx, "svc", base.ServerID))
		other := base
		other.ID, other.IP, other.CreatedAt = "svc/pub/203.0.113.6", "203.0.113.6", &newTime
		save(other)
		moved := app
		moved.Roles = []appRole{{Name: "gateway", PublicIP: other.IP, Addresses: []appAddress{{ID: other.ID, CreatedAt: newTime}}}}
		must(h.noteMailAddresses(ctx, &moved, "p1", "svc"))
		if row := lookup(noteID); row.AddressID != other.ID || row.HeldSince != nil {
			t.Fatalf("replacement address note: %+v", row)
		}
		held := list()
		if len(held) != 1 || !strings.HasPrefix(held[0].ID, noteID+"-") || held[0].IP != base.IP {
			t.Fatalf("old role address lost: %+v", held)
		}
		must(h.FreeHeldAddress(ctx, held[0].ID))
		if err := h.FreeHeldAddress(ctx, held[0].ID); !errors.As(err, &notFound) || notFound.Status != 404 || len(list()) != 0 {
			t.Fatalf("free is not generation bound: %v", err)
		}
	})

	t.Run("mail names", func(t *testing.T) {
		for _, tc := range []struct {
			mode          int32
			portal        bool
			gateway, want string
			ours          map[string]string
		}{
			{gateway: mx},
			{mode: 2, gateway: mx},
			{mode: 4, gateway: mx, want: "webHost"},
			{mode: 4, gateway: mx, ours: map[string]string{"mailbox": "203.0.113.8"}},
			{portal: true, gateway: "www.example.org", want: "mxHost"},
			{mode: 3, gateway: mx, want: "503"},
		} {
			mode.Store(tc.mode)
			zone.Store(tc.portal)
			problems, err := h.mailNameProblems(ctx, "p1", "EXAMPLE.org.", tc.gateway, "MAIL.Example.org.", tc.ours)
			if tc.want == "503" {
				var he *httpx.HTTPError
				if !errors.As(err, &he) || he.Status != 503 {
					t.Fatalf("DNS outage: %v", err)
				}
			} else if err != nil || tc.want == "" && len(problems) != 0 || tc.want != "" && (len(problems) != 1 || problems[0].Field != tc.want) {
				t.Fatalf("DNS mode %d want %q: %+v, %v", tc.mode, tc.want, problems, err)
			}
		}
	})

	t.Run("project and organization teardown", func(t *testing.T) {
		zone.Store(false)
		for i, modeOnDelete := range []int32{2, 3} {
			reset()
			save(base)
			note()
			const orgID = "organization"
			_, err := db.C("organization").InsertOne(ctx, pgdoc.M{"_id": orgID})
			must(err)
			set(db.C("project"), "p1", pgdoc.M{"status": StatusDeleteInProgress, "organizationId": orgID, "services": []pgdoc.M{{"serviceId": "svc"}}})
			mode.Store(modeOnDelete)
			if i == 0 {
				_, err = db.Pool.Exec(ctx, `CREATE FUNCTION reject_mail_hold() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test: hold write failed'; END $$;
					CREATE TRIGGER reject_mail_hold BEFORE UPDATE ON app_mail_address FOR EACH ROW EXECUTE FUNCTION reject_mail_hold()`)
				must(err)
				neighbor := base
				neighbor.ID, neighbor.IP = "svc/pub/203.0.113.7", "203.0.113.7"
				save(neighbor)
				if err := h.TeardownProject(ctx, "p1"); err == nil {
					t.Fatal("project deletion ignored a failed hold write")
				}
				p, err := h.svc.GetProjectByID(ctx, "p1")
				must(err)
				rows, err := h.publicIPs.PublicForProject(ctx, "svc", "p1")
				if err != nil || len(rows) != 2 || p.Status != StatusDeleteInProgress || len(list()) != 0 {
					t.Fatalf("partial release: %s, %+v, %v", p.Status, rows, err)
				}
				_, err = db.Pool.Exec(ctx, `DROP TRIGGER reject_mail_hold ON app_mail_address`)
				must(err)
			}
			before := queries.Load()
			must(h.TeardownProject(ctx, "p1"))
			var p Project
			found, err := db.C("project").Get(ctx, "p1", &p)
			if err != nil || !found || p.Status != StatusDeleted || queries.Load() != before {
				t.Fatalf("teardown with DNS mode %d: %+v, %v", modeOnDelete, p, err)
			}
			// Organizations can be deleted after their project rows have been removed.
			_, err = db.C("project").DeleteByID(ctx, "p1")
			must(err)
			_, err = org.NewRepo(db).DeleteOrganization(ctx, orgID)
			must(err)
			if queries.Load() != before {
				t.Fatal("organization teardown queried DNS")
			}
			assertHeld()
			_, err = db.C("project").InsertOne(ctx, pgdoc.M{"_id": "p1", "status": StatusEnabled})
			must(err)
		}
	})
}
