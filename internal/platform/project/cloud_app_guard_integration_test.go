//go:build integration

package project

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const appGuardUUID = "8aad2cd1-7348-452d-bb08-61e934e762d2"

func appGuardRows(t *testing.T, h *Handler) (*cloud.CloudResource, *cloud.CloudResource, *appRow) {
	t.Helper()
	ctx := t.Context()
	server, err := h.cloud.Insert(ctx, &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{"pveUUID": appGuardUUID, "server": pgdoc.M{"name": "web", "status": "ACTIVE"}}})
	if err != nil {
		t.Fatal(err)
	}
	a := &appRow{ID: "123456abcdef", Name: "My site", Status: "RUNNING", Installed: true, CloudName: "web.example.org", Values: map[string]any{"hostname": "web.example.org"},
		Roles: []appRole{{Name: "server", ServerRowID: server.ID, ServerID: "101", UUID: appGuardUUID, PublicIP: "203.0.113.10"}}}
	row := &cloud.CloudResource{ProjectID: "p1", ServiceID: "svc", Type: cloud.TypeApp, ExternalID: "app-" + a.ID}
	if err := setAppRow(row, a); err != nil {
		t.Fatal(err)
	}
	row, err = h.cloud.Insert(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	return server, row, a
}

func TestAppGuard(t *testing.T) {
	ctx := t.Context()
	db, jobs := serverJobDB(ctx, t, map[string]int{"p1": 3})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Errorf("unexpected provider call %s", r.URL.Path) }))
	defer srv.Close()
	h := serverJobHandler(ctx, t, db, jobs, srv.URL)
	powerReadHandler(t, ctx, db, h)
	if _, err := db.C("project").SetByID(ctx, "p1", pgdoc.M{"services": []pgdoc.M{{"serviceId": "svc"}}}, nil); err != nil {
		t.Fatal(err)
	}
	p := &Project{ID: "p1"}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	server, app, a := appGuardRows(t, h)
	// The server job has committed the VM number; the app has not read it yet.
	a.Roles[0].ServerID = ""
	if err := setAppRow(app, a); err != nil {
		t.Fatal(err)
	}
	if _, err := h.cloud.Insert(ctx, app); err != nil {
		t.Fatal(err)
	}
	add := func(kind, id string, data map[string]any) *cloud.CloudResource {
		t.Helper()
		row, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: es.ID, ProjectID: p.ID, Type: kind, ExternalID: id, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	disk := add(cloud.TypeVolume, "disk", map[string]any{"volume": pgdoc.M{"vmid": 101}})
	address := add(cloud.TypeFloatingIP, "ip", map[string]any{"floatingIp": pgdoc.M{"server_id": "101"}})
	waiting := add(cloud.TypeFloatingIP, "waiting", map[string]any{"floatingIp": pgdoc.M{"server_id": appAddressOwner(a.ID, "server")}})
	other := add(cloud.TypeServer, "102", map[string]any{"server": pgdoc.M{}})
	loose := add(cloud.TypeVolume, "loose", map[string]any{"volume": pgdoc.M{"vmid": 103}})
	check := func(row *cloud.CloudResource, action string, allowed bool) {
		t.Helper()
		err := h.appGuard(ctx, es, p, row, action)
		if allowed && err != nil || !allowed && (err == nil || err.Status != 409 || !strings.Contains(err.Msg, a.Name)) {
			t.Fatalf("%s %q allowed=%t: %v", row.Type, action, allowed, err)
		}
	}
	for action, allow := range appServerActions(t) {
		check(server, action, allow)
		check(other, action, true)
	}
	check(disk, "EXTEND", true)
	check(disk, "DETACH", false)
	rename := func(name string) {
		t.Helper()
		a.App = name
		if err := setAppRow(app, a); err != nil {
			t.Fatal(err)
		}
		if _, err := h.cloud.Insert(ctx, app); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"vpn-tailscale", "vpn-headscale"} {
		rename(name)
		for action := range appServerActions(t) {
			check(server, action, slices.Contains(vpnServerActions, action))
			check(other, action, true)
		}
		check(disk, "EXTEND", false)
		check(disk, "LIST_ATTACH_TARGETS", true)
		check(disk, "START", false)
		check(address, "DETACH", false)
	}
	rename("")
	check(address, "GET_ADDRESS", true)
	check(address, "DETACH", false)
	check(waiting, "", false)
	if err := h.appGuard(ctx, es, &Project{ID: "p2"}, server, ""); err != nil {
		t.Fatal("another project was told of the app")
	}
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.appGuard(dead, es, p, server, ""); err == nil || err.Status != 503 {
		t.Fatalf("unreadable rows: %v", err)
	}
	router := chi.NewRouter()
	h.Routes(router)
	refused := func(method, path, body string) {
		t.Helper()
		r := httptest.NewRequest(method, "/project/p1/cloud"+path, strings.NewReader(body))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "alice"})))
		if w.Code != 409 || !strings.Contains(w.Body.String(), "This belongs to app My site.") {
			t.Fatalf("%s %s %s: %d %s", method, path, body, w.Code, w.Body)
		}
	}
	for _, row := range []*cloud.CloudResource{server, disk, address, waiting} {
		refused("DELETE", "/"+row.ID, "")
	}
	refused("DELETE", "/"+server.ID+"?type=SERVER&ifNoBackups=true", "")
	refused("POST", "/"+server.ID+"/action", `{"action":"INVOKEACTION","data":{"action":"restore_backup"}}`)
	refused("POST", "/"+server.ID+"/action", `{"action":"SET_EGRESS_POLICY","data":{"egressPolicy":"allow"}}`)
	// Console access is on the app allow-list, but still needs an account caller.
	r := httptest.NewRequest("POST", "/project/p1/cloud/"+server.ID+"/action", strings.NewReader(`{"action":"INVOKEACTION","data":{"action":"serial_console"}}`))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: "alice", ProjectToken: &httpx.ProjectToken{ProjectID: "p1", Level: "full"}})))
	if w.Code != 403 {
		t.Fatalf("console for a project token: %d", w.Code)
	}
	refusedRefs := func() {
		t.Helper()
		for _, ref := range []string{server.ID, "101", "0101"} {
			refused("POST", "", fmt.Sprintf(`{"type":"VOLUME","data":{"sizeGiB":4,"serverId":%q}}`, ref))
			refused("POST", "", fmt.Sprintf(`{"type":"IMAGE","data":{"name":"copy","serverId":%q}}`, ref))
			refused("POST", "/"+loose.ID+"/action", fmt.Sprintf(`{"action":"ATTACH","data":{"serverId":%q}}`, ref))
		}
	}
	refusedRefs()
	rename("vpn-tailscale")
	refusedRefs()
	for _, action := range []string{"remotecontrol", "serial_console", "show_console_output", "create_backup", "create_snapshot", "restore_backup",
		"enable_protection", "add_security_group", "remove_security_group", "set_password", "rename", "rebuild", "attach_media"} {
		refused("POST", "/"+server.ID+"/action", fmt.Sprintf(`{"action":%q}`, strings.ToUpper(action)))
		refused("POST", "/"+server.ID+"/action", fmt.Sprintf(`{"action":"INVOKEACTION","data":{"action":%q}}`, action))
	}
	refused("POST", "/"+disk.ID+"/action", `{"action":"EXTEND","data":{"size":40}}`)
}

