//go:build integration

package project

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type appZone struct{ dnsnames.Backend }

func (appZone) Records(context.Context) ([]powerdns.RRSet, error) {
	return []powerdns.RRSet{{Name: "www.example.org.", Type: "A", TTL: 300, Records: []powerdns.Record{{Content: "203.0.113.9"}}}}, nil
}

func TestAppRunReplacementOffer(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 3})
	h := serverJobHandler(ctx, t, db, jobs, "https://example.invalid")
	_, row, a := appGuardRows(t, h)
	failed, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: row.ProjectID, ServiceID: row.ServiceID, Type: cloud.TypeServer,
		ExternalID: cloud.BuildNamePrefix + "failed", Data: map[string]any{"server": pgdoc.M{"status": "ERROR"}}})
	if err != nil {
		t.Fatal(err)
	}
	a.Installed, a.Status = false, "FAILED"
	a.Roles = append(a.Roles, appRole{Name: "worker", ServerRowID: failed.ID})
	queue := func(reason string) error {
		return db.WithTx(ctx, func(tc context.Context) error {
			return h.appQueueRun(tc, row, a, &appInstance{RowID: row.ID}, reason)
		})
	}
	provider := func(status string, closed ...string) {
		t.Helper()
		if ok, err := db.C("externalService").SetByID(ctx, row.ServiceID, pgdoc.M{"status": status, "config.notOffered": closed}, nil); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	for _, reason := range []string{"install", "settings", "update"} {
		provider("PUBLIC", "compute")
		if err := queue(reason); errStatus(err) != 403 {
			t.Fatalf("%s without compute: got %v, want 403", reason, err)
		}
		provider("DISABLED")
		if err := queue(reason); errStatus(err) != 503 {
			t.Fatalf("%s on disabled provider: got %v, want 503", reason, err)
		}
	}
	var queued, servers int
	err = db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM durable_job),
		(SELECT count(*) FROM "cloudResource" WHERE doc->>'type'='SERVER')`).Scan(&queued, &servers)
	if err != nil || queued != 0 || servers != 2 {
		t.Fatalf("got %d jobs, %d servers: %v", queued, servers, err)
	}
	provider("PUBLIC")
	if err := queue("install"); err != nil {
		t.Fatal(err)
	}
	provider("DISABLED")
	a.Roles, a.Installed = a.Roles[:1], true
	if err := queue("repair"); err != nil {
		t.Fatal(err)
	}
	// A successful create can be waiting for the app to read its UUID.
	a.Installed, a.Roles[0].UUID = false, ""
	if err := queue("install"); err != nil {
		t.Fatal(err)
	}
}

func newAppTestSite(t *testing.T) (*Handler, *buildFake) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 6, "p2": 6})
	const fw = "/api2/json/cluster/firewall/options"
	const zones = "/api2/json/cluster/sdn/zones"
	fake := &buildFake{reads: map[string]any{
		"/api2/json/nodes":                       []pve.Node{{Node: "pve1", Status: "online", MaxCPU: 16, MaxMem: 32 << 30}},
		"/api2/json/storage":                     []any{},
		"/api2/json/nodes/pve1/qemu/9000/config": pgdoc.M{"template": 1, "scsi0": "local:disk,size=12G"},
		"/api2/json/nodes/pve1/firewall/options": pgdoc.M{"nftables": 1}, fw: pgdoc.M{"enable": 1},
		"/api2/json/cluster/firewall/ipset":          []any{},
		"/api2/json/cluster/firewall/groups":         []pve.FirewallGroup{{Group: "default", Comment: pve.OwnershipAlias("p1", "default")}},
		"/api2/json/cluster/firewall/groups/default": []pgdoc.M{{"type": "in", "action": "ACCEPT"}},
		"/api2/json/cluster/sdn/vnets":               []pve.SDNVnet{{Vnet: "net1", Zone: "zone"}},
		zones:                                        []pve.SDNZone{{Zone: "zone", Type: "simple"}},
		"/api2/json/cluster/sdn/vnets/net1/subnets":  []pve.SDNSubnet{{CIDR: "198.51.100.0/24", Gateway: "198.51.100.1"}},
	}}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	powerReadHandler(t, ctx, db, h)
	_, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "svc"}}}, nil)
	must(err)
	_, err = db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.network": pgdoc.M{"publicNetworks": []pgdoc.M{{"id": "internet", "cidr": "203.0.113.0/24", "gateway": "203.0.113.1"}}}}, nil)
	must(err)
	for _, net := range []string{"net1", "net2"} {
		_, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p" + net[3:], ServiceID: "svc", ExternalID: net, Type: cloud.TypeNetwork, Data: map[string]any{"network": pgdoc.M{"vnet": net}}})
		must(err)
	}
	h.pveFlavors = pveflavor.New(db)
	for _, f := range []pveflavor.Flavor{{Slug: "small", VCPUs: 1, RAMMb: 512}, {Slug: "fit", VCPUs: 1, RAMMb: 1024}, {Slug: "gpu", VCPUs: 4, RAMMb: 8192, GPUModel: "gpu", GPUCount: 1}, {Slug: "big", VCPUs: 4, RAMMb: 8192}} {
		f.Active, f.DiskGb = true, 10
		must(h.pveFlavors.Save(ctx, &f))
	}
	keys, err := textcrypt.NewBlobKeys("key", map[string]string{"key": strings.Repeat("k", 32)})
	must(err)
	h.SetIdempotency(db.C("create_keys"), strings.Repeat("k", 32))
	h.SetLBCertificates(db.C("lb_certificates"), keys)
	newFakeApps(h)
	h.dnsLookups = db.C("dns_lookup")
	h.dnsNames = dnsnames.NewEngine(db.C("dns_name"), func(context.Context, string) ([]dnsnames.Place, error) {
		return []dnsnames.Place{{Key: "zone", Name: "example.org.", Backend: appZone{}}}, nil
	}, nil)
	catalog, err := apps.Load(fstest.MapFS{
		"pair/app.yaml": {Data: []byte(`schema: 1
