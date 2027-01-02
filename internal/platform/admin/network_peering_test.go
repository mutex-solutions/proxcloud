package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/mutex-solutions/proxcloud/internal/cloud/peering"
	"github.com/mutex-solutions/proxcloud/internal/cloud/peertunnel"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const (
	peeringPath  = "/service/east/peering"
	peeringOn    = `{"enabled":true}`
	peeringOff   = `{"enabled":false}`
	peeringDrain = `{"scope":"all"}`
)

func peeringTestHandler(t *testing.T, db *pgdoc.DB) *Handler {
	t.Helper()
	h := &Handler{repo: NewRepo(db), esSvc: externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("fixture"))}
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
	})
	if err := peering.NewRepo(db).Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	return h
}

func peeringNetwork() pgdoc.M {
	return pgdoc.M{"cidrPool": "198.51.100.0/24", "defaultZone": "local", "zones": pgdoc.M{"local": pgdoc.M{"kind": "evpn"}}}
}

func peeringRequest(t *testing.T, db *pgdoc.DB) (peering.Peering, peering.Side) {
	t.Helper()
	a := peering.Side{ServiceID: "east", ProjectID: "customer-a", NetworkID: "net-a", VNet: "a", CIDRs: []string{"198.51.100.0/26"}}
	b := peering.Side{ServiceID: "east", ProjectID: "customer-b", NetworkID: "net-b", VNet: "b", CIDRs: []string{"198.51.100.64/26"}}
	p, created, err := peering.NewRepo(db).Request(t.Context(), peering.Peering{Requester: a, Accepter: b})
	if err != nil || !created {
		t.Fatalf("request: created %v, %v", created, err)
	}
	return p, b
}