type appSiteZone struct{ sets []powerdns.RRSet }

func (z *appSiteZone) Records(context.Context) ([]powerdns.RRSet, error) { return z.sets, nil }
func (z *appSiteZone) Change(_ context.Context, live []powerdns.RRSet, changes []powerdns.Change) ([]powerdns.RRSet, error) {
	z.sets = powerdns.Apply(live, changes)
	return z.sets, nil
}

func TestAppCloudName(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	h := x.h
	_, row, a := appGuardRows(t, h)
	zone := &appSiteZone{}
	h.dnsNames = dnsnames.NewEngine(x.db.C("dns_name"), func(_ context.Context, project string) ([]dnsnames.Place, error) {
		if project == dnsnames.Site {
			return []dnsnames.Place{{Key: "site", Name: "example.org.", Ending: "example.org", Backend: zone}}, nil
		}
		return nil, nil
	}, nil)
	h.dnsNames.Holder = h.dnsNameHolder
	if err := h.dnsNames.EnsureTable(ctx); err != nil {
		t.Fatal(err)
	}
	allowed := func(project string) bool { return h.certRefused(ctx, project, []string{a.CloudName}) == nil }
	if ready, err := h.appCloudNameOn(ctx, row, a.Roles[0].PublicIP); err != nil || !ready {
		t.Fatalf("ready=%t: %v", ready, err)
	}
	if !allowed("p1") || allowed("p2") || len(zone.sets) != 1 || zone.sets[0].Records[0].Content != a.Roles[0].PublicIP {
		t.Fatal("the site name is not exclusive to the app's project")
	}
	if err := h.appCloudNameOff(ctx, row); err != nil || allowed("p1") {
		t.Fatalf("after release: %v", err)
	}
}

