//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/miekg/dns"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type mailFixture struct {
	*appRunFixture
	dnsMode atomic.Value
	queries atomic.Int32
}

// mailCatalog is the shipped mail app with scripts that do nothing, under another version when one is given.
func mailCatalog(t *testing.T, version string) map[string]*apps.Bundle {
	t.Helper()
	manifest, err := appfiles.FS.ReadFile("mail/app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if version != "" {
		manifest = regexp.MustCompile(`(?m)^version: .*$`).ReplaceAll(manifest, []byte("version: "+version))
	}
	files := fstest.MapFS{"mail/app.yaml": {Data: manifest}}
	for _, role := range []string{"mailbox", "gateway"} {
		for _, script := range []string{"apply", "health"} {
			files["mail/"+role+"/"+script] = &fstest.MapFile{Data: []byte("#!/bin/sh\nexit 0\n")}
		}
	}
	catalog, err := apps.Load(files)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func newMailFixture(t *testing.T) *mailFixture {
	t.Helper()
	x := &mailFixture{appRunFixture: newAppRunFixture(t, false, mailCatalog(t, ""))}
	x.set("externalService", "svc", pgdoc.M{"name": "Region", "config.templates": pgdoc.M{"debian-13": pgdoc.M{"vmid": 9000, "node": "pve1"}}})
	x.must(x.h.pveFlavors.Save(x.ctx, &pveflavor.Flavor{Slug: "mail", VCPUs: 2, RAMMb: 4096, DiskGb: 20, Active: true}))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	x.must(err)
	srv := &dns.Server{Listener: listener, Handler: dns.HandlerFunc(x.answer)}
	go func() { _ = srv.ActivateAndServe() }()
	t.Cleanup(func() { _ = srv.Shutdown() })
	for _, h := range []*Handler{x.h, x.h2} {
		h.SetPublicIPs(h.publicIPs)
		h.dnsNames.Resolvers = func(context.Context, string) ([]string, error) { return []string{listener.Addr().String()}, nil }
	}
	return x
}

func (x *mailFixture) answer(w dns.ResponseWriter, q *dns.Msg) {
	x.queries.Add(1)
	m := new(dns.Msg).SetReply(q)
	question := q.Question[0]
	add := func(value string) {
		rr, err := dns.NewRR(question.Name + " 60 IN " + value)
		if err != nil {
			x.t.Error(err)
		}
		m.Answer = append(m.Answer, rr)
	}
	switch x.dnsMode.Load() {
	case "busy":
		if question.Qtype == dns.TypeMX && question.Name == "example.org." {
			add("MX 10 mail.example.org.")
		} else if question.Qtype == dns.TypeA && question.Name == "mail.example.org." {
			add("A 203.0.113.9")
		}
	case "published": // the customer has added every record
		names, err := x.h.DNSNames().List(x.ctx, "p1")
		if err != nil {
			x.t.Error(err)
		}
		for _, n := range names {
			if n.Name+"." == question.Name && n.Type == dns.TypeToString[question.Qtype] {
				for _, value := range n.Wanted {
					if n.Type == "TXT" {
						value = strconv.Quote(value) // a semicolon would begin a comment
					}
					add(n.Type + " " + value)
				}
			}
		}
	case "down":
		m.Rcode = dns.RcodeServerFailure
	case "right", "two", "wrong":
		if question.Qtype == dns.TypePTR {
			if x.dnsMode.Load() != "wrong" {
				add("PTR MX.Example.org.")
			}
			if x.dnsMode.Load() != "right" {
				add("PTR other.example.org.")
			}
		}
	}
	_ = w.WriteMsg(m)
}

func (x *mailFixture) grant(app *testApp) mailGrant {
	x.t.Helper()
	var g mailGrant
	found, err := x.h.mailGrants.Get(x.ctx, app.id, &g)
	x.must(err)
	if !found {
		x.t.Fatal("missing grant")
	}
	return g
}

func (x *mailFixture) list() MailGrantView {
	x.t.Helper()
	before, queries := x.px.count(), x.queries.Load()
	list, err := x.h.MailGrants(x.ctx)
	x.must(err)
	if len(list) != 1 || before != x.px.count() || queries != x.queries.Load() {
		x.t.Fatalf("list made remote calls or returned %d grants", len(list))
	}
	return list[0]
}

func (x *mailFixture) decide(g mailGrant, state string) *MailGrantView {
	x.t.Helper()
	view, err := x.h.DecideMailGrant(x.ctx, g.ID, g.UUID, state, "Use the relay.", audit.AdminEvent("operator", "operator"))
	x.must(err)
	return view
}

func (x *mailFixture) todo(app *testApp, kind string) dnsnames.Item {
	x.t.Helper()
	var reply struct {
		Data struct{ Todo []dnsnames.Item }
	}
	x.must(json.Unmarshal([]byte(x.detail(app)), &reply))
	for _, item := range reply.Data.Todo {
		if item.Kind == kind {
			return item
		}
	}
	x.t.Fatalf("no %s item", kind)
	return dnsnames.Item{}
}

func (x *mailFixture) failCalls(f func(*http.Request) bool) {
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	x.px.fail = f
}

// Look for Internet rules only. The gateway can always send to its peer on 25.
func (x *mailFixture) port(role appRole, direction, port string) bool {
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	vm := x.px.vms[role.UUID]
	return vm != nil && slices.ContainsFunc(vm.rules, func(r map[string]any) bool {
		return r["type"] == direction && r["proto"] == "tcp" && r["dport"] == port && r["action"] == "ACCEPT" &&
			(direction == "in" && r["source"] == nil || direction == "out" && strings.HasPrefix(strAny(r["dest"]), "+guest/"))
	})
}

type mailZone struct {
	*memZone
	writes []string
}

func (z *mailZone) Change(ctx context.Context, live []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	for _, c := range changes {
		z.writes = append(z.writes, c.Type)
	}
	return z.memZone.Change(ctx, live, changes)
}

func TestMailAppInstall(t *testing.T) {
	x := newMailFixture(t)
	// The fixture normally enables its offer. Start without one and use the
	// same shipped manifest for the operator, the order and the runner.
	_, err := x.h.appOffer.DeleteByID(x.ctx, "mail")
	x.must(err)
	values := pgdoc.M{"domain": "example.org"}
	data := pgdoc.M{"name": "My Site", "app": "mail", "version": x.h.appShipped("mail").Manifest.Version, "networkId": "net1", "publicNetworkId": "internet", "values": values}
	check, create := pgdoc.M{"serviceId": "svc", "data": data}, pgdoc.M{"type": "APP", "data": data}
	for path, body := range map[string]pgdoc.M{"apps/check": check, "cloud": create} {
		if w := x.call("alice", "POST", "p1/"+path, body); w.Code != 404 || x.px.count() != 0 {
			t.Fatalf("disabled mail %s: %d, %d provider calls", path, w.Code, x.px.count())
		}
	}
	x.must(x.h2.SetAppOffer(x.ctx, "mail", true, "operator"))
	x.pool("203.0.113.10-203.0.113.10")
	if w := x.call("alice", "POST", "p1/cloud", create); w.Code != 409 || !strings.Contains(w.Body.String(), "needed: 2, missing: 1") {
		t.Fatalf("one free address: %d %s", w.Code, w.Body)
	}
	x.nothing(0)
	x.pool("203.0.113.10-203.0.113.11")
	if w := x.call("alice", "POST", "p1/apps/check", check); w.Code != 200 || !strings.Contains(w.Body.String(), `"problems":[]`) {
		t.Fatalf("check: %d %s", w.Code, w.Body)
	}
	zone := &mailZone{memZone: x.zone}
	for _, h := range []*Handler{x.h, x.h2} {
		places := h.dnsNames.Places
		h.dnsNames.Places = func(ctx context.Context, id string) ([]dnsnames.Place, error) {
			p, err := places(ctx, id)
			if id == "p1" {
				p[0].Backend = zone
			}
			return p, err
		}
	}
	app := x.order(values, false)
	x.phase(app, "address")
	if len(x.app(app).Todo) != 0 || strings.Contains(x.detail(app), "outbound-mail") {
		t.Fatal("tasks shown before addresses")
	}
	x.phase(app, "name")
	x.wantCount("first DNS preview", "app_mail_address", pgdoc.M{"appId": app.id}, 2)
	if len(x.app(app).Todo) == 0 {
		t.Fatal("no DNS preview after noting the addresses")
	}
	x.phase(app, "open")
	a := x.app(app)
	box, gateway := a.Roles[0], a.Roles[1]
	x.failCalls(func(r *http.Request) bool {
		return r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/"+gateway.ServerID+"/firewall/rules")
	})
	x.step(app)
	if x.instance(app).Opened || x.app(app).Step != "open" || len(zone.writes) != 0 || !x.port(box, "in", "443") || x.port(gateway, "in", "25") {
		t.Fatalf("second write failed: opened=%t, DNS=%v", x.instance(app).Opened, zone.writes)
	}
	x.failCalls(func(r *http.Request) bool {
		// Fail the mailbox write after the cluster-wide firewall check.
		return r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/"+box.ServerID+"/firewall/ipset")
	})
	x.step(app)
	if x.instance(app).Opened || x.app(app).Step != "open" || len(zone.writes) != 0 || !x.port(gateway, "in", "25") {
		t.Fatal("a mailbox failure must not block the gateway write or let the run advance")
	}
	x.failCalls(nil)
	x.phase(app, "dns")
	if !x.instance(app).Opened || !x.port(gateway, "in", "25") || !x.port(box, "in", "443") || len(zone.writes) != 0 {
		t.Fatal("DNS started before both ports and checkpoint")
	}
	x.running(app)
	if len(zone.writes) != 6 || zone.writes[5] != "MX" || len(x.zone.sets["pxc"+app.id+"._domainkey.example.org. TXT"]) != 1 {
		t.Fatalf("DNS writes: %v", zone.writes)
	}
	g := x.grant(app)
	if g.Rev != 1 || !g.pending() || !g.Wanted || g.State != "ASKED" || g.UUID != gateway.UUID || x.port(gateway, "out", "25") || x.port(box, "out", "25") {
		t.Fatalf("first install: %+v", g)
	}
	if item := x.todo(app, "outbound-mail"); item.State != dnsnames.Waiting || !strings.Contains(item.Message, "5 days") {
		t.Fatalf("asked: %+v", item)
	}
	if v := x.list(); v.ProjectName != "p1" || v.ServiceName != "Region" || v.AppName != app.name || v.MailboxIP != box.PublicIP || v.PublicIP != gateway.PublicIP || v.Applied || v.Open {
		t.Fatalf("list: %+v", v)
	}
	// Without membership even the catalogue, check and order are hidden.
	for _, c := range []struct {
		method, path string
		body         pgdoc.M
	}{
		{"GET", "apps", nil}, {"POST", "apps/check", check}, {"POST", "cloud", create},
	} {
		if w := x.call("alice", c.method, "p2/"+c.path, c.body); w.Code != 404 {
			t.Errorf("%s p2/%s: %d, want 404", c.method, c.path, w.Code)
		}
	}
	// Even an owner of both projects cannot address p1's app through p2.
	x.set("project", "p2", pgdoc.M{"memberships": []Membership{{Sub: "alice", Role: RoleOwner}}})
	for _, c := range []struct {
		method, path string
		body         pgdoc.M
	}{
		{"GET", "apps/" + app.row.ID, nil},
		{"POST", "apps/" + app.row.ID + "/reveal", pgdoc.M{"what": "logins"}},
		{"POST", "cloud/" + app.row.ID + "/action", pgdoc.M{"action": "RETRY"}},
		{"DELETE", "cloud/" + app.row.ID, nil},
	} {
		if w := x.call("alice", c.method, "p2/"+c.path, c.body); w.Code != 404 {
			t.Errorf("%s p2/%s: %d, want 404", c.method, c.path, w.Code)
		}
	}
	for _, r := range a.Roles {
		row, err := x.h.cloud.FindByID(x.ctx, r.ServerRowID)
		x.must(err)
		if e := x.h.appGuard(x.ctx, x.es, &Project{ID: "p1"}, row, "ADD_SECURITY_GROUP"); e == nil || e.Status != 409 || e.Msg != "The firewall of a mail server belongs to the app" {
			t.Fatalf("security group on %s: %v", r.Name, e)
		}
	}
	// An install from an older release has no opened key. A grant write
	// must not close the public ports of that already installed app.
	x.exec(`UPDATE app_instance SET doc=doc-'opened' WHERE id=$1`, app.id)
	x.must(x.h2.settleMailGrants(x.ctx))
	if !x.port(gateway, "in", "25") || !x.port(box, "in", "443") {
		t.Fatal("writing an older install closed its public ports")
	}
	if v := x.list(); !v.Applied || v.Open || v.State != "ASKED" {
		t.Fatalf("written closed: %+v", v)
	}
	if v := x.decide(g, "ALLOWED"); !v.Applied || !v.Open || !x.port(gateway, "out", "25") || x.port(box, "out", "25") || x.todo(app, "outbound-mail").State != dnsnames.Ready {
		t.Fatalf("allowed: %+v", v)
	}
	x.change(app, "RETRY", nil, 202)
	x.phase(app, "rules")
	x.exec(`ALTER TABLE app_mail_grant RENAME TO offline`)
	x.step(app)
	if x.app(app).Step != "rules" || !x.port(gateway, "out", "25") {
		t.Fatal("a database error removed the grant or advanced the run")
	}
	x.exec(`ALTER TABLE offline RENAME TO app_mail_grant`)
	x.running(app)
	if now := x.grant(app); !now.AskedAt.Equal(g.AskedAt) || now.Rev != 2 || !x.port(gateway, "out", "25") {
		t.Fatalf("repair: %+v", now)
	}
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"accept": "admin@Example.org"}}, 400)
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"accept": "partner.example name@"}}, 400)
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"outgoing": "relay", "relayHost": "smtp.example.net", "relayUser": "customer", "relayPassword": runSetupMarker, "relaySpf": "include:example.net"}}, 202)
	x.running(app)
	x.must(x.h2.settleMailGrants(x.ctx))
	if v := x.list(); v.State != "ALLOWED" || v.Wanted || v.Open || x.port(gateway, "out", "25") || strings.Contains(x.detail(app), "outbound-mail") {
		t.Fatalf("relay: %+v", v)
	}
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"outgoing": "direct"}}, 202)
	x.running(app)
	x.must(x.h2.settleMailGrants(x.ctx))
	if now := x.grant(app); !now.AskedAt.Equal(g.AskedAt) || now.Rev != 4 || !now.Open || !x.port(gateway, "out", "25") {
		t.Fatalf("back to direct: %+v", now)
	}
	if v := x.decide(g, "REFUSED"); !v.Applied || v.Open || x.port(gateway, "out", "25") || !strings.Contains(x.detail(app), "Use the relay.") {
		t.Fatalf("refused: %+v", v)
	}
	x.unleaked()
	if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code >= 300 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	x.wantCount("deleted app", "app_mail_grant", pgdoc.M{}, 0)
	x.wantCount("held addresses", "pvePublicIp", pgdoc.M{"nic": mailHoldNIC}, 2)
}

