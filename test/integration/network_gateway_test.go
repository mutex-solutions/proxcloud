//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestCustomerGatewayNetworkLifecycle(t *testing.T) {
	ctx := t.Context()
	rig := newNetworkRig(t)
	set := func(collection, id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := rig.db.C(collection).SetByID(ctx, id, fields, nil); err != nil || !ok {
			t.Fatalf("update %s: %t %v", collection, ok, err)
		}
	}
	set("externalService", "pve", pgdoc.M{"config.network.zones.pcm0": pgdoc.M{"kind": "evpn"}, "config.network.customerGateway": true,
		"config.network.publicNetworks": []any{pgdoc.M{"id": "wan", "cidr": "203.0.113.0/24", "gateway": "203.0.113.1"}},
		"config.media":                  pgdoc.M{"offered": true, "storage": "media"}})
	create := func(mode string, status int) *cloud.CloudResource {
		t.Helper()
		w := rig.call(ctx, http.MethodPost, "", pgdoc.M{"type": "NETWORK", "serviceId": "pve", "data": pgdoc.M{"name": "web", "gatewayMode": mode}})
		if w.Code != status {
			t.Fatalf("create %s: %d %s", mode, w.Code, w.Body)
		}
		if status != http.StatusOK {
			if writes := rig.site.taken(); len(writes) > 0 {
				t.Fatalf("refusal staged %v", writes)
			}
			return nil
		}
		var out httpx.Response[cloud.CloudResource]
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Data == nil {
			t.Fatalf("create response: %v %s", err, w.Body)
		}
		return out.Data
	}

	create("customer", 409) // the live zone is still simple
	rig.site.set(func() { rig.site.zoneType = "evpn" })
	set("project", "p1", pgdoc.M{"status": project.StatusDisabled})
	create("customer", 409)
	set("project", "p1", pgdoc.M{"status": project.StatusEnabled})
	// BeforeApply is called with the network lock held. Change the offer after the initial provider read.
	rig.ps.LegBridges = func(context.Context, *pve.Client) (map[string]string, error) {
		set("externalService", "pve", pgdoc.M{"config.network.customerGateway": false})
		return nil, nil
	}
	create("customer", 409)
	rig.ps.LegBridges = nil

	ordinary := create("platform", 200)
	n := ordinary.Data["network"].(map[string]any)
	if _, marked := n["gatewayMode"]; marked || !strings.HasPrefix(ordinary.ExternalID, "v") || n["snat"] != true || n["gateway"] != "10.100.0.1" {
		t.Fatalf("platform network: %v", n)
	}
	set("externalService", "pve", pgdoc.M{"config.network.customerGateway": true})
	row := create("customer", 200)
	n = row.Data["network"].(map[string]any)
	if !pve.IsCustomerGatewayVNet(row.ExternalID) || n["gatewayMode"] != "customer" || n["gateway"] != "10.100.1.1" || n["snat"] != false || n["dhcp"] != false || n["staticPool"] != true {
		t.Fatalf("customer network: %v", n)
	}
	if subs := rig.site.subnets[row.ExternalID]; len(subs) != 1 || subs[0]["gateway"] != "" || subs[0]["snat"] != false {
		t.Fatalf("Proxmox subnet: %v", subs)
	}
	rig.site.taken()
	set("externalService", "pve", pgdoc.M{"config.network.customerGateway": false})
	create("customer", 409)
	if w := rig.call(ctx, http.MethodGet, "/"+row.ID, nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"gatewayMode":"customer"`) {
		t.Fatalf("read while off: %d %s", w.Code, w.Body)
	}
	checkCustomerGatewayOtherProject(t, rig, row)
	if w := rig.call(ctx, http.MethodDelete, "/"+row.ID, nil); w.Code >= 300 || len(rig.site.vnets) != 1 || rig.site.vnets[0]["vnet"] != ordinary.ExternalID {
		t.Fatalf("delete while off: %d %s, left %v", w.Code, w.Body, rig.site.vnets)
	}
	set("externalService", "pve", pgdoc.M{"config.network.customerGateway": true})
	row = create("customer", 200)
	set("project", "p1", pgdoc.M{"status": project.StatusDeleteInProgress})
	if err := rig.h.TeardownProject(ctx, "p1"); err != nil || len(rig.site.vnets) != 0 || len(rig.site.subnets[row.ExternalID]) != 0 {
		t.Fatalf("teardown: %v, left %v", err, rig.site.vnets)
	}
}

func restoredGateway(t *testing.T) *restoredSite {
	t.Helper()
	const netID = "xfw12345"
	s := newRestoredSite(t)
	s.f.sdn = &sdnSite{zoneType: "evpn", vnets: []map[string]any{{"vnet": netID, "zone": "pcm0", "alias": pve.OwnershipAlias("p1", "private")}},
		subnets: map[string][]map[string]any{netID: {{"subnet": "pcm0-192.0.2.0-24", "cidr": "192.0.2.0/24", "gateway": ""}}}}
	s.f.add(101, "pc-p1", "proxcloud;pc-gateway", "net0", "virtio=BC:24:11:00:00:01,bridge="+netID+",firewall=1", "ipconfig0", "ip=192.0.2.1/24",
		"net1", "virtio=BC:24:11:00:01:01,bridge=vmbr1,firewall=1", "ipconfig1", "ip=198.51.100.5/24,gw=198.51.100.1")
	s.f.sets[101]["ipfilter-net1"] = []string{"198.51.100.5"}
	s.restore("101")
	s.sync()
	return s
}

func TestRestoredGatewayAddress(t *testing.T) {
	ctx := t.Context()
	const netID = "xfw12345"
	s := restoredGateway(t)
	s.h.SetPVEFlavors(pveflavor.New(s.db))
	mustInsert(t, s.db, "flavor", pgdoc.M{"_id": "small", "slug": "small", "active": true, "vcpus": 1, "ramMb": 512})
	if _, err := s.db.C("externalService").SetByID(ctx, "s", pgdoc.M{"config.network.customerGateway": true}, nil); err != nil {
		t.Fatal(err)
	}
	leases := func() []project.PublicIP {
		t.Helper()
		rows, err := s.ips.InNetwork(ctx, "s", netID)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if held := leases(); len(held) != 1 || held[0].ServerID != "101" || held[0].NIC != "net0" || held[0].IP != "192.0.2.1" {
		t.Fatalf("leases after one sync: %+v", held)
	}
	const create = `{"type":"SERVER","serviceId":"s","data":{"name":"second","gateway":true,"networkIds":["xfw12345"],"flavorId":"small","hardware":{"profile":"uefi"},"source":{"type":"media","mediaId":"0123456789abcdef01234567"},"rootVolume":{"sizeGiB":10}}}`
	if code, body := s.do(http.MethodPost, "p1", "/cloud", create); code != 409 || !strings.Contains(body, "already has a gateway server") {
		t.Fatalf("second gateway: %d %s", code, body)
	}
	path := func(external string) string {
		t.Helper()
		row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(ctx, "s", external)
		if err != nil || row == nil {
			t.Fatalf("row %s: %v", external, err)
		}
		return "/cloud/" + row.ID
	}
	network, server := path(netID), path("101")
	if code, body := s.do(http.MethodDelete, "p1", network, ""); code != 409 || !strings.Contains(body, "in use by a server") {
		t.Fatalf("network with a gateway: %d %s", code, body)
	}
	if code, body := s.do(http.MethodDelete, "p1", server, ""); code >= 300 || len(leases()) != 0 || s.f.vms[101] != nil {
		t.Fatalf("delete server: %d %s, leases %v", code, body, leases())
	}
	if code, body := s.do(http.MethodDelete, "p1", network, ""); code >= 300 || len(s.f.sdn.vnets) != 0 {
		t.Fatalf("delete network: %d %s", code, body)
	}
	if a, err := s.ips.Allocate(ctx, "s", "p1", "103", "net0", *project.GatewayPool(netID, "192.0.2.0/24")); err != nil || a.IP != "192.0.2.1" {
		t.Fatalf("reuse gateway address: %v %v", a, err)
	}
}

func TestSuspendedGatewayActions(t *testing.T) {
	s := restoredGateway(t)
	ctx := t.Context()
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(ctx, "s", "101")
	if err != nil || row == nil {
		t.Fatal(err)
	}
	if _, err := s.db.C("project").SetByID(ctx, "p1", pgdoc.M{"status": project.StatusDisabled}, nil); err != nil {
		t.Fatal(err)
	}
	path := "/cloud/" + row.ID + "/action"
	if code, body := s.do(http.MethodPost, "p1", path, `{"action":"START"}`); code != 409 || s.f.vms[101].starts != 0 {
		t.Fatalf("suspended project start: %d %s", code, body)
	}
	// A member can stop a paused VM and release the public NIC while disabled.
	if code, body := s.do(http.MethodPost, "p1", path, `{"action":"DETACH_PUBLIC_NETWORK"}`); code != 200 {
		t.Fatalf("detach while disabled: %d %s", code, body)
	}
	if ips, err := s.ips.ForServer(ctx, "s", "101"); err != nil || len(ips) != 1 || ips[0].NIC != "net0" || s.f.config(101, "net1") != "" || s.f.config(101, "ipconfig0") != "ip=192.0.2.1/24" {
		t.Fatalf("after detach: %v %v, net0 %s", ips, err, s.f.config(101, "ipconfig0"))
	}
}

func TestGatewayProjectAndOrganizationDeletion(t *testing.T) {
	ctx := t.Context()
	s := restoredGateway(t)
	// A second create has allocated its address and built the VM, but has not
	// renamed it or published its VM number on the server row yet.
	const bridge = "xfw23456"
	s.f.sdn.vnets = append(s.f.sdn.vnets, map[string]any{"vnet": bridge, "zone": "pcm0", "alias": pve.OwnershipAlias("p1", "second")})
	s.f.sdn.subnets[bridge] = []map[string]any{{"subnet": "pcm0-192.0.2.128-25", "cidr": "192.0.2.128/25", "gateway": ""}}
	name := pve.NewBuildName()
	s.f.add(103, "pc-p1", "proxcloud;pc-gateway", "name", name, "net0", "virtio=BC:24:11:00:00:03,bridge="+bridge+",firewall=1", "ipconfig0", "ip=192.0.2.129/25")
	mustInsert(t, s.db, "cloudResource", pgdoc.M{"type": cloud.TypeServer, "projectId": "p1", "serviceId": "s", "externalId": name, "data": pgdoc.M{"server": pgdoc.M{"status": "BUILD"}}})
	if _, err := s.ips.Allocate(ctx, "s", "p1", "103", "net0", *project.GatewayPool(bridge, "192.0.2.128/25")); err != nil {
		t.Fatal(err)
	}
	orgs := org.NewRepo(s.db)
	if _, err := orgs.DeleteOrganization(ctx, "o1"); err != org.ErrHasProjects {
		t.Fatalf("organization with live projects: %v", err)
	}
	job := project.NewDeletionJob(project.NewRepo(s.db), teardownDeleter(s.h.TeardownProject), nil)
	for _, id := range []string{"p1", "p2"} {
		if _, err := s.db.C("project").SetByID(ctx, id, pgdoc.M{"status": project.StatusDeleteInProgress, "scheduledForDeletionAt": time.Unix(100, 0)}, nil); err != nil {
			t.Fatal(err)
		}
		if n, err := job.ExecuteAll(ctx); err != nil || n != 1 {
			t.Fatalf("delete %s: removed %d: %v", id, n, err)
		}
		if rows, err := s.ips.ForProject(ctx, "s", id); err != nil || len(rows) != 0 {
			t.Fatalf("addresses of %s: %v %v", id, rows, err)
		}
	}
	if _, err := orgs.DeleteOrganization(ctx, "o1"); err != nil || len(s.f.sdn.vnets) != 0 || len(s.f.vms) != 1 || s.f.vms[900] == nil {
		t.Fatalf("organization delete: %v, remaining networks %v, VMs %v", err, s.f.sdn.vnets, s.f.vms)
	}
}

func checkCustomerGatewayOtherProject(t *testing.T, rig *networkRig, row *cloud.CloudResource) {
	t.Helper()
	ctx := t.Context()
	mustInsert(t, rig.db, "users", pgdoc.M{"sub": "other", "email": "other@example.org"})
	mustInsert(t, rig.db, "organization", pgdoc.M{"_id": "o2", "name": "other", "billingProfileId": "bp2"})
	mustInsert(t, rig.db, "organization_members", pgdoc.M{"organizationId": "o2", "sub": "other", "roles": []string{"OWNER"}})
	mustInsert(t, rig.db, "project", pgdoc.M{"_id": "p2", "name": "other", "status": project.StatusEnabled, "organizationId": "o2",
		"memberships": []pgdoc.M{{"sub": "other", "role": project.RoleOwner}},
		"services":    []any{pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p2"}}})
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/project/p2/cloud"+path, strings.NewReader(body))
		w := httptest.NewRecorder()
		rig.router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "other"})))
		return w
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		if w := call(method, "/"+row.ID, ""); w.Code != http.StatusNotFound {
			t.Errorf("other project %s: %d %s", method, w.Code, w.Body)
		}
	}
	flavors := pveflavor.New(rig.db)
	if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: "small", VCPUs: 1, RAMMb: 1024, DiskGb: 10, Active: true}); err != nil {
		t.Fatal(err)
	}
	rig.h.SetPVEFlavors(flavors)
	mustInsert(t, rig.db, "cloudResource", pgdoc.M{"_id": "image", "type": cloud.TypeImage, "externalId": "9000", "serviceId": "pve", "projectId": "p2",
		"data": pgdoc.M{"image": pgdoc.M{"node": "pve1", "name": "image"}}})
	for _, ref := range []string{row.ID, row.ExternalID} {
		w := call(http.MethodPost, "", `{"type":"SERVER","serviceId":"pve","data":{"name":"web","flavorId":"small","imageId":"9000","networkIds":["`+ref+`"]}}`)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "Select one of this project's networks") {
			t.Errorf("other project's server: %d %s", w.Code, w.Body)
		}
	}
	if writes := rig.site.taken(); len(writes) != 0 {
		t.Fatalf("other project staged %v", writes)
	}
}