func TestAppAttachPublic(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	h := x.h
	server, _, a := appGuardRows(t, h)
	role := a.Roles[0]
	h.SetSeeds(NewSeedRepo(x.db, textcrypt.New("k")))
	if err := h.seeds.put(ctx, &ServerSeed{ID: "seed", ServiceID: "svc", ProjectID: "p1", ServerID: role.ServerID, Mode: seedModeURL, InstanceID: "iid-web"}); err != nil {
		t.Fatal(err)
	}
	cfg := pve.VMConfig{"smbios1": "uuid=" + role.UUID}
	writes, replace := 0, "before"
	var afterPlug bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/cluster/resources"):
			if afterPlug {
				afterPlug = false
				http.Error(w, "unavailable", 500)
				return
			}
			data = []pve.ClusterResource{{Type: "qemu", Node: "n", Pool: "pc-p1", VMID: 101}}
		case strings.HasSuffix(path, "/dns"):
			data = pgdoc.M{"dns1": "192.0.2.53"}
		case strings.HasSuffix(path, "/status/current"):
			data = pgdoc.M{"status": "running"}
		case r.Method == "GET" && strings.HasSuffix(path, "/config"):
			data = cfg
		case r.Method == "GET":
			data = []any{}
			if replace == "before" && strings.HasSuffix(path, "/network") {
				cfg["smbios1"] = "uuid=other"
			}
		default:
			writes++
			if strings.HasSuffix(path, "/config") {
				cfg["net1"], cfg["ipconfig1"] = r.FormValue("net1"), r.FormValue("ipconfig1")
				afterPlug = true
			} else if replace == "after" && strings.HasSuffix(path, "/ipfilter-net1") {
				cfg["smbios1"] = "uuid=other"
			}
		}
		_ = json.NewEncoder(w).Encode(pgdoc.M{"data": data})
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	h.pveFor = func(*externalservice.ExternalService) (*pve.Service, error) { return ps, nil }
	attach := func() (*PublicIP, error) { return h.appAttachPublic(ctx, ps, x.es, x.proj, server, role, "vmbr1") }
	if _, err := attach(); err == nil || writes != 0 {
		t.Fatalf("replaced during allocation: %d writes, %v", writes, err)
	}
	cfg["smbios1"], replace = "uuid="+role.UUID, "after"
	if _, err := attach(); err == nil || writes == 0 || cfg.Str("net1") != "" {
		t.Fatalf("replaced before config: %d writes, %v", writes, err)
	}
	cfg["smbios1"], replace = "uuid="+role.UUID, ""
	if _, err := attach(); err == nil || !publicNICPlugged(cfg, "vmbr1", role.PublicIP) {
		t.Fatalf("expected interrupted attach after plugging net1: %v", err)
	}
	before := writes
	// A plugged NIC without its MAC cannot be rendered into the seed yet.
	if _, err := attach(); err == nil {
		t.Fatal("acknowledged a failed reseed")
	}
	cfg["net1"] = strings.Replace(cfg.Str("net1"), "virtio,", "virtio=BC:24:11:00:00:02,", 1)
	ip, err := attach()
	if err != nil || ip == nil || ip.CreatedAt == nil || ip.RowID != server.ID || !publicNICPlugged(cfg, "vmbr1", ip.IP) || writes != before {
		t.Fatalf("resume: %v %v, %d new writes", ip, err, writes-before)
	}
	seed, err := h.seeds.ForServer(ctx, "svc", "p1", role.ServerID)
	if err != nil || seed == nil || !strings.Contains(seed.NetworkConfig, "eth1") || !strings.Contains(seed.NetworkConfig, ip.IP+"/") {
		t.Fatalf("resumed without the public address in the seed: %v", err)
	}
	again, err := attach()
	if err != nil || writes != before || again.ID != ip.ID || !again.CreatedAt.Equal(*ip.CreatedAt) {
		t.Fatalf("repeat: %v %v, %d new writes", again, err, writes-before)
	}
	rows, err := h.cloud.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeFloatingIP)
	if err != nil || len(rows) != 1 || !rows[0].CreatedAt.Equal(*ip.CreatedAt) {
		t.Fatalf("billing: %v %v", rows, err)
	}
	w := httptest.NewRecorder()
	h.pvePublicNetworkAction(w, httptest.NewRequest("POST", "/", nil), &user.User{}, x.proj, x.es, server, "ATTACH_PUBLIC_NETWORK", map[string]any{"networkId": "vmbr1"})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "already attached to this public network, with address "+ip.IP) || writes != before {
		t.Fatalf("repeat public action: %d %s", w.Code, w.Body)
	}
	// The customer's attach still succeeds if reseeding or refreshing the row fails.
	delete(cfg, "net1")
	w = httptest.NewRecorder()
	h.pvePublicNetworkAction(w, httptest.NewRequest("POST", "/", nil), &user.User{Sub: "owner"}, x.proj, x.es, server, "ATTACH_PUBLIC_NETWORK", map[string]any{"networkId": "vmbr1"})
	if w.Code != 200 || afterPlug || !publicNICPlugged(cfg, "vmbr1", ip.IP) || !strings.Contains(w.Body.String(), `"rebootRequired":true`) || !strings.Contains(w.Body.String(), `"networkId":"vmbr1"`) || !strings.Contains(w.Body.String(), ip.IP) {
		t.Fatalf("public action: %d %s", w.Code, w.Body)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n, err := x.db.C("auditEvent").Count(ctx, pgdoc.M{"action": "CLOUD_RESOURCE_ACTION", "resourceMetadata.verb": "ATTACH_PUBLIC_NETWORK"})
		if err != nil || n > 1 || time.Now().After(end) {
			t.Fatalf("attach audit events: %d, %v", n, err)
		}
		if n == 1 {
			break
		}
	}
}

