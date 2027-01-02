package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

func runnerSiteRoutes() fakeRoutes {
	return fakeRoutes{
		"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Query().Get("path")
			if path == "/access" || path == "/nodes" {
				fmt.Fprintf(w, `{"data":{%q:{"Sys.Audit":1}}}`, path)
			} else {
				fmt.Fprintf(w, `{"data":{%q:{"SDN.Audit":1}}}`, path)
			}
		},
		"GET /api2/json/cluster/sdn/controllers":               say(`{"data":[]}`),
		"GET /api2/json/cluster/sdn/prefix-lists":              say(`{"data":[]}`),
		"GET /api2/json/cluster/sdn/route-maps/entries":        say(`{"data":[]}`),
		"GET /api2/json/cluster/sdn/fabrics/all":               say(`{"data":{"fabrics":[],"nodes":[]}}`),
		"GET /api2/json/access/acl":                            say(`{"data":[]}`),
		"GET /api2/json/cluster/sdn/zones":                     say(`{"data":[{"zone":"pcrunzon","type":"simple","nodes":"pve1"}]}`),
		"GET /api2/json/cluster/sdn/vnets":                     say(`{"data":[{"vnet":"pcrunnet","zone":"pcrunzon"}]}`),
		"GET /api2/json/cluster/sdn/vnets/pcrunnet/subnets":    say(`{"data":[{"subnet":"pcrunzon-10.35.2.0-24","cidr":"10.35.2.0/24","gateway":"10.35.2.1","snat":1}]}`),
		"GET /api2/json/cluster/status":                        say(`{"data":[{"name":"pve1","type":"node","ip":"203.0.113.8","online":1}]}`),
		"GET /api2/json/nodes/pve1/network":                    say(`{"data":[{"iface":"vmbr0","address":"203.0.113.8"}]}`),
		"GET /api2/json/nodes/pve1/sdn/zones/pcrunzon/content": say(`{"data":[{"vnet":"pcrunnet","status":"available"}]}`),
		"GET /api2/json/cluster/firewall/options":              say(`{"data":{"enable":1}}`),
		"GET /api2/json/nodes":                                 say(`{"data":[{"node":"pve1","status":"online"}]}`),
		"GET /api2/json/nodes/pve1/firewall/options":           say(`{"data":{"nftables":1}}`),
		"GET /api2/json/cluster/firewall/groups":               say(`{"data":[]}`),
		"GET /api2/json/cluster/firewall/ipset":                say(`{"data":[]}`),
		"GET /api2/json/cluster/resources":                     say(`{"data":[]}`),
		"GET /api2/json/cluster/firewall/rules":                say(`{"data":[]}`),
	}
}

