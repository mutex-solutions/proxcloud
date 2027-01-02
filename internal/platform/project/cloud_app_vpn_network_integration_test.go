//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const vpnTestPool = "10.1.0.0/16"

func newVPNNetworkFixture(t *testing.T) (*appRunFixture, *Project, *cloud.CloudResource) {
	t.Helper()
	x, fake := newHookFixture(t, "vpn-networks/vpn-tailscale", runManifest(t, "vpn-tailscale", false, "router"))
	x.set("externalService", "svc", pgdoc.M{"config.network.cidrPool": vpnTestPool})
	var err error
	x.es, err = x.h.esSvc.Get(x.ctx, "svc")
	x.must(err)
	p, err := x.h.svc.repo.FindByID(x.ctx, "p1")
	x.must(err)
	for _, h := range []*Handler{x.h, x.h2} {
		hook := fake.hook(true)
		hook.Check = h.vpnAppCheck
		h.appHooks["vpn-networks/vpn-tailscale"] = hook
	}
	attach, err := x.h.cloud.FindByServiceIDAndExternalID(x.ctx, "svc", "net1")
	x.must(err)
	attach.Data = pve.NetworkData("net1", "office", "zone", pve.SubnetDetail([]pve.SDNSubnet{vpnTestSubnet("10.1.1.0/24")}, pve.SDNZone{Zone: "zone", Type: "evpn"}))
	attach, err = x.h.cloud.Insert(x.ctx, attach)
	x.must(err)
	x.fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn/vnets"] = []pve.SDNVnet{{Vnet: "net1", Zone: "zone", Alias: pve.VnetAlias("p1", "office")}}
		f.reads["/api2/json/cluster/sdn/zones"] = []pve.SDNZone{{Zone: "zone", Type: "evpn"}, {Zone: "other", Type: "evpn"}}
		f.reads["/api2/json/cluster/sdn/vnets/net1/subnets"] = []pve.SDNSubnet{vpnTestSubnet("10.1.1.0/24")}
		var rules []pve.FirewallRule
		for _, dest := range []string{vpnTestPool, "192.0.2.0/24"} {
			for _, kind := range []string{"forward", "in"} {
				rules = append(rules, pve.FirewallRule{Type: kind, Action: "DROP", Source: vpnTestPool, Dest: dest, Enable: 1, Comment: "proxcloud:isolation"})
			}
		}
		f.reads["/api2/json/cluster/firewall/rules"] = rules
	})
	return x, p, attach
}

func vpnTestSubnet(cidr string) pve.SDNSubnet {
	address, _, _ := strings.Cut(cidr, "/")
	stem := address[:strings.LastIndexByte(address, '.')+1]
	return pve.SDNSubnet{CIDR: cidr, Gateway: stem + "1", Subnet: "zone-" + strings.ReplaceAll(cidr, "/", "-")}
}

func (x *appRunFixture) vpnTestNetwork(project, service, bridge, rowZone, liveZone string, subs ...pve.SDNSubnet) *cloud.CloudResource {
	x.t.Helper()
	row, err := x.h.cloud.Insert(x.ctx, &cloud.CloudResource{ProjectID: project, ServiceID: service, ExternalID: bridge, Type: cloud.TypeNetwork,
		Data: pve.NetworkData(bridge, bridge, rowZone, pve.SubnetDetail(slices.Clone(subs), pve.SDNZone{Zone: rowZone, Type: "evpn"}))})
	x.must(err)
	x.fake.set(func(f *buildFake) {
		const vnets = "/api2/json/cluster/sdn/vnets"
		f.reads[vnets] = append(f.reads[vnets].([]pve.SDNVnet), pve.SDNVnet{Vnet: bridge, Zone: liveZone, Alias: pve.VnetAlias(project, bridge)})
		f.reads[vnets+"/"+bridge+"/subnets"] = subs
	})
	return row
}