func TestAppAttachPublicSeedISO(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	x.es.Config["metadata"] = map[string]any{"isoStorage": "iso"}
	h := x.h
	server, _, a := appGuardRows(t, h)
	h.SetSeeds(NewSeedRepo(x.db, textcrypt.New("k")))
	site := &seedSite{cfg: pve.VMConfig{"smbios1": "uuid=" + appGuardUUID, "digest": "d"}}
	refuse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse && strings.HasSuffix(r.URL.Path, "/upload") {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/config") && r.FormValue("net1") != "" {
			r.PostForm.Set("net1", "virtio=BC:24:11:00:00:02,bridge=vmbr1,firewall=1")
		}
		site.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	seed := &ServerSeed{ServiceID: "svc", ProjectID: "p1", ServerID: "101", Node: "pve1", Mode: seedModeISO, InstanceID: "iid-web", Hostname: "web"}
	if err := h.pveWriteSeed(ctx, ps, x.es, seed, ""); err != nil {
		t.Fatal(err)
	}
	attach := func() (*PublicIP, error) {
		return h.appAttachPublic(ctx, ps, x.es, x.proj, server, a.Roles[0], "vmbr1")
	}
	refuse = true
	if _, err := attach(); err == nil || !publicNICPlugged(site.cfg, "vmbr1", a.Roles[0].PublicIP) {
		t.Fatalf("expected refused CD upload after plug: %v", err)
	}
	refuse = false
	for range 2 {
		if _, err := attach(); err != nil || site.uploads != 2 || site.cfg.SeedCDVolume() == seed.ISO {
			t.Fatalf("expected one replacement CD, got %d uploads in total: %v", site.uploads, err)
		}
	}
}