func TestRunnerSiteTopologyEvidence(t *testing.T) {
	const cidr, gateway, deny = "10.35.2.0/24", "10.35.2.1", "203.0.113.8/32"
	good := runnerSiteRoutes()
	want := map[string]string{"unapplied vnet": "not set up on node pve1", "unreviewed node address": "8.8.4.4/32", "nftables disabled": "nftables", "shared runner zone": "zone pcrunzon", "bridge collides": "named pcrunnet"}
	for _, tc := range []struct{ name, path, body string }{
		{name: "applied without edit digest"},
		{"dedicated VRF", "GET /api2/json/cluster/sdn/zones", `{"data":[{"zone":"pcrunzon","type":"simple","nodes":"pve1","dedicated-vrf":1}]}`},
		{"unapplied vnet", "GET /api2/json/cluster/sdn/vnets", `{"data":[{"vnet":"pcrunnet","zone":"pcrunzon","state":"new"}]}`},
		{"missing ACL visibility", "GET /api2/json/access/permissions", `{"data":null}`},
		{"DHCP enabled", "GET /api2/json/cluster/sdn/zones", `{"data":[{"zone":"pcrunzon","type":"simple","nodes":"pve1","dhcp":"dnsmasq"}]}`},
		{"shared runner zone", "GET /api2/json/cluster/sdn/vnets", `{"data":[{"vnet":"pcrunnet","zone":"pcrunzon"},{"vnet":"tenant","zone":"pcrunzon","digest":"tenant"}]}`},
		{"unapplied subnet", "GET /api2/json/cluster/sdn/vnets/pcrunnet/subnets", `{"data":[{"subnet":"pcrunzon-10.35.2.0-24","cidr":"10.35.2.0/24","gateway":"10.35.2.1","snat":1,"pending":{}}]}`},
		{"bridge collides", "GET /api2/json/nodes/pve1/network", `{"data":[{"iface":"pcrunnet","address":"203.0.113.8"}]}`},
		{"unreviewed node address", "GET /api2/json/nodes/pve1/network", `{"data":[{"iface":"vmbr0","address":"8.8.4.4"}]}`},
		{"nftables disabled", "GET /api2/json/nodes/pve1/firewall/options", `{"data":{"nftables":0}}`},
		{"unknown cluster rules", "GET /api2/json/cluster/firewall/rules", `{"data":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := fakeRoutes{}
			for k, v := range good {
				routes[k] = v
			}
			if tc.path != "" {
				routes[tc.path] = say(tc.body)
			}
			routes["GET /api2/json/cluster/sdn/vnets/tenant/subnets"] = say(`{"data":[{"cidr":"10.99.0.0/24"}]}`)
			_, client := fakePVE(t, routes)
			proof, err := client.RunnerTopologyEvidence(t.Context(), "pve1", cidr, gateway, deny)
			if tc.path == "" && (err != nil || len(proof) != 64) || tc.path != "" && (err == nil || proof != "") {
				t.Fatalf("got %q, %v", proof, err)
			}
			if named := want[tc.name]; named != "" && !strings.Contains(err.Error(), named) {
				t.Fatalf("%v does not name %q", err, named)
			}
		})
	}
}

func TestRunnerSiteManagerVersionIsPerNodeAndUnique(t *testing.T) {
	for _, body := range []string{`{"data":null}`, `{"data":[{"Package":"pve-manager","Version":"9.2.99"},{"Package":"pve-manager","Version":"9.2.99"}]}`, `{"data":[{"Package":"pve-manager","Version":"9.2.99"}]}`,
		`{"data":[{"Package":"pve-manager","OldVersion":"9.2.99","Version":"9.3.1"}]}`} { // an update waits
		_, c := fakePVE(t, fakeRoutes{"GET /api2/json/nodes/runner1/apt/versions": say(body)})
		version, err := c.RunnerManagerVersion(t.Context(), "runner1")
		if strings.Count(body, "pve-manager") == 1 && (err != nil || version != "9.2.99") || strings.Count(body, "pve-manager") != 1 && err == nil {
			t.Fatalf("got %q, %v for %s", version, err, body)
		}
	}
}

func TestRunnerSiteRequiresQuorumOrStandaloneProof(t *testing.T) {
	for _, tc := range []struct {
		data string
		pass bool
	}{
		{`[{"type":"node","name":"pve1","online":1}]`, true},
		{`[{"type":"cluster","name":"site","quorate":1,"nodes":2},{"type":"node","name":"pve1","online":1},{"type":"node","name":"pve2","online":1}]`, true},
		{`[{"type":"cluster","name":"site","quorate":0,"nodes":1},{"type":"node","name":"pve1","online":1}]`, false},
		{`[{"type":"cluster","name":"site","quorate":1,"nodes":2},{"type":"node","name":"pve1","online":1}]`, false},
	} {
		_, c := fakePVE(t, fakeRoutes{"GET /api2/json/cluster/status": say(`{"data":` + tc.data + `}`)})
		if err := c.RunnerClusterReady(t.Context(), "pve1"); (err == nil) != tc.pass {
			t.Fatalf("qualification for %s: %v", tc.data, err)
		}
	}
}

func TestRunnerSiteEvidenceSurvivesUnrelatedChanges(t *testing.T) {
	evidence := func(routes fakeRoutes) (string, error) {
		_, c := fakePVE(t, routes)
		return c.RunnerTopologyEvidence(t.Context(), "pve1", "10.35.2.0/24", "10.35.2.1", "203.0.113.8/32")
	}
	original, err := evidence(runnerSiteRoutes())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		cidr string
		pass bool
	}{
		{"10.66.0.0/24", true}, {"10.35.2.128/25", false}, {"8.8.4.0/24", false},
	} {
		routes := runnerSiteRoutes()
		routes["GET /api2/json/access/acl"] = say(`{"data":[{"path":"/pool/tenant","roleid":"PVEAuditor"}]}`)
		routes["GET /api2/json/cluster/firewall/rules"] = say(`{"data":[{"pos":1,"action":"DROP","type":"in"}]}`)
		routes["GET /api2/json/nodes/pve1/network"] = say(`{"data":[{"iface":"vmbr0","address":"10.2.1.1"}]}`)
		routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[{"vnet":"pcrunnet","zone":"pcrunzon","digest":"new-file"},{"vnet":"tenant","zone":"other"}]}`)
		routes["GET /api2/json/cluster/sdn/vnets/tenant/subnets"] = say(`{"data":[{"cidr":"` + tc.cidr + `"}]}`)
		got, err := evidence(routes)
		if tc.pass && (err != nil || got != original) || !tc.pass && (err == nil || got != "") {
			t.Fatalf("tenant %s: %q, %v", tc.cidr, got, err)
		}
	}
	routes := runnerSiteRoutes()
	routes["GET /api2/json/cluster/sdn/zones"] = say(`{"data":[{"zone":"pcrunzon","type":"simple","nodes":"pve1","mtu":1400}]}`)
	if got, err := evidence(routes); err != nil || got == original {
		t.Fatalf("runner zone drift did not change digest: %q, %v", got, err)
	}
}

