package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func peerSDNAnswer(t *testing.T, data any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("pending") != "1" {
			t.Errorf("%s would hide staged changes", r.URL)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}
}

func TestPeerNetwork(t *testing.T) {
	for _, tc := range []struct {
		name, refusal string
		pending       bool
	}{
		{name: "applied"},
		{name: "staged vnet", pending: true},
		{name: "new vnet", pending: true},
		{name: "staged zone", pending: true},
		{name: "new subnet", pending: true},
		{name: "changed subnet", pending: true},
		{name: "deleted subnet", pending: true},
		{name: "missing", refusal: "available"},
		{name: "deleted", refusal: "deletion"},
		{name: "foreign", refusal: "project"},
		{name: "unowned", refusal: "project"},
		{name: "vlan aware", refusal: "VLAN"},
		{name: "no subnets", refusal: "subnet"},
		{name: "last subnet deleted", refusal: "subnet"},
		{name: "ipv6", refusal: "IPv4"},
		{name: "invalid prefix", refusal: "IPv4"},
		{name: "no gateway", refusal: "gateway"},
		{name: "invalid gateway", refusal: "gateway"},
		{name: "read error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := SDNVnet{Vnet: "app", Zone: "z", Alias: VnetAlias("project", "web")}
			z := SDNZone{Zone: "z", Type: "evpn", ExitNodes: "exit1"}
			subs := []SDNSubnet{{CIDR: "198.51.100.0/24", Gateway: "198.51.100.1"}, {CIDR: "10.2.0.0/24", Gateway: "10.2.0.1"}}
			want := []string{subs[1].CIDR, subs[0].CIDR}
			switch tc.name {
			case "staged vnet":
				v.State = "changed"
			case "new vnet":
				v = SDNVnet{Vnet: v.Vnet, State: "new", Pending: map[string]string{"zone": v.Zone, "alias": v.Alias}}
			case "staged zone":
				z.Pending = map[string]string{"exitnodes": "exit2"}
			case "new subnet":
				subs[1].State, subs[1].Pending, subs[1].Gateway = "new", map[string]string{"gateway": subs[1].Gateway}, ""
			case "changed subnet":
				subs[1].Pending = map[string]int{"snat": 1}
			case "deleted subnet":
				subs[0].State, want = "deleted", want[:1]
			case "missing":
				v.Vnet = "another"
			case "deleted":
				v.State = "deleted"
			case "foreign":
				v.Alias = VnetAlias("other", "web")
			case "unowned":
				v.Alias = ""
			case "vlan aware":
				v.VlanAware = 1
			case "no subnets":
				subs = []SDNSubnet{}
			case "last subnet deleted":
				subs[0].State, subs[1].State = "deleted", "deleted"
			case "ipv6":
				subs[1].CIDR, subs[1].Gateway = "2001:db8::/64", "2001:db8::1"
			case "invalid prefix":
				subs[1].CIDR = "not a subnet"
			case "no gateway":
				subs[1].Gateway = ""
			case "invalid gateway":
				subs[1].Gateway = "not an address"
			}
			routes := fakeRoutes{
				"GET /api2/json/cluster/sdn/vnets":             peerSDNAnswer(t, []SDNVnet{{Vnet: "db", Zone: "z", Alias: VnetAlias("other", "db")}, v}),
				"GET /api2/json/cluster/sdn/zones":             peerSDNAnswer(t, []SDNZone{z}),
				"GET /api2/json/cluster/sdn/vnets/app/subnets": peerSDNAnswer(t, subs),
			}
			if tc.name == "read error" {
				routes["GET /api2/json/cluster/sdn/vnets/app/subnets"] = refuse
			}
			_, c := fakePVE(t, routes)
			got, err := c.PeerNetwork(t.Context(), "project", "app")
			var refused *PeerRefused
			switch {
			case tc.name == "read error":
				if err == nil || errors.As(err, &refused) {
					t.Fatalf("read failed, got %v", err)
				}
			case tc.refusal != "":
				if !errors.As(err, &refused) || !strings.Contains(refused.Reason, tc.refusal) || strings.Contains(refused.Reason, "exit1") {
					t.Fatalf("want customer refusal about %s, got %v", tc.refusal, err)
				}
			case err != nil || got.Zone != "z" || got.Pending != tc.pending || !slices.Equal(got.CIDRs, want):
				t.Fatalf("got %+v, %v; want %v, pending %v", got, err, want, tc.pending)
			}
		})
	}
}

