package pve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestOwnershipAlias(t *testing.T) {
	a := OwnershipAlias("p1", "web-net")
	pid, name, ok := aliasProject(a)
	if !ok || pid != "p1" || name != "web-net" {
		t.Fatalf("round trip: %v %v %v", pid, name, ok)
	}
	if _, _, ok := aliasProject("vmbr0"); ok {
		t.Fatal("foreign alias must not parse")
	}
	if _, _, ok := aliasProject("st:broken"); ok {
		t.Fatal("malformed alias must not parse")
	}
}

func TestFirstHostAndDHCPRange(t *testing.T) {
	_, ipnet, _ := net.ParseCIDR("10.100.5.0/24")
	if gw := firstHost(ipnet); gw != "10.100.5.1" {
		t.Fatalf("gw = %s", gw)
	}
	start, end := dhcpRange(ipnet, "10.100.5.1")
	if start != "10.100.5.10" || end != "10.100.5.254" {
		t.Fatalf("range = %s..%s", start, end)
	}
}

func TestStaticHostRange(t *testing.T) {
	tests := []struct {
		cidr, gateway, first, last string
	}{
		{"10.113.0.0/29", "10.113.0.1", "10.113.0.2", "10.113.0.6"},
		{"10.113.0.0/29", "", "10.113.0.1", "10.113.0.6"},
		{"10.113.0.0/29", "10.113.0.4", "10.113.0.1", "10.113.0.6"},
		{"10.113.0.0/29", "10.113.0.6", "10.113.0.1", "10.113.0.5"},
		{"10.113.0.248/29", "10.113.0.249", "10.113.0.250", "10.113.0.254"},
		{"10.113.0.0/30", "10.113.0.1", "10.113.0.2", "10.113.0.2"},
		{"10.113.0.252/30", "10.113.0.254", "10.113.0.253", "10.113.0.253"},
		{"10.113.0.0/28", "10.113.0.1", "10.113.0.10", "10.113.0.14"},
		{"10.113.0.240/28", "10.113.0.241", "10.113.0.250", "10.113.0.254"},
		{"10.113.0.128/25", "10.113.0.129", "10.113.0.138", "10.113.0.254"},
		{"10.113.0.0/24", "10.113.0.10", "10.113.0.11", "10.113.0.254"},
		{"10.113.0.0/16", "10.113.0.1", "10.113.0.10", "10.113.255.254"},
		{"255.255.255.248/29", "255.255.255.249", "255.255.255.250", "255.255.255.254"},
		{"0.0.0.0/0", "0.0.0.1", "0.0.0.10", "255.255.255.254"},
		{"10.113.0.0/31", "", "", ""},
		{"10.113.0.1/32", "", "", ""},
		{"2001:db8::/64", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.cidr+"/gateway="+tt.gateway, func(t *testing.T) {
			_, ipnet, err := net.ParseCIDR(tt.cidr)
			if err != nil {
				t.Fatal(err)
			}
			first, last := staticHostRange(ipnet, tt.gateway)
			if first != tt.first || last != tt.last {
				t.Fatalf("range = %q..%q, want %q..%q", first, last, tt.first, tt.last)
			}
			if first != "" && (!ipnet.Contains(net.ParseIP(first)) || !ipnet.Contains(net.ParseIP(last))) {
				t.Fatal("range escapes its subnet")
			}
		})
	}
	for _, ipnet := range []*net.IPNet{nil, {IP: net.IPv4(10, 0, 0, 1), Mask: net.IPMask{255, 0, 255, 0}}} {
		if first, last := staticHostRange(ipnet, ""); first != "" || last != "" {
			t.Errorf("invalid subnet: %q..%q", first, last)
		}
	}
}

func TestDHCPRangeKeepsMinimum(t *testing.T) {
	for _, cidr := range []string{"10.113.0.0/29", "10.113.0.0/30", "10.113.0.0/31", "10.113.0.1/32", "2001:db8::/64"} {
		_, ipnet, _ := net.ParseCIDR(cidr)
		if first, last := dhcpRange(ipnet, ""); first != "" || last != "" {
			t.Errorf("%s: unexpected DHCP range %q..%q", cidr, first, last)
		}
	}
	for _, tt := range []struct{ cidr, first, last string }{
		{"10.113.0.240/28", "10.113.0.250", "10.113.0.254"},
		{"10.113.0.128/25", "10.113.0.138", "10.113.0.254"},
		{"10.113.0.0/16", "10.113.0.10", "10.113.255.254"},
	} {
		_, ipnet, _ := net.ParseCIDR(tt.cidr)
		if first, last := dhcpRange(ipnet, firstHost(ipnet)); first != tt.first || last != tt.last {
			t.Errorf("%s: DHCP range %q..%q, want %s..%s", tt.cidr, first, last, tt.first, tt.last)
		}
	}
}

func TestCreateNetworkStagesVnetAndSubnet(t *testing.T) {
	var gotVnet map[string]string
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			// The VNI max spans zones: a per-project EVPN zone's vnet counts too.
			fmt.Fprint(w, `{"data":[{"vnet":"vabc12","zone":"overlay","tag":100005,"alias":"st:p2:other"},{"vnet":"vdef34","zone":"pzzzzzz1","tag":100009,"alias":"st:p3:x"}]}`)
		},
		"POST /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			gotVnet = map[string]string{}
			for k := range r.PostForm {
				gotVnet[k] = r.PostFormValue(k)
			}
			fmt.Fprint(w, `{"data":null}`)
		},
	})
	srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	// Register subnet handler via a wrapping fake is awkward — instead assert via
	// the vnet form and let subnet POST 500 (fake has no route) to exercise rollback.
	_, err := srv.CreateNetwork(context.Background(), CreateNetworkReq{
		ProjectID: "p1", Name: "web", Zone: ZoneConfig{Key: "overlay", Kind: "evpn"},
		CIDR: "10.100.0.0/24", DHCP: true, SNAT: true,
	})
	if err == nil {
		t.Fatal("expected subnet-create failure from the fake")
	}
	if gotVnet["zone"] != "overlay" || gotVnet["alias"] != "st:p1:web" {
		t.Fatalf("vnet form = %v", gotVnet)
	}
	if gotVnet["tag"] != "100010" { // cluster-wide maxTag 100009 + 1
		t.Fatalf("tag = %v", gotVnet["tag"])
	}
}

// F49: a VLAN zone has no DHCP and no SNAT of Proxmox's, so the subnet is written with neither, whatever was asked;
// the gateway stays as the address the site's router holds.
func TestCreateNetworkVLANZoneWritesNoDHCPNoSNAT(t *testing.T) {
	for kind, want := range map[string]string{"vlan": "", "simple": "start-address=10.100.0.10,end-address=10.100.0.254"} {
		var sub url.Values
		mux := http.NewServeMux()
		mux.HandleFunc("GET /api2/json/cluster/sdn/vnets", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) })
		mux.HandleFunc("POST /api2/json/cluster/sdn/vnets", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":null}`) })
		mux.HandleFunc("POST /api2/json/cluster/sdn/vnets/{vnet}/subnets", func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			sub = r.PostForm
			fmt.Fprint(w, `{"data":null}`)
		})
		ts := httptest.NewServer(mux)
		defer ts.Close()
		c, err := New(Config{APIURL: ts.URL, TokenID: "test@pve!test", Secret: "fake"})
		if err != nil {
			t.Fatal(err)
		}
		res, err := (&Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}).CreateNetwork(context.Background(), CreateNetworkReq{
			ProjectID: "p1", Name: "web", Zone: ZoneConfig{Key: "z", Kind: kind, VlanMin: 3900, VlanMax: 3999}, CIDR: "10.100.0.0/24", DHCP: true, SNAT: true,
		})
		if err != nil || res.Gateway != "10.100.0.1" || sub.Get("gateway") != "10.100.0.1" {
			t.Fatalf("%s: %+v %v, subnet %v", kind, res, err, sub)
		}
		if sub.Get("dhcp-range") != want || (sub.Get("snat") == "1") != (kind != "vlan") {
			t.Fatalf("%s: subnet form %v", kind, sub)
		}
	}
}

func TestNetworkSyncProviderFiltersByAlias(t *testing.T) {
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"zone":"overlay","type":"simple","dhcp":"dnsmasq"}]}`)
		},
		"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[
				{"vnet":"vaaa11","zone":"overlay","alias":"st:p1:web"},
				{"vnet":"vbbb22","zone":"overlay","alias":"st:p2:other"},
				{"vnet":"vmgmt","zone":"overlay","alias":"ops managed"}
			]}`)
		},
		"GET /api2/json/cluster/sdn/vnets/vaaa11/subnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"subnet":"overlay-10.100.0.0-24","cidr":"10.100.0.0/24","gateway":"10.100.0.1","snat":1,"dhcp-range":[{"start-address":"10.100.0.10","end-address":"10.100.0.254"}]}]}`)
		},
	})
	srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	rs, err := srv.NetworkSyncProvider("pve", "p1").List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].ExternalID != "vaaa11" {
		t.Fatalf("rows = %+v", rs)
	}
	netMap := rs[0].Data["network"].(map[string]any)
	if netMap["name"] != "web" || netMap["cidr"] != "10.100.0.0/24" || netMap["snat"] != true || netMap["dhcp"] != true {
		t.Fatalf("network = %v", netMap)
	}
}