// A sender that the gateway took under the first version must not stop a later change or the update.
func TestMailAppKeepsSenders(t *testing.T) {
	x := newMailFixture(t)
	shipped := x.h.appCatalog
	x.h.appCatalog = mailCatalog(t, "1.0.0")
	app := x.order(pgdoc.M{"domain": "example.org", "accept": "partner news@partner.example"}, false)
	x.running(app)
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"dmarc": "quarantine"}}, 202)
	x.running(app)
	x.h.appCatalog = shipped
	version := shipped["mail"].Manifest.Version
	x.change(app, "UPDATE", pgdoc.M{"version": version}, 202)
	if a := x.running(app); a.Version != version || a.Values["accept"] != "partner news@partner.example" || a.Values["dmarc"] != "quarantine" {
		t.Fatalf("after the update: %s %v", a.Version, a.Values)
	}
}

func TestMailAppDecision(t *testing.T) {
	x := newMailFixture(t)
	app := x.order(pgdoc.M{"domain": "example.org"}, false)
	gateway := x.running(app).Roles[1]
	g := x.grant(app)
	for _, tc := range []struct {
		id, uuid, state, note string
		status                int
	}{
		{"unknown", g.UUID, "REFUSED", "", 404},
		{app.id, "other", "ALLOWED", "", 409},
		{app.id, g.UUID, "ASKED", "", 400},
		{app.id, g.UUID, "REFUSED", "two\nlines", 400},
		{app.id, g.UUID, "REFUSED", strings.Repeat("ñ", 301), 400},
	} {
		_, err := x.h.DecideMailGrant(x.ctx, tc.id, tc.uuid, tc.state, tc.note, audit.AdminEvent("operator", "operator"))
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != tc.status {
			t.Fatalf("expected %d: %v", tc.status, err)
		}
	}
	// The project is suspended. Both VMs can be off while rules change.
	x.set("project", "p1", pgdoc.M{"status": StatusDisabled})
	x.fake.set(func(f *buildFake) {
		for _, v := range f.vms {
			v.status = "stopped"
		}
	})
	if v := x.decide(g, "ALLOWED"); !v.Applied || !v.Open {
		t.Fatalf("suspended: %+v", v)
	}
	x.set("project", "p1", pgdoc.M{"status": StatusEnabled})
	// Stop after recording a refusal. No state change is needed for a retry.
	x.failCalls(func(*http.Request) bool { return true })
	v := x.decide(g, "REFUSED")
	if v.Applied || !v.Open || v.State != "REFUSED" || !x.port(gateway, "out", "25") {
		t.Fatalf("unapplied refusal: %+v", v)
	}
	for range 3 {
		if _, err := x.second.maintain(x.ctx); err != nil {
			t.Fatal(err)
		}
		if v := x.list(); v.Applied || !v.Open || v.State != "REFUSED" {
			t.Fatalf("unreachable provider: %+v", v)
		}
	}
	x.failCalls(nil)
	_, release, held, err := x.h.appLock(x.ctx, app.id, 0)
	x.must(err)
	if !held {
		t.Fatal("lock busy")
	}
	before := x.px.count()
	x.must(x.h2.settleMailGrants(x.ctx))
	release()
	if x.px.count() != before || x.list().Applied {
		t.Fatal("pass wrote while a run held the lock")
	}
	_, err = x.second.maintain(x.ctx)
	x.must(err)
	if v := x.list(); !v.Applied || v.Open || x.port(gateway, "out", "25") || !strings.Contains(x.detail(app), "Use the relay.") || x.todo(app, "outbound-mail").State != dnsnames.Failed {
		t.Fatalf("revocation not recovered: %+v", v)
	}
	// Stop after the firewall write but before the conditional acknowledgement.
	allow := x.refuse("app_mail_grant", "UPDATE", `OLD.doc->'doneRev' IS DISTINCT FROM NEW.doc->'doneRev'`)
	v = x.decide(g, "ALLOWED")
	allow()
	if v.Applied || v.Open || !x.port(gateway, "out", "25") || x.todo(app, "outbound-mail").State == dnsnames.Ready {
		t.Fatalf("unacknowledged write: %+v", v)
	}
	if v := x.decide(g, "ALLOWED"); !v.Applied || !v.Open || x.grant(app).Rev != 4 {
		t.Fatalf("retry: %+v", v)
	}

	// A second decision lands while the first one is in Proxmox. The first
	// worker must not mark the second revision done, even after writing a rule.
	var raced atomic.Bool
	x.failCalls(func(r *http.Request) bool {
		if r.Method == "DELETE" && strings.Contains(r.URL.Path, "/firewall/rules/") && raced.CompareAndSwap(false, true) {
			_, err := x.db.Pool.Exec(x.ctx, `UPDATE app_mail_grant SET doc=doc || '{"state":"ALLOWED","rev":6}' WHERE id=$1`, app.id)
			if err != nil {
				t.Error(err)
			}
		}
		return false
	})
	v = x.decide(g, "REFUSED")
	x.failCalls(nil)
	if !raced.Load() || v.Applied || v.State != "ALLOWED" || x.grant(app).DoneRev != 4 || x.port(gateway, "out", "25") {
		t.Fatalf("stale acknowledgement: %+v", v)
	}
	x.must(x.h2.settleMailGrants(x.ctx))
	if !x.port(gateway, "out", "25") || !x.list().Applied {
		t.Fatal("second decision not applied")
	}
	var wg sync.WaitGroup
	for i, h := range []*Handler{x.h, x.h2} {
		wg.Go(func() {
			if _, err := h.DecideMailGrant(x.ctx, g.ID, g.UUID, []string{"ALLOWED", "REFUSED"}[i], "", audit.AdminEvent("operator", "operator")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if v := x.list(); !v.Applied || v.Open != (v.State == "ALLOWED") || v.Open != x.port(gateway, "out", "25") {
		t.Fatalf("concurrent decisions: %+v", v)
	}
	// Reuse the number with another UUID. Never send it a write for the old one.
	x.decide(g, "ALLOWED")
	id, err := strconv.Atoi(g.ServerID)
	x.must(err)
	const replacement = "00000000-0000-4000-a000-000000000001"
	x.fake.set(func(f *buildFake) { f.vms[id].uuid = replacement })
	before = x.px.count()
	if v := x.decide(g, "REFUSED"); !v.Applied || v.Open {
		t.Fatalf("old VM gone: %+v", v)
	}
	for _, call := range x.px.requests[before:] {
		if strings.Contains(call, "/"+g.ServerID+"/") && !strings.HasPrefix(call, "GET ") {
			t.Fatal("changed the other VM")
		}
	}
	a := x.app(app)
	a.Roles[1].UUID = replacement
	old := x.grant(app)
	x.must(x.h.mailAfterRun(x.ctx, app.row, a, x.instance(app)))
	if now := x.grant(app); now.Rev != old.Rev+1 || now.State != "ASKED" || now.Note != "" || now.By != "" || now.DecidedAt != nil || !now.pending() {
		t.Fatalf("replacement: %+v", now)
	}
	var he *httpx.HTTPError
	if _, err := x.h.DecideMailGrant(x.ctx, g.ID, g.UUID, "ALLOWED", "", audit.AdminEvent("operator", "operator")); !errors.As(err, &he) || he.Status != 409 {
		t.Fatalf("old UUID: %v", err)
	}
}

func TestMailAppRevokeWithoutMailbox(t *testing.T) {
	for _, loss := range []string{"replaced", "missing row"} {
		t.Run(loss, func(t *testing.T) {
			x := newMailFixture(t)
			app := x.order(pgdoc.M{"domain": "example.org"}, false)
			roles := x.running(app).Roles
			box, gateway := roles[0], roles[1]
			g := x.grant(app)
			if v := x.decide(g, "ALLOWED"); !v.Applied || !v.Open || !x.port(gateway, "out", "25") {
				t.Fatalf("not open before refusal: %+v", v)
			}
			before := x.px.count()
			if loss == "replaced" {
				id, err := strconv.Atoi(box.ServerID)
				x.must(err)
				x.fake.set(func(f *buildFake) { f.vms[id].uuid = "00000000-0000-4000-a000-000000000001" })
				x.decide(g, "REFUSED")
			} else {
				x.exec(`DELETE FROM "cloudResource" WHERE id=$1`, box.ServerRowID)
				// The gateway write fails too. Only the next pass can acknowledge it.
				x.failCalls(func(r *http.Request) bool { return r.Method == "DELETE" })
				if v := x.decide(g, "REFUSED"); v.Applied || !v.Open || !x.port(gateway, "out", "25") {
					t.Fatalf("failed write acknowledged: %+v", v)
				}
				x.failCalls(nil)
				x.must(x.h2.settleMailGrants(x.ctx))
			}
			if v := x.list(); v.State != "REFUSED" || !v.Applied || v.Open || x.port(gateway, "out", "25") {
				t.Fatalf("refusal not applied to gateway: %+v", v)
			}
			for _, call := range x.px.requests[before:] {
				if strings.Contains(call, "/qemu/"+box.ServerID+"/") && !strings.HasPrefix(call, "GET ") {
					t.Fatalf("wrote to unverified mailbox: %s", call)
				}
			}
		})
	}
}

func TestMailAppNames(t *testing.T) {
	x := newMailFixture(t)
	x.dnsMode.Store("busy")
	values := pgdoc.M{"domain": "example.org"}
	data := pgdoc.M{"name": "Mail", "app": "mail", "version": x.h.appShipped("mail").Manifest.Version, "networkId": "net1", "publicNetworkId": "internet", "values": values}
	check := func() string {
		t.Helper()
		w := x.call("alice", "POST", "p1/apps/check", pgdoc.M{"serviceId": "svc", "data": data})
		if w.Code != 200 {
			t.Fatalf("check: %d %s", w.Code, w.Body)
		}
		return w.Body.String()
	}
	if body := check(); !strings.Contains(body, `"field":"webHost"`) || !strings.Contains(body, "pxc…._domainkey.example.org") {
		t.Fatalf("preview did not report the MX conflict or selector: %s", body)
	}
	if w := x.call("alice", "POST", "p1/cloud", pgdoc.M{"type": "APP", "data": data}); w.Code != 400 || !strings.Contains(w.Body.String(), `"field":"webHost"`) {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	x.noOrder()
	data["values"] = pgdoc.M{"domain": "example.org", "webHost": "mx.example.org", "outgoing": "relay", "relayHost": "mx.example.org.", "relayUser": "user", "relayPassword": "value", "relaySpf": "include:example.net", "accept": "a@sub.EXAMPLE.org"}
	body := check()
	for _, field := range []string{"webHost", "relayHost", "accept"} {
		if !strings.Contains(body, `"field":"`+field+`"`) {
			t.Errorf("missing problem: %s", field)
		}
	}
	for _, phase := range []string{"address", "dns"} {
		x.dnsMode.Store("empty")
		app := x.order(values, false)
		x.phase(app, phase)
		x.dnsMode.Store("busy")
		if a := x.failed(app); !strings.Contains(a.Message, "Mail for example.org goes to mail.example.org today") || !strings.Contains(a.Message, "delete it and install it again") || len(a.Todo) != 0 || len(x.zone.sets) != 0 {
			t.Fatalf("conflict during %s: %s, %d items, %d sets", phase, a.Message, len(a.Todo), len(x.zone.sets))
		}
		if w := x.del(x.h, "p1", app, &httpx.RequestContext{Sub: "alice"}); w.Code >= 300 {
			t.Fatalf("delete: %d %s", w.Code, w.Body)
		}
	}
	values["webHost"] = "inbox.example.org"
	app := x.order(values, false)
	x.running(app)
	if !x.zone.has("inbox.example.org") || x.zone.has("mail.example.org") {
		t.Fatal("new webmail name not used")
	}
}

// The scripts make the first account only in an installation, so a change before its end is still part of it.
func TestMailAppSettingsBeforeInstalled(t *testing.T) {
	x := newMailFixture(t)
	app := x.order(pgdoc.M{"domain": "example.org"}, false)
	x.until(app, "first certificate", false, func(a *appRow) bool { return a.Status == "WAITING" })
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"dmarc": "quarantine"}}, 202)
	if in := x.instance(app); in.Run.Action != "SET_VALUES" || !slices.Equal(in.Run.Fields, []string{"dmarc"}) {
		t.Fatalf("the change is not recorded: %+v", in.Run)
	}
	if a := x.applied(app, "install"); a.Values["dmarc"] != "quarantine" {
		t.Fatal("the change was lost")
	}
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"dmarc": "reject"}}, 202)
	x.applied(app, "settings")
	x.change(app, "RETRY", nil, 202)
	x.applied(app, "repair") // never an installation again
}