func TestPrepareRunnerSite(t *testing.T) {
	const cidr, gateway = "10.35.2.0/24", "10.35.2.1"
	defer func(d time.Duration) { runnerReloadWait = d }(runnerReloadWait)
	runnerReloadWait = 0
	for _, stop := range []string{"", "zone", "vnet", "subnet", "apply", "bad readback", "node reload"} {
		t.Run("interrupt-"+stop, func(t *testing.T) {
			routes := runnerSiteRoutes()
			var pool *PoolInfo
			zones, vnets, subnets := []SDNZone{}, []SDNVnet{}, []SDNSubnet{}
			writes, locks := 0, 0
			locked := false
			routes["POST /api2/json/cluster/sdn/lock"] = func(w http.ResponseWriter, r *http.Request) {
				if locked || r.FormValue("allow-pending") != pbool(len(zones) > 0 && zones[0].State == "new") {
					t.Error("unexpected lock or allow-pending")
				}
				locks++
				locked = true
				fmt.Fprint(w, `{"data":"test-lock"}`)
			}
			routes["DELETE /api2/json/cluster/sdn/lock"] = func(w http.ResponseWriter, r *http.Request) {
				if !locked || r.FormValue("lock-token") != "test-lock" || r.Form.Has("force") {
					t.Error("unexpected unlock")
				}
				locked = false
				fmt.Fprint(w, `{"data":null}`)
			}
			for path, rows := range map[string]any{"zones": &zones, "vnets": &vnets, "vnets/pcrunnet/subnets": &subnets} {
				routes["GET /api2/json/cluster/sdn/"+path] = func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("pending") != "1" {
						t.Error("missing pending inventory")
					}
					json.NewEncoder(w).Encode(map[string]any{"data": rows})
				}
			}
			routes["GET /api2/json/pools/proxcloud-runners"] = func(w http.ResponseWriter, _ *http.Request) {
				if pool == nil {
					w.WriteHeader(404)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"data": pool})
			}
			interrupted := false
			for path, step := range map[string]string{"POST /api2/json/pools": "pool", "POST /api2/json/cluster/sdn/zones": "zone", "POST /api2/json/cluster/sdn/vnets": "vnet", "POST /api2/json/cluster/sdn/vnets/pcrunnet/subnets": "subnet", "PUT /api2/json/cluster/sdn": "apply"} {
				routes[path] = func(w http.ResponseWriter, r *http.Request) {
					if !locked || step != "pool" && r.FormValue("lock-token") != "test-lock" {
						t.Errorf("%s outside the SDN lock", step)
					}
					if step == stop && !interrupted {
						interrupted = true
						w.WriteHeader(500)
						return
					}
					writes++
					f := r.FormValue
					switch step {
					case "pool":
						pool = &PoolInfo{PoolID: f("poolid"), Comment: f("comment")}
					case "zone":
						zones = append(zones, SDNZone{Zone: f("zone"), Type: f("type"), Nodes: f("nodes"), IPAM: f("ipam"), DHCP: f("dhcp"), State: "new"})
					case "vnet":
						if r.Form.Has("tag") {
							t.Error("untagged runner vnet must omit tag")
							w.WriteHeader(400)
							return
						}
						vnets = append(vnets, SDNVnet{Vnet: f("vnet"), Zone: f("zone"), Alias: f("alias"), State: "new"})
					case "subnet":
						if f("snat") != "1" || f("dhcp-range") != "" || f("type") != "subnet" {
							t.Errorf("bad subnet: %v", r.Form)
						}
						subnets = append(subnets, SDNSubnet{Subnet: "pcrunzon-10.35.2.0-24", CIDR: f("subnet"), Gateway: f("gateway"), SNAT: 1, State: "new"})
					case "apply":
						if len(zones) != 1 || len(vnets) != 1 || len(subnets) != 1 {
							t.Error("wrong staged shape")
							w.WriteHeader(500)
							return
						}
						if f("release-lock") != "1" {
							t.Error("commit did not request lock release")
						}
						locked = false
						zones[0].State, vnets[0].State, subnets[0].State = "", "", ""
						if stop == "bad readback" {
							subnets[0].SNAT = 0
						}
						fmt.Fprint(w, `{"data":"UPID:pve1:apply"}`)
						return
					}
					fmt.Fprint(w, `{"data":null}`)
				}
			}
			routes["GET /api2/json/nodes/pve1/tasks/UPID:pve1:apply/status"] = say(`{"data":{"status":"stopped","exitstatus":"OK"}}`)
			reloaded := stop != "node reload"
			routes["GET /api2/json/nodes/pve1/sdn/zones/pcrunzon/content"] = func(w http.ResponseWriter, _ *http.Request) {
				if reloaded {
					fmt.Fprint(w, `{"data":[{"vnet":"pcrunnet","status":"available"}]}`)
					return
				}
				fmt.Fprint(w, `{"data":[{"vnet":"pcrunnet","status":"pending","statusmsg":"local sdn network configuration is too old, please reload"}]}`)
			}
			_, c := fakePVE(t, routes)
			s := Service{C: c}
			prepare := func() error { return s.PrepareRunnerSite(t.Context(), []string{"pve1"}, cidr, gateway) }
			wantLocks := 1
			if stop != "" {
				if err := prepare(); err == nil || locked {
					t.Fatal("interruption not reported or lock not released")
				}
				if stop == "bad readback" {
					return
				}
				wantLocks++
			}
			if stop == "node reload" { // the objects are applied: a retry checks the node, and applies nothing
				err := prepare()
				var conflict *ConflictError
				if !errors.As(err, &conflict) || !strings.Contains(err.Error(), "on node pve1") || writes != 5 {
					t.Fatalf("retry on a node without the bridge: %v; writes %d", err, writes)
				}
				reloaded = true
				wantLocks = 1
			}
			for range 2 {
				if err := prepare(); err != nil || writes != 5 || locked || locks != wantLocks {
					t.Fatalf("prepare: %v; writes %d, locks %d, held %t", err, writes, locks, locked)
				}
			}
			if _, err := c.RunnerTopologyEvidence(t.Context(), "pve1", cidr, gateway, "203.0.113.8/32"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPrepareRunnerSiteRefusesUnrelatedChanges(t *testing.T) {
	for _, tc := range []struct{ name, path, data string }{
		{"EVPN controller", "controllers", `[{"controller":"evpn1","type":"evpn","state":"changed","pending":{"asn":64512}}]`},
		{"new zone", "zones", `[{"zone":"pcrunzon","type":"simple","nodes":"pve1"},{"zone":"other","state":"new"}]`},
		{"prefix list", "prefix-lists", `[{"id":"other","state":"deleted"}]`},
		{"route map entry", "route-maps/entries", `[{"pending":{"order":1}}]`},
		{"fabric", "fabrics/all", `{"fabrics":[{"state":"changed"}],"nodes":[]}`},
		{"fabric node", "fabrics/all", `{"fabrics":[],"nodes":[{"state":"new"}]}`},
		{"incomplete fabric inventory", "fabrics/all", `{"fabrics":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := runnerSiteRoutes()
			routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
			routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[{"vnet":"pcrunnet","state":"new","pending":{"zone":"pcrunzon","alias":"proxcloud: managed runner VMs"}}]}`)
			routes["GET /api2/json/cluster/sdn/vnets/pcrunnet/subnets"] = say(`{"data":[{"subnet":"pcrunzon-10.35.2.0-24","cidr":"10.35.2.0/24","state":"new","pending":{"gateway":"10.35.2.1","snat":1}}]}`)
			locked, checked := false, false
			routes["POST /api2/json/cluster/sdn/lock"] = func(w http.ResponseWriter, r *http.Request) {
				if r.FormValue("allow-pending") != "1" {
					t.Error("missing resume flag")
				}
				locked = true
				fmt.Fprint(w, `{"data":"test-lock"}`)
			}
			routes["DELETE /api2/json/cluster/sdn/lock"] = func(w http.ResponseWriter, r *http.Request) {
				locked = false
				fmt.Fprint(w, `{"data":null}`)
			}
			path := "GET /api2/json/cluster/sdn/" + tc.path
			before := routes[path]
			routes[path] = func(w http.ResponseWriter, r *http.Request) {
				if !locked {
					before(w, r)
					return
				}
				checked = r.URL.Query().Get("pending") == "1"
				fmt.Fprintf(w, `{"data":%s}`, tc.data)
			}
			routes["PUT /api2/json/cluster/sdn"] = func(http.ResponseWriter, *http.Request) { t.Error("applied unrelated changes") }
			_, c := fakePVE(t, routes)
			err := (&Service{C: c}).PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1")
			if err == nil || locked || !checked {
				t.Fatalf("prepare: %v, locked=%t, checked=%t", err, locked, checked)
			}
		})
	}
}

func TestPrepareRunnerSiteRequiresSDNLockAndVisibility(t *testing.T) {
	for _, hidden := range []string{"", "/sdn/controllers/evpn1", "/nodes/pve1"} {
		routes := runnerSiteRoutes()
		routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
		routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[]}`)
		routes["GET /api2/json/access/acl"] = say(`{"data":[{"path":"` + hidden + `"}]}`)
		permissions := routes["GET /api2/json/access/permissions"]
		routes["GET /api2/json/access/permissions"] = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("path") == hidden {
				fmt.Fprint(w, `{"data":{}}`)
				return
			}
			permissions(w, r)
		}
		routes["POST /api2/json/cluster/sdn/lock"] = func(w http.ResponseWriter, r *http.Request) {
			if hidden == "" {
				w.WriteHeader(500)
				return
			}
			fmt.Fprint(w, `{"data":"test-lock"}`)
		}
		released := false
		routes["DELETE /api2/json/cluster/sdn/lock"] = func(http.ResponseWriter, *http.Request) { released = true }
		routes["POST /api2/json/cluster/sdn/vnets"] = func(http.ResponseWriter, *http.Request) { t.Error("staged without complete visibility and lock") }
		_, c := fakePVE(t, routes)
		err := (&Service{C: c}).PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1")
		if err == nil || released != (hidden != "") {
			t.Fatalf("hidden %q: err %v, released %t", hidden, err, released)
		}
	}
}

func TestPrepareRunnerSiteChecksEveryNodeNetwork(t *testing.T) {
	for cidr, refused := range map[string]bool{"10.35.77.9/16": true, "10.36.77.9/16": false} {
		routes := runnerSiteRoutes()
		routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
		routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[{"zone":"pcrunzon","vnet":"pcrunnet","alias":"proxcloud: managed runner VMs"}]}`)
		// The storage VLAN is on another member, and its address is outside the runner subnet.
		routes["GET /api2/json/cluster/status"] = say(`{"data":[{"type":"cluster","name":"c","quorate":1,"nodes":2},{"name":"pve1","type":"node","ip":"203.0.113.8","online":1},{"name":"pve2","type":"node","ip":"203.0.113.9","online":1}]}`)
		routes["GET /api2/json/nodes/pve2/network"] = say(`{"data":[{"iface":"bond0.40","type":"vlan","address":"` + strings.TrimSuffix(cidr, "/16") + `","cidr":"` + cidr + `"}]}`)
		_, c := fakePVE(t, routes) // a write has no route here
		err := (&Service{C: c}).PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1")
		if refused != (err != nil && strings.Contains(err.Error(), "overlaps the node network "+cidr)) || !refused && err != nil {
			t.Fatalf("storage VLAN %s: %v", cidr, err)
		}
	}
}