func TestVPNNetworkScope(t *testing.T) {
	x, p, a := newVPNNetworkFixture(t)
	b := x.vpnTestNetwork("p1", "svc", "net2", "zone", "zone", vpnTestSubnet("10.1.2.0/24"), vpnTestSubnet("10.1.3.0/24"))
	foreign := x.vpnTestNetwork("p2", "svc", "foreign", "zone", "zone", vpnTestSubnet("10.1.4.0/24"))
	otherService := x.vpnTestNetwork("p1", "other", "offsite", "zone", "zone", vpnTestSubnet("10.1.5.0/24"))
	wrongZone := x.vpnTestNetwork("p1", "svc", "wrong", "zone", "other", vpnTestSubnet("10.1.6.0/24"))
	otherZone := x.vpnTestNetwork("p1", "svc", "other", "other", "other", vpnTestSubnet("10.1.7.0/24"))
	outside := x.vpnTestNetwork("p1", "svc", "outside", "zone", "zone", vpnTestSubnet("10.2.0.0/24"))
	bad := x.vpnTestNetwork("p1", "svc", "bad", "zone", "zone", vpnTestSubnet("10.1.8.1/24"))
	overlap := x.vpnTestNetwork("p1", "svc", "overlap", "zone", "zone", vpnTestSubnet("10.1.0.0/22"))
	customer := x.vpnTestNetwork("p1", "svc", "xfw00001", "zone", "zone", pve.SDNSubnet{CIDR: "10.1.9.0/24"})
	delete(customer.Data["network"].(map[string]any), "gatewayMode")
	customer, err := x.h.cloud.Insert(x.ctx, customer)
	x.must(err)
	ps, err := x.h.pveFor(x.es)
	x.must(err)
	subs, err := ps.C.ListSDNSubnets(x.ctx, customer.ExternalID)
	x.must(err)
	if subs[0].Gateway != "10.1.9.1" {
		t.Fatalf("fixture must expose the synthetic gateway: %+v", subs)
	}
	check := func(bridge string, ids ...string) (vpnScope, error) {
		return x.h.vpnCheck(x.ctx, p, x.es, bridge, ids)
	}
	s, err := check(a.ExternalID, b.ID, a.ID)
	x.must(err)
	if len(s.Options) != 2 || !slices.Equal(s.CIDRs, []string{"10.1.1.0/24", "10.1.2.0/24", "10.1.3.0/24"}) || s.Node != "" ||
		!strings.Contains(s.autoApprover, vpnTestPool) || strings.Contains(s.autoApprover, "10.1.2.0/24") {
		t.Fatalf("EVPN scope: %+v", s)
	}
	for _, row := range []*cloud.CloudResource{foreign, otherService, wrongZone, otherZone, outside, bad, overlap, customer} {
		s, err := check(a.ExternalID, row.ID)
		var invalid *vpnNetworkError
		if !errors.As(err, &invalid) || invalid.removedID != "" || invalid.field != "networks" ||
			slices.ContainsFunc(s.Options, func(n vpnNetwork) bool { return n.ID == row.ID }) {
			t.Fatalf("target %s: %+v, %v", row.ExternalID, s, err)
		}
		if row == customer && invalid.message != vpnCustomerGateway {
			t.Fatal(invalid)
		}
	}
	if s, err := check(customer.ExternalID, a.ID); err == nil || err.Error() != vpnCustomerGateway || slices.ContainsFunc(s.Options, func(n vpnNetwork) bool { return n.ID == customer.ID }) {
		t.Fatalf("customer-gateway attachment: %+v, %v", s, err)
	}
	// A stale live row does not prove deletion. A scoped archive does, even
	// if the live VNet ID is later reused by a different project.
	x.fake.set(func(f *buildFake) { f.reads["/api2/json/cluster/sdn/vnets/net2/subnets"] = []pve.SDNSubnet{} })
	_, err = check(a.ExternalID, b.ID)
	var invalid *vpnNetworkError
	if !errors.As(err, &invalid) || invalid.removedID != "" {
		t.Fatalf("stale live row: %v", err)
	}
	x.must(x.h.cloud.DeleteAndArchive(x.ctx, b, time.Now()))
	_, err = check(a.ExternalID, b.ID)
	if !errors.As(err, &invalid) || invalid.removedID != b.ID {
		t.Fatalf("archived target: %v", err)
	}

	x.fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn/zones"] = []pve.SDNZone{{Zone: "zone", Type: "vlan"}}
	})
	out, err := x.h.vpnAppCheck(x.ctx, appHookCheck{Project: p, Service: x.es, Bridge: a.ExternalID, Manifest: &apps.Manifest{Name: "vpn-tailscale"}, Values: pgdoc.M{"networks": []any{a.ID}}})
	x.must(err)
	if len(out.Problems) != 0 || len(out.Items) != 1 || out.Items[0].Message != vpnVLANRouting {
		t.Fatalf("VLAN check: %+v", out)
	}
}