// The portal finds records that the customer adds elsewhere after the run, and the tasks go without another run.
func TestMailAppTasksFollowDNS(t *testing.T) {
	x := newMailFixture(t)
	app := x.order(pgdoc.M{"domain": "example.net"}, false)
	x.running(app)
	run := x.instance(app).Run.ID
	states := func() (names, others []string) {
		var reply struct {
			Data struct{ Todo []dnsnames.Item }
		}
		x.must(json.Unmarshal([]byte(x.detail(app)), &reply))
		for _, item := range reply.Data.Todo {
			if item.Kind == "dns" {
				names = append(names, item.State)
			} else {
				others = append(others, item.Kind)
			}
		}
		return names, others
	}
	waiting, others := states()
	if len(waiting) != 6 || slices.Contains(waiting, dnsnames.Ready) || !slices.Equal(others, []string{"outbound-mail", "ptr"}) {
		t.Fatalf("before: %v %v", waiting, others)
	}
	x.dnsMode.Store("published")
	x.exec(`UPDATE dns_name SET doc=jsonb_set(doc, '{checkedAt}', to_jsonb(clock_timestamp() - interval '5 minutes'))`)
	x.h2.DNSNames().Sweep(x.ctx, dnsnames.InInternet)
	ready, others := states()
	if len(ready) != 6 || slices.ContainsFunc(ready, func(s string) bool { return s != dnsnames.Ready }) || !slices.Equal(others, []string{"outbound-mail", "ptr"}) {
		t.Fatalf("after the records were added: %v %v", ready, others)
	}
	if x.instance(app).Run.ID != run || x.app(app).Status != "RUNNING" {
		t.Fatal("it took another run")
	}
}

