//go:build integration

package project

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestTailscaleOffer(t *testing.T) {
	x, _, attached := newVPNNetworkFixture(t)
	// Start both replicas with the shipped catalog, without the fixture's offer,
	// public pool, hosted zone or test hooks.
	_, err := x.h.appOffer.DeleteByID(x.ctx, tailscaleApp)
	x.must(err)
	_, err = x.db.C("externalService").DeleteByID(x.ctx, "dns")
	x.must(err)
	x.set("externalService", "svc", pgdoc.M{"config.network.publicNetworks": []any{}})
	catalog, err := apps.Load(appfiles.FS)
	x.must(err)
	for _, h := range []*Handler{x.h, x.h2} {
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
	}
	create, check, data := vpnOrder(x)
	data["version"] = catalog[tailscaleApp].Manifest.Version
	data["values"] = pgdoc.M{"networks": []string{attached.ID}}
	if w := x.call("reader", "GET", "p1/apps", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"apps":[]`) {
		t.Fatal("apps visible by default")
	}
	if w := x.call("manager", "POST", "p1/cloud", create); w.Code != 404 || x.px.count() != 0 {
		t.Fatal("startup or an order without an offer reached the provider")
	}
	x.wantCount("default off", "app_offer", nil, 0)
	views, err := x.h.AppCatalogue(x.ctx)
	x.must(err)
	if !slices.ContainsFunc(views, func(v AppAdminView) bool { return v.Name == tailscaleApp && !v.Enabled }) {
		t.Fatal("operator cannot enable Tailscale")
	}
	x.must(x.h2.SetAppOffer(x.ctx, tailscaleApp, true, "operator"))
	location := func(why string) {
		t.Helper()
		w := x.call("reader", "GET", "p1/apps", nil)
		var reply struct{ Data struct{ Apps []appListing } }
		x.must(json.Unmarshal(w.Body.Bytes(), &reply))
		list := reply.Data.Apps
		if w.Code != 200 || len(list) != 1 || list[0].Name != tailscaleApp || list[0].Group != "vpn" || len(list[0].Locations) != 1 {
			t.Fatal("expected only the Tailscale offer in the VPN group")
		}
		l := list[0].Locations[0]
		if l.ServiceID != "svc" || l.Ready != (why == "") || !strings.Contains(l.Why, why) || l.Ready && l.Why != "" {
			t.Fatalf("location: %+v, want reason containing %q", l, why)
		}
	}
	location("debian-13")
	x.set("externalService", "svc", pgdoc.M{"config.templates": pgdoc.M{"debian-13": pgdoc.M{"vmid": 9001, "node": "pve1"}}})
	location("debian-13") // A configured image whose template is gone is not available either.
	x.set("externalService", "svc", pgdoc.M{"config.templates.debian-13.vmid": 9000, "config.notOffered": []string{"compute"}})
	location("servers")
	x.set("externalService", "svc", pgdoc.M{"config.notOffered": []string{}})
	const fw = "/api2/json/cluster/firewall/options"
	x.fake.set(func(f *buildFake) { f.reads[fw] = pgdoc.M{"enable": 0} })
	location("isolation")
	if w := x.call("manager", "POST", "p1/cloud", create); w.Code != 409 {
		t.Fatalf("firewall off: %d", w.Code)
	}
	x.fake.set(func(f *buildFake) { f.reads[fw] = pgdoc.M{"enable": 1} })
	x.vpnSubnets(attached, "10.2.1.0/24") // outside the tenant pool
	location("network")
	x.vpnSubnets(attached, "10.1.1.0/24")
	x.set("externalService", "svc", pgdoc.M{"config.firewallEnforced": pgdoc.M{"ok": false, "at": time.Now()}})
	location("not enforcing")
	x.set("externalService", "svc", pgdoc.M{"config.firewallEnforced": pgdoc.M{"ok": true, "at": time.Now()}})
	x.fake.set(func(f *buildFake) { f.vms[501] = &buildFakeVM{pool: "pc-p2", status: "running"} })
	location("")
	listed := x.px.count()
	foreign := x.vpnTestNetwork("p2", "svc", "foreign", "zone", "zone", vpnTestSubnet("10.1.2.0/24"))
	data["values"] = pgdoc.M{"networks": []string{foreign.ID}}
	if w := x.call("manager", "POST", "p1/cloud", create); w.Code != 400 || strings.Contains(w.Body.String(), foreign.ID) {
		t.Fatal("foreign target not refused safely")
	}
	data["values"] = pgdoc.M{"networks": []string{attached.ID}}
	beforeCheck := x.px.count()
	w := x.call("manager", "POST", "p1/apps/check", check)
	var order httpx.Response[appOrder]
	x.must(json.Unmarshal(w.Body.Bytes(), &order))
	o := order.Data
	if w.Code != 200 || o == nil || len(o.Problems) != 0 || len(o.Sizes) != 1 || o.Sizes[0].Name != "router" ||
		o.VPN == nil || len(o.VPN.Networks) != 1 || o.VPN.Networks[0].ID != attached.ID || len(o.Items) != 0 {
		t.Fatalf("private router check: %d %s", w.Code, w.Body)
	}
	x.noOrder()
	x.px.mu.Lock()
	defer x.px.mu.Unlock()
	const vmRules = "GET /api2/json/nodes/pve1/qemu/501/firewall/rules"
	if slices.Contains(x.px.requests[:listed], vmRules) {
		t.Fatal("listing apps scanned an unrelated VM's firewall rules")
	}
	if !slices.Contains(x.px.requests[listed:beforeCheck], vmRules) || !slices.Contains(x.px.requests[beforeCheck:], vmRules) {
		t.Fatal("create and check must both verify firewall enforcement live")
	}
}

func TestTailscaleInstalledRouter(t *testing.T) {
	x, _, attached := newVPNNetworkFixture(t)
	// Use the shipped form and the normal runner. Only the guest programs are stand-ins.
	manifest, err := appfiles.FS.ReadFile("vpn-tailscale/app.yaml")
	x.must(err)
	catalog, err := apps.Load(fstest.MapFS{
		"vpn-tailscale/app.yaml": {Data: manifest},
		"vpn-tailscale/router/apply": {Data: []byte(`#!/bin/sh
set -e
. etc/proxcloud-app/env
test "$FORM_JOIN" = signIn && test "$FORM_PREPARED" = false || exit 1
printf '%s' "$FORM_NETWORKS" > stub/routes
echo 'Router installed'
`)},
		"vpn-tailscale/router/health":     {Data: []byte("#!/bin/sh\n. etc/proxcloud-app/env\ntest \"$(cat stub/routes)\" = \"$FORM_NETWORKS\"\n")},
		"vpn-tailscale/router/vpn-status": {Data: []byte("cat stub/status\n")},
		"vpn-tailscale/router/sign-in":    {Data: []byte("test \"$2\" = open && cat stub/link\n")},
	})
	x.must(err)
	x.set("externalService", "svc", pgdoc.M{"config.templates": pgdoc.M{"debian-13": pgdoc.M{"vmid": 9000, "node": "pve1"}}, "config.network.publicNetworks": []any{}})
	x.fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn/zones"] = []pve.SDNZone{{Zone: "zone", Type: "simple", DHCP: "dnsmasq"}}
	})
	for _, h := range []*Handler{x.h, x.h2} {
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
	}
	x.must(x.h.SetAppOffer(x.ctx, tailscaleApp, true, "operator"))
	create, _, data := vpnOrder(x)
	data["version"] = catalog[tailscaleApp].Manifest.Version
	data["values"] = pgdoc.M{"networks": []string{attached.ID}}
	w := x.call("manager", "POST", "p1/cloud", create)
	var reply httpx.Response[cloud.CloudResource]
	x.must(json.Unmarshal(w.Body.Bytes(), &reply))
	if w.Code != 202 || reply.Data == nil {
		t.Fatalf("manage-only order: %d %s", w.Code, w.Body)
	}
	row, err := appOfRow(reply.Data)
	x.must(err)
	app := &testApp{id: row.ID, row: reply.Data}
	x.must(x.h2.SetAppOffer(x.ctx, tailscaleApp, false, "operator"))
	if w := x.call("manager", "POST", "p1/cloud", create); w.Code != 404 {
		t.Fatal("a new order succeeded after the offer was withdrawn")
	}
	first := x.applied(app, "install")
	if !first.Installed || first.Values["join"] != "signIn" || first.PublicNetworkID != "" || len(first.Roles) != 1 || first.Roles[0].PublicIP != "" {
		t.Fatal("expected one installed private router with interactive enrollment")
	}
	role := first.Roles[0]
	x.wantCount("billed server", "cloudResource", pgdoc.M{"type": cloud.TypeServer}, 1)
	x.wantCount("billed public address", "cloudResource", pgdoc.M{"type": cloud.TypeFloatingIP}, 0)
	x.wantCount("DHCP only", "pvePublicIp", nil, 0)
	const link = "https://login.tailscale.com/a/Transient1234"
	g := x.guests()[0]
	g.Guest.Stub("status", `{"state":"NeedsLogin","AuthURL":"`+link+`"}`)
	g.Guest.Stub("link", link)
	base := "p1/apps/" + app.row.ID
	if w := x.call("reader", "GET", base+"/vpn/status", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"needs_login"`) || !strings.Contains(w.Body.String(), `"canSignIn":false`) || strings.Contains(w.Body.String(), link) {
		t.Fatal("reader did not receive safe status")
	}
	if detail := x.detail(app); !strings.Contains(detail, `"canSignIn":true`) || !strings.Contains(detail, `"needsApiAccess":false`) || strings.Contains(detail, link) {
		t.Fatal("sign-in not offered safely in app detail")
	}
	w = x.call("manager", "POST", base+"/vpn/sign-in", pgdoc.M{"mode": "open", "operationId": "61a9bcae-e02c-4189-a515-1234567890ac"})
	var signed httpx.Response[map[string]string]
	x.must(json.Unmarshal(w.Body.Bytes(), &signed))
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || signed.Data == nil || len(*signed.Data) != 1 || (*signed.Data)["url"] != link {
		t.Fatalf("default sign-in failed: %d", w.Code)
	}
	log := pgdoc.M{"what": "log"}
	if w := x.call("manager", "POST", base+"/reveal", log); w.Code != 403 {
		t.Fatal("manage token could reveal logs")
	}
	if w := x.call("alice", "POST", base+"/reveal", log); w.Code != 200 || !strings.Contains(w.Body.String(), "Router installed") || strings.Contains(w.Body.String(), link) {
		t.Fatal("expected only safe installation diagnostics")
	}
	g.Guest.Stub("status", `{"state":"Running","selfValid":true,"nodeId":"nJoined"}`)
	w = x.call("manager", "POST", "p1/cloud/"+app.row.ID+"/action", pgdoc.M{"action": "SET_VALUES", "data": pgdoc.M{"values": first.Values}})
	if w.Code != 202 {
		t.Fatalf("settings after offer withdrawal: %d", w.Code)
	}
	x.applied(app, "settings")

	// While down-level, only ordinary server and network operations are available.
	for _, h := range []*Handler{x.h, x.h2} {
		h.SetAppRuns(false)
	}
	if w := x.call("manager", "GET", base+"/vpn/status", nil); w.Code != 404 {
		t.Fatal("status available without the app runtime")
	}
	g.boot()
	x.vpnSubnets(attached, "10.1.1.0/24", "10.1.2.0/24")
	x.h.vpnQueueDrift(x.ctx)
	if vm := x.vm(role.ServerID); x.instance(app).Run.JobID != "" || vm == nil || vm.uuid != role.UUID {
		t.Fatal("downgrade did not leave the router in place")
	}
	for _, h := range []*Handler{x.h, x.h2} {
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
		h.SetAppRuns(true)
	}
	x.h2.vpnQueueDrift(x.ctx)
	// On DHCP each subnet adds a resolver. The regular server sync owns those DNS rules.
	ps, err := x.h.pveFor(x.es)
	x.must(err)
	x.must(ReconcileServerEgress(x.ctx, x.db, x.h.audit, ps, "svc", "p1", time.Now()))
	last := x.applied(app, "repair")
	if x.maxVMs != 1 || last.Roles[0].UUID != role.UUID || last.VPN == nil ||
		!slices.Equal(last.VPN.AppliedCIDRs, networkCIDRs(attached)) || !slices.Equal(x.vpnGrants(role.UUID), last.VPN.AppliedCIDRs) {
		t.Fatal("the same router did not reconcile after reboot and upgrade")
	}
	if w := x.call("manager", "GET", base+"/vpn/status", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"nodeId":"nJoined"`) || strings.Contains(x.logs(), link) {
		t.Fatal("router lost its join or logged a link")
	}

	// The older version let the subnet go that the router was installed on. Its IP filter still names it, so a repair is
	// refused until the subnet is back, as the guide for a downgrade says.
	settle := func(cidrs ...string) {
		t.Helper()
		x.vpnSubnets(attached, cidrs...)
		x.must(ReconcileServerEgress(x.ctx, x.db, x.h.audit, ps, "svc", "p1", time.Now()))
	}
	settle("10.1.2.0/24")
	x.h2.vpnQueueDrift(x.ctx)
	x.phase(app, "rules")
	x.step(app)
	x.age(app, appPhases["rules"].limit)
	x.failed(app)
	settle("10.1.1.0/24", "10.1.2.0/24")
	if w := x.call("manager", "POST", "p1/cloud/"+app.row.ID+"/action", pgdoc.M{"action": "RETRY", "data": pgdoc.M{}}); w.Code != 202 {
		t.Fatalf("repair: %d %s", w.Code, w.Body)
	}
	if got := x.applied(app, "repair"); got.Roles[0].UUID != role.UUID || !slices.Equal(got.VPN.AppliedCIDRs, networkCIDRs(attached)) {
		t.Fatal("the router did not come back with its subnet")
	}
	x.wantDel(app, 202, "")
	x.forgotten(app)
	x.wantCount("server removed", "cloudResource", pgdoc.M{"type": cloud.TypeServer}, 0)
}