// A backup from before the public address changed brings back the seed CD of its time, which routes the guest through a card
// that goes. The restored server gets a CD with the network it has, and with the instance that its disk is of. Until it has,
// the check fails, also when the card is gone already.
func TestRestoredServerGetsASeedForItsNetwork(t *testing.T) {
	ctx := t.Context()
	x := newCertFixture(t)
	h := x.h
	if _, err := x.db.C("externalService").SetByID(ctx, "svc", pgdoc.M{"config.metadata": pgdoc.M{"isoStorage": "iso"}}, nil); err != nil {
		t.Fatal(err)
	}
	es, err := h.esSvc.Get(ctx, "svc")
	if err != nil {
		t.Fatal(err)
	}
	appGuardRows(t, h)
	h.SetSeeds(NewSeedRepo(x.db, textcrypt.New("k")))
	const archived, later = "203.0.113.11", "203.0.113.12"
	site := &seedSite{cfg: pve.VMConfig{"smbios1": "uuid=" + appGuardUUID, "digest": "d", "net0": "virtio=BC:24:11:00:00:01,bridge=v1", "ipconfig0": "ip=10.0.0.5/24"}}
	plug := func(mac, ip string) {
		site.cfg["net1"], site.cfg["ipconfig1"] = "virtio=BC:24:11:00:00:"+mac+",bridge=vmbr1,firewall=1", "ip="+ip+"/24,gw=203.0.113.1"
	}
	refuse := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse && strings.HasSuffix(r.URL.Path, "/upload") {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/101/config") && r.Method != http.MethodGet {
			_ = r.ParseForm()
			for _, key := range strings.Split(r.PostForm.Get("delete"), ",") {
				delete(site.cfg, key)
			}
			r.PostForm.Del("delete")
		}
		site.ServeHTTP(w, r)
	}))
	defer srv.Close()
	ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	plug("02", archived)
	if err := h.pveWriteSeed(ctx, ps, es, &ServerSeed{ServiceID: "svc", ProjectID: "p1", ServerID: "101", Node: "pve1", Mode: seedModeISO, InstanceID: "iid-first", Hostname: "web"}, ""); err != nil {
		t.Fatal(err)
	}
	old := site.cfg.SeedCDVolume()
	plug("03", later)
	seed, err := h.seeds.ForServer(ctx, "svc", "p1", "101")
	if err != nil || seed == nil {
		t.Fatal(seed, err)
	}
	seed.InstanceID = "iid-rebuilt"
	if err := h.pveWriteSeed(ctx, ps, es, seed, ""); err != nil || site.cfg.SeedCDVolume() == old {
		t.Fatalf("the CD of the rebuild: %v", err)
	}

	slot := ""
	for key := range site.cfg {
		if strings.Contains(site.cfg.Str(key), "pcseed-") {
			slot = key
		}
	}
	plug("02", archived)
	site.cfg[slot] = old + ",media=cdrom"
	vm := &pve.ClusterResource{VMID: 101, Node: "pve1", Pool: "pc-p1"}
	refuse = true
	for range 2 {
		if err := h.restoreServerAddress(ctx, ps, vm); err == nil || site.cfg.Str("net1") != "" || site.cfg.Str("ipconfig1") == "" {
			t.Fatalf("without a CD: %v, config %v", err, site.cfg)
		}
	}
	refuse = false
	if err := h.restoreServerAddress(ctx, ps, vm); err != nil {
		t.Fatal(err)
	}
	seed, err = h.seeds.ForServer(ctx, "svc", "p1", "101")
	if err != nil || seed == nil || seed.ISO == old || seed.ISO != site.cfg.SeedCDVolume() || seed.InstanceID != "iid-first" ||
		strings.Contains(seed.NetworkConfig, "203.0.113.") || site.cfg.Str("ipconfig1") != "" {
		t.Fatalf("after the check: seed %+v, %v, config %v", seed, err, site.cfg)
	}
}
