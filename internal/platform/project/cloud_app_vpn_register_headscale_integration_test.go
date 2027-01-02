//go:build integration

package project

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/acme"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const headscaleTestName = "vpn.example.org"

// headscaleTestOrder is an order of the shipped form with no sign-in provider.
func headscaleTestOrder(x *appRunFixture, version, network string) (create, check, data pgdoc.M) {
	x.must(x.h.pveFlavors.Save(x.ctx, &pveflavor.Flavor{Slug: "server", VCPUs: 2, RAMMb: 2048, DiskGb: 20, Active: true}))
	data = pgdoc.M{"app": headscaleApp, "version": version, "name": "Own VPN", "networkId": "net1", "publicNetworkId": "internet",
		"values": pgdoc.M{"hostname": headscaleTestName, "networks": []string{network}, "adminEmail": "owner@example.org"}}
	return pgdoc.M{"type": "APP", "data": data}, pgdoc.M{"serviceId": "svc", "data": data}, data
}

// headscaleAuthorities is a site that gets certificates from these authorities.
func headscaleAuthorities(x *appRunFixture, list ...acme.Authority) *acme.Engine {
	e := &acme.Engine{DB: x.db, Jobs: durablejobs.New(x.db), Authorities: list, Site: func(context.Context) (acme.Site, error) { return acme.Site{}, nil }}
	x.must(e.Ensure(x.ctx))
	return e
}

var headscaleStaging = acme.Authority{ID: "test", Name: "Test authority"}