func TestVPNNetworkSimplePlacement(t *testing.T) {
	x, p, a := newVPNNetworkFixture(t)
	b := x.vpnTestNetwork("p1", "svc", "net2", "zone", "zone", vpnTestSubnet("10.1.2.0/24"))
	x.fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn/zones"] = []pve.SDNZone{{Zone: "zone", Type: "simple", DHCP: "dnsmasq"}}
	})
	check := func() vpnScope {
		s, err := x.h.vpnCheck(x.ctx, p, x.es, a.ExternalID, []string{a.ID})
		x.must(err)
		if len(s.Options) != 1 || s.Options[0].ID != a.ID {
			t.Fatalf("Simple options: %+v", s.Options)
		}
		return s
	}
	if s := check(); s.Node != "" || len(s.Stranded) != 0 {
		t.Fatalf("empty network placement: %+v", s)
	}
	if _, err := x.h.vpnCheck(x.ctx, p, x.es, a.ExternalID, []string{b.ID}); err == nil {
		t.Fatal("Simple zone allowed advertising a different network")
	}
	if _, err := x.h.vpnCheckMode(x.ctx, p, x.es, a.ExternalID, []string{a.ID}, true); err == nil || err.Error() != vpnStaticNetwork {
		t.Fatalf("Headscale allowed DHCP: %v", err)
	}
	vms := []pve.ClusterResource{{Type: "qemu", VMID: 501, Name: "member-1", Pool: "pc-p1", Node: "pve1", Status: "running"},
		{Type: "qemu", VMID: 502, Name: "member-2", Pool: "pc-p1", Node: "pve2", Status: "running"}}
	x.fake.set(func(f *buildFake) {
		f.vms[501] = &buildFakeVM{name: "member-1", status: "running", pool: "pc-p1", config: pgdoc.M{"net0": "virtio,bridge=net1"}}
		f.reads["/api2/json/cluster/resources?type=vm"] = vms
		f.reads["/api2/json/cluster/resources?type=node"] = []pve.ClusterResource{{Type: "node", Node: "pve1", Status: "online"}, {Type: "node", Node: "pve2", Status: "online"}}
		f.reads["/api2/json/nodes/pve2/qemu/502/config"] = pgdoc.M{"net0": "virtio,bridge=net1"}
		f.reads["/api2/json/nodes/pve2/qemu/502/status/current"] = pgdoc.M{"status": "running"}
		f.reads["/api2/json/nodes/pve2/qemu/502/firewall/rules"] = []any{}
	})
	if s := check(); s.Node != "pve1" || !slices.Equal(s.Stranded, []string{"pve2"}) {
		t.Fatalf("Simple tie: %+v", s)
	}
	x.fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/resources?type=vm"] = append(vms, pve.ClusterResource{Type: "qemu", VMID: 503, Name: "member-3", Pool: "pc-p1", Node: "pve2", Status: "running"})
		f.reads["/api2/json/nodes/pve2/qemu/503/config"] = pgdoc.M{"net0": "virtio,bridge=net1"}
		f.reads["/api2/json/nodes/pve2/qemu/503/status/current"] = pgdoc.M{"status": "running"}
		f.reads["/api2/json/nodes/pve2/qemu/503/firewall/rules"] = []any{}
	})
	if s := check(); s.Node != "pve2" || !slices.Equal(s.Stranded, []string{"pve1"}) {
		t.Fatalf("Simple majority: %+v", s)
	}
}