func TestEnsureZoneIdempotent(t *testing.T) {
	created := 0
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"zone":"overlay","type":"evpn"}]}`)
		},
		"POST /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			created++
			fmt.Fprint(w, `{"data":null}`)
		},
	})
	srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	if err := srv.EnsureZone(context.Background(), ZoneConfig{Key: "overlay", Kind: "evpn"}); err != nil {
		t.Fatal(err)
	}
	if created != 0 {
		t.Fatal("existing zone must not be re-created")
	}
}

func TestZoneIDFor(t *testing.T) {
	re := regexp.MustCompile(`^p[0-9a-z]{7}$`)
	seen := map[string]string{}
	for _, pid := range []string{"6a46b1464d44db697643c5f7", "6a46b1464d44db697643c5f8", "p1", ""} {
		id := ZoneIDFor(pid)
		if !re.MatchString(id) {
			t.Fatalf("ZoneIDFor(%q) = %q, want p+7 base36 (8 chars)", pid, id)
		}
		if ZoneIDFor(pid) != id {
			t.Fatalf("ZoneIDFor(%q) not deterministic", pid)
		}
		if prev, dup := seen[id]; dup {
			t.Fatalf("ZoneIDFor collision %q/%q -> %s", prev, pid, id)
		}
		seen[id] = pid
	}
}

func TestIsolationRules(t *testing.T) {
	const pool, comment = "10.100.0.0/16", isolationComment
	if got, want := isolationRules(pool, nil, nil, comment), []FirewallRule{
		{Type: "forward", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
	}; !reflect.DeepEqual(got, want) {
		t.Fatalf("no blocked: got %+v", got)
	}
	got := isolationRules(pool, []string{"192.0.2.0/24", "198.51.100.0/24"}, nil, comment)
	want := []FirewallRule{
		{Type: "forward", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
		{Type: "forward", Action: "DROP", Source: pool, Dest: "192.0.2.0/24,198.51.100.0/24", Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: pool, Dest: "192.0.2.0/24,198.51.100.0/24", Enable: 1, Comment: comment},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// The sandbox networks are dropped both ways: tenants to the workers (kubelet, VXLAN), and the
// workers to the tenants and the management networks they would otherwise reach through an exit
// node's SNAT.
func TestIsolationRulesSandbox(t *testing.T) {
	const pool, comment = "10.100.0.0/16", isolationComment
	got := isolationRules(pool, []string{"192.0.2.0/24"}, []string{"10.110.0.0/24", "10.111.0.0/24"}, comment)
	want := []FirewallRule{
		{Type: "forward", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
		{Type: "forward", Action: "DROP", Source: pool, Dest: "192.0.2.0/24,10.110.0.0/24,10.111.0.0/24", Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: pool, Dest: "192.0.2.0/24,10.110.0.0/24,10.111.0.0/24", Enable: 1, Comment: comment},
		{Type: "forward", Action: "DROP", Source: "10.110.0.0/24,10.111.0.0/24", Dest: pool + ",192.0.2.0/24", Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: "10.110.0.0/24,10.111.0.0/24", Dest: pool + ",192.0.2.0/24", Enable: 1, Comment: comment},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	// Nothing blocked but a sandbox: still both directions.
	got = isolationRules(pool, nil, []string{"10.110.0.0/24"}, comment)
	if len(got) != 6 || got[2].Dest != "10.110.0.0/24" || got[4].Source != "10.110.0.0/24" || got[4].Dest != pool {
		t.Fatalf("sandbox without blocked: %+v", got)
	}
}

// The endpoints the workers' VM firewall opens (here the build bucket on a management network, as on the lab) are
// accepted over TCP above the sandbox DROP, so the DROP no longer undoes the VM firewall; bad entries are skipped.
func TestIsolationRulesSandboxEndpoints(t *testing.T) {
	const pool, comment = "10.100.0.0/16", isolationComment
	got := isolationRules(pool, []string{"10.88.0.0/24"}, []string{"10.110.0.0/24"}, comment,
		"10.88.0.41:9000", "10.89.0.227:443", "10.88.0.41:9000", "bucket:9000", "[::1]:443", "10.88.0.10")
	acc := func(typ, dest, port string) FirewallRule {
		return FirewallRule{Type: typ, Action: "ACCEPT", Proto: "tcp", Source: "10.110.0.0/24", Dest: dest, DPort: port, Enable: 1, Comment: comment}
	}
	want := []FirewallRule{
		{Type: "forward", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: pool, Dest: pool, Enable: 1, Comment: comment},
		{Type: "forward", Action: "DROP", Source: pool, Dest: "10.88.0.0/24,10.110.0.0/24", Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: pool, Dest: "10.88.0.0/24,10.110.0.0/24", Enable: 1, Comment: comment},
		acc("forward", "10.88.0.41", "9000"), acc("in", "10.88.0.41", "9000"),
		acc("forward", "10.89.0.227", "443"), acc("in", "10.89.0.227", "443"),
		{Type: "forward", Action: "DROP", Source: "10.110.0.0/24", Dest: pool + ",10.88.0.0/24", Enable: 1, Comment: comment},
		{Type: "in", Action: "DROP", Source: "10.110.0.0/24", Dest: pool + ",10.88.0.0/24", Enable: 1, Comment: comment},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	// No sandbox network: nothing to accept.
	if got := isolationRules(pool, nil, nil, comment, "10.88.0.41:9000"); len(got) != 2 {
		t.Fatalf("endpoints without a sandbox network: %+v", got)
	}
}

// The reconcile writes the endpoint ACCEPTs with their port, the gate reads them back, and a changed endpoint is a
// different rule set (sameRule compares proto and port), so the next reconcile rewrites it.
func TestReconcileIsolationSandboxEndpoints(t *testing.T) {
	ctx := context.Background()
	opts := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/firewall/options": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":{"enable":1}}`)
		},
	}
	sbx := []string{"10.110.0.0/24"}
	srv, rules, _ := isolationFakeNodes(t, nil, opts)
	if err := srv.ReconcileIsolation(ctx, "p1", "10.100.0.0/16", nil, sbx, "10.88.0.41:9000"); err != nil {
		t.Fatal(err)
	}
	var accepts []string
	for _, r := range *rules {
		if r.Action == "ACCEPT" && r.Comment == isolationComment {
			accepts = append(accepts, r.Type+" "+r.Proto+" "+r.Source+" "+r.Dest+":"+r.DPort)
		}
	}
	if want := []string{"forward tcp 10.110.0.0/24 10.88.0.41:9000", "in tcp 10.110.0.0/24 10.88.0.41:9000"}; !reflect.DeepEqual(accepts, want) {
		t.Fatalf("accepts %v, want %v", accepts, want)
	}
	if err := srv.CheckSandboxIsolation(ctx, "10.100.0.0/16", nil, sbx, "10.88.0.41:9000"); err != nil {
		t.Fatalf("gate on the rules in place: %v", err)
	}
	if err := srv.CheckSandboxIsolation(ctx, "10.100.0.0/16", nil, sbx, "10.88.0.41:9001"); err == nil {
		t.Fatal("another port: the gate passed")
	}
	if err := srv.CheckSandboxIsolation(ctx, "10.100.0.0/16", nil, sbx); err == nil {
		t.Fatal("an ACCEPT nobody asked for: the gate passed")
	}
	if err := srv.ReconcileIsolation(ctx, "p1", "10.100.0.0/16", nil, sbx, "10.88.0.41:9001"); err != nil {
		t.Fatal(err)
	}
	if err := srv.CheckSandboxIsolation(ctx, "10.100.0.0/16", nil, sbx, "10.88.0.41:9001"); err != nil {
		t.Fatalf("after the endpoint moved: %v", err)
	}
}