name: pair
version: 1.0.0
title: Two servers
summary: A pair of private servers.
stability: preview
roles:
  - name: web
    image: debian
    size: {vcpu: 1, memoryMiB: 1024, diskGiB: 10}
    timeoutMinutes: 15
  - name: db
    image: debian
    size: {vcpu: 1, memoryMiB: 512, diskGiB: 10}
    timeoutMinutes: 15
`)}, "pair/web/apply": {Data: []byte("#!/bin/sh\n")}, "pair/web/health": {Data: []byte("#!/bin/sh\n")},
		"pair/db/apply": {Data: []byte("#!/bin/sh\n")}, "pair/db/health": {Data: []byte("#!/bin/sh\n")},
		"site/app.yaml": {Data: []byte(`schema: 1
name: site
version: 1.0.0
title: Personal site
summary: A test site.
stability: preview
form:
  - {key: hostname, type: hostname, label: Address, required: true}
  - {key: setup, type: secret, label: Setup, required: true, for: [web], once: true}
generated: [{key: password, type: password, for: [web]}]
roles:
  - name: web
    image: debian
    size: {vcpu: 1, memoryMiB: 1024, diskGiB: 10}
    public: true
    certificate: true
    timeoutMinutes: 15
dns: [{name: "${form.hostname}", type: A, value: "${role.web.publicIp}"}]
finish:
  links: [{label: Site, url: "https://${form.hostname}/"}]
  logins: [{label: Admin, user: admin, password: password}]