// The name of the vnet decides, whatever Proxmox says about its subnet.
func TestPeerNetworkRefusesCustomerGateway(t *testing.T) {
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/cluster/sdn/vnets":                  peerSDNAnswer(t, []SDNVnet{{Vnet: "xfw0abcd", Zone: "z", Alias: VnetAlias("project", "web")}}),
		"GET /api2/json/cluster/sdn/zones":                  peerSDNAnswer(t, []SDNZone{{Zone: "z", Type: "evpn", ExitNodes: "exit1"}}),
		"GET /api2/json/cluster/sdn/vnets/xfw0abcd/subnets": peerSDNAnswer(t, []SDNSubnet{{CIDR: "10.2.0.0/24", Gateway: "10.2.0.1"}}),
	})
	var refused *PeerRefused
	if got, err := c.PeerNetwork(t.Context(), "project", "xfw0abcd"); !errors.As(err, &refused) || !strings.Contains(refused.Reason, "own gateway server") {
		t.Fatalf("a network behind a customer's gateway can be connected: %+v, %v", got, err)
	}
}

func TestPeeringSite(t *testing.T) {
	evpn := SDNZone{Zone: "z", Type: "evpn", ExitNodes: "n1"}
	simple := SDNZone{Zone: "z", Type: "simple"}
	const one = `{"data":[{"node":"n1","status":"online"}]}`
	const two = `{"data":[{"node":"n1","status":"online"},{"node":"n2","status":"offline"}]}`
	for _, tc := range []struct {
		name                        string
		zone                        SDNZone
		nodes, installed            string
		localProblem, tunnelProblem string
	}{
		{"evpn", evpn, two, "9.3.0", "", ""},
		{"newer major", evpn, two, "10.0.1", "", ""},
		{"two exits", SDNZone{Zone: "z", Type: "evpn", ExitNodes: "n1;n2"}, two, "", "", "exit node"},
		{"no exits", SDNZone{Zone: "z", Type: "evpn"}, one, "", "", "exit node"},
		{"update not installed", evpn, one, "9.2.99", "", "9.3"},
		{"unknown version", evpn, one, "unknown", "", "9.3"},
		{"gateway unreadable", evpn, one, "", "", "n1"},
		{"simple", simple, one, "9.3.1", "", ""},
		{"offline member counts", simple, two, "", "one node", "one node"},
		{"closed member counts", simple, two, "", "one node", "one node"},
		{"dedicated vrf", SDNZone{Zone: "z", Type: "simple", DedicatedVRF: 1}, one, "", "VRF", "VRF"},
		{"vlan", SDNZone{Zone: "z", Type: "vlan"}, one, "", "VLAN", "VLAN"},
		{"missing", SDNZone{Zone: "other", Type: "evpn"}, one, "", "zone", "zone"},
		{"staged", SDNZone{Zone: "z", Type: "evpn", State: "changed"}, one, "", "apply", "apply"},
		{"pending only", SDNZone{Zone: "z", Type: "simple", Pending: map[string]int{}}, one, "", "apply", "apply"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := fakeRoutes{
				"GET /api2/json/cluster/sdn/zones":     peerSDNAnswer(t, []SDNZone{tc.zone}),
				"GET /api2/json/nodes":                 say(tc.nodes),
				"GET /api2/json/nodes/n1/apt/versions": refuse,
			}
			if tc.installed != "" {
				routes["GET /api2/json/nodes/n1/apt/versions"] = say(fmt.Sprintf(`{"data":[{"Package":"pve-manager","CurrentState":"Installed","OldVersion":%q,"Version":"9.3.2"}]}`, tc.installed))
			}
			_, c := fakePVE(t, routes)
			if strings.HasPrefix(tc.name, "closed") {
				c.closedNodes = func(context.Context) ([]string, error) { return []string{"n2"}, nil }
			}
			got, err := c.PeeringSite(t.Context(), "z")
			matches := func(reason, want string) bool {
				return (reason == "") == (want == "") && strings.Contains(reason, want)
			}
			gateway := ""
			if tc.tunnelProblem == "" {
				gateway = "n1"
			}
			if err != nil || got.Gateway != gateway || !matches(got.OneLocation, tc.localProblem) || !matches(got.Tunnel, tc.tunnelProblem) {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}

func TestPeeringEnforced(t *testing.T) {
	const accept = `{"data":[{"type":"forward","action":"ACCEPT","enable":1}]}`
	const group = `{"data":[{"type":"group","action":"ops","enable":1}]}`
	const empty = `{"data":[]}`
	const host = "GET /api2/json/nodes/n2/firewall/rules"
	const ops = "GET /api2/json/cluster/firewall/groups/ops"
	for _, tc := range []struct {
		name, reason string
		readError    bool
	}{
		{name: "enforcing"},
		{name: "switch off", reason: "datacenter"},
		{name: "legacy", reason: "node n2"},
		{name: "vm names missing group", reason: "node n2"},
		{name: "forward accept", reason: "node n2"},
		{name: "other forward action", reason: "node n2"},
		{name: "disabled accept"},
		{name: "drop and reject"},
		{name: "forward accept in group", reason: "node n2"},
		{name: "disabled group"},
		{name: "disabled accept in group"},
		{name: "group warning only"},
		{name: "host read fails", readError: true},
		{name: "group read fails", readError: true},
		{name: "options read fails", readError: true},
		{name: "null rules", readError: true},
		{name: "no nodes", readError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := fakeRoutes{
				"GET /api2/json/cluster/firewall/options":  say(`{"data":{"enable":1}}`),
				"GET /api2/json/nodes":                     say(`{"data":[{"node":"n1","status":"online"},{"node":"n2","status":"online"},{"node":"n3","status":"offline"}]}`),
				"GET /api2/json/nodes/n1/firewall/options": say(`{"data":{"nftables":1}}`),
				"GET /api2/json/nodes/n2/firewall/options": say(`{"data":{"nftables":1}}`),
				"GET /api2/json/cluster/firewall/groups":   say(empty),
				"GET /api2/json/cluster/firewall/ipset":    say(empty),
				"GET /api2/json/cluster/resources":         say(empty),
				"GET /api2/json/nodes/n1/firewall/rules":   say(`{"data":[{"type":"in","action":"ACCEPT","enable":1}]}`),
				host:                                       say(empty),
			}
			switch tc.name {
			case "switch off":
				routes["GET /api2/json/cluster/firewall/options"] = say(`{"data":{"enable":0}}`)
			case "legacy":
				routes["GET /api2/json/nodes/n2/firewall/options"] = say(`{"data":{"nftables":0}}`)
			case "vm names missing group":
				routes["GET /api2/json/cluster/resources"] = say(`{"data":[{"type":"qemu","node":"n2","vmid":102}]}`)
				routes["GET /api2/json/nodes/n2/qemu/102/firewall/rules"] = say(group)
			case "forward accept":
				routes[host] = say(accept)
			case "other forward action":
				routes[host] = say(`{"data":[{"type":"forward","action":"OTHER","enable":1}]}`)
			case "disabled accept":
				routes[host] = say(`{"data":[{"type":"forward","action":"ACCEPT","enable":0}]}`)
			case "drop and reject":
				routes[host] = say(`{"data":[{"type":"forward","action":"DROP","enable":1},{"type":"forward","action":"REJECT","enable":1}]}`)
			case "forward accept in group":
				routes[host], routes[ops] = say(group), say(accept)
			case "disabled group":
				routes[host] = say(`{"data":[{"type":"group","action":"ops","enable":0}]}`)
			case "disabled accept in group":
				routes[host], routes[ops] = say(group), say(`{"data":[{"type":"forward","action":"ACCEPT","enable":0}]}`)
			case "group warning only":
				routes["GET /api2/json/cluster/firewall/groups"] = say(`{"data":[{"group":"ops","comment":"st:p:web"}]}`)
				routes[ops] = say(`{"data":[{"type":"in","action":"ACCEPT","enable":1,"source":"+dc/gone"}]}`)
			case "host read fails":
				routes[host] = refuse
			case "group read fails":
				routes[host], routes[ops] = say(group), refuse
			case "options read fails":
				routes["GET /api2/json/nodes/n2/firewall/options"] = refuse
			case "null rules":
				routes[host] = say(`{"data":null}`)
			case "no nodes":
				routes["GET /api2/json/nodes"] = say(empty)
			}
			_, c := fakePVE(t, routes)
			err := c.PeeringEnforced(t.Context())
			var off *NotEnforced
			if tc.reason != "" {
				if !errors.As(err, &off) || !strings.Contains(off.Reason, tc.reason) {
					t.Fatalf("want NotEnforced naming %q, got %v", tc.reason, err)
				}
			} else if (err != nil) != tc.readError || errors.As(err, &off) {
				t.Fatalf("read error expected: %t, got %v", tc.readError, err)
			}
		})
	}
}