// Only a management-side endpoint is opened: one in the tenant pool or an operator-blocked range is refused.
func TestReconcileIsolationRefusesTenantEndpoints(t *testing.T) {
	opts := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/firewall/options": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":{"enable":1}}`)
		},
	}
	srv, rules, _ := isolationFakeNodes(t, nil, opts)
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", []string{"10.120.0.0/24"}, []string{"10.110.0.0/24"},
		"10.88.0.41:9000", "10.100.7.9:443", "10.120.0.5:22"); err != nil {
		t.Fatal(err)
	}
	var accepts []string
	for _, r := range *rules {
		if r.Action == "ACCEPT" && r.Comment == isolationComment {
			accepts = append(accepts, r.Dest+":"+r.DPort)
		}
	}
	if want := []string{"10.88.0.41:9000", "10.88.0.41:9000"}; !reflect.DeepEqual(accepts, want) {
		t.Fatalf("accepts %v, want %v", accepts, want)
	}
}

func TestReconcileIsolationSandbox(t *testing.T) {
	srv, rules, _ := isolationFake(t, nil)
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", []string{"2001:db8::/64"}, []string{"10.110.0.5/24", "10.110.0.0/24"}); err != nil {
		t.Fatal(err)
	}
	var drops []string
	for _, r := range *rules {
		if r.Action == "DROP" {
			drops = append(drops, r.Type+" "+r.Source+" "+r.Dest)
		}
	}
	want := []string{
		"forward 10.100.0.0/16 10.100.0.0/16", "in 10.100.0.0/16 10.100.0.0/16",
		"forward 10.100.0.0/16 192.0.2.0/24,10.110.0.0/24", "in 10.100.0.0/16 192.0.2.0/24,10.110.0.0/24",
		"forward 10.110.0.0/24 10.100.0.0/16,192.0.2.0/24", "in 10.110.0.0/24 10.100.0.0/16,192.0.2.0/24",
	}
	if !reflect.DeepEqual(drops, want) {
		t.Fatalf("drops:\n%s\nwant:\n%s", strings.Join(drops, "\n"), strings.Join(want, "\n"))
	}
	// The fake's management network is 192.0.2.0/24; 198.51.100.0/24 is an operator-blocked one.
	for _, bad := range [][]string{{"10.100.7.0/24"}, {"10.0.0.0/8"}, {"not-a-cidr"}, {"fd00::/64"},
		{"192.0.0.0/16"}, {"192.0.2.128/25"}, {"198.51.100.0/24"}} {
		srv, rules, writes := isolationFake(t, nil)
		if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", []string{"198.51.100.0/24"}, bad); err == nil {
			t.Fatalf("sandboxCidrs %v accepted", bad)
		}
		if *writes != 0 || len(*rules) != 0 {
			t.Fatalf("sandboxCidrs %v: %d writes before the refusal", bad, *writes)
		}
	}
}

// isolationFake is a cluster with two vnets of p1, one of p2 and a firewall rule list
// behaving like PVE's (a new rule lands on top, positions renumber); the management
// network comes from the node's bridge.
func isolationFake(t *testing.T, rules []FirewallRule) (*Service, *[]FirewallRule, *int) {
	return isolationFakeNodes(t, rules, nil)
}

// isolationFakeNodes adds cluster members and overrides routes.
func isolationFakeNodes(t *testing.T, rules []FirewallRule, extra map[string]func(http.ResponseWriter, *http.Request), members ...string) (*Service, *[]FirewallRule, *int) {
	writes := 0
	renumber := func() {
		for i := range rules {
			rules[i].Pos = i
		}
	}
	renumber()
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/status": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[`+strings.Join(append([]string{`{"type":"node","name":"pve1","ip":"192.0.2.11"}`}, members...), ",")+`]}`)
		},
		"GET /api2/json/nodes/pve1/network": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"iface":"vmbr0","address":"192.0.2.11","gateway":"192.0.2.1","cidr":"192.0.2.11/24"},
				{"iface":"vmbr1","cidr":"203.0.113.5/24"}]}`)
		},
		"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[
				{"vnet":"vaaa11","zone":"overlay","alias":"st:p1:web"},
				{"vnet":"vbbb22","zone":"overlay","alias":"st:p1:db"},
				{"vnet":"vccc33","zone":"overlay","alias":"st:p2:other"}
			]}`)
		},
		"GET /api2/json/cluster/sdn/vnets/vaaa11/subnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"cidr":"10.100.1.0/24"}]}`)
		},
		"GET /api2/json/cluster/sdn/vnets/vbbb22/subnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"cidr":"10.100.0.0/24"}]}`)
		},
		"GET /api2/json/cluster/firewall/rules": func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"data": append([]FirewallRule{}, rules...)}) // no rule is [], not null
		},
		"POST /api2/json/cluster/firewall/rules": func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			if len(r.PostFormValue("source")) > 512 || len(r.PostFormValue("dest")) > 512 {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"errors":{"source":"value may only be 512 characters long"},"data":null}`)
				return
			}
			writes++
			rules = append([]FirewallRule{{
				Type: r.PostFormValue("type"), Action: r.PostFormValue("action"), Source: r.PostFormValue("source"),
				Dest: r.PostFormValue("dest"), Comment: r.PostFormValue("comment"), Enable: map[string]int{"1": 1}[r.PostFormValue("enable")],
				Proto: r.PostFormValue("proto"), DPort: r.PostFormValue("dport"),
			}}, rules...)
			renumber()
			fmt.Fprint(w, `{"data":null}`)
		},
	}
	for pos := range 200 {
		routes["DELETE /api2/json/cluster/firewall/rules/"+strconv.Itoa(pos)] = func(w http.ResponseWriter, r *http.Request) {
			writes++
			rules = slices.Delete(rules, pos, pos+1)
			renumber()
			fmt.Fprint(w, `{"data":null}`)
		}
	}
	maps.Copy(routes, extra)
	_, c := fakePVE(t, routes)
	return &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}, &rules, &writes
}

// blanketGateway is a project's rule set up to v0.19.0: its subnets reached every port of their own gateways.
func blanketGateway(projectID, own string) []FirewallRule {
	c := isolationComment + ":" + projectID
	return []FirewallRule{
		{Type: "forward", Action: "ACCEPT", Source: own, Dest: own, Enable: 1, Comment: c},
		{Type: "in", Action: "ACCEPT", Source: own, Dest: own, Enable: 1, Comment: c},
	}
}

// A gateway address is an address of the node: of the node's ports a project reaches DNS and DHCP on its own gateways,
// and ping. Its machines reach each other on every port, which is the forward chain.
func TestProjectReachesOnlyGatewayServices(t *testing.T) {
	const vm, gw, gw2 = "10.100.1.10", "10.100.1.1", "10.100.0.1"
	sandbox := []string{"10.110.0.0/24"}
	rules := append(projectIsolationRules("p1", []string{"10.100.0.0/24", "10.100.1.0/24"}),
		isolationRules("10.100.0.0/16", []string{"192.0.2.0/24", "198.51.100.0/24"}, sandbox, isolationComment, "192.0.2.41:9000")...)
	for _, c := range []struct {
		chain string
		packet
		want string
	}{
		{"in", packet{"DNS", vm, gw, "udp", 53}, "allow"},
		{"in", packet{"DNS over TCP", vm, gw, "tcp", 53}, "allow"},
		{"in", packet{"DHCP renewal", vm, gw, "udp", 67}, "allow"},
		{"in", packet{"ping", vm, gw, "icmp", 0}, "allow"},
		{"in", packet{"ping, the project's other gateway", vm, gw2, "icmp", 0}, "allow"},
		{"in", packet{"DNS, another project's gateway", vm, "10.100.9.1", "udp", 53}, "drop"},
		{"in", packet{"ping, another project's gateway", vm, "10.100.9.1", "icmp", 0}, "drop"},
		{"in", packet{"DNS, a management address", vm, "192.0.2.11", "udp", 53}, "drop"},
		{"in", packet{"API, a management address", vm, "192.0.2.11", "tcp", 8006}, "drop"},
		{"in", packet{"DNS, a blocked network", vm, "198.51.100.1", "udp", 53}, "drop"},
		{"in", packet{"DNS, the sandbox gateway", vm, "10.110.0.1", "udp", 53}, "drop"},
		{"in", packet{"DNS, from a sandbox machine", "10.110.0.10", gw, "udp", 53}, "drop"},
		// No rule of the portal decides an address request: a machine without an address sends it as 0.0.0.0.
		{"in", packet{"DHCP request", "0.0.0.0", "255.255.255.255", "udp", 67}, "pass"},
		{"forward", packet{"machine to machine", vm, "10.100.0.10", "tcp", 8006}, "allow"},
		{"forward", packet{"machine to machine", vm, "10.100.0.10", "udp", 4789}, "allow"},
		{"forward", packet{"another project's machine", vm, "10.100.9.10", "tcp", 22}, "drop"},
		{"forward", packet{"internet", vm, "1.1.1.1", "tcp", 443}, "pass"},
	} {
		if got := hostChain(rules, c.chain, c.packet); got != c.want {
			t.Errorf("%s: %s (%s %d to %s): %s, want %s", c.chain, c.what, c.proto, c.port, c.dst, got, c.want)
		}
	}
	for _, g := range []string{gw, gw2} {
		for _, port := range []int{22, 111, 3128, 4444, 5900, 8006, 60000} {
			for _, proto := range []string{"tcp", "udp"} {
				if got := hostChain(rules, "in", packet{"", vm, g, proto, port}); got != "drop" {
					t.Errorf("%s %d on %s: %s, want drop", proto, port, g, got)
				}
			}
		}
	}
}

// afterWrite calls check after every request to PVE that is not a read.
type afterWrite struct {
	http.RoundTripper
	check func(string)
}

func (a afterWrite) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := a.RoundTripper.RoundTrip(r)
	if r.Method != http.MethodGet {
		a.check(r.Method)
	}
	return resp, err
}

// A project made before the rule gets it from the next reconcile: the exact list, with the sandbox and blocked rules and
// the ones made by hand where they were, and after no single write is wanted traffic without its ACCEPT.
func TestReconcileIsolationNarrowsTheGatewayOfAnExistingProject(t *testing.T) {
	const own, pool, vm = "10.100.0.0/24,10.100.1.0/24", "10.100.0.0/16", "10.100.1.10"
	blocked, sandbox := []string{"198.51.100.0/24"}, []string{"10.110.0.0/24"}
	drops := isolationRules(pool, []string{"192.0.2.0/24", "198.51.100.0/24"}, sandbox, isolationComment, "192.0.2.41:9000")
	ntp := FirewallRule{Type: "in", Action: "ACCEPT", Proto: "udp", Source: pool, DPort: "123", Enable: 1, Comment: "ops ntp"}
	ssh := FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", Source: "192.0.2.0/24", DPort: "22", Enable: 1, Comment: "ops ssh"}
	p2 := blanketGateway("p2", "10.100.5.0/24")
	before := blanketGateway("p1", own)
	srv, rules, writes := isolationFake(t, slices.Concat([]FirewallRule{ntp}, before, p2, drops, []FirewallRule{ssh}))
	srv.C.http.Transport = afterWrite{cmp.Or(srv.C.http.Transport, http.DefaultTransport), func(method string) {
		for _, p := range []packet{{"DNS", vm, "10.100.1.1", "udp", 53}, {"DNS over TCP", vm, "10.100.1.1", "tcp", 53},
			{"DHCP renewal", vm, "10.100.1.1", "udp", 67}, {"ping", vm, "10.100.1.1", "icmp", 0}} {
			if got := hostChain(*rules, "in", p); got != "allow" {
				t.Errorf("write %d (%s): %s is %s", *writes, method, p.what, got)
			}
		}
		if got := hostChain(*rules, "forward", packet{"", vm, "10.100.0.10", "tcp", 5432}); got != "allow" {
			t.Errorf("write %d (%s): machine to machine is %s", *writes, method, got)
		}
	}}
	reconcile := func() {
		t.Helper()
		if err := srv.ReconcileIsolation(context.Background(), "p1", pool, blocked, sandbox, "192.0.2.41:9000"); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	gw := func(proto, dport string) FirewallRule {
		return FirewallRule{Type: "in", Action: "ACCEPT", Proto: proto, Source: own, Dest: own, DPort: dport, Enable: 1, Comment: isolationComment + ":p1"}
	}
	want := slices.Concat([]FirewallRule{gw("icmp", ""), gw("tcp", "53"), gw("udp", "53,67"), ntp, before[0]}, p2, drops, []FirewallRule{ssh})
	if !slices.EqualFunc(*rules, want, sameLiveRule) {
		t.Fatalf("rules:\n%+v\nwant:\n%+v", *rules, want)
	}
	if *writes != 4 {
		t.Errorf("%d writes, want 3 rules in and 1 out", *writes)
	}
	reconcile()
	if *writes != 4 {
		t.Errorf("%d writes on an up-to-date rule set", *writes-4)
	}
}

// The provider's address range may change while a project keeps a network of the former one. No provider-wide DROP names
// that network, so the project's own rules close its gateway, on the path of the sync, with no moment without DNS.
func TestReconcileIsolationInventoryClosesTheGatewayOfARetainedNetwork(t *testing.T) {
	const pool, oldVM, newVM, oldGW, newGW = "10.60.0.0/16", "10.100.1.10", "10.60.1.10", "10.100.1.1", "10.60.1.1"
	drops := isolationRules(pool, []string{"192.0.2.0/24"}, nil, isolationComment)
	for _, cidrs := range [][]string{{"10.100.1.0/24"}, {"10.100.1.0/24", "10.60.1.0/24"}} {
		srv, rules, writes := isolationFakeNodes(t, append(blanketGateway("p1", strings.Join(cidrs, ",")), drops...), map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/sdn/vnets/vbbb22/subnets": func(w http.ResponseWriter, _ *http.Request) {
				if len(cidrs) == 1 {
					fmt.Fprint(w, `{"data":[]}`)
				} else {
					fmt.Fprint(w, `{"data":[{"cidr":"10.60.1.0/24"}]}`)
				}
			},
		})
		paths := [][2]string{{oldVM, oldGW}}
		if len(cidrs) > 1 {
			paths = append(paths, [][2]string{{newVM, newGW}, {oldVM, newGW}, {newVM, oldGW}}...)
		}
		wanted := func(when string) {
			for _, p := range paths {
				for _, k := range []packet{{"DNS", p[0], p[1], "udp", 53}, {"DNS over TCP", p[0], p[1], "tcp", 53},
					{"DHCP renewal", p[0], p[1], "udp", 67}, {"ping", p[0], p[1], "icmp", 0}} {
					if got := hostChain(*rules, "in", k); got != "allow" {
						t.Errorf("%v, %s: %s from %s to %s is %s", cidrs, when, k.what, p[0], p[1], got)
					}
				}
			}
		}
		srv.C.http.Transport = afterWrite{cmp.Or(srv.C.http.Transport, http.DefaultTransport), func(m string) { wanted("after a " + m) }}
		reconcile := func() {
			t.Helper()
			if err := srv.ReconcileIsolationInventory(context.Background(), "p1", pool, nil, nil, cidrs); err != nil {
				t.Fatal(err)
			}
			wanted("reconciled")
			for _, p := range paths {
				for _, port := range []int{1, 22, 52, 54, 66, 68, 111, 3128, 8006, 65535} {
					for _, proto := range []string{"tcp", "udp"} {
						if got := hostChain(*rules, "in", packet{"", p[0], p[1], proto, port}); got != "drop" {
							t.Errorf("%v: %s %d from %s to %s: %s, want drop", cidrs, proto, port, p[0], p[1], got)
						}
					}
				}
				if got := hostChain(*rules, "in", packet{"", p[0], p[1], "tcp", 67}); got != "drop" {
					t.Errorf("%v: tcp 67: %s, want drop", cidrs, got)
				}
			}
		}
		reconcile()
		done := *writes
		reconcile()
		if *writes != done {
			t.Errorf("%v: %d writes on an up-to-date rule set", cidrs, *writes-done)
		}
		// Each rule switched off by hand comes back, on top of the others, and changes no verdict there.
		for i := range *rules {
			if (*rules)[i].Comment == isolationComment+":p1" && (*rules)[i].Action == "DROP" {
				(*rules)[i].Enable = 0
				reconcile()
			}
		}
	}
}

// A rule that still names a subnet the project gave back goes before anything is added: the range may be another
// project's next. One that names only subnets the project has stays until its replacement is in place.
func TestSetProjectIsolationOrderOfWrites(t *testing.T) {
	for _, c := range []struct {
		name, had, first string
	}{
		{"a subnet given back", "10.100.1.0/24,10.100.2.0/24", "DELETE"},
		{"a subnet added", "10.100.1.0/24", "POST"},
	} {
		srv, rules, _ := isolationFake(t, blanketGateway("p1", c.had))
		var methods []string
		srv.C.http.Transport = afterWrite{cmp.Or(srv.C.http.Transport, http.DefaultTransport), func(m string) { methods = append(methods, m) }}
		cidrs := []string{"10.100.1.0/24"}
		if c.first == "POST" {
			cidrs = append(cidrs, "10.100.3.0/24")
		}
		if err := srv.setProjectIsolation(context.Background(), "p1", "10.100.0.0/16", cidrs); err != nil {
			t.Fatal(err)
		}
		want := projectIsolationRules("p1", cidrs)
		slices.Reverse(want)
		if methods[0] != c.first || !slices.EqualFunc(*rules, want, sameLiveRule) {
			t.Errorf("%s: writes %v, rules:\n%+v\nwant:\n%+v", c.name, methods, *rules, want)
		}
	}
}

// One rule names all networks of a project. A delete that stops before the isolation is reconciled, here because Proxmox
// refuses it, leaves the other networks theirs, with no moment without, and the connection with another network too.
func TestRefusedDeleteKeepsTheAccessOfOtherNetworks(t *testing.T) {
	const freed = "10.100.2.0/24"
	all := []string{"10.100.0.0/24", "10.100.1.0/24", freed}
	peer, err := peeringAccepts("p1", []string{"10.100.0.0/24"}, []string{"10.100.7.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	refuse := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }
	for name, run := range map[string]func(*Service) error{
		"subnet":  func(s *Service) error { return s.RemoveSubnet(t.Context(), "p1", "vaaa11", freed) },
		"network": func(s *Service) error { return s.DeleteNetwork(t.Context(), "p1", "vddd44") },
	} {
		subnets := func(cidrs ...string) func(http.ResponseWriter, *http.Request) {
			var subs []SDNSubnet
			for _, c := range cidrs {
				subs = append(subs, SDNSubnet{Subnet: "gone", CIDR: c})
			}
			return func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": subs})
			}
		}
		routes := map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/sdn/vnets/vaaa11/subnets":         subnets(all[1], freed),
			"DELETE /api2/json/cluster/sdn/vnets/vaaa11/subnets/gone": refuse,
		}
		if name == "network" {
			routes["GET /api2/json/cluster/sdn/vnets"] = say(`{"data":[{"vnet":"vaaa11","zone":"overlay","alias":"st:p1:web"},
				{"vnet":"vbbb22","zone":"overlay","alias":"st:p1:db"},{"vnet":"vddd44","zone":"overlay","alias":"st:p1:old"}]}`)
			routes["GET /api2/json/cluster/sdn/vnets/vaaa11/subnets"] = subnets(all[1])
			routes["GET /api2/json/cluster/sdn/vnets/vddd44/subnets"] = subnets(freed)
			routes["DELETE /api2/json/cluster/sdn/vnets/vddd44/subnets/gone"] = refuse
		}
		drops := isolationRules("10.100.0.0/16", nil, nil, isolationComment)
		srv, rules, _ := isolationFakeNodes(t, slices.Concat(projectIsolationRules("p1", all), peer, drops), routes)
		srv.C.http.Transport = afterWrite{cmp.Or(srv.C.http.Transport, http.DefaultTransport), func(method string) {
			for _, p := range []packet{{"between networks", "10.100.1.10", "10.100.0.10", "tcp", 5432}, {"to the connected network", "10.100.0.10", "10.100.7.10", "tcp", 443}} {
				if got := hostChain(*rules, "forward", p); got != "allow" {
					t.Errorf("%s, after a %s: %s is %s", name, method, p.what, got)
				}
			}
			if got := hostChain(*rules, "in", packet{"DNS", "10.100.1.10", "10.100.1.1", "udp", 53}); got != "allow" {
				t.Errorf("%s, after a %s: DNS is %s", name, method, got)
			}
		}}
		if err := run(srv); err == nil {
			t.Fatalf("%s: the refused delete went through", name)
		}
		if got := hostChain(*rules, "forward", packet{"", "10.100.2.10", "10.100.0.10", "tcp", 22}); got != "drop" {
			t.Errorf("%s: the freed range still has access: %s", name, got)
		}
		want := slices.Concat(projectIsolationRules("p1", all[:2]), peer, drops)
		if len(*rules) != len(want) || slices.ContainsFunc(want, func(w FirewallRule) bool {
			return !slices.ContainsFunc(*rules, func(r FirewallRule) bool { return sameLiveRule(r, w) })
		}) {
			t.Errorf("%s: rules\n%+v\nwant\n%+v", name, *rules, want)
		}
	}
}

func TestRemoveSubnetLeaseLostAtDelete(t *testing.T) {
	const pool, freed = "10.100.0.0/16", "10.100.2.0/24"
	ctx, lose := context.WithCancel(t.Context())
	defer lose()
	old := []string{"10.100.0.0/24", "10.100.1.0/24", freed}
	var rules *[]FirewallRule
	staged := false
	srv, rules, _ := isolationFakeNodes(t, projectIsolationRules("p1", old), map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/vnets/vaaa11/subnets": func(w http.ResponseWriter, _ *http.Request) {
			subs := []SDNSubnet{{CIDR: old[1]}}
			if !staged {
				subs = append(subs, SDNSubnet{Subnet: "gone", CIDR: freed})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": subs})
		},
		"DELETE /api2/json/cluster/sdn/vnets/vaaa11/subnets/gone": func(w http.ResponseWriter, _ *http.Request) {
			for _, r := range *rules {
				if strings.Contains(r.Source+r.Dest, freed) {
					t.Errorf("staged with stale grant: %+v", r)
				}
			}
			staged = true
			lose()
			fmt.Fprint(w, `{"data":null}`)
		},
	})
	_ = srv.RemoveSubnet(ctx, "p1", "vaaa11", freed)
	if !staged {
		t.Fatal("subnet removal was not staged")
	}
	// Another replica still has the inventory from before the lease was lost.
	if err := srv.ReconcileIsolationInventory(t.Context(), "p1", pool, nil, nil, old); err == nil {
		t.Fatal("stale inventory accepted")
	}
	if err := srv.setProjectIsolation(t.Context(), "p2", pool, []string{freed}); err != nil {
		t.Fatal(err)
	}
	for _, r := range *rules {
		if r.Comment == isolationComment+":p1" && strings.Contains(r.Source+r.Dest, freed) {
			t.Fatalf("reused CIDR still allowed: %+v", r)
		}
	}
}

func TestReconcileIsolationBuildsAndKeepsOrder(t *testing.T) {
	ops := FirewallRule{Type: "in", Action: "ACCEPT", Dest: "10.9.9.9", Comment: "ops"}
	other := projectIsolationRules("p2", []string{"10.100.5.0/24"})[0]
	srv, rules, _ := isolationFake(t, []FirewallRule{ops, other})
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", []string{"198.51.100.0/24"}, nil); err != nil {
		t.Fatal(err)
	}
	const blocked = "192.0.2.0/24,198.51.100.0/24"
	var got []string
	for _, r := range *rules {
		got = append(got, r.Type+" "+r.Action+" "+r.Source+" "+r.Dest+" "+strings.TrimLeft(r.Proto+r.DPort+" ", " ")+r.Comment)
	}
	own := "10.100.0.0/24,10.100.1.0/24"
	want := []string{
		"in ACCEPT " + own + " " + own + " icmp proxcloud:isolation:p1",
		"in ACCEPT " + own + " " + own + " tcp53 proxcloud:isolation:p1",
		"in ACCEPT " + own + " " + own + " udp53,67 proxcloud:isolation:p1",
		"forward ACCEPT " + own + " " + own + " proxcloud:isolation:p1",
		"forward ACCEPT 10.100.5.0/24 10.100.5.0/24 proxcloud:isolation:p2",
		"forward DROP 10.100.0.0/16 10.100.0.0/16 proxcloud:isolation",
		"in DROP 10.100.0.0/16 10.100.0.0/16 proxcloud:isolation",
		"forward DROP 10.100.0.0/16 " + blocked + " proxcloud:isolation",
		"in DROP 10.100.0.0/16 " + blocked + " proxcloud:isolation",
		"in ACCEPT  10.9.9.9 ops",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rules:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A project that kept a network from a former cidrPool names it in the same rule as its networks in the pool. When the DROPs
// are written again the rule goes back above them, wherever in the list the pool's networks are, in a cut list too.
func TestReconcileIsolationKeepsAProjectOnBothSidesOfThePool(t *testing.T) {
	for _, outside := range []int{1, 20, 60} {
		var cidrs []string
		for i := range outside {
			cidrs = append(cidrs, fmt.Sprintf("10.100.%d.0/24", 100+i))
		}
		for i := range 30 {
			cidrs = append(cidrs, fmt.Sprintf("10.60.%d.0/24", 100+i))
		}
		srv, rules, _ := isolationFake(t, projectIsolationRules("p2", cidrs))
		if err := srv.ReconcileIsolation(context.Background(), "p1", "10.60.0.0/16", nil, nil); err != nil {
			t.Fatal(err)
		}
		for _, c := range [][2]string{{"10.60.100.10", "10.60.129.10"}, {"10.60.129.10", "10.60.100.10"}, {"10.60.110.10", "10.100.100.10"}, {"10.100.100.10", "10.60.110.10"}} {
			if got := hostChain(*rules, "forward", packet{"", c[0], c[1], "tcp", 22}); got != "allow" {
				t.Errorf("%d networks outside the pool: %s to %s: %s", outside, c[0], c[1], got)
			}
		}
		if got := hostChain(*rules, "forward", packet{"", "10.60.100.10", "10.60.200.10", "tcp", 22}); got != "drop" {
			t.Errorf("%d networks outside the pool: to another project's network: %s", outside, got)
		}
	}
}

func TestSubnetBudgetIncludesStagedSubnetsAcrossProjectNetworks(t *testing.T) {
	var own []SDNSubnet
	for i := range maxProjectSubnets - 1 {
		own = append(own, SDNSubnet{CIDR: fmt.Sprintf("192.0.2.%d/32", i)})
	}
	pending := SDNSubnet{CIDR: "198.51.100.1/32", State: "deleted"}
	s, _, _ := isolationFakeNodes(t, nil, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/vnets": say(`{"data":[{"vnet":"a","alias":"st:p1:a"},{"vnet":"b","alias":"st:p1:b","state":"new"},{"vnet":"c","alias":"st:p2:c"}]}`),
		"GET /api2/json/cluster/sdn/vnets/a/subnets": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": own})
		},
		"GET /api2/json/cluster/sdn/vnets/b/subnets": func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []SDNSubnet{pending}})
		},
		"GET /api2/json/cluster/sdn/vnets/c/subnets": say(`{"data":[{"cidr":"203.0.113.1/32"}]}`),
	})
	if got, err := s.SubnetCIDRsForCreate(t.Context(), "p1"); err != nil || !slices.Contains(got, "203.0.113.1/32") {
		t.Fatalf("below the limit: %v", err)
	}
	pending.State = "new"
	if _, err := s.SubnetCIDRsForCreate(t.Context(), "p1"); !errors.As(err, new(*ConflictError)) {
		t.Fatalf("at the limit: %v", err)
	}
	if _, err := s.SubnetCIDRsForCreate(t.Context(), "p2"); err != nil {
		t.Fatalf("another project's limit: %v", err)
	}
}

func TestReconcileIsolationIdempotent(t *testing.T) {
	own := "10.100.0.0/24,10.100.1.0/24"
	current := append(projectIsolationRules("p1", strings.Split(own, ",")),
		isolationRules("10.100.0.0/16", []string{"192.0.2.0/24"}, nil, isolationComment)...)
	srv, _, writes := isolationFake(t, current)
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	if *writes != 0 {
		t.Fatalf("%d writes on an up-to-date rule set", *writes)
	}
}

// A rule disabled by hand (enable 0) counts as missing: the next reconcile puts every rule back enabled, in order.
func TestReconcileIsolationRepairsDisabledRules(t *testing.T) {
	own := "10.100.0.0/24,10.100.1.0/24"
	want := append(projectIsolationRules("p1", strings.Split(own, ",")),
		isolationRules("10.100.0.0/16", []string{"192.0.2.0/24"}, nil, isolationComment)...)
	for _, off := range []int{0, 5} { // a project ACCEPT, a provider DROP
		current := slices.Clone(want)
		current[off].Enable = 0
		srv, rules, writes := isolationFake(t, current)
		if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", nil, nil); err != nil {
			t.Fatal(err)
		}
		if *writes == 0 {
			t.Fatalf("rule %d disabled: no write", off)
		}
		if !slices.EqualFunc(*rules, want, sameLiveRule) {
			t.Fatalf("rule %d disabled: rules after the reconcile:\n%+v\nwant:\n%+v", off, *rules, want)
		}
	}
}

// A disabled copy of a project ACCEPT above its enabled twin: the reconcile deletes the disabled copy, not the twin.
func TestReconcileIsolationDisabledAcceptAboveEnabledTwin(t *testing.T) {
	own := "10.100.0.0/24,10.100.1.0/24"
	want := append(projectIsolationRules("p1", strings.Split(own, ",")),
		isolationRules("10.100.0.0/16", []string{"192.0.2.0/24"}, nil, isolationComment)...)
	off := want[0]
	off.Enable = 0
	srv, rules, _ := isolationFake(t, append([]FirewallRule{off}, want...))
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(*rules, want, sameLiveRule) {
		t.Fatalf("rules after the reconcile:\n%+v\nwant:\n%+v", *rules, want)
	}
}

// One portal: a changed pool replaces its own DROPs and leaves no stale ones behind.
func TestReconcileIsolationReplacesOwnRules(t *testing.T) {
	own := "10.100.0.0/24,10.100.1.0/24"
	current := append(projectIsolationRules("p1", strings.Split(own, ",")),
		isolationRules("10.100.0.0/16", []string{"192.0.2.0/24", "198.51.100.0/24"}, nil, isolationComment)...)
	srv, rules, _ := isolationFake(t, current)
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	var drops []string
	for _, r := range *rules {
		if r.Action == "DROP" {
			drops = append(drops, r.Type+" "+r.Dest)
		}
	}
	want := []string{"forward 10.100.0.0/16", "in 10.100.0.0/16", "forward 192.0.2.0/24", "in 192.0.2.0/24"}
	if !reflect.DeepEqual(drops, want) {
		t.Fatalf("drops = %v, want %v", drops, want)
	}
	if (*rules)[0].Action != "ACCEPT" || (*rules)[1].Action != "ACCEPT" {
		t.Fatalf("ACCEPTs fell below the DROPs: %+v", *rules)
	}
}

// Two portals: neither may remove the other's DROPs, whatever their pools.
func TestReconcileIsolationLeavesOtherPortals(t *testing.T) {
	theirs := isolationRules("10.60.0.0/16", []string{"192.0.2.0/24"}, nil, isolationComment+"/other-")
	theirAccept := projectIsolationRules("p9", []string{"10.200.7.0/24"})[0]
	srv, rules, _ := isolationFake(t, append([]FirewallRule{theirAccept}, theirs...))
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range append(theirs, theirAccept) {
		if !slices.ContainsFunc(*rules, func(g FirewallRule) bool { return sameRule(g, r) }) {
			t.Fatalf("rule of another portal is gone: %+v", r)
		}
	}
	if (*rules)[len(*rules)-1].Comment != isolationComment+"/other-" {
		t.Fatalf("rules of the other portal were moved: %+v", *rules)
	}
	srv.PoolPrefix = "pcx-"
	if got := srv.isolationOwner(); got != isolationComment+"/pcx-" {
		t.Fatalf("owner = %q", got)
	}
}

// A dead node must not block a network change, and what only it knew must not lose its DROP.
func TestReconcileIsolationWithNodeDown(t *testing.T) {
	nodeDown := func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "595 No route to host", 595)
	}
	stale := isolationRules("10.100.0.0/16", []string{"192.0.2.0/24", "198.51.100.0/24"}, nil, isolationComment)
	srv, rules, _ := isolationFakeNodes(t, stale, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/nodes/pve2/network": nodeDown,
	}, `{"type":"node","name":"pve2","ip":"192.0.2.12"}`)
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range stale {
		if !slices.ContainsFunc(*rules, func(g FirewallRule) bool { return sameRule(g, r) }) {
			t.Fatalf("DROP went while a node was down: %+v", r)
		}
	}
	if (*rules)[0].Comment != isolationComment+":p1" {
		t.Fatalf("the project's ACCEPTs must still be set: %+v", *rules)
	}

	// No DROPs at all: a partial list beats none.
	srv, rules, _ = isolationFakeNodes(t, nil, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/nodes/pve2/network": nodeDown,
	}, `{"type":"node","name":"pve2","ip":"192.0.2.12"}`)
	if err := srv.ReconcileIsolation(context.Background(), "p1", "10.100.0.0/16", nil, nil); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(*rules, func(g FirewallRule) bool { return g.Action == "DROP" && g.Dest == "192.0.2.0/24" }) {
		t.Fatalf("no DROP for the networks the live nodes know: %+v", *rules)
	}
}

// A rule list that shifts between the read and the delete must not cost another rule.
func TestDeleteClusterRuleByIdentity(t *testing.T) {
	ops := FirewallRule{Type: "in", Action: "ACCEPT", Dest: "10.9.9.9", Comment: "ops"}
	stale := projectIsolationRules("p1", []string{"10.100.1.0/24"})
	srv, rules, _ := isolationFake(t, append([]FirewallRule{ops}, stale...))
	if err := srv.setProjectIsolation(context.Background(), "p1", "10.100.0.0/16", nil); err != nil {
		t.Fatal(err)
	}
	if len(*rules) != 1 || (*rules)[0].Comment != "ops" {
		t.Fatalf("rules = %+v", *rules)
	}
}

func TestEnsureProjectZonePayload(t *testing.T) {
	var got map[string]string
	ctrlCreated := false
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"zone":"overlay","type":"evpn","vrf-vxlan":10000},{"zone":"pother01","type":"evpn","vrf-vxlan":10007}]}`)
		},
		"GET /api2/json/cluster/sdn/controllers": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"controller":"ctl","type":"evpn"}]}`)
		},
		"POST /api2/json/cluster/sdn/controllers": func(w http.ResponseWriter, r *http.Request) {
			ctrlCreated = true
			fmt.Fprint(w, `{"data":null}`)
		},
		"POST /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			got = map[string]string{}
			for k := range r.PostForm {
				got[k] = r.PostFormValue(k)
			}
			fmt.Fprint(w, `{"data":null}`)
		},
	})
	srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	tmpl := ZoneConfig{Key: "overlay", Kind: "evpn", Controller: "tmplctl", ExitNodes: []string{"pve1"}, MTU: 1450}
	z, err := srv.EnsureProjectZone(context.Background(), "p1", tmpl, "ctl")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"zone": ZoneIDFor("p1"), "type": "evpn", "controller": "ctl", "vrf-vxlan": "10008",
		"mtu": "1450", "exitnodes": "pve1", "ipam": "pve",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("zone form = %v\nwant %v", got, want)
	}
	if z.Key != ZoneIDFor("p1") || ctrlCreated {
		t.Fatalf("zone = %+v, ctrlCreated = %v", z, ctrlCreated)
	}
}

// A project's zone whose delete waits for an apply still runs. Made again with other values it would read as somebody's
// edit, and every network change of the site would wait for an operator. A new zone does not take its number either.
func TestEnsureProjectZoneWhileItsDeleteIsStaged(t *testing.T) {
	id := ZoneIDFor("p1")
	const live = `{"zone":"pother01","type":"evpn","vrf-vxlan":10007}`
	running := `{"zone":"` + id + `","type":"evpn","state":"deleted","vrf-vxlan":10009,"controller":"oldctl","mtu":8950,"exitnodes":"pve1","ipam":"pve","mac":"BC:24:11:00:00:01"}`
	for _, tc := range []struct {
		name, project, zones, vnets string
		want                        map[string]string // nil = refused
	}{
		{"its own", "p1", live + "," + running, `{"vnet":"v1","zone":"` + id + `","alias":"st:p1:web","state":"deleted"}`, map[string]string{"zone": id, "type": "evpn",
			"vrf-vxlan": "10009", "controller": "oldctl", "mtu": "8950", "exitnodes": "pve1", "ipam": "pve", "mac": "BC:24:11:00:00:01"}},
		{"another project's", "p2", live + "," + running, "", map[string]string{"zone": ZoneIDFor("p2"), "type": "evpn",
			"vrf-vxlan": "10010", "controller": "ctl", "mtu": "1450", "ipam": "pve"}},
		{"another owner's network in it", "p1", running, `{"vnet":"v1","zone":"` + id + `","alias":"ops","state":"deleted"}`, nil},
		{"another kind of zone", "p1", `{"zone":"` + id + `","type":"vlan","state":"deleted"}`, "", nil},
	} {
		var got map[string]string
		_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("pending") == "1" {
					fmt.Fprint(w, `{"data":[`+tc.zones+`]}`)
				} else {
					fmt.Fprint(w, `{"data":[`+live+`]}`)
				}
			},
			"GET /api2/json/cluster/sdn/vnets":       say(`{"data":[` + tc.vnets + `]}`),
			"GET /api2/json/cluster/sdn/controllers": say(`{"data":[{"controller":"ctl","type":"evpn"}]}`),
			"POST /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				got = map[string]string{}
				for k := range r.PostForm {
					got[k] = r.PostFormValue(k)
				}
				fmt.Fprint(w, `{"data":null}`)
			},
		})
		z, err := (&Service{C: c}).EnsureProjectZone(t.Context(), tc.project, ZoneConfig{Key: "overlay", Kind: "evpn"}, "ctl")
		if tc.want == nil {
			if err == nil || !strings.Contains(err.Error(), "collides") || got != nil {
				t.Errorf("%s: %v, wrote %v", tc.name, err, got)
			}
		} else if err != nil || !reflect.DeepEqual(got, tc.want) || z.Key != tc.want["zone"] || strconv.Itoa(z.VRFVxlan) != tc.want["vrf-vxlan"] {
			t.Errorf("%s: %v, %+v, wrote\n%v\nwant\n%v", tc.name, err, z, got, tc.want)
		}
	}
}

func TestEnsureProjectZoneCollision(t *testing.T) {
	id := ZoneIDFor("p1")
	tests := []struct{ name, zones, vnets string }{
		{"non-evpn zone with our id", `[{"zone":"` + id + `","type":"vlan"}]`, `[]`},
		{"another owner's vnet in it", `[{"zone":"` + id + `","type":"evpn"}]`, `[{"vnet":"vx","zone":"` + id + `","alias":"st:p2:web"}]`},
		{"foreign vnet in it", `[{"zone":"` + id + `","type":"evpn"}]`, `[{"vnet":"vx","zone":"` + id + `","alias":"ops"}]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"data":`+tt.zones+`}`)
				},
				"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"data":`+tt.vnets+`}`)
				},
			})
			srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
			if _, err := srv.EnsureProjectZone(context.Background(), "p1", ZoneConfig{Key: "overlay", Kind: "evpn"}, "ctl"); err == nil || !strings.Contains(err.Error(), "collides") {
				t.Fatalf("err = %v, want a collision", err)
			}
		})
	}
}