func TestMailAppForgetProject(t *testing.T) {
	x := newMailFixture(t)
	app := x.order(pgdoc.M{"domain": "example.org"}, false)
	x.running(app)
	_, err := x.db.C("organization").InsertOne(x.ctx, pgdoc.M{"_id": "org"})
	x.must(err)
	x.set("project", "p1", pgdoc.M{"status": StatusDeleteInProgress, "organizationId": "org"})
	pool := func() {
		members := []pgdoc.M{}
		for id := range x.fake.pool("pc-p1") {
			members = append(members, pgdoc.M{"type": "qemu", "vmid": id, "node": "pve1"})
		}
		x.fake.set(func(f *buildFake) { f.reads["/api2/json/pools/pc-p1"] = pgdoc.M{"poolid": "pc-p1", "members": members} })
	}
	pool()
	allow := x.refuse("app_mail_grant", "DELETE", "true")
	if err := x.h.TeardownProject(x.ctx, "p1"); err == nil {
		t.Fatal("project deletion ignored a grant deletion failure")
	}
	x.wantCount("retry", "project", pgdoc.M{"_id": "p1", "status": StatusDeleteInProgress}, 1)
	x.wantCount("retry", "app_mail_grant", pgdoc.M{}, 1)
	allow()
	pool()
	x.must(x.h.TeardownProject(x.ctx, "p1"))
	x.wantCount("project gone", "app_mail_grant", pgdoc.M{}, 0)
	_, err = x.db.C("project").DeleteByID(x.ctx, "p1")
	x.must(err)
	_, err = org.NewRepo(x.db).DeleteOrganization(x.ctx, "org")
	x.must(err)
	x.wantCount("organization gone", "app_mail_grant", pgdoc.M{}, 0)
	x.wantCount("organization gone", "pvePublicIp", pgdoc.M{"nic": mailHoldNIC}, 2)
}