func TestVPNNetworkMutationFences(t *testing.T) {
	for _, action := range []string{"DELETE", "REMOVE_SUBNET"} {
		for _, change := range []string{"create-first", "settings-first", "mutation-first", "settings-after"} {
			t.Run(action+"/"+change, func(t *testing.T) {
				x, p, a := newVPNNetworkFixture(t)
				b := x.vpnTestNetwork("p1", "svc", "net2", "zone", "zone", vpnTestSubnet("10.1.2.0/24"), vpnTestSubnet("10.1.3.0/24"))
				create, _, data := vpnOrder(x)
				data["values"].(pgdoc.M)["networks"] = []string{b.ID}
				var existing *testApp
				if strings.HasPrefix(change, "settings-") {
					existing = x.order(pgdoc.M{"setup": runSetupMarker, "networks": []string{a.ID}}, false)
					x.running(existing)
				}
				entered, resume := make(chan struct{}), make(chan struct{})
				var once sync.Once
				unblock := func() { once.Do(func() { close(resume) }) }
				defer unblock()
				var validation atomic.Int32
				hook := x.h.appHooks["vpn-networks/vpn-tailscale"]
				hook.Check = func(ctx context.Context, c appHookCheck) (appHookChecked, error) {
					n := validation.Add(1)
					checked, err := x.h.vpnAppCheck(ctx, c)
					if change == "create-first" && n == 2 || (change == "settings-first" || change == "mutation-first") && n == 1 {
						close(entered)
						<-resume
					}
					return checked, err
				}
				x.h.appHooks["vpn-networks/vpn-tailscale"] = hook
				write := make(chan *httptest.ResponseRecorder, 1)
				writeVPN := func() {
					if existing == nil {
						write <- x.call("alice", "POST", "p1/cloud", create)
					} else {
						write <- x.action(x.h, "p1", existing, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"networks": []string{b.ID}}}, &httpx.RequestContext{Sub: "alice"})
					}
				}
				waitEntered := func() {
					t.Helper()
					select {
					case w := <-write:
						t.Fatalf("order did not reach validation barrier: %d %s", w.Code, w.Body)
					case <-entered:
					case <-time.After(12 * time.Second):
						t.Fatal("did not reach SDN barrier")
					}
				}
				if change != "settings-after" {
					go writeVPN()
					waitEntered()
				}
				mutate := func() *httptest.ResponseRecorder {
					w := httptest.NewRecorder()
					if action == "DELETE" {
						x.h2.pveDeleteNetwork(x.ctx, w, x.es, p, b)
					} else {
						r := httptest.NewRequest("POST", "/", nil).WithContext(x.ctx)
						x.h2.pveSubnetAction(x.ctx, w, r, &user.User{Sub: "alice"}, p, x.es, b, action, pgdoc.M{"cidr": "10.1.3.0/24"})
					}
					return w
				}
				if change == "mutation-first" || change == "settings-after" {
					// Minimal SDN write replies; reads use the same fake inventory as validation.
					x.fake.set(func(f *buildFake) {
						f.reads["/api2/json/cluster/sdn"] = f.task("sdn", 0, false)
						var staged sync.Once
						f.gate = func(r *http.Request) bool {
							if r.Method != "DELETE" {
								return true
							}
							if change == "settings-after" && strings.HasPrefix(r.URL.Path, "/api2/json/cluster/sdn/vnets/net2") {
								staged.Do(func() { close(entered); <-resume })
							}
							x.fake.set(func(f *buildFake) {
								const root = "/api2/json/cluster/sdn/vnets"
								switch r.URL.Path {
								case root + "/net2":
									f.reads[root] = f.reads[root].([]pve.SDNVnet)[:1]
								case root + "/net2/subnets/zone-10.1.3.0-24":
									f.reads[root+"/net2/subnets"] = []pve.SDNSubnet{vpnTestSubnet("10.1.2.0/24")}
								}
							})
							return true
						}
					})
					if change == "settings-after" {
						mutation := make(chan *httptest.ResponseRecorder, 1)
						go func() { mutation <- mutate() }()
						waitEntered()
						go writeVPN()
						select {
						case w := <-write:
							t.Fatalf("settings did not wait for SDN: %d %s", w.Code, w.Body)
						case <-time.After(100 * time.Millisecond):
						}
						unblock()
						if w := <-mutation; w.Code >= 300 {
							t.Fatalf("first network mutation: %d %s", w.Code, w.Body)
						}
						w := <-write
						if action == "DELETE" && w.Code != 409 || action == "REMOVE_SUBNET" && w.Code != 202 {
							t.Fatalf("settings against current scope: %d %s", w.Code, w.Body)
						}
						if action == "REMOVE_SUBNET" { // the still-present parent now has only one live range
							scope, err := x.h.vpnCheck(x.ctx, p, x.es, a.ExternalID, []string{b.ID})
							x.must(err)
							if !slices.Equal(scope.CIDRs, []string{"10.1.2.0/24"}) {
								t.Fatalf("settings could still select a removed subnet: %+v", scope)
							}
						}
						return
					}
					if w := mutate(); w.Code >= 300 {
						t.Fatalf("first network mutation: %d %s", w.Code, w.Body)
					}
					unblock()
					if w := <-write; w.Code != http.StatusConflict {
						t.Fatalf("stale create: %d %s", w.Code, w.Body)
					}
					x.wantCount("no stale app", "app_instance", pgdoc.M{}, 0)
					x.wantCount("released quota", "pveQuotaReservation", pgdoc.M{}, 0)
					return
				}
				mutation := make(chan *httptest.ResponseRecorder, 1)
				go func() { mutation <- mutate() }()
				select {
				case w := <-mutation:
					t.Fatalf("mutation did not wait for VPN write: %d %s", w.Code, w.Body)
				case <-time.After(100 * time.Millisecond):
				}
				unblock()
				if w := <-write; w.Code != http.StatusAccepted {
					t.Fatalf("VPN write: %d %s", w.Code, w.Body)
				}
				if w := <-mutation; w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "selected by a VPN") {
					t.Fatalf("network mutation: %d %s", w.Code, w.Body)
				}
			})
		}
	}
}