func TestDeleteProjectZoneIfEmpty(t *testing.T) {
	id := ZoneIDFor("p1")
	for _, tt := range []struct {
		name, vnets string
		wantGone    bool
	}{
		{"last vnet gone", `[{"vnet":"vx","zone":"overlay","alias":"st:p2:x"}]`, true},
		{"vnet still there", `[{"vnet":"vx","zone":"` + id + `","alias":"st:p1:web"}]`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deleted := false
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"data":`+tt.vnets+`}`)
				},
				"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"data":[{"zone":"`+id+`","type":"evpn"}]}`)
				},
				"GET /api2/json/nodes": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) },
				"DELETE /api2/json/cluster/sdn/zones/" + id: func(w http.ResponseWriter, r *http.Request) {
					deleted = true
					fmt.Fprint(w, `{"data":null}`)
				},
			})
			srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
			gone, err := srv.DeleteProjectZoneIfEmpty(context.Background(), "p1")
			if err != nil || gone != tt.wantGone || deleted != tt.wantGone {
				t.Fatalf("gone=%v deleted=%v err=%v, want %v", gone, deleted, err, tt.wantGone)
			}
		})
	}
}

// TestTeardownProjectNetworks: teardown stages the delete of every vnet the
// project owns (subnet, then vnet), drops its isolation rule once, before, and never touches
// another project's or an operator's vnet.
func TestTeardownProjectNetworks(t *testing.T) {
	var calls []string
	rec := func(s string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, s)
			fmt.Fprint(w, `{"data":null}`)
		}
	}
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/nodes":             func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) },
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) },
		"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[
				{"vnet":"vaaa11","zone":"overlay","alias":"st:p1:web"},
				{"vnet":"vccc33","zone":"overlay","alias":"st:p2:other"},
				{"vnet":"opsnet","zone":"overlay","alias":"ops"}
			]}`)
		},
		"GET /api2/json/cluster/firewall/rules": func(w http.ResponseWriter, r *http.Request) {
			own := `{"pos":0,"type":"forward","action":"ACCEPT","source":"10.100.0.0/24","dest":"10.100.0.0/24","comment":"proxcloud:isolation:p1"},`
			if slices.Contains(calls, "del rule 0") {
				own = ""
			}
			fmt.Fprint(w, `{"data":[`+own+`{"pos":1,"type":"forward","action":"DROP","comment":"proxcloud:isolation"}]}`)
		},
		"DELETE /api2/json/cluster/firewall/rules/0": rec("del rule 0"),
		"GET /api2/json/cluster/sdn/vnets/vaaa11/subnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"subnet":"overlay-10.100.0.0-24","cidr":"10.100.0.0/24"}]}`)
		},
		"DELETE /api2/json/cluster/sdn/vnets/vaaa11/subnets/overlay-10.100.0.0-24": rec("del subnet vaaa11"),
		"DELETE /api2/json/cluster/sdn/vnets/vaaa11":                               rec("del vnet vaaa11"),
	})
	srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	staged, err := srv.TeardownProjectNetworks(context.Background(), "p1")
	if err != nil || !staged {
		t.Fatalf("staged=%v err=%v", staged, err)
	}
	if want := []string{"del rule 0", "del subnet vaaa11", "del vnet vaaa11"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	if staged, err := srv.TeardownProjectNetworks(context.Background(), "p9"); err != nil || staged {
		t.Fatalf("no vnets: staged=%v err=%v, want nothing staged", staged, err)
	}
}

