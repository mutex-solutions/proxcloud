package pve

import (
	"encoding/json"
	"net/http"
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