func TestMailAppPass(t *testing.T) {
	x := newMailFixture(t)
	app := x.order(pgdoc.M{"domain": "example.org"}, false)
	x.running(app)
	// The first instance has lost its cloud row. The second grant is not
	// pending but has lost its instance. Neither must delay the live app.
	_, err := x.h.appInstances.InsertOne(x.ctx, appInstance{ID: "0", ProjectID: "p1"})
	x.must(err)
	for _, g := range []mailGrant{
		{ID: "0", State: "ASKED", Wanted: false, Rev: 1, AskedAt: time.Now().Add(-time.Hour)},
		{ID: "1", State: "REFUSED", Wanted: true, Rev: 2, DoneRev: 2, AskedAt: time.Now().Add(-2 * time.Hour)},
	} {
		_, err := x.h.mailGrants.InsertOne(x.ctx, g)
		x.must(err)
	}
	views, err := x.h.MailGrants(x.ctx)
	x.must(err)
	if len(views) != 3 || views[0].ID != app.id || views[1].ID != "1" || views[2].ID != "0" {
		t.Fatalf("grant order: %+v", views)
	}
	if err := x.h2.settleMailGrants(x.ctx); err == nil || x.grant(app).DoneRev != 1 {
		t.Fatalf("pass did not report the missing row and settle the live request: %v", err)
	}
	x.wantCount("orphan", "app_mail_grant", pgdoc.M{"_id": "1"}, 0)
}