// F49: a subnet written with SNAT and a DHCP range before VLAN zones stopped getting them is still answered as what
// Proxmox does there: neither. The same subnet in a simple zone with DHCP keeps both.
// F2: and in a zone without a DHCP server (a simple zone made without one, an EVPN zone) the range does nothing, so
// the sync answers dhcp false there, which also corrects a row written dhcp true before the create read the zone.
func TestNetworkSyncProviderAnswersVLANZoneWithoutDHCPAndSNAT(t *testing.T) {
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"zone":"pcm1","type":"vlan"},{"zone":"pcm0","type":"simple","dhcp":"dnsmasq"},{"zone":"pc","type":"simple"},{"zone":"ev","type":"evpn"}]}`)
		},
		"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"vnet":"vlan1","zone":"pcm1","alias":"st:p1:old"},{"vnet":"simp1","zone":"pcm0","alias":"st:p1:web"},
				{"vnet":"nodhcp1","zone":"pc","alias":"st:p1:k8s"},{"vnet":"evpn1","zone":"ev","alias":"st:p1:ev"}]}`)
		},
	}
	for _, vnet := range []string{"vlan1", "simp1", "nodhcp1", "evpn1"} {
		routes["GET /api2/json/cluster/sdn/vnets/"+vnet+"/subnets"] = func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"cidr":"10.121.0.0/24","gateway":"10.121.0.1","snat":1,"dhcp-range":[{"start-address":"10.121.0.10","end-address":"10.121.0.254"}]}]}`)
		}
	}
	_, c := fakePVE(t, routes)
	rs, err := (&Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}).NetworkSyncProvider("pve", "p1").List(context.Background())
	if err != nil || len(rs) != 4 {
		t.Fatalf("rows %+v, err %v", rs, err)
	}
	for _, r := range rs {
		n := r.Data["network"].(map[string]any)
		row := n["subnetDetails"].([]any)[0].(map[string]any)
		snat, dhcp := r.ExternalID != "vlan1", r.ExternalID == "simp1"
		if n["snat"] != snat || n["dhcp"] != dhcp || row["snat"] != snat || n["gateway"] != "10.121.0.1" {
			t.Fatalf("%s: network %v", r.ExternalID, n)
		}
	}
}

// A /29 has no DHCP range even when its zone runs DHCP. Only the static zone can serve Go live.
func TestNetworkSyncStaticPool(t *testing.T) {
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"zone":"auto","dhcp":"dnsmasq"},{"zone":"fixed"}]}`)
		},
		"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"vnet":"v1","zone":"auto","alias":"st:p1:auto"},{"vnet":"v2","zone":"fixed","alias":"st:p1:fixed"},{"vnet":"v3","zone":"fixed","alias":"st:p1:mixed"}]}`)
		},
		"GET /api2/json/cluster/sdn/vnets/v3/subnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"cidr":"2001:db8::/64","gateway":"2001:db8::1"},{"cidr":"192.0.2.0/29","gateway":"192.0.2.1"}]}`)
		},
	}
	for _, vnet := range []string{"v1", "v2"} {
		routes["GET /api2/json/cluster/sdn/vnets/"+vnet+"/subnets"] = func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"cidr":"192.0.2.0/29","gateway":"192.0.2.1"}]}`)
		}
	}
	_, c := fakePVE(t, routes)
	s := &Service{C: c}
	ctx := context.Background()
	rows, err := s.NetworkSyncProvider("pve", "p1").List(ctx)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows %+v, err %v", rows, err)
	}
	for _, row := range rows {
		n := row.Data["network"].(map[string]any)
		// IPv4 sorts first for display, even when Proxmox defaults to IPv6.
		details := n["subnetDetails"].([]any)
		v4 := details[0].(map[string]any)
		_, _, _, _, static, err := s.VnetStaticPoolFor(ctx, row.ExternalID, "192.0.2.0/29")
		if err != nil || static != (row.ExternalID != "v1") || v4["staticPool"] != static || n["staticPool"] != (row.ExternalID == "v2") || n["dhcp"] != false {
			t.Errorf("%s: inventory %v, live static pool %v, err %v", row.ExternalID, n, static, err)
		}
		if row.ExternalID == "v3" && details[1].(map[string]any)["staticPool"] != false {
			t.Errorf("IPv6 should not have a static IPv4 pool: %v", details)
		}
	}
}

func TestSubnetDetailWithoutStaticPool(t *testing.T) {
	fixed := SDNZone{Zone: "fixed"}
	for _, n := range []map[string]any{
		SubnetDetail(nil, fixed),
		// Without repair, the first subnet in Proxmox order must work even if a usable one sorts first.
		SubnetDetail([]SDNSubnet{{CIDR: "192.0.2.8/31"}, {CIDR: "192.0.2.0/29"}}, fixed),
		SubnetDetail([]SDNSubnet{{CIDR: "192.0.2.0/29"}}, SDNZone{}), // zone not visible
	} {
		if n["staticPool"] != false {
			t.Errorf("unexpected static pool: %v", n)
		}
	}
}

// F2: the live zone says whether Proxmox hands out addresses; a zone not made yet gets what EnsureZone gives it.
func TestZoneDHCP(t *testing.T) {
	var created url.Values
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"zone":"pc","type":"simple"},{"zone":"pcm0","type":"simple","dhcp":"dnsmasq"}]}`)
		},
		"POST /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			created = r.PostForm
			fmt.Fprint(w, `{"data":null}`)
		},
	})
	srv := &Service{C: c}
	for _, tt := range []struct {
		z    ZoneConfig
		want bool
	}{
		{ZoneConfig{Key: "pc", Kind: "simple"}, false},                // made by hand without DHCP: the config's kind does not say
		{ZoneConfig{Key: "pcm0", Kind: "simple", NoDHCP: true}, true}, // an existing zone is never changed
		{ZoneConfig{Key: "new", Kind: "simple"}, true},
		{ZoneConfig{Key: "new", Kind: "simple", NoDHCP: true}, false},
		{ZoneConfig{Key: "new", Kind: "evpn"}, false},
		{ZoneConfig{Key: "new", Kind: "vlan"}, false},
	} {
		if got, err := srv.ZoneDHCP(context.Background(), tt.z); err != nil || got != tt.want {
			t.Errorf("%+v: %v, %v; want %v", tt.z, got, err, tt.want)
		}
	}
	// EnsureZone and ZoneDHCP agree on a zone not made yet.
	for noDHCP, want := range map[bool]string{false: "dnsmasq", true: ""} {
		created = nil
		if err := srv.EnsureZone(context.Background(), ZoneConfig{Key: "new", Kind: "simple", NoDHCP: noDHCP}); err != nil {
			t.Fatal(err)
		}
		if created.Get("type") != "simple" || created.Get("ipam") != "pve" || created.Get("dhcp") != want {
			t.Errorf("NoDHCP %v: zone form %v", noDHCP, created)
		}
	}
}