// The offer stands alone: no Tailscale in the release, and a site that gives no names.
func TestHeadscaleOffer(t *testing.T) {
	x, _, attached := newVPNNetworkFixture(t)
	_, err := x.h.appOffer.DeleteByID(x.ctx, tailscaleApp)
	x.must(err)
	_, err = x.db.C("externalService").DeleteByID(x.ctx, "dns")
	x.must(err)
	catalog, err := apps.Load(appfiles.FS)
	x.must(err)
	for _, h := range []*Handler{x.h, x.h2} {
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
		delete(h.appHooks, apps.VPNNetworks+"/"+tailscaleApp)
	}
	create, check, data := headscaleTestOrder(x, catalog[headscaleApp].Manifest.Version, attached.ID)
	if w := x.call("reader", "GET", "p1/apps", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"apps":[]`) {
		t.Fatal("apps visible by default")
	}
	if w := x.call("alice", "POST", "p1/cloud", create); w.Code != 404 || x.px.count() != 0 {
		t.Fatal("startup or an order without an offer reached the provider")
	}
	views, err := x.h.AppCatalogue(x.ctx)
	x.must(err)
	if !slices.ContainsFunc(views, func(v AppAdminView) bool { return v.Name == headscaleApp && !v.Enabled }) ||
		slices.ContainsFunc(views, func(v AppAdminView) bool { return v.Name == tailscaleApp }) {
		t.Fatal("operator cannot enable Headscale on its own")
	}
	x.must(x.h2.SetAppOffer(x.ctx, headscaleApp, true, "operator"))
	location := func(why string) {
		t.Helper()
		w := x.call("reader", "GET", "p1/apps", nil)
		var reply struct{ Data struct{ Apps []appListing } }
		x.must(json.Unmarshal(w.Body.Bytes(), &reply))
		list := reply.Data.Apps
		if w.Code != 200 || len(list) != 1 || list[0].Name != headscaleApp || list[0].Group != "vpn" || len(list[0].Locations) != 1 {
			t.Fatal("expected only the Headscale offer in the VPN group")
		}
		if l := list[0].Locations[0]; l.ServiceID != "svc" || l.Ready != (why == "") || l.Why != why {
			t.Fatalf("location: %+v, want reason %q", l, why)
		}
	}
	for _, list := range [][]acme.Authority{nil, {headscaleStaging}} {
		x.h.SetCertificateOrders(headscaleAuthorities(x, list...))
		location(headscaleAuthority)
	}
	x.h.SetCertificateOrders(headscaleAuthorities(x, acme.LetsEncrypt, headscaleStaging))
	x.set("project", "p1", pgdoc.M{"publicNetworkIds": []string{"svc/another"}})
	location(headscalePublic)
	x.set("project", "p1", pgdoc.M{"publicNetworkIds": []string{"svc/internet"}})
	location("Missing image: debian-13")
	x.set("externalService", "svc", pgdoc.M{"config.templates": pgdoc.M{"debian-13": pgdoc.M{"vmid": 9000, "node": "pve1"}}})
	const fw, zones = "/api2/json/cluster/firewall/options", "/api2/json/cluster/sdn/zones"
	x.fake.set(func(f *buildFake) { f.reads[fw] = pgdoc.M{"enable": 0} })
	location(errVPNFence.Msg)
	if w := x.call("alice", "POST", "p1/cloud", create); w.Code != 409 {
		t.Fatalf("firewall off: %d", w.Code)
	}
	x.fake.set(func(f *buildFake) {
		f.reads[fw] = pgdoc.M{"enable": 1}
		f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "simple", DHCP: "dnsmasq"}}
	})
	location(headscaleNetworks)
	x.fake.set(func(f *buildFake) { f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "evpn"}} })
	location("")

	for _, path := range []string{"p1/apps/check", "p1/cloud"} {
		body := check
		if path == "p1/cloud" {
			body = create
		}
		if w := x.call("manager", "POST", path, body); w.Code != 403 {
			t.Fatalf("%s without api_access: %d", path, w.Code)
		}
	}
	foreign := x.vpnTestNetwork("p2", "svc", "foreign", "zone", "zone", vpnTestSubnet("10.1.2.0/24"))
	values := data["values"].(pgdoc.M)
	values["networks"] = []string{foreign.ID}
	if w := x.call("alice", "POST", "p1/cloud", create); w.Code != 400 || strings.Contains(w.Body.String(), foreign.ID) {
		t.Fatal("foreign target not refused safely")
	}
	values["networks"] = []string{attached.ID}
	// Everything else is right: a test authority alone must not cost a server and an address.
	x.h.SetCertificateOrders(headscaleAuthorities(x, headscaleStaging))
	for path, c := range map[string]struct {
		body   pgdoc.M
		status int
	}{"p1/apps/check": {check, 200}, "p1/cloud": {create, 400}} {
		if w := x.call("alice", "POST", path, c.body); w.Code != c.status || strings.Count(w.Body.String(), `"field":`) != 1 || !strings.Contains(w.Body.String(), headscaleAuthority) {
			t.Fatalf("%s with a test authority: %d %s", path, w.Code, w.Body)
		}
	}
	x.noOrder()
	x.h.SetCertificateOrders(headscaleAuthorities(x, acme.LetsEncrypt))
	w := x.call("alice", "POST", "p1/apps/check", check)
	var order httpx.Response[appOrder]
	x.must(json.Unmarshal(w.Body.Bytes(), &order))
	o := order.Data
	if w.Code != 200 || o == nil || len(o.Problems) != 0 || len(o.Sizes) != 1 || o.Sizes[0].FlavorID != "server" || o.Sizes[0].DiskGiB != 20 ||
		o.VPN == nil || len(o.VPN.Networks) != 1 || o.VPN.AutoApproverRule != "" || !strings.Contains(w.Body.String(), "A record "+headscaleTestName) {
		t.Fatalf("check: %d %s", w.Code, w.Body)
	}
	x.noOrder()
}

func TestHeadscaleInstalledServer(t *testing.T) {
	x, _, attached := newVPNNetworkFixture(t)
	// Use the shipped forms and the normal runner. Only the guest programs are stand-ins.
	files := fstest.MapFS{"vpn-headscale/server/vpn-policy": {Data: []byte("#!/bin/sh\necho '[{\"cidr\":\"10.1.1.0/24\",\"state\":\"ready\"}]'\n")}}
	for name, role := range map[string]string{headscaleApp: "server", tailscaleApp: "router"} {
		manifest, err := appfiles.FS.ReadFile(name + "/app.yaml")
		x.must(err)
		files[name+"/app.yaml"] = &fstest.MapFile{Data: manifest}
		files[name+"/"+role+"/apply"] = &fstest.MapFile{Data: []byte(`#!/bin/sh
set -e
. etc/proxcloud-app/env
printf '%s' "$FORM_NETWORKS" > stub/routes
chmod 700 opt/proxcloud-app/current/*/*
echo 'VPN configured'
`)}
		files[name+"/"+role+"/health"] = &fstest.MapFile{Data: []byte(`#!/bin/sh
. etc/proxcloud-app/env
test "$(cat stub/routes)" = "$FORM_NETWORKS" && test "$(cat stub/owner)" = ready
`)}
	}
	catalog, err := apps.Load(files)
	x.must(err)
	x.set("externalService", "svc", pgdoc.M{"config.templates": pgdoc.M{"debian-13": pgdoc.M{"vmid": 9000, "node": "pve1"}}})
	for _, h := range []*Handler{x.h, x.h2} {
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
	}
	x.must(x.h.SetAppOffer(x.ctx, headscaleApp, true, "operator"))
	order := func(sub string, create pgdoc.M) *testApp {
		t.Helper()
		w := x.call(sub, "POST", "p1/cloud", create)
		var reply httpx.Response[cloud.CloudResource]
		x.must(json.Unmarshal(w.Body.Bytes(), &reply))
		if w.Code != 202 || reply.Data == nil {
			t.Fatalf("order: %d %s", w.Code, w.Body)
		}
		a, err := appOfRow(reply.Data)
		x.must(err)
		return &testApp{id: a.ID, row: reply.Data}
	}
	x.px.script("owner", "missing")
	create, _, _ := headscaleTestOrder(x, catalog[headscaleApp].Manifest.Version, attached.ID)
	app := order("alice", create)
	base := "p1/apps/" + app.row.ID
	_, generated, err := x.h.appOpen(x.instance(app))
	x.must(err)
	password := generated["adminPassword"]
	detail := func(wants ...string) {
		t.Helper()
		got := x.detail(app)
		for _, want := range append(wants, `"canSignIn":false`) {
			if !strings.Contains(got, want) {
				t.Fatalf("detail without %s: %s", want, got)
			}
		}
		if password == "" || strings.Contains(got, password) || strings.Contains(x.logs(), password) {
			t.Fatal("the administrator password is missing or stands outside the reveal")
		}
	}

	// Without the Owner nothing is public: no port, no name, no link.
	x.phase(app, "health")
	for range 3 {
		x.step(app)
	}
	if x.instance(app).Run.Phase != "health" || x.open() || x.zone.has(headscaleTestName) {
		t.Fatal("the server opened before it was healthy")
	}
	detail(`"links":[]`)
	x.px.script("owner", "ready")
	first := x.applied(app, "install")
	role := first.Roles[0]
	if !first.Installed || len(first.Roles) != 1 || role.PublicIP == "" || role.PrivateIP == "" || !x.open() || !x.zone.has(headscaleTestName) {
		t.Fatalf("expected one installed public server: %+v", first)
	}
	for kind, n := range map[string]int{cloud.TypeServer: 1, cloud.TypeFloatingIP: 1, cloud.TypeApp: 1} {
		x.wantCount("billed", "cloudResource", pgdoc.M{"type": kind}, n)
	}

	// The links wait for a public DNS that leads here alone. The access rules show either way.
	const policy = `"policy":[{"cidr":"10.1.1.0/24","state":"ready"}]`
	resolver, records := vpnTestDNS(t)
	x.h.dnsNames.Resolvers = func(context.Context, string) ([]string, error) { return []string{resolver}, nil }
	detail(`"links":[]`, policy)
	records.Store(&[]string{"A 203.0.113.250"})
	detail(`"links":[]`, policy)
	records.Store(&[]string{"A " + role.PublicIP})
	detail("https://"+headscaleTestName+"/admin", "https://"+headscaleTestName+"/connect", policy, `"mode":"headscale"`,
		`"needsApiAccess":true`, `"updateNeedsApiAccess":false`)

	// Each route asks for its right and the app's own project. The sign-in of the other way does not serve this one.
	x.set("project", "p2", pgdoc.M{"memberships": []Membership{{Sub: "alice", Role: RoleOwner}}})
	settings := pgdoc.M{"action": "SET_VALUES", "data": pgdoc.M{"values": first.Values}}
	signIn := pgdoc.M{"mode": "open", "operationId": "61a9bcae-e02c-4189-a515-1234567890ac"}
	logins, other := pgdoc.M{"what": "logins"}, "p2/apps/"+app.row.ID
	for _, c := range []struct {
		sub, method, path string
		body              pgdoc.M
		status            int
	}{
		{"reader", "GET", base, nil, 200},
		{"reader", "POST", base + "/reveal", logins, 403},
		{"manager", "POST", base + "/reveal", logins, 403},
		{"manager", "POST", base + "/reveal", pgdoc.M{"what": "log"}, 403},
		{"manager", "POST", "p1/cloud/" + app.row.ID + "/action", settings, 403},
		{"reader", "DELETE", "p1/cloud/" + app.row.ID, nil, 403},
		{"alice", "GET", base + "/vpn/status", nil, 404},
		{"alice", "POST", base + "/vpn/sign-in", signIn, 404},
		{"alice", "GET", other, nil, 404},
		{"alice", "POST", other + "/reveal", logins, 404},
		{"alice", "POST", "p2/cloud/" + app.row.ID + "/action", settings, 404},
		{"alice", "DELETE", "p2/cloud/" + app.row.ID, nil, 404},
	} {
		if w := x.call(c.sub, c.method, c.path, c.body); w.Code != c.status || strings.Contains(w.Body.String(), password) {
			t.Errorf("%s %s %s: %d, want %d", c.sub, c.method, c.path, w.Code, c.status)
		}
	}
	w := x.call("alice", "POST", base+"/reveal", logins)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "owner@example.org") || !strings.Contains(w.Body.String(), password) {
		t.Fatalf("no administrator login: %d", w.Code)
	}
	if w := x.call("alice", "POST", base+"/reveal", pgdoc.M{"what": "log"}); w.Code != 200 || !strings.Contains(w.Body.String(), "VPN configured") || strings.Contains(w.Body.String(), password) {
		t.Fatal("expected only safe installation diagnostics")
	}

	// Without the offer there are no new installs, and the old one goes on, whatever authority the site has by now.
	x.must(x.h2.SetAppOffer(x.ctx, headscaleApp, false, "operator"))
	if w := x.call("alice", "POST", "p1/cloud", create); w.Code != 404 {
		t.Fatal("a new order succeeded after the offer was withdrawn")
	}
	x.h.SetCertificateOrders(headscaleAuthorities(x, headscaleStaging))
	if w := x.call("alice", "POST", "p1/cloud/"+app.row.ID+"/action", settings); w.Code != 202 {
		t.Fatalf("settings after offer withdrawal: %d %s", w.Code, w.Body)
	}
	x.h.SetCertificateOrders(nil)
	x.applied(app, "settings")

	// Both ways stay in place while the previous release runs on the same database.
	x.must(x.h.SetAppOffer(x.ctx, tailscaleApp, true, "operator"))
	x.h.SetCertificateOrders(headscaleAuthorities(x, headscaleStaging)) // Tailscale needs no certificate
	router := order("manager", pgdoc.M{"type": "APP", "data": pgdoc.M{"app": tailscaleApp, "version": catalog[tailscaleApp].Manifest.Version,
		"name": "Router", "networkId": "net1", "values": pgdoc.M{"networks": []string{attached.ID}}}})
	x.h.SetCertificateOrders(nil)
	second := x.running(router).Roles[0]
	for _, h := range []*Handler{x.h, x.h2} {
		h.SetAppRuns(false)
	}
	for _, g := range x.guests() {
		g.boot()
	}
	x.vpnSubnets(attached, "10.1.1.0/24", "10.1.2.0/24")
	x.h.vpnQueueDrift(x.ctx)
	for _, a := range []*testApp{app, router} {
		if x.instance(a).Run.JobID != "" {
			t.Fatal("a change was queued without the app runtime")
		}
	}
	for _, h := range []*Handler{x.h, x.h2} {
		x.must(h.SetApps(x.ctx, catalog, x.db, h.lbCertKeys))
		h.SetAppRuns(true)
	}
	x.h2.vpnQueueDrift(x.ctx)
	for a, before := range map[*testApp]appRole{app: role, router: second} {
		last := x.running(a)
		if x.maxVMs != 2 || last.Roles[0].UUID != before.UUID || last.Roles[0].PublicIP != before.PublicIP || last.VPN == nil ||
			!slices.Equal(last.VPN.AppliedCIDRs, networkCIDRs(attached)) || !slices.Equal(x.vpnGrants(before.UUID), last.VPN.AppliedCIDRs) {
			t.Fatalf("%s did not reconcile on its server after the upgrade", last.App)
		}
	}
	detail("https://"+headscaleTestName+"/admin", policy[:len(policy)-1]+`,{"cidr":"10.1.2.0/24","state":"unknown"}]`)

	// While its name stands, the address stays as well. Then the project takes both VPNs with it.
	held := func(what string) {
		t.Helper()
		x.wantCount(what, "pvePublicIp", pgdoc.M{"serverId": role.ServerID, "nic": publicNIC}, 1)
		if vm := x.vm(role.ServerID); vm == nil || vm.uuid != role.UUID {
			t.Fatalf("%s: the server is gone while a name leads to it", what)
		}
	}
	x.zone.down(errZoneDown)
	x.wantDel(app, 409, "DNS record could not be removed yet")
	held("after the delete")
	x.set("project", "p1", pgdoc.M{"status": StatusDeleteInProgress})
	pool := func() {
		members := []pgdoc.M{}
		for id := range x.fake.pool("pc-p1") {
			members = append(members, pgdoc.M{"type": "qemu", "vmid": id, "node": "pve1"})
		}
		x.fake.set(func(f *buildFake) { f.reads["/api2/json/pools/pc-p1"] = pgdoc.M{"poolid": "pc-p1", "members": members} })
	}
	pool()
	if err := x.h.TeardownProject(x.ctx, "p1"); err == nil {
		t.Fatal("the project ended while a name was left")
	}
	held("after the project's first pass")
	x.zone.down(nil)
	_, err = x.h.cloud.DeleteAndArchiveIfUnchanged(x.ctx, attached, time.Now())
	x.must(err)
	pool()
	x.must(x.h.TeardownProject(x.ctx, "p1"))
	x.forgotten(app)
	x.forgotten(router)
	x.wantCount("after the project", "cloudResource", pgdoc.M{"projectId": "p1", "type": pgdoc.M{"$in": []string{cloud.TypeServer, cloud.TypeFloatingIP}}}, 0)
	x.wantCount("after the project", "pvePublicIp", pgdoc.M{"projectId": "p1"}, 0)
	if len(x.fake.pool("pc-p1")) != 0 || x.zone.has(headscaleTestName) {
		t.Fatal("a server or the name is left")
	}
}
