package pve

import (
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
)

func TestMetalVNetReadback(t *testing.T) {
	for _, name := range []string{"applied", "foreign zone", "foreign owner", "foreign sibling", "pending VNet", "tag passthrough", "pending zone", "non-EVPN", "DHCP zone", "wrong node", "offline node", "pending subnet", "DHCP subnet", "missing subnet"} {
		t.Run(name, func(t *testing.T) {
			zone := ZoneIDFor("project")
			v := SDNVnet{Vnet: "v1", Alias: OwnershipAlias("project", "private"), Zone: zone}
			z := SDNZone{Zone: zone, Type: "evpn", Nodes: "n1,n2"}
			sub := map[string]any{"cidr": "10.2.3.0/24"}
			node := Node{Node: "n2", Status: "online"}
			var siblings []SDNVnet
			switch name {
			case "foreign zone":
				v.Zone, z.Zone = "other", "other"
			case "foreign owner":
				v.Alias = OwnershipAlias("other", "private")
			case "foreign sibling":
				siblings = append(siblings, SDNVnet{Vnet: "v2", Zone: zone, Alias: OwnershipAlias("other", "private")})
			case "pending VNet":
				v.Pending = map[string]string{"alias": "new"}
			case "tag passthrough":
				v.VlanAware = 1
			case "pending zone":
				z.State = "changed"
			case "non-EVPN":
				z.Type = "simple"
			case "DHCP zone":
				z.DHCP = "dnsmasq"
			case "wrong node":
				z.Nodes = "n1,n20"
			case "offline node":
				node.Status = "offline"
			case "pending subnet":
				sub["pending"] = map[string]string{"gateway": "10.2.3.1"}
			case "DHCP subnet":
				sub["dhcp-range"] = []map[string]string{{"start-address": "10.2.3.8", "end-address": "10.2.3.9"}}
			case "missing subnet":
				sub["cidr"] = "10.2.4.0/24"
			}
			response := func(data any, pending bool) func(http.ResponseWriter, *http.Request) {
				return func(w http.ResponseWriter, r *http.Request) {
					if pending && r.URL.Query().Get("pending") != "1" {
						t.Error("missing pending read")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
				}
			}
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/cluster/sdn/vnets":            response(append(siblings, v), true),
				"GET /api2/json/cluster/sdn/zones":            response([]SDNZone{z}, true),
				"GET /api2/json/nodes":                        response([]Node{node}, false),
				"GET /api2/json/cluster/sdn/vnets/v1/subnets": response([]map[string]any{sub}, true),
			})
			err := (&Service{C: c}).CheckMetalVNet(t.Context(), "project", "v1", "10.2.3.0/24", "n2")
			if (err == nil) != (name == "applied") {
				t.Fatalf("readback: %v", err)
			}
		})
	}
}

func TestMetalNode(t *testing.T) {
	const (
		apt = `[{"Package":"pve-manager","CurrentState":"Installed","OldVersion":"9.3.1","Version":"9.3.2"},{"Package":"proxmox-firewall","CurrentState":"Installed","OldVersion":"1.2.7","Version":"1.2.7"},
{"Package":"ifupdown2","CurrentState":"ConfigFiles","Version":"3.3"},{"Package":"vim","CurrentState":"Installed","OldVersion":"9"}]`
		up = `{"uptime":3600}`
		// Far from the clock of the test: only the clock of the node counts.
		clock = `{"time":1700003600,"localtime":1700007200}`
	)
	ca := strings.Repeat("AB:", 31) + "AB"
	certs := `[{"filename":"pve-ssl.pem","fingerprint":"00"},{"filename":"pve-root-ca.pem","fingerprint":"` + ca + `"}]`
	for name, tc := range map[string]struct {
		node, bridge, apt, status, clock, certs string
		ok                                      bool
	}{
		"read":          {"n1", "vmbr9", apt, up, clock, certs, true},
		"hidden bridge": {"n1", "vmbr8", apt, up, clock, certs, true},
		"offline":       {"n2", "vmbr9", apt, up, clock, certs, false},
		"unknown node":  {"n3", "vmbr9", apt, up, clock, certs, false},
		"no version":    {"n1", "vmbr9", `[]`, up, clock, certs, false},
		"no uptime":     {"n1", "vmbr9", apt, `{}`, clock, certs, false},
		"no time":       {"n1", "vmbr9", apt, up, `{}`, certs, false},
		"no cluster CA": {"n1", "vmbr9", apt, up, clock, `[]`, false},
	} {
		say := func(body string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"data":` + body + `}`)) }
		}
		_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/nodes":                      say(`[{"node":"n1","status":"online"},{"node":"n2","status":"offline"}]`),
			"GET /api2/json/nodes/n1/status":            say(tc.status),
			"GET /api2/json/nodes/n1/time":              say(tc.clock),
			"GET /api2/json/nodes/n1/apt/versions":      say(tc.apt),
			"GET /api2/json/nodes/n1/certificates/info": say(tc.certs),
			"GET /api2/json/nodes/n1/network":           say(`[{"iface":"vmbr0","mtu":"1500"},{"iface":"vmbr9","active":1,"bridge_ports":"eno2","priority":7,"mtu":"1450","options":["post-up wire-login fixture-one"]}]`),
		})
		got, err := (&Service{C: c}).MetalNode(t.Context(), tc.node, tc.bridge)
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
		if !tc.ok {
			continue
		}
		var bridge map[string]string
		options := ""
		if tc.bridge == "vmbr9" {
			bridge = map[string]string{"active": "1", "bridge_ports": "eno2", "mtu": "1450"}
			options = "[post-up wire-login fixture-one]"
		}
		if !maps.Equal(got.Packages, map[string]string{"pve-manager": "9.3.1", "proxmox-firewall": "1.2.7"}) || !maps.Equal(got.Bridge, bridge) ||
			got.ClusterCA != strings.Repeat("ab", 32) || got.BootedAt.Unix() != 1700000000 || got.BridgeOptions != options {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
