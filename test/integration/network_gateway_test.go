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
	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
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

// An address that cannot go back to the pool while its gateway server is deleted goes later: with the minute sample, or
// with the next gateway of the network. VM 900 has a network card, so nothing proves the address unused by itself.
func TestDeletedGatewayAddressIsReleasedLater(t *testing.T) {
	ctx := t.Context()
	s := restoredGateway(t)
	s.h.SetPVEFlavors(pveflavor.New(s.db))
	mustInsert(t, s.db, "flavor", pgdoc.M{"_id": "small", "slug": "small", "active": true, "vcpus": 1, "ramMb": 512})
	if _, err := s.db.C("externalService").SetByID(ctx, "s", pgdoc.M{"config.network.customerGateway": true}, nil); err != nil {
		t.Fatal(err)
	}
	const netID = "xfw12345"
	held := func() int {
		t.Helper()
		rows, err := s.ips.ForProject(ctx, "s", "p1")
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	sample := func() {
		t.Helper()
		if _, err := s.job.RunPVEState(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sql := func(q string) {
		t.Helper()
		if _, err := s.db.Pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	// The public address has been billed for an hour.
	hourAgo := time.Now().UTC().Add(-time.Hour)
	if n, err := s.db.C("pvePublicIp").SetFields(ctx, pgdoc.M{"nic": "net1"}, pgdoc.M{"createdAt": hourAgo}, nil); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err := s.db.C("cloudResource").DeleteMany(ctx, pgdoc.M{"type": cloud.TypeFloatingIP}); err != nil {
		t.Fatal(err)
	}
	s.sync()
	servers := cloud.NewRepo(s.db)
	billed := func() int {
		t.Helper()
		rows, err := servers.FindByServiceProjectAndType(ctx, "s", "p1", cloud.TypeFloatingIP)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	if billed() != 1 {
		t.Fatalf("%d billed addresses, want the gateway's", billed())
	}
	remove := func() (int, *cloud.CloudResource) {
		t.Helper()
		row, err := servers.FindByServiceIDAndExternalID(ctx, "s", "101")
		if err != nil || row == nil {
			t.Fatalf("server row: %v", err)
		}
		code, _ := s.do(http.MethodDelete, "p1", "/cloud/"+row.ID, "")
		if row, err = servers.FindByServiceIDAndExternalID(ctx, "s", "101"); err != nil {
			t.Fatal(err)
		}
		return code, row
	}

	// The addresses can neither go nor be marked: the server stays to delete again.
	s.f.noSets.Store(true)
	sql(`CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$;
		CREATE TRIGGER no BEFORE UPDATE ON "pvePublicIp" FOR EACH ROW EXECUTE FUNCTION no()`)
	if code, row := remove(); code < 500 || row == nil || held() != 2 || s.f.vms[101] != nil {
		t.Fatalf("delete without a note of the addresses: %d, row %v, %d addresses", code, row, held())
	}

	// The database refuses the mark once: it is written again, and no second delete is needed.
	sql(`CREATE SEQUENCE marks; CREATE OR REPLACE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF nextval('marks') = 1 THEN RAISE EXCEPTION 'no'; END IF; RETURN NEW; END $$`)
	if code, row := remove(); code != http.StatusAccepted || row != nil || held() != 2 {
		t.Fatalf("delete while the sets cannot be read: %d, row %v, %d addresses", code, row, held())
	}
	sample()
	if held() != 1 {
		t.Fatalf("the public address is in no set, and the private one waits: %d addresses", held())
	}
	if billed() != 0 {
		t.Fatal("a released public address is still billed while the private one waits")
	}
	const create = `{"type":"SERVER","serviceId":"s","data":{"name":"second","gateway":true,"networkIds":["xfw12345"],"flavorId":"small","hardware":{"profile":"uefi"},"source":{"type":"media","mediaId":"0123456789abcdef01234567"},"rootVolume":{"sizeGiB":10}}}`
	if code, body := s.do(http.MethodPost, "p1", "/cloud", create); code != http.StatusBadGateway || held() != 1 {
		t.Fatalf("gateway while the address cannot go: %d %s, %d addresses", code, body, held())
	}
	// The next gateway takes the private address back itself. This site has no media, which is asked later.
	s.f.noSets.Store(false)
	if code, body := s.do(http.MethodPost, "p1", "/cloud", create); strings.Contains(body, "already has a gateway server") || held() != 0 {
		t.Fatalf("gateway after a failed release: %d %s, %d addresses", code, body, held())
	}

	// The sample alone frees the private address too, and only the marked one: another server holds its own.
	if _, err := s.ips.Allocate(ctx, "s", "p1", "103", "net0", *project.GatewayPool(netID, "192.0.2.0/24")); err != nil {
		t.Fatal(err)
	}
	sample()
	if held() != 1 {
		t.Fatal("the sample released the address of a server that was not deleted")
	}
	s.f.noSets.Store(true)
	if err := s.ips.ReleaseServerBefore(ctx, "s", "p1", "103", time.Now().UTC().Add(time.Second)); err == nil || held() != 1 {
		t.Fatalf("release while the sets cannot be read: %v", err)
	}
	s.f.noSets.Store(false)
	sample()
	if held() != 0 {
		t.Fatal("the sample left the private address of a destroyed server")
	}
}

// Proxmox gives the number of a deleted server to the next one. What the old one still holds is not the new one's.
func TestNumberOfDeletedServerWithWaitingAddresses(t *testing.T) {
	ctx := t.Context()
	s := newRestoredSite(t)
	if ip := s.attach("p1", 101); ip != pubPrefix+"5" {
		t.Fatalf("first server: %s", ip)
	}
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(ctx, "s", "101")
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	s.f.noSets.Store(true)
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+row.ID, ""); code != http.StatusAccepted {
		t.Fatalf("delete: %d %s", code, body)
	}
	waiting := map[string]string{"v1/10.0.0.30": "p1/101/net0", "vmbr1/" + pubPrefix + "5": "p1/101/net1"}
	s.want(waiting)
	members := func() map[int]string {
		t.Helper()
		addrs, err := project.MemberAddrs(s.ips, "s")(ctx, "p1")
		if err != nil {
			t.Fatal(err)
		}
		return addrs.VM
	}
	if got := members(); len(got) != 0 {
		t.Fatalf("members after the delete: %v", got)
	}

	s.f.add(101, "pc-p1", "proxcloud", "net0", "virtio=BC:24:11:00:00:03,bridge=v1,firewall=1", "ipconfig0", "ip=10.0.0.29/24,gw=10.0.0.1")
	if _, err := s.db.C("cloudResourceHistory").DeleteMany(ctx, pgdoc.M{}); err != nil { // as if the delete was minutes ago
		t.Fatal(err)
	}
	s.sync()
	if got := members(); len(got) != 1 || got[101] != "10.0.0.29" {
		t.Fatalf("members: %v", got)
	}
	// .5 waits and .6 is another VM's.
	if ip := s.attach("p1", 101); ip != pubPrefix+"7" {
		t.Fatalf("the new server got %s, want an address of its own", ip)
	}
	if got := s.f.config(101, "ipconfig0"); got != "ip=10.0.0.29/24" {
		t.Fatalf("private address of the new server: %s", got)
	}
	live := map[string]string{"v1/10.0.0.29": "p1/101/net0", "vmbr1/" + pubPrefix + "7": "p1/101/net1"}
	waiting["v1/10.0.0.29"], waiting["vmbr1/"+pubPrefix+"7"] = live["v1/10.0.0.29"], live["vmbr1/"+pubPrefix+"7"]
	s.want(waiting)
	s.f.noSets.Store(false)
	if _, err := s.job.RunPVEState(ctx); err != nil {
		t.Fatal(err)
	}
	s.want(live)
}

// The same while the database refuses the mark as well. An allocation names the row of its server, so the new server of
// that number gets a public address of its own. One of an older version names none: the new server goes on with it, and the
// mark that is written later must not take it away again. The private address is the new one, not the old.
func TestNumberOfDeletedServerWithUnmarkedAddresses(t *testing.T) {
	t.Run("named", func(t *testing.T) { unmarkedAddresses(t, true) })
	t.Run("of an older version", func(t *testing.T) { unmarkedAddresses(t, false) })
}

func unmarkedAddresses(t *testing.T, named bool) {
	t.Helper()
	ctx := t.Context()
	s := newRestoredSite(t)
	want := s.attach("p1", 101)
	if named {
		want = pubPrefix + "7" // .5 is the deleted server's and .6 another VM's
	} else if n, err := s.db.C("pvePublicIp").SetFields(ctx, pgdoc.M{"serverId": "101"}, nil, []string{"rowId"}); err != nil || n == 0 {
		t.Fatal(n, err)
	}
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(ctx, "s", "101")
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	s.f.noSets.Store(true)
	if _, err := s.db.Pool.Exec(ctx, `CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$;
		CREATE TRIGGER no BEFORE UPDATE ON "pvePublicIp" FOR EACH ROW EXECUTE FUNCTION no()`); err != nil {
		t.Fatal(err)
	}
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+row.ID, ""); code < 500 || s.f.vms[101] != nil {
		t.Fatalf("delete without a note of the addresses: %d %s", code, body)
	}
	destroyed := time.Now().UTC()
	if _, err := s.db.Pool.Exec(ctx, `DROP TRIGGER no ON "pvePublicIp"`); err != nil {
		t.Fatal(err)
	}

	// As a create does it: the address is taken under the number, and then the server has its row.
	for _, c := range []string{"cloudResource", "cloudResourceHistory"} {
		if _, err := s.db.C(c).DeleteMany(ctx, pgdoc.M{"externalId": "101"}); err != nil {
			t.Fatal(err)
		}
	}
	mustInsert(t, s.db, "pvePublicIp", pgdoc.M{"_id": "s/v1/10.0.0.29", "serviceId": "s", "networkId": "v1", "ip": "10.0.0.29", "prefix": 24,
		"projectId": "p1", "serverId": "101", "nic": "net0", "createdAt": time.Now().UTC()})
	s.f.add(101, "pc-p1", "proxcloud", "net0", "virtio=BC:24:11:00:00:03,bridge=v1,firewall=1", "ipconfig0", "ip=10.0.0.29/24,gw=10.0.0.1")
	s.sync()
	if ip := s.attach("p1", 101); ip != want {
		t.Fatalf("the new server got %s, want %s", ip, want)
	}
	if got := s.f.config(101, "ipconfig0"); got != "ip=10.0.0.29/24" {
		t.Fatalf("private address of the new server: %s", got)
	}

	// What ReleaseServerBefore repeats behind the delete, and the sample after it.
	if err := s.ips.ReleaseServerBefore(ctx, "s", "p1", "101", destroyed); err == nil {
		t.Fatal("the old private address went although the sets cannot be read")
	}
	s.f.noSets.Store(false)
	if _, err := s.job.RunPVEState(ctx); err != nil {
		t.Fatal(err)
	}
	s.want(map[string]string{"v1/10.0.0.29": "p1/101/net0", "vmbr1/" + want: "p1/101/net1"})
}

// A disc that stays claimed for a moment is no reason to keep the addresses of a destroyed gateway server.
func TestDeletedGatewayWithClaimedDisc(t *testing.T) {
	ctx := t.Context()
	s := restoredGateway(t)
	discs := media.NewRepo(s.db)
	s.h.SetPVEMedia(discs, "")
	row, err := cloud.NewRepo(s.db).FindByServiceIDAndExternalID(ctx, "s", "101")
	if err != nil || row == nil {
		t.Fatal(row, err)
	}
	const disc = "0123456789abcdef01234567"
	mustInsert(t, s.db, "pveCustomerMedia", pgdoc.M{"_id": disc, "serviceId": "s", "projectId": "p1", "name": "gw.iso", "state": media.Ready, "usedBy": []string{row.ID}})
	if _, err := s.db.Pool.Exec(ctx, `CREATE SEQUENCE claims; CREATE FUNCTION once() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN IF nextval('claims') = 1 THEN RAISE EXCEPTION 'no'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER once BEFORE UPDATE ON "pveCustomerMedia" FOR EACH ROW EXECUTE FUNCTION once()`); err != nil {
		t.Fatal(err)
	}
	s.f.noSets.Store(true) // the address cannot go with the delete either
	if code, body := s.do(http.MethodDelete, "p1", "/cloud/"+row.ID, ""); code < 500 || s.f.vms[101] != nil {
		t.Fatalf("delete with a disc that stays claimed: %d %s", code, body)
	}
	if used, err := discs.ServerHasClaim(ctx, "s", "p1", row.ID); err != nil || !used {
		t.Fatalf("the disc is free, so this tests nothing: %v", err)
	}
	s.f.noSets.Store(false)
	if _, err := s.job.RunPVEState(ctx); err != nil {
		t.Fatal(err)
	}
	if a, err := s.ips.Allocate(ctx, "s", "p1", "103", "net0", *project.GatewayPool("xfw12345", "192.0.2.0/24")); err != nil || a.IP != "192.0.2.1" {
		t.Fatalf("the gateway address after one sample: %v %v", a, err)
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