func TestVPNNetworkAppliedReference(t *testing.T) {
	x, p, a := newVPNNetworkFixture(t)
	b := x.vpnTestNetwork("p1", "svc", "net2", "zone", "zone", vpnTestSubnet("10.1.2.0/24"), vpnTestSubnet("10.1.3.0/24"))
	app := x.order(pgdoc.M{"setup": runSetupMarker, "networks": []string{b.ID}}, false)
	x.running(app)
	row, applied, _, err := x.h.appRead(x.ctx, p.ID, app.row.ID)
	x.must(err)
	applied.VPN.AppliedNetworkIDs = []string{b.ID} // simulate the last successful route checkpoint
	x.must(x.h.appSave(x.ctx, row, applied))
	x.px.script("apply-exit", "1")
	x.change(app, "SET_VALUES", pgdoc.M{"values": pgdoc.M{"networks": []string{a.ID}}}, 202)
	failed := x.failed(app)
	if ids, _ := vpnNetworkIDs(failed.Values["networks"]); !slices.Equal(ids, []string{a.ID}) {
		t.Fatal("failed run must leave the new desired selection committed")
	}
	w := httptest.NewRecorder()
	if x.h2.pveDeleteNetwork(x.ctx, w, x.es, p, b) || w.Code != 409 || !strings.Contains(w.Body.String(), "selected by a VPN") {
		t.Fatalf("applied reference did not fence DELETE: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/", nil).WithContext(x.ctx)
	u := &user.User{Sub: "alice"}
	x.h2.pveSubnetAction(x.ctx, w, r, u, p, x.es, b, "REMOVE_SUBNET", pgdoc.M{"cidr": "10.1.3.0/24"})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "selected by a VPN") {
		t.Fatalf("applied reference did not fence REMOVE_SUBNET: %d %s", w.Code, w.Body)
	}

	// ADD_SUBNET still refreshes the row even when a VPN references the parent.
	x.fake.set(func(f *buildFake) {
		f.reads["/api2/json/cluster/sdn"] = f.task("sdn", 0, false)
		f.gate = func(r *http.Request) bool {
			const path = "/api2/json/cluster/sdn/vnets/net2/subnets"
			if r.Method == "POST" && r.URL.Path == path {
				x.fake.set(func(f *buildFake) {
					f.reads[path] = append(f.reads[path].([]pve.SDNSubnet), vpnTestSubnet("10.1.4.0/24"))
				})
			}
			return true
		}
	})
	w = httptest.NewRecorder()
	x.h2.pveSubnetAction(x.ctx, w, r, u, p, x.es, b, "ADD_SUBNET", pgdoc.M{"cidr": "10.1.4.0/24"})
	fresh, err := x.h.cloud.FindByID(x.ctx, b.ID)
	x.must(err)
	if w.Code != 200 || !slices.Contains(networkCIDRs(fresh), "10.1.4.0/24") {
		t.Fatalf("ADD_SUBNET did not refresh its parent: %d %s", w.Code, w.Body)
	}

	// A row that cannot be read from storage is not permission to stage a delete.
	c := x.vpnTestNetwork("p1", "svc", "net3", "zone", "zone", vpnTestSubnet("10.1.5.0/24"))
	x.set("cloudResource", app.row.ID, pgdoc.M{"data": []any{"malformed"}})
	w = httptest.NewRecorder()
	if x.h2.pveDeleteNetwork(x.ctx, w, x.es, p, c) || w.Code != 503 || !strings.Contains(w.Body.String(), "VPN networks could not be checked") {
		t.Fatalf("unreadable VPN references did not fence DELETE: %d %s", w.Code, w.Body)
	}
}