func TestMailAppGuardDoesNotAffectWebServer(t *testing.T) {
	x := newAppRunFixture(t, false, runManifest(t, "web-server", true, "web:public"))
	app := x.order(runSiteValues, false)
	server, err := x.h.cloud.FindByID(x.ctx, x.app(app).Roles[0].ServerRowID)
	x.must(err)
	if e := x.h.appGuard(x.ctx, x.es, &Project{ID: "p1"}, server, "ADD_SECURITY_GROUP"); e != nil {
		t.Fatalf("security group on web server: %v", e)
	}
}

func TestMailAppPTR(t *testing.T) {
	x := newMailFixture(t)
	app := x.order(pgdoc.M{"domain": "example.org"}, false)
	x.running(app)
	for _, mode := range []string{"right", "wrong", "two", "down", "empty"} {
		x.dnsMode.Store(mode)
		x.set("app_mail_grant", app.id, pgdoc.M{"ptrAt": time.Now().UTC().Add(-2 * time.Minute)})
		before := x.queries.Load()
		ptr := x.todo(app, "ptr")
		if (ptr.State == dnsnames.Ready) != (mode == "right") || strings.Contains(ptr.Message, "No DNS resolver") != (mode == "down") || len(ptr.Values) != 2 || x.queries.Load() <= before {
			t.Fatalf("%s: %+v", mode, ptr)
		}
		before = x.queries.Load()
		if again := x.todo(app, "ptr"); x.queries.Load() != before || ptr.Message != again.Message || ptr.State != again.State {
			t.Fatalf("%s not cached: %+v", mode, again)
		}
		if mode == "two" && len(x.list().Pointer) != 2 {
			t.Fatal("list omitted reverse names")
		}
	}
}