func TestPrepareRunnerSiteNamesMissingSDNDirectory(t *testing.T) {
	routes := runnerSiteRoutes()
	routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
	routes["GET /api2/json/cluster/sdn/zones"] = say(`{"data":[]}`)
	routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[]}`)
	routes["POST /api2/json/cluster/sdn/lock"] = func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack() // Proxmox puts the error on the status line
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(conn, "HTTP/1.1 500 unable to open file '/etc/pve/sdn/.lock.tmp.1' - No such file or directory\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}
	routes["POST /api2/json/cluster/sdn/zones"] = func(http.ResponseWriter, *http.Request) { t.Error("staged without the lock") }
	_, c := fakePVE(t, routes)
	err := (&Service{C: c}).PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1")
	var conflict *ConflictError
	if !errors.As(err, &conflict) || !strings.Contains(err.Error(), "mkdir /etc/pve/sdn") {
		t.Fatalf("missing SDN directory: %v", err)
	}
}

// A process that died during a preparation left Proxmox's SDN lock. Each SDN write that Proxmox refuses for it says so, with
// the command that ends it, is logged as paused network changes, and nothing is unlocked by force.
func TestLeftSDNLockIsNamed(t *testing.T) {
	var logged strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	locked := func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack() // Proxmox puts the error on the status line
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		fmt.Fprint(conn, "HTTP/1.1 500 create sdn object failed: invalid lock token provided!\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}
	routes := runnerSiteRoutes()
	routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
	routes["GET /api2/json/cluster/sdn/zones"] = say(`{"data":[]}`)
	routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[]}`)
	routes["DELETE /api2/json/cluster/sdn/lock"] = func(http.ResponseWriter, *http.Request) { t.Error("somebody's lock was taken away") }
	for _, path := range []string{"POST /api2/json/cluster/sdn/lock", "POST /api2/json/cluster/sdn/zones", "POST /api2/json/cluster/sdn/vnets",
		"DELETE /api2/json/cluster/sdn/vnets/v1", "PUT /api2/json/cluster/sdn"} {
		routes[path] = locked
	}
	_, c := fakePVE(t, routes)
	c.serviceID = "svc-7"
	s := &Service{C: c}
	for name, write := range map[string]func() error{
		"runner preparation": func() error { return s.PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1") },
		"zone":               func() error { return c.CreateSDNZone(t.Context(), "z1", "simple", nil) },
		"network":            func() error { return c.CreateSDNVnet(t.Context(), "v1", "z1", "a", 0) },
		"network delete":     func() error { return c.DeleteSDNVnet(t.Context(), "v1") },
		"apply":              func() error { _, err := c.ApplySDN(t.Context()); return err },
	} {
		logged.Reset()
		var refused *ApplyRefused
		if err := write(); !errors.As(err, &refused) || !strings.Contains(refused.Reason, "pvesh delete /cluster/sdn/lock --force 1") {
			t.Errorf("%s: %v", name, err)
		}
		if got := logged.String(); !strings.Contains(got, "alert=network_changes_paused") || !strings.Contains(got, "serviceId=svc-7") {
			t.Errorf("%s: logged %q", name, got)
		}
	}
}