// The detail a create and a subnet action write is the sync's: one derivation, from the subnet and the live zone.
func TestNetworkDetailReadsTheLiveZone(t *testing.T) {
	for zone, want := range map[string]bool{`{"zone":"pc","type":"simple"}`: false, `{"zone":"pc","type":"simple","dhcp":"dnsmasq"}`: true} {
		_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[`+zone+`]}`) },
			"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"data":[{"vnet":"v1","zone":"pc","alias":"st:p1:web"}]}`)
			},
			"GET /api2/json/cluster/sdn/vnets/v1/subnets": func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"data":[{"cidr":"10.100.0.0/24","gateway":"10.100.0.1","snat":1,"dhcp-range":[{"start-address":"10.100.0.10","end-address":"10.100.0.254"}]}]}`)
			},
		})
		n, err := (&Service{C: c}).NetworkDetail(context.Background(), "v1")
		if err != nil || n["dhcp"] != want || n["snat"] != true || len(n["subnetDetails"].([]any)) != 1 {
			t.Errorf("%s: %v, %v", zone, n, err)
		}
	}
}

// A project's DROPs of the gateways it may not reach are replaced, never lifted: the new ones stand before an old one goes.
// An ACCEPT that names a subnet the project gave up goes before anything else.
func TestProjectIsolationIsReplacedWithoutAGap(t *testing.T) {
	const pool, kept, added, freed = "10.100.0.0/16", "10.100.1.0/24", "10.100.0.0/24", "10.100.7.0/24"
	comment := isolationComment + ":p1"
	old := append(projectIsolationRules("p1", []string{kept}),
		FirewallRule{Type: "in", Action: "DROP", Source: kept, Dest: "192.0.2.0/24", Enable: 1, Comment: comment},
		FirewallRule{Type: "forward", Action: "ACCEPT", Source: kept + "," + freed, Dest: kept + "," + freed, Enable: 1, Comment: comment})
	var done []string
	rules := slices.Clone(old)
	routes := fakeRoutes{
		"GET /api2/json/cluster/firewall/rules": func(w http.ResponseWriter, _ *http.Request) {
			for i := range rules {
				rules[i].Pos = i
			}
			json.NewEncoder(w).Encode(map[string]any{"data": rules})
		},
		"POST /api2/json/cluster/firewall/rules": func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			done = append(done, "add")
			rules = append([]FirewallRule{{Type: r.PostForm.Get("type"), Action: r.PostForm.Get("action"), Source: r.PostForm.Get("source"),
				Dest: r.PostForm.Get("dest"), Comment: r.PostForm.Get("comment"), Proto: r.PostForm.Get("proto"), DPort: r.PostForm.Get("dport"), Enable: 1}}, rules...)
			fmt.Fprint(w, `{"data":null}`)
		},
	}
	for pos := range 50 {
		routes["DELETE /api2/json/cluster/firewall/rules/"+strconv.Itoa(pos)] = func(w http.ResponseWriter, _ *http.Request) {
			what := "del " + rules[pos].Action
			if strings.Contains(rules[pos].Source, freed) {
				what = "del freed"
			}
			done = append(done, what)
			rules = slices.Delete(rules, pos, pos+1)
			fmt.Fprint(w, `{"data":null}`)
		}
	}
	_, c := fakePVE(t, routes)
	s := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	if err := s.setProjectIsolation(t.Context(), "p1", pool, []string{added, kept}); err != nil {
		t.Fatal(err)
	}
	lastAdd, drop := -1, slices.Index(done, "del DROP")
	for i, d := range done {
		if d == "add" {
			lastAdd = i
		}
	}
	if lastAdd < 0 || drop < lastAdd || done[0] != "del freed" {
		t.Fatalf("order of the writes: %v", done)
	}
	for _, r := range rules {
		if strings.Contains(r.Source, freed) || r.Action == "DROP" && r.Dest == "192.0.2.0/24" {
			t.Errorf("left: %+v", r)
		}
	}
}