`)}, "site/web/apply": {Data: []byte("#!/bin/sh\n")}, "site/web/health": {Data: []byte("#!/bin/sh\n")},
	})
	must(err)
	must(h.SetApps(ctx, catalog, db, keys))
	return h, fake
}

func TestAppServerPlacement(t *testing.T) {
	ctx := t.Context()
	h, fake := newAppTestSite(t)
	db := h.cloud.DB()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	h.SetAppRuns(true)
	must(h.appOffer.Upsert(ctx, "pair", pgdoc.M{"enabled": true}))
	_, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"quota.servers": 16}, nil)
	must(err)
	router := chi.NewRouter()
	h.Routes(router)
	post := func(status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("POST", "/project/p1/cloud", strings.NewReader(`{"type":"APP","data":{
			"app":"pair","version":"1.0.0","name":"Pair","networkId":"net1","node":"absent","targetNode":"absent",
			"roles":{"web":{"node":"absent"},"db":{"flavorId":"big","targetNode":"absent"}}}}`))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "alice"})))
		if w.Code != status {
			t.Fatalf("got %d, want %d: %s", w.Code, status, w.Body)
		}
		return w
	}
	checkRows := func(apps int64) {
		t.Helper()
		for table, want := range map[string]int64{"cloudResource": 2 + 3*apps, "app_instance": apps, "pveServerBuild": 2 * apps, "pveQuotaReservation": 2 * apps} {
			got, err := db.C(table).Count(ctx, nil)
			must(err)
			if got != want {
				t.Fatalf("%s: got %d, want %d", table, got, want)
			}
		}
	}
	const zones = "/api2/json/cluster/sdn/zones"
	nodes := []pve.Node{{Node: "pve1", Status: "online", MaxCPU: 1, MaxMem: 64 << 30}, {Node: "pve2", Status: "online", MaxCPU: 1, MaxMem: 64 << 30}}
	fake.set(func(f *buildFake) {
		f.reads["/api2/json/nodes"] = nodes
		f.reads["/api2/json/nodes/pve2/firewall/options"] = pgdoc.M{"nftables": 1}
		f.reads["/api2/json/storage"] = []pgdoc.M{{"storage": "local", "shared": 1}}
		f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "simple", DHCP: "dnsmasq"}}
	})
	post(400) // Even two private roles need platform addresses.
	fake.set(func(f *buildFake) { f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "simple"}} })
	// Each node fits four vCPUs, not five. Return the refusal on the last node.
	w := post(409)
	for _, want := range []string{"net1", "pve2", "this server"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Fatal(w.Body)
		}
	}
	checkRows(0)
	create := func(web, database string) *appRow {
		t.Helper()
		var result struct{ Data cloud.CloudResource }
		must(json.Unmarshal(post(202).Body.Bytes(), &result))
		a, err := appOfRow(&result.Data)
		must(err)
		if len(a.Roles) != 2 || a.Roles[0].Name != "web" || a.Roles[1].Name != "db" {
			t.Fatal("manifest order changed")
		}
		var held [2]PVEReservation
		for i, want := range []string{web, database} {
			server, err := h.cloud.FindByID(ctx, a.Roles[i].ServerRowID)
			must(err)
			var b pveServerBuild
			found, err := h.serverBuilds.Get(ctx, server.ExternalID, &b)
			must(err)
			req := b.Plan.Req
			if !found || req.TargetNode != want || req.Name != "pair-"+a.Roles[i].Name || !req.EgressDeny || len(req.SecurityGroups) != 0 {
				t.Fatalf("role %s: got %q on %q, want %s", a.Roles[i].Name, req.Name, req.TargetNode, want)
			}
			_, err = h.pveReservations.col.Get(ctx, b.Plan.ReservationID, &held[i])
			must(err)
		}
		if held[1].CreatedAt.Before(held[0].CreatedAt) != (web == database) {
			t.Fatal("only a simple zone should plan the larger database flavor first")
		}
		return a
	}
	fake.set(func(*buildFake) { nodes[1].MaxCPU = 16 })
	create("pve2", "pve2") // The first role fits on either node, the second only here.
	checkRows(1)
	fake.set(func(*buildFake) { nodes[0].MaxCPU = 16 })
	a := create("pve1", "pve1")
	for _, node := range []string{"pve1", "pve2", "pve1", "pve2"} {
		create(node, node)
	}
	fake.set(func(f *buildFake) { f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "evpn"}} })
	create("pve1", "pve2")
	checkRows(7)

	// The web server now stands on pve2. The scheduler would prefer pve1.
	p, err := h.svc.GetProjectByID(ctx, "p1")
	must(err)
	es, err := h.esSvc.Get(ctx, "svc")
	must(err)
	_, err = db.C("cloudResource").SetByID(ctx, a.Roles[0].ServerRowID, pgdoc.M{"externalId": "501"}, nil)
	must(err)
	fake.set(func(f *buildFake) {
		nodes[0].MaxMem = 128 << 30
		f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "simple"}}
		f.reads["/api2/json/cluster/resources?type=vm"] = []pve.ClusterResource{{Type: "qemu", Pool: "pc-p1", Node: "pve2", VMID: 501}}
		f.reads["/api2/json/nodes/pve2/qemu/501/status/current"] = pgdoc.M{"status": "running"}
	})
	data := map[string]any{"name": "ordinary", "imageId": "debian", "flavorId": "big", "networkIds": []any{"net1"}, "node": "pve2", "targetNode": "pve2"}
	plan, _, give, err := h.pvePlanServer(ctx, nil, p, es, data, nil)
	must(err)
	give()
	if plan.Req.TargetNode != "pve1" {
		t.Fatal("ordinary server accepted a node from the request")
	}
	a.Roles = a.Roles[1:]
	replace := func() ([]*pveServerPlan, func(), error) {
		return h.appPlanServers(ctx, nil, p, es, a, &h.appCatalog["pair"].Manifest, "")
	}
	plans, release, err := replace()
	must(err)
	release()
	if len(plans) != 1 || plans[0].Req.TargetNode != "pve2" {
		t.Fatal("replacement did not follow the live peer")
	}
	// A live cluster listing is not enough if the node itself cannot answer.
	fake.set(func(f *buildFake) { f.reads["/api2/json/nodes/pve2/qemu/501/status/current"] = pgdoc.M{} })
	if plans, _, err := replace(); err == nil || len(plans) != 0 {
		t.Fatal("placed a replacement without a live status")
	}
	fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/resources?type=node"] = []pve.ClusterResource{{Type: "node", Node: "pve2", Status: "offline"}}
	})
	if plans, _, err := replace(); err == nil || len(plans) != 0 {
		t.Fatal("placed a replacement while the other host was down")
	}
	checkRows(7)
}

func TestAppCreate(t *testing.T) {
	ctx := t.Context()
	logs := logged(t)
	h, fake := newAppTestSite(t)
	db, keys, catalog := h.cloud.DB(), h.appKeys, h.appCatalog
	const fw = "/api2/json/cluster/firewall/options"
	const zones = "/api2/json/cluster/sdn/zones"
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	set := func(table, id string, fields pgdoc.M) {
		t.Helper()
		ok, err := db.C(table).SetByID(ctx, id, fields, nil)
		must(err)
		if !ok {
			t.Fatal(table, id)
		}
	}
	router := chi.NewRouter()
	h.Routes(router)
	const marker = "secret-marker-do-not-record"
	rc := &httpx.RequestContext{Sub: "alice"}
	call := func(path string, body any, status int, key string) *httptest.ResponseRecorder {
		t.Helper()
		method := "POST"
		if body == nil {
			method = "GET"
		}
		raw, err := json.Marshal(body)
		must(err)
		r := httptest.NewRequest(method, "/project/"+path, strings.NewReader(string(raw)))
		if key != "" {
			r.Header.Set(IdempotencyKeyHeader, key)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, rc)))
		if strings.Contains(w.Body.String(), marker) {
			t.Fatal("form secret in response")
		}
		if w.Code != status {
			t.Fatalf("%s: got %d, want %d: %s", path, w.Code, status, w.Body)
		}
		return w
	}
	values := pgdoc.M{"hostname": "www.example.org", "setup": marker}
	data := pgdoc.M{"app": "site", "version": "1.0.0", "name": "My Site", "networkId": "net1", "publicNetworkId": "internet", "values": values}
	create := pgdoc.M{"type": "APP", "data": data}
	check := pgdoc.M{"serviceId": "svc", "data": data}
	post := func(status int) { t.Helper(); call("p1/cloud", create, status, "") }
	if w := call("p1/apps", nil, 200, ""); !strings.Contains(w.Body.String(), `"apps":[]`) {
		t.Fatal(w.Body)
	}
	call("p1/apps/check", check, 404, "")
	post(404)
	h.SetAppRuns(true)
	post(404)
	must(h.appOffer.Upsert(ctx, "site", pgdoc.M{"enabled": true}))
	if w := call("p1/apps", nil, 200, ""); !strings.Contains(w.Body.String(), `"ready":true`) || strings.Contains(w.Body.String(), "archive") {
		t.Fatal(w.Body)
	}
	rc.ProjectToken = &httpx.ProjectToken{ProjectID: "p1", Level: "read", ReadRequest: true}
	call("p1/apps", nil, 200, "")
	call("p1/apps/check", check, 403, "")
	post(403)
	rc.ProjectToken.Level = "manage"
	call("p1/apps/check", check, 403, "")
	post(403)
	rc.ProjectToken.Level = "full"
	data["keyName"] = "personal"
	post(403)
	call("p1/apps/check", check, 403, "")
	delete(data, "keyName")
	rc.ProjectToken = nil
	for _, tc := range []struct {
		field  string
		value  any
		status int
	}{
		{"version", "1.0.1", 409}, {"app", "missing", 404}, {"networkId", "net2", 400}, {"publicNetworkId", "other", 400},
		{"roles", pgdoc.M{"web": pgdoc.M{"flavorId": "small"}}, 400}, {"roles", pgdoc.M{"web": pgdoc.M{"flavorId": "gpu"}}, 400},
		{"roles", pgdoc.M{"web": pgdoc.M{"diskGiB": 9}}, 400}, {"roles", pgdoc.M{"web": pgdoc.M{"diskGiB": 0}}, 400},
		{"values", pgdoc.M{"setup": marker + "'"}, 400},
	} {
		prev := data[tc.field]
		data[tc.field] = tc.value
		post(tc.status)
		data[tc.field] = prev
	}
	h.appKeys = nil
	post(503)
	h.appKeys = keys
	set("project", "p1", pgdoc.M{"status": StatusDisabled})
	post(409)
	set("project", "p1", pgdoc.M{"status": StatusEnabled})
	set("externalService", "svc", pgdoc.M{"status": "DISABLED"})
	post(503)
	set("externalService", "svc", pgdoc.M{"status": "ENABLED"})
	m := &catalog["site"].Manifest
	m.Roles[0].Image = "absent"
	post(400)
	m.Roles[0].Image = "debian"
	m.Roles = append(m.Roles, apps.Role{Name: "db", Image: "debian"})
	if w := call("p1/apps/check", check, 200, ""); !strings.Contains(w.Body.String(), `"problems":[]`) {
		t.Fatal(w.Body)
	}
	fake.set(func(f *buildFake) { f.reads[zones] = []pve.SDNZone{} })
	call("p1/apps/check", check, 503, "")
	post(503)
	fake.set(func(f *buildFake) { f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "simple"}} })
	m.Roles = m.Roles[:1]
	for _, tc := range []struct {
		path  string
		value any
	}{{fw, pgdoc.M{"enable": 0}}, {fw, nil}, {zones, []pve.SDNZone{{Zone: "zone", Type: "simple", DHCP: "dnsmasq"}}}} {
		prev := fake.reads[tc.path]
		fake.set(func(f *buildFake) { f.reads[tc.path] = tc.value })
		post(400)
		fake.set(func(f *buildFake) { f.reads[tc.path] = prev })
	}
	// A single private role can use DHCP, without certificate access or a public address.
	role, records := m.Roles[0], m.Records
	m.Roles[0].Public, m.Roles[0].Certificate, m.Records = false, false, nil
	fake.set(func(f *buildFake) { f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "simple", DHCP: "dnsmasq"}} })
	rc.ProjectToken = &httpx.ProjectToken{ProjectID: "p1", Level: "manage"}
	delete(data, "publicNetworkId")
	if w := call("p1/apps/check", check, 200, ""); !strings.Contains(w.Body.String(), `"problems":[]`) {
		t.Fatal(w.Body)
	}
	data["publicNetworkId"], rc.ProjectToken = "internet", nil
	fake.set(func(f *buildFake) { f.reads[zones] = []pve.SDNZone{{Zone: "zone", Type: "simple"}} })
	m.Roles[0], m.Records = role, records
	for q, status := range map[string]int{"floatingIps": 409, "servers": 400} {
		set("project", "p1", pgdoc.M{"quota": pgdoc.M{q: 0}})
		post(status)
	}
	set("project", "p1", pgdoc.M{"quota": pgdoc.M{"servers": 6}})
	data["cloudName"] = true
	delete(values, "hostname")
	post(400)
	must(db.C("externalService").Upsert(ctx, "dns", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": externalservice.ProviderHostedDNS, "siteZone": "apps.example.org"}}))
	values["hostname"] = "www.example.org"
	post(400)
	delete(data, "cloudName")
	w := call("p1/apps/check", check, 200, "")
	var preview struct {
		Data appOrder `json:"data"`
	}
	must(json.Unmarshal(w.Body.Bytes(), &preview))
	if len(preview.Data.Problems) > 0 || len(preview.Data.Items) != 1 || !slices.Equal(preview.Data.Items[0].Replace, []string{"203.0.113.9"}) || strings.Contains(w.Body.String(), "192.0.2.") || !strings.Contains(w.Body.String(), "the public address of web") {
		t.Fatal(w.Body)
	}
	// The order is priced by what a create takes: the disk of the image, and the flavor's storage before the provider's.
	sized := func(want appSize) {
		t.Helper()
		var got struct {
			Data appOrder `json:"data"`
		}
		must(json.Unmarshal(call("p1/apps/check", check, 200, "").Body.Bytes(), &got))
		if !reflect.DeepEqual(got.Data.Sizes, []appSize{want}) {
			t.Fatalf("got %+v, want %+v", got.Data.Sizes, want)
		}
	}
	sized(appSize{"web", "fit", 12, 12, nil}) // no profile: the storage of the template
	set("externalService", "svc", pgdoc.M{"config.defaultStorageProfile": "bulk",
		"config.storageClasses": pgdoc.M{"slow": pgdoc.M{"class": "standard"}, "quick": pgdoc.M{"class": "performance"}},
		"config.storageProfiles": pgdoc.M{"bulk": pgdoc.M{"storages": pgdoc.M{"pve1": "slow", "pve2": "slow"}}, "fast": pgdoc.M{"storages": pgdoc.M{"*": "quick"}},
			"mixed": pgdoc.M{"storages": pgdoc.M{"pve1": "slow", "pve2": "quick"}}}})
	sized(appSize{"web", "fit", 12, 12, &appStorage{"bulk", "standard"}})
	set("externalService", "svc", pgdoc.M{"config.defaultStorageProfile": "mixed"}) // the node decides the class
	sized(appSize{"web", "fit", 12, 12, nil})
	fit, err := h.pveFlavors.Get(ctx, "fit")
	must(err)
	fit.StorageProfile = "fast"
	must(h.pveFlavors.Save(ctx, fit))
	data["roles"] = pgdoc.M{"web": pgdoc.M{"diskGiB": 30}}
	sized(appSize{"web", "fit", 30, 12, &appStorage{"fast", "performance"}})
	delete(data, "roles")
	fit.StorageProfile = ""
	must(h.pveFlavors.Save(ctx, fit))
	set("externalService", "svc", pgdoc.M{"config.defaultStorageProfile": "", "config.storageProfiles": pgdoc.M{}})
	counts := func(n int) {
		t.Helper()
		for table, want := range map[string]int{"app_instance": n, "app_bundle": min(n, 1), "durable_job": 2 * n, "cloudResource": 2 + 3*n, "pvePublicIp": n, "pveServerBuild": n, "pveQuotaReservation": n, "create_keys": min(n, 1)} {
			var got int
			must(db.Pool.QueryRow(ctx, `SELECT count(*) FROM `+pgx.Identifier{table}.Sanitize()).Scan(&got))
			if got != want {
				t.Fatalf("%s: got %d want %d", table, got, want)
			}
		}
	}
	must(h.idempotency.Ensure(ctx))
	counts(0)
	// Make each insert fail in turn, including each child job and row, and the final key binding.
	for _, tc := range []struct{ table, when string }{
		{"app_bundle", "true"}, {"pvePublicIp", "true"}, {"cloudResource", `NEW.doc->>'type'='FLOATING_IP'`}, {"cloudResource", `NEW.doc->>'type'='SERVER'`}, {"cloudResource", `NEW.doc->>'type'='APP'`},
		{"durable_job", `NEW.kind='` + durablejobs.ServerCreate + `'`}, {"durable_job", `NEW.kind='` + durablejobs.AppRun + `'`},
		{"pveServerBuild", "true"}, {"app_instance", "true"}, {"create_keys", `NEW.doc->>'state'='DONE'`},
	} {
		table := pgx.Identifier{tc.table}.Sanitize()
		_, err := db.Pool.Exec(ctx, fmt.Sprintf(`CREATE OR REPLACE FUNCTION refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected'; END $$;
		CREATE TRIGGER refuse_write BEFORE INSERT OR UPDATE ON %s FOR EACH ROW WHEN (%s) EXECUTE FUNCTION refuse()`, table, tc.when))
		must(err)
		call("p1/cloud", create, 503, "same")
		_, err = db.Pool.Exec(ctx, `DROP TRIGGER refuse_write ON `+table)
		must(err)
		counts(0)
	}
	w = call("p1/cloud", create, 202, "same")
	var made struct {
		Data cloud.CloudResource `json:"data"`
	}
	must(json.Unmarshal(w.Body.Bytes(), &made))
	row := &made.Data
	a, err := appOfRow(row)
	must(err)
	if a.Status != "INSTALLING" || len(a.Roles) != 1 || a.Roles[0].PublicIP != "" || len(a.Roles[0].Addresses) != 1 || a.Roles[0].FlavorID != "fit" || a.Values["setup"] != nil {
		t.Fatal("invalid app row")
	}
	w = call("p1/cloud", create, 202, "same")
	if w.Header().Get(IdempotencyReplayedHeader) != "true" || !strings.Contains(w.Body.String(), row.ID) {
		t.Fatal("not a replay of the app")
	}
	counts(1)
	server, err := h.cloud.FindByID(ctx, a.Roles[0].ServerRowID)
	must(err)
	if server == nil || !server.PendingCreate() || !strings.Contains(fmt.Sprint(server.Data), "BUILD") {
		t.Fatal("missing BUILD row")
	}
	var build pveServerBuild
	found, err := h.serverBuilds.Get(ctx, server.ExternalID, &build)
	must(err)
	if build.Plan.Req.Spec.DiskGb != 12 {
		t.Fatal("the disk is not the one that was checked")
	}
	if !found || !build.Plan.Req.EgressDeny || len(build.Plan.Req.SecurityGroups) != 0 {
		t.Fatal("the server inherited project rules or allows egress")
	}
	_, _, in, err := h.appRead(ctx, "p1", row.ID)
	must(err)
	form, generated, err := h.appOpen(in)
	must(err)
	if form["setup"] != marker || generated["password"] == "" || in.Run.JobID == "" {
		t.Fatal("missing sealed inputs or run")
	}
	path := "p1/apps/" + row.ID
	w = call(path, nil, 200, "")
	if strings.Contains(w.Body.String(), generated["password"]) || !strings.Contains(w.Body.String(), `"links":[]`) {
		t.Fatal("exposed password or link")
	}
	rc.ProjectToken = &httpx.ProjectToken{ProjectID: "p1", Level: "read", ReadRequest: true}
	call(path, nil, 200, "")
	show := pgdoc.M{"what": "logins"}
	call(path+"/reveal", show, 403, "")
	rc.ProjectToken = nil
	for _, prefix := range []string{"p2/apps", "p2/apps/" + row.ID} {
		call(prefix, nil, 404, "")
	}
	call("p2/apps/check", check, 404, "")
	call("p2/apps/"+row.ID+"/reveal", show, 404, "")
	set("project", "p2", pgdoc.M{"memberships": []Membership{{Sub: "alice", Role: RoleOwner}}})
	call("p2/apps/"+row.ID, nil, 404, "")
	call("p2/apps/"+row.ID+"/reveal", show, 404, "")
	w = call(path+"/reveal", show, 200, "")
	if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), generated["password"]) {
		t.Fatal("login reveal")
	}
	_, in.Log, err = keys.Seal([]byte("guest output"), in.aad("log"))
	must(err)
	set("app_instance", a.ID, pgdoc.M{"log": in.Log, "onceGone": []string{"setup"}})
	w = call(path+"/reveal", pgdoc.M{"what": "log"}, 200, "")
	if w.Header().Get("Cache-Control") != "no-store" || !strings.Contains(w.Body.String(), "guest output") {
		t.Fatal("log reveal")
	}
	if n, err := db.C("auditEvent").Count(ctx, pgdoc.M{"action": "APP_REVEAL"}); err != nil || n != 2 {
		t.Fatalf("audit count: %d %v", n, err)
	}
	_, err = h.dnsNames.Store.InsertOne(ctx, dnsnames.Name{ProjectID: "p1", Owner: "app/" + a.ID, FQDN: "www.example.org", Type: "A", Zone: "elsewhere/p1", Values: []dnsnames.Value{{Text: "203.0.113.5"}}})
	must(err)
	w = call(path, nil, 200, "")
	if !strings.Contains(w.Body.String(), `"onceNeeded":["setup"]`) || !strings.Contains(w.Body.String(), "203.0.113.5") {
		t.Fatal("missing one-time field or pending removal")
	}
	item := preview.Data.Items[0]
	data["replace"] = map[string][]string{item.ID: item.Replace}
	w = call("p1/cloud", create, 202, "")
	var second struct {
		Data cloud.CloudResource `json:"data"`
	}
	must(json.Unmarshal(w.Body.Bytes(), &second))
	_, _, next, err := h.appRead(ctx, "p1", second.Data.ID)
	must(err)
	if len(in.Replace) != 0 || !slices.Equal(next.Replace[item.ID], item.Replace) {
		t.Fatal("the app did not preserve the replacement choice")
	}
	delete(data, "replace")
	data["cloudName"] = true
	delete(values, "hostname")
	w = call("p1/cloud", create, 202, "")
	if !strings.Contains(w.Body.String(), `"cloudName":"my-site-`) || !strings.Contains(w.Body.String(), ".apps.example.org") {
		t.Fatal("missing cloud name")
	}
	counts(3)
	// Existing installs remain readable when the offer is withdrawn, but not
	// before the runner and its guards are wired.
	set("app_offer", "site", pgdoc.M{"enabled": false})
	post(404)
	set("cloudResource", row.ID, pgdoc.M{"data.app.installed": true})
	// So do their settings, by the form of the installed version, and their updates, each with its own form.
	newer := *catalog["site"]
	newer.Manifest.Version, newer.Manifest.Form = "1.1.0", append(slices.Clone(m.Form), apps.Field{Key: "owner", Type: "text", Label: "Owner", Required: true})
	h.appCatalog = map[string]*apps.Bundle{"site": &newer}
	for _, c := range []struct{ on, installed, update bool }{{false, true, true}, {true, false, true}, {false, false, false}} {
		set("app_offer", "site", pgdoc.M{"enabled": c.on})
		set("cloudResource", row.ID, pgdoc.M{"data.app.installed": c.installed})
		w := call(path, nil, 200, "")
		var read struct {
			Data struct {
				Form, UpdateForm                    []apps.Field
				Update, CloudNameField, CloudEnding string
			} `json:"data"`
		}
		must(json.Unmarshal(w.Body.Bytes(), &read))
		d := read.Data
		if c.installed != strings.Contains(w.Body.String(), "https://www.example.org/") || len(d.Form) != 2 || d.CloudNameField != "hostname" || d.CloudEnding != "apps.example.org" {
			t.Fatal(w.Body)
		}
		if c.update != (d.Update == "1.1.0") || c.update != (len(d.UpdateForm) == 3) {
			t.Fatal(c, w.Body)
		}
	}
	h.SetAppRuns(false)
	call(path, nil, 404, "")
	call(path+"/reveal", show, 404, "")
	rows, err := db.Pool.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname=current_schema()`)
	must(err)
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	must(err)
	for _, table := range tables {
		var leak bool
		must(db.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM `+pgx.Identifier{table}.Sanitize()+` t WHERE strpos(row_to_json(t)::text,$1)>0 OR strpos(row_to_json(t)::text,$2)>0 OR strpos(row_to_json(t)::text,$3)>0)`, marker, generated["password"], "guest output").Scan(&leak))
		if leak {
			t.Errorf("secret in %s", table)
		}
	}
	for _, s := range []string{marker, generated["password"], "guest output"} {
		if strings.Contains(logs(), s) {
			t.Fatal("secret in logs")
		}
	}
}