func TestPrepareRunnerSiteRefusesConflicts(t *testing.T) {
	for _, tc := range []struct{ name, path, data string }{
		{"pool", "pools/proxcloud-runners", `{"comment":"other"}`},
		{"zone IPAM", "cluster/sdn/zones", `[{"zone":"pcrunzon","type":"simple","nodes":"pve1","ipam":"pve"}]`},
		{"dedicated VRF", "cluster/sdn/zones", `[{"zone":"pcrunzon","type":"simple","nodes":"pve1","dedicated-vrf":1}]`},
		{"staged VRF", "cluster/sdn/zones", `[{"zone":"pcrunzon","type":"simple","state":"new","pending":{"nodes":"pve1","dedicated-vrf":1}}]`},
		{"staged IPAM", "cluster/sdn/zones", `[{"zone":"pcrunzon","type":"simple","nodes":"pve1","state":"new","pending":{"ipam":"pve"}}]`},
		{"zone nodes", "cluster/sdn/zones", `[{"zone":"pcrunzon","type":"simple","nodes":"pve1,pve2"}]`},
		{"vnet alias", "cluster/sdn/vnets", `[{"vnet":"pcrunnet","zone":"pcrunzon","digest":"v","alias":"st:tenant:mine"}]`},
		{"foreign subnet", "cluster/sdn/vnets/pcrunnet/subnets", `[{"subnet":"other","cidr":"10.66.0.0/24","gateway":"10.66.0.1","snat":1}]`},
		{"foreign staged subnet ID", "cluster/sdn/vnets/pcrunnet/subnets", `[{"subnet":"other-10.35.2.0-24","cidr":"10.35.2.0/24","state":"new","pending":{"gateway":"10.35.2.1","snat":1}}]`},
		{"overlap", "cluster/sdn/vnets", `[{"vnet":"tenant","zone":"other"}]`},
		{"guard", "cluster/sdn/zones", `[{"zone":"other","state":"changed"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := runnerSiteRoutes()
			routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
			routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[{"zone":"pcrunzon","vnet":"pcrunnet","alias":"proxcloud: managed runner VMs","digest":"v"}]}`)
			routes["GET /api2/json/cluster/sdn/vnets/tenant/subnets"] = say(`{"data":[{"cidr":"10.35.0.0/16"}]}`)
			if tc.name == "guard" {
				routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[]}`)
			}
			routes["POST /api2/json/cluster/sdn/lock"] = func(http.ResponseWriter, *http.Request) { t.Error("lock requested despite conflict") }
			routes["GET /api2/json/"+tc.path] = say(`{"data":` + tc.data + `}`)
			_, c := fakePVE(t, routes)
			err := (&Service{C: c}).PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1")
			var conflict *ConflictError
			var refused *ApplyRefused
			if !errors.Is(err, ErrRunnerVMIdentity) && !errors.As(err, &conflict) && !errors.As(err, &refused) {
				t.Fatalf("expected refusal before any write, got %v", err)
			}
		})
	}
}

// The grants of docs/proxmox-permissions.md leave out Sys.Audit on /access: the
// refusal must give the operator the missing right and the command, whole.
func TestPrepareRunnerSiteNamesMissingGrant(t *testing.T) {
	for _, tc := range []struct {
		name   string
		absent map[string]string // path → its answer
		want   []string
	}{
		{"default grants", map[string]string{"/access": `{}`}, []string{"it lacks Sys.Audit on /access.",
			"pveum acl modify /access --users 'proxcloud@pve' --tokens 'proxcloud@pve!t1' --roles PVEAuditor --propagate 0 ("}},
		{"shadowed and unpropagated", map[string]string{"/nodes": `{"Sys.Audit":0}`, "/sdn/zones": `{}`, "/sdn/zones/other": `{}`}, []string{
			"it lacks propagated Sys.Audit on /nodes; propagated SDN.Audit on /sdn/zones.",
			"pveum acl modify /nodes --users 'proxcloud@pve' --tokens 'proxcloud@pve!t1' --roles PVEAuditor --propagate 1 && " +
				"pveum acl modify /sdn/zones --users 'proxcloud@pve' --tokens 'proxcloud@pve!t1' --roles ProxCloudPlatform --propagate 1 ("}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := runnerSiteRoutes()
			routes["GET /api2/json/access/acl"] = say(`{"data":[{"path":"/sdn/zones/other"}]}`)
			permissions := routes["GET /api2/json/access/permissions"]
			routes["GET /api2/json/access/permissions"] = func(w http.ResponseWriter, r *http.Request) {
				path := r.URL.Query().Get("path")
				if held, ok := tc.absent[path]; ok {
					fmt.Fprintf(w, `{"data":{%q:%s}}`, path, held)
					return
				}
				permissions(w, r)
			}
			_, c := fakePVE(t, routes) // a write has no route here
			_, err := c.readRunnerNetwork(context.WithValue(t.Context(), sdnLockKey{}, "test-lock"), "10.35.2.0/24", "10.35.2.1", nil)
			var conflict *ConflictError
			for _, want := range tc.want {
				if !errors.As(err, &conflict) || !strings.Contains(conflict.Msg, want) {
					t.Fatalf("got %v, want a conflict with %q", err, want)
				}
			}
			if _, ok := tc.absent["/access"]; !ok {
				return
			}
			routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
			err = (&Service{C: c}).PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1")
			if !errors.As(err, &conflict) || !strings.Contains(conflict.Msg, tc.want[1]) {
				t.Fatalf("prepare: %v", err)
			}
		})
	}
}

// Every failed read or write says which step failed and what Proxmox answered.
func TestPrepareRunnerSiteNamesFailedStep(t *testing.T) {
	for path, want := range map[string]string{
		"GET /api2/json/cluster/status":                 "check the cluster nodes",
		"GET /api2/json/nodes/pve1/network":             "read the node networks",
		"GET /api2/json/pools/proxcloud-runners":        "read the runner pool",
		"GET /api2/json/access/permissions":             "read the token's rights on /access",
		"GET /api2/json/cluster/sdn/zones":              "read the SDN zones",
		"GET /api2/json/cluster/sdn/vnets":              "read the SDN vnets",
		"POST /api2/json/cluster/sdn/lock":              "Cannot lock the Proxmox SDN configuration",
		"GET /api2/json/cluster/sdn/route-maps/entries": "read the pending changes to SDN route-maps/entries",
		"GET /api2/json/cluster/sdn/fabrics/all":        "read the pending changes to SDN fabrics",
		"POST /api2/json/cluster/sdn/vnets":             "create the runner vnet",
	} {
		routes := runnerSiteRoutes()
		routes["GET /api2/json/pools/proxcloud-runners"] = say(`{"data":{"comment":"proxcloud: managed runner VMs"}}`)
		routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[]}`)
		routes["POST /api2/json/cluster/sdn/lock"] = say(`{"data":"test-lock"}`)
		routes["DELETE /api2/json/cluster/sdn/lock"] = say(`{"data":null}`)
		routes[path] = func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"errors":{"x":"the reason"}}`)
		}
		_, c := fakePVE(t, routes)
		err := (&Service{C: c}).PrepareRunnerSite(t.Context(), []string{"pve1"}, "10.35.2.0/24", "10.35.2.1")
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "the reason") || strings.Contains(err.Error(), "test-lock") {
			t.Errorf("%s: %v", path, err)
		}
	}
}
