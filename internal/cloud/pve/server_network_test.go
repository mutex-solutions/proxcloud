package pve

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func TestISOInstallerNetworkReadbackAndInventory(t *testing.T) {
	static := VMConfig{
		"smbios1": "uuid=00000000-0000-4000-8000-000000000500",
		"net0":    "virtio=02:00:00:00:00:01,bridge=v1,mtu=1", "ipconfig0": "ip=192.0.2.12/24",
		"net1": "e1000=02:00:00:00:00:02,bridge=wan,mtu=1500", "ipconfig1": "ip=198.51.100.21/27,gw=198.51.100.1",
		"nameserver": "203.0.113.53,203.0.113.54",
	}
	dhcp := VMConfig{"net0": "e1000=02:00:00:00:00:03,bridge=dhcp", "ipconfig0": "ip=dhcp"}
	staticNICs := []any{
		map[string]any{"slot": "net0", "role": "private", "mac": "02:00:00:00:00:01", "mode": "static", "address": "192.0.2.12", "prefix": 24, "dns": []any{"203.0.113.53", "203.0.113.54"}, "mtu": 1450},
		map[string]any{"slot": "net1", "role": "public", "mac": "02:00:00:00:00:02", "mode": "static", "address": "198.51.100.21", "prefix": 27, "gateway": "198.51.100.1", "dns": []any{"203.0.113.53", "203.0.113.54"}, "mtu": 1500},
	}
	// A public network can have no gateway: the public adapter then shows none.
	noGateway := maps.Clone(static)
	noGateway["ipconfig1"] = "ip=198.51.100.21/27"
	noGatewayWAN := maps.Clone(staticNICs[1].(map[string]any))
	delete(noGatewayWAN, "gateway")
	const (
		privateReport   = `{"name":"ens18","hardware-address":"02:00:00:00:00:01","ip-addresses":[{"ip-address-type":"ipv4","ip-address":"192.0.2.12","prefix":24}]}`
		publicIP        = `"ip-addresses":[{"ip-address-type":"ipv4","ip-address":"198.51.100.21","prefix":27}]`
		publicAdapter   = `{"name":"ens19","hardware-address":"02:00:00:00:00:02"`
		privateReserved = "192.0.2.12/reserved"
		publicReserved  = "198.51.100.21/reserved"
		privateGuest    = "192.0.2.12/guest"
		publicGuest     = "198.51.100.21/guest"
	)
	reply := func(interfaces ...string) string {
		return `{"data":{"result":[` + strings.Join(interfaces, ",") + `]}}`
	}
	for _, tt := range []struct {
		name, agentReply string
		cfg              VMConfig
		nics             []any
		private, public  string
		agentOK          bool
	}{
		{"enabled but silent", "", static, staticNICs, privateReserved, publicReserved, false},
		{"enabled with no reportable addresses", reply(), static, staticNICs, privateReserved, publicReserved, true},
		{"malformed reply is not a guest address", reply(strings.Replace(privateReport, "192.0.2.12", "", 1)), static, staticNICs, privateReserved, publicReserved, false},
		{"null address list is malformed", reply(privateReport, `{"name":"ens19","ip-addresses":null}`), static, staticNICs, privateReserved, publicReserved, false},
		{"invalid MAC is malformed", reply(privateReport, `{"name":"ens19","hardware-address":"not-a-MAC"}`), static, staticNICs, privateReserved, publicReserved, false},
		{"public adapter omits addresses", reply(privateReport, publicAdapter+`}`), static, staticNICs, privateGuest, publicReserved, true},
		{"public IP reported on private adapter", reply(`{"name":"ens18","hardware-address":"02:00:00:00:00:01",`+publicIP+`}`, publicAdapter+`,"ip-addresses":[]}`), static, staticNICs, publicGuest + "," + privateReserved, publicReserved, true},
		{"public IP reported without MAC", reply(privateReport, `{"name":"ens19",`+publicIP+`}`), static, staticNICs, privateGuest + "," + publicGuest, publicReserved, true},
		{"public IP reported on public adapter", reply(privateReport, `{"name":"ens19","hardware-address":"02-00-00-00-00-02",`+publicIP+`}`), static, staticNICs, privateGuest, publicGuest, true},
		{"public network without a gateway", "", noGateway, []any{staticNICs[0], noGatewayWAN}, privateReserved, publicReserved, false},
		{"DHCP", "", dhcp, []any{map[string]any{"slot": "net0", "role": "private", "mac": "02:00:00:00:00:03", "mode": "dhcp"}}, "", "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, c := fakePVE(t, fakeRoutes{
				"GET " + mediaVM + "/config": func(w http.ResponseWriter, _ *http.Request) {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": tt.cfg})
				},
				"GET " + mediaVM + "/agent/network-get-interfaces": func(w http.ResponseWriter, _ *http.Request) {
					if tt.agentReply == "" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_, _ = w.Write([]byte(tt.agentReply))
				},
				"GET /api2/json/cluster/sdn/vnets": say(`{"data":[{"vnet":"v1","zone":"overlay"},{"vnet":"dhcp","zone":"staged"}]}`),
				"GET /api2/json/cluster/sdn/zones": say(`{"data":[{"zone":"overlay","mtu":1450},{"zone":"staged","mtu":1400,"state":"new"}]}`),
			})
			svc := &Service{C: c, guestDNS: []string{"203.0.113.55"}}
			r := ClusterResource{VMID: 500, Node: "pve1", Status: "running", Tags: JoinTags(mediaServerPrefix+testServerID, mediaAgentTag)}
			v := &vmInventory{svc: svc, configs: map[int]VMConfig{500: tt.cfg}}
			inventory, agentOK := v.serverData(t.Context(), r, nil, func() map[string]int { return svc.installBridgeMTUs(t.Context()) })
			if agentOK != tt.agentOK {
				t.Fatalf("agentOK = %v", agentOK)
			}
			if direct := svc.ReadServerData(t.Context(), r); !reflect.DeepEqual(inventory, direct) {
				t.Fatalf("inventory = %v; readback = %v", inventory, direct)
			}
			server := inventory["server"].(map[string]any)
			if got := server["guestInstallNetwork"]; !reflect.DeepEqual(got, tt.nics) {
				t.Fatalf("installer network = %#v; want %#v", got, tt.nics)
			}
			if (server["addressMode"] == "reserved") == strings.Contains(tt.private+tt.public, "/guest") {
				t.Fatalf("addressMode = %v", server["addressMode"])
			}
			for group, want := range map[string]string{"private": tt.private, "public": tt.public} {
				rows, _ := server["addresses"].(map[string]any)[group].([]any)
				var got []string
				for _, row := range rows {
					a := row.(map[string]any)
					got = append(got, a["addr"].(string)+"/"+a["source"].(string))
				}
				if strings.Join(got, ",") != want {
					t.Errorf("%s addresses = %v; want %q", group, got, want)
				}
			}
			assertShapeStable(t, "ISO server data", inventory)
			if uuid := vmConfigUUID(tt.cfg); uuid != "" {
				inventory[vmUUIDKey] = uuid
				p := &ServerSyncProvider{inventory: v, cached: map[string]*cloud.CloudResource{"500": {Data: inventory}}}
				sampled := p.sampledData(r)["server"].(map[string]any)
				if sampled["addressMode"] != server["addressMode"] || !reflect.DeepEqual(sampled["guestInstallNetwork"], tt.nics) {
					t.Fatalf("sample lost installer settings or address origin: %v", sampled)
				}
			}
		})
	}
}

func TestISOInstallerNetworkDNSFallback(t *testing.T) {
	_, c := fakePVE(t, fakeRoutes{"GET /api2/json/nodes/pve1/dns": say(`{"data":{"dns1":"203.0.113.53","dns2":"127.0.0.1"}}`)})
	cfg := VMConfig{"net0": "virtio,bridge=v1", "ipconfig0": "ip=192.0.2.12/24"}
	for _, tt := range []struct {
		provider []string
		want     string
	}{
		{[]string{"203.0.113.54"}, "203.0.113.54"},
		{nil, "203.0.113.53"},
	} {
		svc := &Service{C: c, guestDNS: tt.provider}
		rows := svc.installNetworkSettings(t.Context(), "pve1", cfg, nil)
		if got := rows[0].(map[string]any)["dns"]; !reflect.DeepEqual(got, []any{tt.want}) {
			t.Errorf("DNS = %v, want %s", got, tt.want)
		}
	}
}