func TestVPNNetworkSubnetLimit(t *testing.T) {
	x, p, a := newVPNNetworkFixture(t)
	ps, err := x.h2.pveFor(x.es)
	x.must(err)
	var cidrs []string
	for i := range vpnMaxRanges {
		cidrs = append(cidrs, fmt.Sprintf("10.1.%d.0/24", i+1))
	}
	x.vpnSubnets(a, cidrs...)
	b := x.vpnTestNetwork("p1", "svc", "net2", "zone", "zone", vpnTestSubnet("10.1.100.0/24"))
	app := x.order(pgdoc.M{"setup": runSetupMarker, "networks": []string{a.ID}}, false)
	x.running(app)
	staged := func() (n int) {
		x.px.mu.Lock()
		defer x.px.mu.Unlock()
		for _, r := range x.px.requests {
			if strings.HasPrefix(r, "POST ") && strings.Contains(r, "/sdn/") {
				n++
			}
		}
		return n
	}
	add := func(name string, network *cloud.CloudResource, says string) {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/", nil).WithContext(x.ctx)
		x.h2.pveSubnetAction(x.ctx, w, r, &user.User{Sub: "alice"}, p, x.es, network, "ADD_SUBNET", pgdoc.M{"cidr": "10.1.200.0/24"})
		if w.Code != 409 || !strings.Contains(w.Body.String(), says) || staged() != 0 {
			t.Fatalf("%s: %d %s, %d staged changes", name, w.Code, w.Body, staged())
		}
	}
	add("the network it is attached to", a, "attached to this network")
	// Proxmox answers the read of the guard without a list, and each later one as usual.
	const path = "/api2/json/cluster/sdn/vnets/net1/subnets"
	var subs any
	x.fake.set(func(f *buildFake) { subs, f.reads[path] = f.reads[path], json.RawMessage("null") })
	reads := 0
	x.px.mu.Lock()
	x.px.fail = func(r *http.Request) bool {
		if r.Method == "GET" && r.URL.Path == path {
			if reads++; reads == 2 {
				x.fake.set(func(f *buildFake) { f.reads[path] = subs })
			}
		}
		return false
	}
	x.px.mu.Unlock()
	w := httptest.NewRecorder()
	x.h2.pveSubnetAction(x.ctx, w, httptest.NewRequest("POST", "/", nil).WithContext(x.ctx), &user.User{Sub: "alice"}, p, x.es, a, "ADD_SUBNET", pgdoc.M{"cidr": "10.1.200.0/24"})
	if w.Code < 400 || staged() != 0 || reads != 1 {
		t.Fatalf("no list of subnets: %d %s, %d staged changes, %d reads", w.Code, w.Body, staged(), reads)
	}
	x.px.mu.Lock()
	x.px.fail = nil
	x.px.mu.Unlock()
	x.fake.set(func(f *buildFake) { f.reads[path] = subs })
	x.change(app, "RETRY", nil, 202)
	x.running(app)
	choose := func(ids ...string) {
		x.set("cloudResource", app.row.ID, pgdoc.M{"data.app.values.networks": ids})
	}
	choose(b.ID)
	add("attached only", a, "attached to this network")
	x.must(x.h.vpnGuardSubnet(x.ctx, ps, p, b))
	x.vpnSubnets(a, cidrs[1:]...)
	x.must(x.h.vpnGuardSubnet(x.ctx, ps, p, b))
	choose(a.ID, b.ID)
	add("64 in all", b, "forward at most 64")
	add("64 in all", a, "forward at most 64")
	// The last change reached Proxmox, and the row could not be refreshed after it.
	stale := func(live ...string) {
		var subs []pve.SDNSubnet
		for _, c := range live {
			subs = append(subs, vpnTestSubnet(c))
		}
		x.fake.set(func(f *buildFake) { f.reads["/api2/json/cluster/sdn/vnets/net1/subnets"] = subs })
	}
	x.vpnSubnets(a, cidrs[1:]...)
	stale(cidrs...)
	choose(a.ID)
	add("64 at Proxmox and 63 on the row", a, "attached to this network")
	x.vpnSubnets(a, cidrs[2:]...)
	stale(cidrs[1:]...)
	choose(a.ID, b.ID)
	add("64 in all at Proxmox and 63 on the rows", b, "forward at most 64")
	other := x.vpnTestNetwork("p1", "svc", "net3", "zone", "zone", vpnTestSubnet("10.1.101.0/24"))
	x.must(x.h.vpnGuardSubnet(x.ctx, ps, p, other))
}

func TestVPNNetworkRetryWithoutConsumedKey(t *testing.T) {
	files := runFiles("vpn-tailscale", false, "router")
	manifest := files["vpn-tailscale/app.yaml"]
	manifest.Data = []byte(strings.ReplaceAll(string(manifest.Data), "key: setup", "key: key"))
	catalog, err := apps.Load(files)
	if err != nil {
		t.Fatal(err)
	}
	x, _ := newHookFixture(t, "vpn-networks/vpn-tailscale", catalog)
	x.px.script("apply-exit", "1")
	app := x.order(pgdoc.M{"key": runSetupMarker, "networks": []string{x.netRow()}}, false)
	x.failed(app)
	var detail struct{ Data struct{ OnceNeeded []string } }
	x.must(json.Unmarshal([]byte(x.detail(app)), &detail))
	if len(detail.Data.OnceNeeded) != 0 || !slices.Contains(x.instance(app).OnceGone, "key") {
		t.Fatal("consumed Tailscale key should not be required for retry")
	}
	x.px.script("apply-exit", "0")
	x.change(app, "RETRY", nil, 202)
	x.running(app)
}
