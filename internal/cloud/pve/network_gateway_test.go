package pve

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestCustomerGatewayNetworkRequests(t *testing.T) {
	for _, tc := range []struct {
		prefix, subnet string
		customer       bool
	}{
		{"v", "dhcp-range=start-address%3D192.0.2.10%2Cend-address%3D192.0.2.254&gateway=192.0.2.1&snat=1&subnet=192.0.2.0%2F24&type=subnet", false},
		{"xfw", "subnet=192.0.2.0%2F24&type=subnet", true},
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			var vnet, subnet, path string
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api2/json/cluster/sdn/vnets", say(`{"data":[]}`))
			mux.HandleFunc("POST /api2/json/cluster/sdn/vnets", func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				vnet = string(body)
				reply(w, nil)
			})
			mux.HandleFunc("POST /api2/json/cluster/sdn/vnets/{vnet}/subnets", func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				subnet, path = string(body), r.PathValue("vnet")
				reply(w, nil)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			s, err := NewService(Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			// Even if a caller passes the platform defaults, the customer subnet must omit all three fields.
			res, err := s.CreateNetwork(t.Context(), CreateNetworkReq{ProjectID: "p1", Name: "web", CIDR: "192.0.2.0/24",
				Zone: ZoneConfig{Key: "z", Kind: "evpn"}, CustomerGateway: tc.customer, SNAT: true, DHCP: true})
			if err != nil || res.Gateway != "192.0.2.1" || !regexp.MustCompile("^"+tc.prefix+"[a-z0-9]{5}$").MatchString(res.Vnet) {
				t.Fatalf("create: %+v, %v", res, err)
			}
			if vnet != "alias=st%3Ap1%3Aweb&tag=100000&vnet="+res.Vnet+"&zone=z" || path != res.Vnet || subnet != tc.subnet {
				t.Fatalf("vnet %s, subnet on %s: %s", vnet, path, subnet)
			}
		})
	}
}

func TestCustomerGatewayNetworkReads(t *testing.T) {
	const vnet = "xfw12abc"
	for _, tc := range []struct{ cidr, gateway, first, last string }{
		{"10.2.3.0/24", "10.2.3.1", "10.2.3.10", "10.2.3.254"},
		{"10.2.3.0/28", "10.2.3.1", "10.2.3.10", "10.2.3.14"},
		{"10.2.3.0/29", "10.2.3.1", "10.2.3.2", "10.2.3.6"},
		{"10.2.3.248/29", "10.2.3.249", "10.2.3.250", "10.2.3.254"},
	} {
		t.Run(tc.cidr, func(t *testing.T) {
			ctx := t.Context()
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/cluster/sdn/vnets":                  say(`{"data":[{"vnet":"xfw12abc","zone":"z","alias":"st:p1:web"}]}`),
				"GET /api2/json/cluster/sdn/zones":                  say(`{"data":[{"zone":"z","type":"evpn"}]}`),
				"GET /api2/json/cluster/sdn/vnets/xfw12abc/subnets": say(fmt.Sprintf(`{"data":[{"cidr":%q}]}`, tc.cidr)),
			})
			s := &Service{C: c}
			cidr, gw, first, last, static, err := s.VnetStaticPoolFor(ctx, vnet, tc.cidr)
			if err != nil || !static || cidr != tc.cidr || gw != tc.gateway || first != tc.first || last != tc.last {
				t.Fatalf("pool: %s gateway %s, %s..%s, static %t: %v", cidr, gw, first, last, static, err)
			}
			rows, err := s.NetworkSyncProvider("r", "p1").List(ctx)
			if err != nil || len(rows) != 1 || rows[0].ExternalID != vnet {
				t.Fatalf("sync: %+v, %v", rows, err)
			}
			n := rows[0].Data["network"].(map[string]any)
			sub := n["subnetDetails"].([]any)[0].(map[string]any)
			if n["gatewayMode"] != "customer" || n["gateway"] != tc.gateway || sub["gateway"] != tc.gateway || n["staticPool"] != true || n["snat"] != false || n["dhcp"] != false {
				t.Fatalf("network: %v", n)
			}
			// Runner and Metal admission read the applied SDN state, not the gateway shown to guests.
			if _, err := c.RunnerNetwork(ctx, "p1", vnet, tc.cidr); err == nil || !strings.Contains(err.Error(), "with a gateway") {
				t.Errorf("runner: %v", err)
			}
			if err := s.CheckMetalVNet(ctx, "p1", vnet, tc.cidr, "n1"); err == nil || !strings.Contains(err.Error(), "project-owned VNet") {
				t.Errorf("Metal: %v", err)
			}
		})
	}
}

func TestCustomerGatewayOnlyFillsMissingGateway(t *testing.T) {
	for _, name := range []string{"v12345", "xfw", "xfw1234", "xfw12345", "xfw123456"} {
		_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/sdn/vnets/" + name + "/subnets": say(`{"data":[{"cidr":"192.0.2.0/24","gateway":"192.0.2.254"},{"cidr":"bad"},{"cidr":"198.51.100.0/24"}]}`),
		})
		subs, err := c.ListSDNSubnets(t.Context(), name)
		if err != nil || len(subs) != 3 {
			t.Fatal(subs, err)
		}
		_, marked := NetworkData(name, "web", "z", nil)["network"].(map[string]any)["gatewayMode"]
		if marked != (name == "xfw12345") {
			t.Errorf("%s: gatewayMode present: %t", name, marked)
		}
		want := map[string]string{"192.0.2.0/24": "192.0.2.254"}
		if marked {
			want["198.51.100.0/24"] = "198.51.100.1"
		}
		for _, sub := range subs {
			if sub.Gateway != want[sub.CIDR] {
				t.Errorf("%s: %s gateway %q", name, sub.CIDR, sub.Gateway)
			}
		}
	}
}

func TestCustomerGatewayClientDNS(t *testing.T) {
	for bridge, wantDNS := range map[string]string{"v12345": "192.0.2.53", "xfw12345": "192.0.2.1"} {
		t.Run(bridge, func(t *testing.T) {
			f, s := newSandboxFake(t)
			s.guestDNS = []string{"192.0.2.54"}
			tpl := egressVM(f, 9000, "vtenant")
			tpl.pool, tpl.cfg["nameserver"] = "pc-templates", "192.0.2.53"
			row, err := s.CreateServer(t.Context(), CreateServerReq{ProjectID: "p1", Name: "web", TemplateVMID: 9000, TemplateNode: "pve1",
				Bridge: bridge, Spec: ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, EgressDeny: true,
				AssignIP: func(context.Context, int) (string, int, string, error) { return "192.0.2.10", 24, "192.0.2.1", nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			id, _ := strconv.Atoi(row.ExternalID)
			vm := f.vms[id]
			if vm.cfg["ipconfig0"] != "ip=192.0.2.10/24,gw=192.0.2.1" || vm.cfg["nameserver"] != wantDNS {
				t.Fatalf("route %v, DNS %v", vm.cfg["ipconfig0"], vm.cfg["nameserver"])
			}
			if got := strings.Join(dnsOpen(vm), ","); got != "tcp "+wantDNS+",udp "+wantDNS {
				t.Fatalf("DNS rules: %s", got)
			}
		})
	}
}