func TestProviderPeering(t *testing.T) {
	ctx, db := t.Context(), templateUpdatesDB(t)
	h := peeringTestHandler(t, db)
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	var fault atomic.Value
	fault.Store("")
	cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write: %s", r.Method)
		}
		mode := fault.Load().(string)
		if mode == "offline" {
			http.Error(w, "sensitive diagnostic", 403)
			return
		}
		data := `[]`
		switch strings.TrimPrefix(r.URL.Path, "/api2/json") {
		case "/cluster/sdn/zones":
			data = `[{"zone":"local","type":"evpn"}]`
			if mode == "vlan" {
				data = `[{"zone":"local","type":"vlan"}]`
			}
		case "/cluster/firewall/options":
			data = `{"enable":1}`
		case "/nodes":
			data = `[{"node":"n1","status":"online"}]`
		case "/nodes/n1/firewall/options":
			data = `{"nftables":1}`
			if mode == "legacy" {
				data = `{"nftables":0}`
			}
		case "/cluster/resources":
			if mode == "missing group" {
				data = `[{"type":"qemu","node":"n1","vmid":101,"name":"customer-server"}]`
			}
		case "/nodes/n1/qemu/101/firewall/rules":
			data = `[{"type":"group","action":"customer-group"}]`
		}
		fmt.Fprintf(w, `{"data":%s}`, data)
	}))
	t.Cleanup(cluster.Close)
	put := func(table, id string, doc pgdoc.M) {
		t.Helper()
		if err := db.C(table).Upsert(ctx, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	put("adminPermission", "reader", pgdoc.M{"role": "SUPPORT"})
	put(externalServiceCollection, "east", pgdoc.M{"type": "CLOUD", "name": "East", "config": pgdoc.M{
		"provider": "proxmox", "region": "east", "network": peeringNetwork(), "apiUrl": cluster.URL, "tokenId": "fixture"},
		"secret": h.esSvc.EncryptSecret(pgdoc.M{"tokenSecret": "sensitive"})})
	put(externalServiceCollection, "west", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": "proxmox", "region": "west"}})
	put(externalServiceCollection, "dns", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": "powerdns"}})
	reader := &httpx.RequestContext{Sub: "reader"}
	customer := &httpx.RequestContext{Sub: "customer"}
	operator := &httpx.RequestContext{SigV4KeyID: "operator"}
	for _, tc := range []struct{ method, suffix, body string }{{"GET", "", ""}, {"PUT", "", peeringOn}, {"POST", "/drain", peeringDrain}, {"POST", "/command", ""}, {"POST", "/apply", ""}} {
		for _, rc := range []*httpx.RequestContext{nil, customer, reader, operator} {
			want, path := 403, peeringPath+tc.suffix
			if rc == reader && tc.method == "GET" {
				want = 200
			}
			if rc == operator {
				want, path = 404, "/service/dns/peering"+tc.suffix
			}
			if w := tuDo(r, tc.method, path, tc.body, rc); w.Code != want {
				t.Fatalf("%s %s: %d, want %d", tc.method, path, w.Code, want)
			}
		}
	}
	var changes []audit.PropertyChange
	wantChange := func(field, value string) {
		t.Helper()
		if !slices.ContainsFunc(changes, func(c audit.PropertyChange) bool {
			return c.Field == field && fmt.Sprint(c.NewValue) == value
		}) {
			t.Fatalf("audit: %+v, want %s = %s", changes, field, value)
		}
	}
	call := func(method, path, body string, status int, contains string) peeringView {
		t.Helper()
		capture, holder := audit.WithSnapshotCapture(httpx.WithRC(ctx, operator))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequestWithContext(capture, method, path, strings.NewReader(body)))
		text := w.Body.String()
		if w.Code != status || !strings.Contains(text, contains) || strings.Contains(text, "sensitive") || strings.Contains(text, "customer-") {
			t.Fatalf("%s %s: %d %s, want %d %q", method, path, w.Code, text, status, contains)
		}
		if status >= 400 || !strings.Contains(path, "/peering") {
			return peeringView{}
		}
		var got httpx.Response[peeringView]
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Data == nil || !strings.Contains(text, `"gateway":`) {
			t.Fatalf("bad view: %s (%v)", text, err)
		}
		changes = holder.Changes()
		return *got.Data
	}
	read := func() peeringView { return call("GET", peeringPath, "", 200, "") }
	if v := read(); v.Enabled || !v.Drained || !v.SameLocation.OK || !v.Enforced.OK {
		t.Fatalf("before: %+v", v)
	}
	for _, body := range []string{`{}`, `{"enabled":null}`, `{"enabled":"true"}`, `{"enabled":true,"gateway":1}`, `{"gateway":{"address":"192.0.2.1","port":1,"draining":true}}`, `{"enabled":true,"more":1}`, `{"enabled":true} {}`} {
		call("PUT", peeringPath, body, 400, "")
	}
	for _, body := range []string{`{}`, `{"scope":"other"}`, `{"scope":"all","enabled":true}`} {
		call("POST", peeringPath+"/drain", body, 400, "")
	}
	call("POST", peeringPath+"/drain", `{"scope":"locations"}`, 409, "no gateway")
	for mode, why := range map[string]string{"legacy": "legacy", "vlan": "VLAN", "offline": "Could not", "missing group": "missing security group"} {
		fault.Store(mode)
		v := read()
		if v.SameLocation.OK && v.Enforced.OK || v.Enabled {
			t.Fatalf("%s: %+v", mode, v)
		}
		call("PUT", peeringPath, peeringOn, 409, why)
	}
	fault.Store("")
	set := func(path string, value any) {
		t.Helper()
		if ok, err := db.C(externalServiceCollection).SetByID(ctx, "east", pgdoc.M{"config.network." + path: value}, nil); err != nil || !ok {
			t.Fatalf("set %s: %v", path, err)
		}
	}
	set("isolation", pve.IsolationEVPN)
	call("PUT", peeringPath, peeringOn, 409, "shared")
	set("isolation", pve.IsolationShared)
	// The live check saw the old settings. The switch must not enable a different site.
	factory := h.pveFor
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		set("isolation", pve.IsolationEVPN)
		return factory(es)
	})
	call("PUT", peeringPath, peeringOn, 409, "changed")
	h.SetProxmox(factory)
	set("isolation", pve.IsolationShared)
	if es, err := h.esSvc.Get(ctx, "east"); err != nil || hasKey(es.Config["network"].(pgdoc.M), "peering") {
		t.Fatalf("a read or refusal wrote peering: %v", err)
	}
	call("PUT", "/service/west/peering", peeringOn, 409, "cidrPool")
	call("PUT", "/service/west/peering", peeringOff, 200, `"drained":true`)
	if es, err := h.esSvc.Get(ctx, "west"); err != nil || es.Config["network"].(pgdoc.M)["peering"].(pgdoc.M)["enabled"] != false {
		t.Fatalf("missing network block: %v", err)
	}

	put("users", "customer", pgdoc.M{"sub": "customer"})
	put("project", "demo", pgdoc.M{"status": "ENABLED", "memberships": []pgdoc.M{{"sub": "customer", "role": "OWNER"}}, "services": []pgdoc.M{{"serviceId": "east"}, {"serviceId": "west"}}})
	users := user.NewRepo(db)
	projects := project.NewService(project.NewRepo(db), nil, nil, users, nil)
	client := chi.NewRouter()
	project.NewHandler(projects, project.NewPolicy(nil), nil, users, nil, nil, nil, h.esSvc, nil, nil, "east").Routes(client)
	feature := func(enabled bool) {
		t.Helper()
		w := tuDo(client, "GET", "/init/demo", "", customer)
		var init struct {
			Data struct {
				Features map[string][]string `json:"features"`
			} `json:"data"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &init) != nil || len(init.Data.Features) != 2 || slices.Contains(init.Data.Features["east"], "networkPeering") != enabled || slices.Contains(init.Data.Features["west"], "networkPeering") {
			t.Fatalf("init, east enabled %v: %d %s", enabled, w.Code, w.Body)
		}
	}
	setStatus := func(status string) {
		t.Helper()
		if ok, err := db.C(externalServiceCollection).SetByID(ctx, "east", pgdoc.M{"status": status}, nil); err != nil || !ok {
			t.Fatalf("set provider status: %v", err)
		}
	}
	feature(false)
	setStatus(externalservice.StatusDisabled)
	call("PUT", peeringPath, peeringOn, 409, "provider is disabled")
	if v := call("GET", peeringPath, "", 200, `"providerDisabled":true`); v.Enabled || !v.Drained {
		t.Fatalf("refused enable changed the saved switch: %+v", v)
	}
	setStatus("ACTIVE")
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		setStatus(externalservice.StatusDisabled)
		return factory(es)
	})
	call("PUT", peeringPath, peeringOn, 409, "changed")
	h.SetProxmox(factory)
	setStatus("ACTIVE")
	call("PUT", peeringPath, peeringOn, 200, `"drained":false`)
	wantChange("config.network.peering.enabled", "true")
	feature(true)
	setStatus(externalservice.StatusDisabled)
	if v := call("GET", peeringPath, "", 200, `"providerDisabled":true`); !v.Enabled || v.Drained {
		t.Fatalf("disabling provider did not preserve the saved switch: %+v", v)
	}
	call("PUT", peeringPath, peeringOff, 200, `"drained":true`)
	call("POST", peeringPath+"/drain", peeringDrain, 202, `"drained":true`)
	setStatus("ACTIVE")
	feature(false)
	call("PUT", peeringPath, peeringOn, 200, `"enabled":true`)
	p, b := peeringRequest(t, db)
	repo := peering.NewRepo(db)
	if _, err := repo.Activate(ctx, p.ID, p.Requester, b, "actor", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	call("PUT", peeringPath, peeringOff, 409, "1. Use drain to end them")
	call("DELETE", "/service/east", "", 409, "drain")
	call("PUT", "/service/east", `{"config":{"description":"renamed"}}`, 200, "renamed")
	for _, key := range []string{"isolation", "defaultZone", "zone", "pool"} {
		n := peeringNetwork()
		switch key {
		case "isolation":
			n["isolation"] = pve.IsolationEVPN
		case "defaultZone":
			n["zones"].(pgdoc.M)["other"] = pgdoc.M{"kind": "evpn"}
			n["defaultZone"] = "other"
		case "zone":
			n["zones"].(pgdoc.M)["local"].(pgdoc.M)["mtu"] = 1400
		case "pool":
			n["cidrPool"] = "203.0.113.0/24"
		}
		call("PUT", "/service/east/update", asJSON(pgdoc.M{"config": pgdoc.M{"network": n}}), 409, "drain")
	}
	fault.Store("offline")
	v := call("POST", peeringPath+"/drain", peeringDrain, 202, `"livePeerings":1`)
	wantChange("peeringsEnded", "1")
	wantChange("config.network.peering.enabled", "false")
	if v.Enabled || v.LivePeerings != 1 || v.Drained {
		t.Fatalf("draining: %+v", v)
	}
	feature(false)
	if row, err := repo.Get(ctx, p.ID); err != nil || row.State != peering.Removing {
		t.Fatalf("state: %s, %v", row.State, err)
	}
	const detail = "location east: datacenter firewall rule at position 7 still connects the networks"
	if err := repo.SetHealth(ctx, p.ID, peering.Unconfirmed, detail); err != nil {
		t.Fatal(err)
	}
	call("GET", peeringPath, "", 200, `"removalErrors":["`+detail+`"]`)
	call("POST", peeringPath+"/drain", peeringDrain, 202, detail)
	wantChange("peeringsEnded", "0")
	call("PUT", "/service/east", `{"config":{"network":null}}`, 409, "drain")
	if read().Drained {
		t.Fatal("reported drained before withdrawal")
	}
	if err := repo.Withdrawn(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if v := read(); !v.Drained || v.LivePeerings != 0 || len(v.RemovalErrors) != 0 {
		t.Fatalf("withdrawn: %+v", v)
	}
	call("DELETE", "/service/east", "", 400, "projects")
	set("peering.gateway", pgdoc.M{"node": "n1", "address": "192.0.2.1", "port": 51820})
	call("PUT", peeringPath, peeringOff, 200, "")
	call("PUT", "/service/east", asJSON(pgdoc.M{"config": pgdoc.M{"network": peeringNetwork()}}), 200, "gateway")
	call("PUT", "/service/east", `{"config":{"network":null}}`, 409, "gateway")
	call("DELETE", "/service/east", "", 409, "gateway")
}

func TestProviderPeeringWriteSurvivesTunnelRefreshFailure(t *testing.T) {
	ctx, db := t.Context(), templateUpdatesDB(t)
	h := peeringTestHandler(t, db)
	h.SetProxmox(nil)
	// Fail the provider listing used only by the live tunnel refresh, not the save transaction.
	pool, err := pgxpool.NewWithConfig(ctx, db.Pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	pool.Close()
	providers := externalservice.NewService(externalservice.NewRepo(&pgdoc.DB{Pool: pool}), nil)
	repo := peering.NewRepo(db)
	h.SetPeerTunnels(peertunnel.New(providers, repo, nil, nil))
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	operator := &httpx.RequestContext{SigV4KeyID: "operator"}
	seed := func() {
		t.Helper()
		n := peeringNetwork()
		n["peering"] = pgdoc.M{"enabled": true}
		if err := db.C(externalServiceCollection).Upsert(ctx, "east", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": "proxmox", "network": n}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(method, path, body string, code, count int, drained bool) {
		t.Helper()
		w := tuDo(r, method, path, body, operator)
		var got httpx.Response[peeringView]
		text := w.Body.String()
		if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != code || err != nil || got.Errors != nil || got.Data == nil ||
			got.Data.Enabled || got.Data.LivePeerings != count || got.Data.Drained != drained || got.Data.View != nil ||
			!strings.Contains(text, `"tunnelRefreshFailed":true`) || strings.Contains(text, "closed pool") {
			t.Fatalf("%s: %d %s, want %d with saved switch and count and no tunnel data", method, w.Code, text, code)
		}
		if es, err := h.esSvc.Get(ctx, "east"); err != nil || es.PVENetworkConfig().Peering.Enabled {
			t.Fatalf("%s did not commit switch-off: %v", method, err)
		}
	}
	seed()
	check("PUT", peeringPath, peeringOff, 200, 0, true)
	seed()
	p, b := peeringRequest(t, db)
	if _, err := repo.Activate(ctx, p.ID, p.Requester, b, "actor", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	check("POST", peeringPath+"/drain", peeringDrain, 202, 1, false)
	if row, err := repo.Get(ctx, p.ID); err != nil || row.State != peering.Removing {
		t.Fatalf("drain did not commit withdrawal: %s, %v", row.State, err)
	}
	if w := tuDo(r, "GET", peeringPath, "", operator); w.Code != 500 {
		t.Fatalf("GET hid tunnel refresh failure: %d %s", w.Code, w.Body)
	}
}

func TestProviderPeeringGateway(t *testing.T) {
	ctx, db := t.Context(), templateUpdatesDB(t)
	h := peeringTestHandler(t, db)
	factory := h.pveFor
	h.SetPeerTunnels(peertunnel.New(h.esSvc, peering.NewRepo(db), func(es *externalservice.ExternalService) (*pve.Service, error) {
		s, err := factory(es)
		if err == nil {
			s.ApplyGuardOff = true
		}
		return s, err
	}, func(ctx, _ context.Context) (context.Context, func(), bool, error) { return ctx, func() {}, true, nil }))
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	var fabric, applies, locked atomic.Int32
	cluster := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := `[]`
		switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); path {
		case "/cluster/sdn/zones":
			data = `[{"zone":"local","type":"evpn","exitnodes":"n1"}]`
		case "/cluster/firewall/options":
			data = `{"enable":1}`
		case "/nodes":
			data = `[{"node":"n1","status":"online"}]`
		case "/nodes/n1/firewall/options":
			data = `{"nftables":1}`
		case "/nodes/n1/apt/versions":
			data = `[{"Package":"pve-manager","CurrentState":"Installed","Version":"9.3.1"}]`
		case "/cluster/sdn/fabrics/fabric":
			if fabric.Load() == 1 {
				data = `[{"id":"pcwan","protocol":"wireguard"}]`
			}
		case "/cluster/sdn/fabrics/node/pcwan":
			if fabric.Load() == 0 {
				http.NotFound(w, r)
				return
			}
			data = `[{"node_id":"n1","role":"internal","interfaces":["name=pcwan,listen_port=51820,public_key=fixture-public-key"]}]`
		case "/cluster/sdn":
			applies.Add(1)
			data = `null`
		case "/cluster/firewall/rules":
			if err := db.WithTx(ctx, func(ctx context.Context) error {
				free, err := db.TryLockXact(ctx, externalservice.PVEProvidersLock)
				if !free {
					locked.Add(1)
				}
				return err
			}); err != nil {
				t.Error(err)
			}
		default:
			if r.Method != http.MethodGet {
				t.Errorf("unexpected write: %s %s", r.Method, path)
			}
		}
		fmt.Fprintf(w, `{"data":%s}`, data)
	}))
	t.Cleanup(cluster.Close)
	location := func(id, pool string, peering any) {
		n := peeringNetwork()
		n["cidrPool"] = pool
		if peering != nil {
			n["peering"] = peering
		}
		if err := db.C(externalServiceCollection).Upsert(ctx, id, pgdoc.M{"type": "CLOUD", "name": id, "config": pgdoc.M{
			"provider": "proxmox", "region": id, "network": n, "apiUrl": cluster.URL, "tokenId": "fixture"},
			"secret": h.esSvc.EncryptSecret(pgdoc.M{"tokenSecret": "sensitive"})}); err != nil {
			t.Fatal(err)
		}
	}
	location("east", "10.30.0.0/16", nil)
	location("west", "10.40.0.0/16", nil)
	trail := ""
	call := func(method, suffix, body string, status int, contains ...string) string {
		t.Helper()
		capture, holder := audit.WithSnapshotCapture(httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "operator"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequestWithContext(capture, method, peeringPath+suffix, strings.NewReader(body)))
		for _, c := range contains {
			if !strings.Contains(w.Body.String(), c) {
				t.Fatalf("%s %s %s: %s, want %s", method, suffix, body, w.Body, c)
			}
		}
		if w.Code != status {
			t.Fatalf("%s %s %s: %d %s, want %d", method, suffix, body, w.Code, w.Body, status)
		}
		if method == "POST" && suffix != "/drain" && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s may be stored", suffix)
		}
		trail = asJSON(holder.Changes())
		return w.Body.String()
	}
	const set = `{"gateway":{"node":"n1","address":"192.0.2.1","port":51820}}`
	call("GET", "", "", 200, `"gateway":null`, `"gateways":{"node":"n1"}`, `"tunnelConnections":0`, `"state":"not_set_up"`)
	call("POST", "/command", "", 409, "Set the gateway")
	call("PUT", "", `{"gateway":{"address":"gateway.example","port":51820}}`, 400)
	call("PUT", "", set, 200, `"enabled":false`, `"gateway":{"node":"n1","address":"192.0.2.1","port":51820,"draining":false}`)
	if !strings.Contains(trail, "192.0.2.1") || strings.Contains(trail, "enabled") {
		t.Fatalf("audit of the gateway: %s", trail)
	}
	call("PUT", "", peeringOn, 200, `"enabled":true`, `"address":"192.0.2.1"`)
	call("POST", "/drain", `{"scope":"locations"}`, 202, `"enabled":true`, `"draining":true`)
	call("PUT", "", set, 200, `"enabled":true`, `"draining":false`)
	if body := call("POST", "/command", "{}", 200, "PC_NODE='n1'", `"complete":true`); strings.Contains(body, "sensitive") || strings.Contains(trail, "PC_NODE") {
		t.Fatalf("a secret in the command, or the command in the audit log: %s %s", body, trail)
	}
	if locked.Load() == 0 {
		t.Fatal("a provider can be saved while the command writes its rules")
	}
	fabric.Store(1)
	call("POST", "/apply", "", 200, `"applied":true`)
	if applies.Load() != 1 {
		t.Fatalf("%d applies", applies.Load())
	}
	call("GET", "", "", 200, `"publicKey":"fixture-public-key"`)
	call("PUT", "", `{"gateway":null}`, 409, "Remove the tunnel")
	fabric.Store(0)
	call("PUT", "", `{"enabled":false,"gateway":null}`, 200, `"enabled":false`, `"gateway":null`)
	if es, err := h.esSvc.Get(ctx, "east"); err != nil || hasKey(es.Config["network"].(pgdoc.M)["peering"].(pgdoc.M), "gateway") {
		t.Fatalf("the gateway is still stored: %v", err)
	}
	// The address check of this package decides about another location. It cannot read all of this cluster.
	location("west", "10.40.0.0/16", pgdoc.M{"gateway": pgdoc.M{"node": "n1", "address": "192.0.2.2", "port": 51820}})
	call("PUT", "", set, 409, "could not be checked")
}

func TestPeeringProviderRaces(t *testing.T) {
	db := templateUpdatesDB(t)
	pool, err := pgxpool.NewWithConfig(t.Context(), db.Pool.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	other := &pgdoc.DB{Pool: pool}
	h := peeringTestHandler(t, db)
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	call := func(ctx context.Context, method, path, body string) int {
		ctx = httpx.WithRC(ctx, &httpx.RequestContext{SigV4KeyID: "operator"})
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
		return w.Code
	}
	seed := func(t *testing.T, network pgdoc.M) {
		if err := db.C(externalServiceCollection).Upsert(t.Context(), "east", pgdoc.M{"type": "CLOUD", "name": "East", "config": pgdoc.M{"provider": "proxmox", "region": "east", "network": network}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("two switches and a provider save", func(t *testing.T) {
		seed(t, nil)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for _, put := range []struct{ path, body string }{{peeringPath, peeringOff}, {peeringPath, peeringOff}, {"/service/east", asJSON(pgdoc.M{"config": pgdoc.M{"network": peeringNetwork()}})}} {
			wg.Go(func() {
				if code := call(ctx, "PUT", put.path, put.body); code != 200 {
					t.Errorf("%s: %d", put.path, code)
				}
			})
		}
		wg.Wait()
		es, err := h.esSvc.Get(ctx, "east")
		if err != nil || es.PVENetworkConfig().CIDRPool != "198.51.100.0/24" || es.Config["network"].(pgdoc.M)["peering"].(pgdoc.M)["enabled"] != false {
			t.Fatalf("lost update: %v", err)
		}
	})
	for _, action := range []string{"off", "drain", "pool", "zone", "zone without provisioning"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			n := peeringNetwork()
			n["peering"] = pgdoc.M{"enabled": true}
			seed(t, n)
			p, b := peeringRequest(t, db)
			doc, err := h.repo.FindDoc(ctx, externalServiceCollection, "east")
			if err != nil {
				t.Fatal(err)
			}
			was := readOf(doc)
			next := ensureConfig(doc)["network"].(pgdoc.M)
			if action == "pool" {
				next["cidrPool"] = "203.0.113.0/24"
			} else {
				next["zones"].(pgdoc.M)["local"].(pgdoc.M)["mtu"] = 1400
			}
			change := func() int {
				switch action {
				case "off":
					return call(ctx, "PUT", peeringPath, peeringOff)
				case "drain":
					return call(ctx, "POST", peeringPath+"/drain", peeringDrain)
				case "zone without provisioning":
					return call(ctx, "PUT", "/service/east/update", asJSON(doc))
				default:
					// Direct caller, without the connection form's outer changedProxmox lock.
					err := h.writeProvider(ctx, "east", doc, was, func(ctx context.Context) error { return h.repo.ReplaceDoc(ctx, externalServiceCollection, "east", doc) })
					w := httptest.NewRecorder()
					httpx.WriteError(w, err)
					return w.Code
				}
			}
			// Pause acceptance after validation until the other replica is actually waiting
			// on the advisory lock. It must not be holding the provider row at that point.
			done := make(chan int, 1)
			repo := peering.NewRepo(other)
			_, err = repo.Activate(ctx, p.ID, p.Requester, b, "actor", func(tx context.Context) error {
				go func() { done <- change() }()
				for {
					var waiting bool
					if err := other.Pool.QueryRow(tx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`).Scan(&waiting); err != nil {
						return err
					}
					if waiting {
						break
					}
					select {
					case code := <-done:
						return fmt.Errorf("save finished during acceptance: %d", code)
					case <-time.After(time.Millisecond):
					}
				}
				var es externalservice.ExternalService
				_, err := other.C(externalServiceCollection).GetForUpdate(tx, "east", &es)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			want, state := 409, peering.Active
			if action == "drain" {
				want, state = 202, peering.Removing
			}
			if code := <-done; code != want {
				t.Fatalf("save: %d, want %d", code, want)
			}
			if got, err := repo.Get(ctx, p.ID); err != nil || got.State != state {
				t.Fatalf("state %s, %v", got.State, err)
			}
			es, err := h.esSvc.Get(ctx, "east")
			if err != nil || es.PVENetworkConfig().Peering.Enabled != (state == peering.Active) || !samePeeringNetwork(es, &externalservice.ExternalService{Config: pgdoc.M{"network": n}}) {
				t.Fatalf("settings disagree with %s: %v", state, err)
			}
			if _, err := other.C("networkPeering").DeleteByID(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// beforeCount runs its function once, right before the first read of the peerings.
type beforeCount struct{ run func() }

func (b *beforeCount) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if run := b.run; run != nil && strings.HasPrefix(q.SQL, "SELECT") && strings.Contains(q.SQL, `"networkPeering"`) {
		b.run = nil
		run()
	}
	return ctx
}

func (*beforeCount) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The location is switched on again and its last peering withdrawn between the two reads of a GET: it was never drained.
func TestPeeringReadIsOneMoment(t *testing.T) {
	ctx, db := t.Context(), templateUpdatesDB(t)
	network := peeringNetwork()
	network["peering"] = pgdoc.M{"enabled": true}
	if err := db.C(externalServiceCollection).Upsert(ctx, "east", pgdoc.M{"type": "CLOUD", "name": "East", "config": pgdoc.M{"provider": "proxmox", "region": "east", "network": network}}); err != nil {
		t.Fatal(err)
	}
	hook := &beforeCount{}
	cfg := db.Pool.Config()
	cfg.ConnConfig.Tracer = hook
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h := peeringTestHandler(t, &pgdoc.DB{Pool: pool})
	h.pveFor = nil // no cluster to ask
	r := chi.NewRouter()
	h.routeExternalServiceMut(r)
	repo := peering.NewRepo(db)
	p, b := peeringRequest(t, db)
	if _, err := repo.Activate(ctx, p.ID, p.Requester, b, "actor", func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	operator := &httpx.RequestContext{SigV4KeyID: "operator"}
	if w := tuDo(r, "POST", peeringPath+"/drain", peeringDrain, operator); w.Code != 202 {
		t.Fatalf("drain: %d %s", w.Code, w.Body)
	}
	hook.run = func() {
		if ok, err := db.C(externalServiceCollection).SetByID(ctx, "east", pgdoc.M{"config.network.peering.enabled": true}, nil); err != nil || !ok {
			t.Errorf("switch on: %v %v", ok, err)
		}
		if err := repo.Withdrawn(ctx, p.ID); err != nil {
			t.Error(err)
		}
	}
	w := tuDo(r, "GET", peeringPath, "", operator)
	if hook.run != nil {
		t.Fatal("the count was not read")
	}
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"livePeerings":1,"drained":false`) {
		t.Fatalf("a state that never was: %d %s", w.Code, w.Body)
	}
	if w := tuDo(r, "GET", peeringPath, "", operator); !strings.Contains(w.Body.String(), `"enabled":true`) || !strings.Contains(w.Body.String(), `"livePeerings":0,"drained":false`) {
		t.Fatalf("the next read: %s", w.Body)
	}
}
