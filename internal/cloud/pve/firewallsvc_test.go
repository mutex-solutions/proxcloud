package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestNicFirewallParams(t *testing.T) {
	cfg := VMConfig{
		"net0":     "virtio=AA:BB:CC:DD:EE:01,bridge=vaaa11",
		"net1":     "virtio=AA:BB:CC:DD:EE:02,bridge=vmbr0,firewall=0",
		"net2":     "virtio=AA:BB:CC:DD:EE:03,bridge=vmbr1,firewall=1",
		"netfoo":   "bridge=x",
		"scsi0":    "local:vm-1-disk-0",
		"memory":   2048,
		"ipconfig": "ip=dhcp",
	}
	want := map[string]string{
		"net0": "virtio=AA:BB:CC:DD:EE:01,bridge=vaaa11,firewall=1",
		"net1": "virtio=AA:BB:CC:DD:EE:02,bridge=vmbr0,firewall=1",
	}
	if got := nicFirewallParams(cfg); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
	if got := nicBridge("virtio=AA,bridge=vaaa11,firewall=1"); got != "vaaa11" {
		t.Fatalf("nicBridge = %q", got)
	}
}

// TestExtraNICKeys: a clone keeps only net0; every other NIC (and its ipconfig)
// is deleted so no inherited public NIC/ipfilter survives into a new server.
func TestExtraNICKeys(t *testing.T) {
	cfg := VMConfig{
		"net0":      "virtio,bridge=vaaa11",
		"net1":      "virtio,bridge=vmbr1,firewall=1",
		"ipconfig1": "ip=203.0.113.5/24,gw=203.0.113.1",
		"net3":      "virtio,bridge=vmbr0",
		"ipconfig0": "ip=dhcp",
		"netfoo":    "bridge=x",
	}
	if got, want := extraNICKeys(cfg), []string{"ipconfig1", "net1", "net3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := extraNICKeys(VMConfig{"net0": "virtio,bridge=v"}); len(got) != 0 {
		t.Fatalf("net0 only: got %v", got)
	}
}

func TestDatacenterFirewallEnabled(t *testing.T) {
	for body, want := range map[string]bool{
		`{"data":{"enable":1,"policy_in":"DROP"}}`: true,
		`{"data":{"enable":0}}`:                    false,
		`{"data":{}}`:                              false, // never set = PVE default off
	} {
		_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/firewall/options": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) },
		})
		got, err := c.DatacenterFirewallEnabled(context.Background())
		if err != nil || got != want {
			t.Fatalf("%s: got %v, %v; want %v", body, got, err, want)
		}
	}
}

// vmFirewallFake serves vm 101 (net0 on vnet vaaa11, net1 on a public bridge)
// with the given ipfilter-net0 entries ("" = no set), recording firewall writes.
func vmFirewallFake(t *testing.T, existing string) (*Service, *[]string) {
	var calls []string
	const vm = "/api2/json/nodes/pve1/qemu/101/firewall"
	rec := func(prefix string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			calls = append(calls, prefix+" "+r.Form.Encode())
			fmt.Fprint(w, `{"data":null}`)
		}
	}
	sets := `{"data":[]}`
	if existing != "" {
		sets = `{"data":[{"name":"ipfilter-net0"},{"name":"other"}]}`
	}
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/nodes/pve1/qemu/101/config": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":{"net0":"virtio=AA,bridge=vaaa11,firewall=1","net1":"virtio=BB,bridge=vmbr9,firewall=1"}}`)
		},
		"GET /api2/json/cluster/sdn/vnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"vnet":"vaaa11","zone":"overlay","alias":"st:p1:web"}]}`)
		},
		"GET /api2/json/cluster/sdn/zones": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"zone":"overlay","type":"evpn"}]}`)
		},
		"GET /api2/json/cluster/sdn/vnets/vaaa11/subnets": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"cidr":"10.100.0.0/24"},{"cidr":"10.100.9.0/24"}]}`)
		},
		"GET " + vm + "/ipset":                  func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, sets) },
		"GET " + vm + "/ipset/ipfilter-net0":    func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, existing) },
		"POST " + vm + "/ipset":                 rec("create"),
		"POST " + vm + "/ipset/ipfilter-net0":   rec("add"),
		"DELETE " + vm + "/ipset/ipfilter-net0": rec("drop"),
		"PUT " + vm + "/options":                rec("options"),
	})
	return &Service{C: c, PoolPrefix: "tp-"}, &calls
}

func TestSecureVM(t *testing.T) {
	tests := []struct {
		name     string
		existing string
		want     []string
	}{
		{"fresh VM: vnet NIC gets its subnets, public NIC none", "", []string{
			"create comment=proxcloud+anti-spoof&name=ipfilter-net0",
			"add cidr=10.100.0.0%2F24",
			"add cidr=10.100.9.0%2F24",
			"options dhcp=1&enable=1&ipfilter=1&macfilter=1&policy_in=DROP&policy_out=ACCEPT",
		}},
		{"set already right: options only", `{"data":[{"cidr":"10.100.9.0/24"},{"cidr":"10.100.0.0/24"}]}`, []string{
			"options dhcp=1&enable=1&ipfilter=1&macfilter=1&policy_in=DROP&policy_out=ACCEPT",
		}},
		{"stale set is rebuilt", `{"data":[{"cidr":"10.100.0.0/24"},{"cidr":"10.200.0.5/32"}]}`, []string{
			"drop force=1",
			"create comment=proxcloud+anti-spoof&name=ipfilter-net0",
			"add cidr=10.100.0.0%2F24",
			"add cidr=10.100.9.0%2F24",
			"options dhcp=1&enable=1&ipfilter=1&macfilter=1&policy_in=DROP&policy_out=ACCEPT",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, calls := vmFirewallFake(t, tt.existing)
			if err := s.SecureVM(context.Background(), "pve1", 101); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(*calls, tt.want) {
				t.Fatalf("calls:\n%v\nwant:\n%v", *calls, tt.want)
			}
		})
	}
}

// groupFake serves the cluster groups and records group/rule creates.
func groupFake(t *testing.T, groups string) (*Service, *[]string) {
	var calls []string
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/firewall/groups": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, groups) },
		"POST /api2/json/cluster/firewall/groups": func(w http.ResponseWriter, r *http.Request) {
			r.ParseForm()
			calls = append(calls, "group "+r.PostFormValue("comment"))
			fmt.Fprint(w, `{"data":null}`)
		},
	})
	return &Service{C: c, PoolPrefix: "tp-"}, &calls
}

func TestEnsureDefaultSecurityGroupExisting(t *testing.T) {
	s, calls := groupFake(t, `{"data":[{"group":"gother","comment":"st:p2:default"},{"group":"gdef1","comment":"st:p1:default"}]}`)
	id, err := s.EnsureDefaultSecurityGroup(context.Background(), "p1", "10.100.0.0/16")
	if err != nil || id != "gdef1" {
		t.Fatalf("id = %q, %v", id, err)
	}
	if len(*calls) != 0 {
		t.Fatalf("an existing default must not be rewritten: %v", *calls)
	}
}

func TestEnsureDefaultSecurityGroupCreates(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch {
		case r.Method == "GET" && r.URL.Path == "/api2/json/cluster/firewall/groups":
			fmt.Fprint(w, `{"data":[{"group":"gweb1","comment":"st:p1:web"},{"group":"gdef9","comment":"st:p2:default"}]}`)
			return
		case r.Method == "POST" && r.URL.Path == "/api2/json/cluster/firewall/groups":
			calls = append(calls, "group "+r.PostFormValue("comment"))
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api2/json/cluster/firewall/groups/g"):
			calls = append(calls, "rule "+r.PostFormValue("type")+" "+r.PostFormValue("action")+" src="+r.PostFormValue("source"))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
		fmt.Fprint(w, `{"data":null}`)
	}))
	t.Cleanup(srv.Close)
	c, err := New(Config{APIURL: srv.URL, TokenID: "proxcloud@pve!t1", Secret: "sec"})
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{C: c, PoolPrefix: "tp-"}
	id, err := s.EnsureDefaultSecurityGroup(context.Background(), "p1", "10.100.0.0/16")
	if err != nil || len(id) != 8 || id[0] != 'g' {
		t.Fatalf("id = %q, %v", id, err)
	}
	want := []string{"group st:p1:default", "rule in ACCEPT src=10.100.0.0/16"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v; want %v", calls, want)
	}
}

func TestDefaultGroupRules(t *testing.T) {
	got := defaultGroupRules("10.100.0.0/16")
	if len(got) != 1 || got[0].Type != "in" || got[0].Action != "ACCEPT" || got[0].Source != "10.100.0.0/16" || got[0].DPort != "" {
		t.Fatalf("rules = %+v", got)
	}
	if got := defaultGroupRules(""); got != nil {
		t.Fatalf("no pool must never emit an any-source ACCEPT: %+v", got)
	}
}

func TestServerSecurityGroups(t *testing.T) {
	const groups = `{"data":[
		{"group":"gweb1","comment":"st:p1:web"},
		{"group":"gdb01","comment":"st:p1:db"},
		{"group":"gfor1","comment":"st:p2:admin"},
		{"group":"gunm1","comment":"hand-made"}
	]}`
	tests := []struct {
		name     string
		refs     []string
		want     []string
		notFound string
	}{
		{"by name", []string{"web"}, []string{"gweb1"}, ""},
		{"by id, deduped", []string{"gdb01", "db", "web"}, []string{"gdb01", "gweb1"}, ""},
		{"another project's group", []string{"web", "admin"}, nil, "admin"},
		{"another project's id", []string{"gfor1"}, nil, "gfor1"},
		{"unmanaged group", []string{"gunm1"}, nil, "gunm1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := groupFake(t, groups)
			got, err := s.ServerSecurityGroups(context.Background(), "p1", tt.refs, "10.100.0.0/16")
			if tt.notFound != "" {
				var nf *SecurityGroupNotFoundError
				if !errors.As(err, &nf) || nf.Ref != tt.notFound {
					t.Fatalf("err = %v; want not-found %q", err, tt.notFound)
				}
				return
			}
			if err != nil || !slices.Equal(got, tt.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

// TestDeleteProjectSecurityGroups: teardown empties and drops only the
// project's own groups.
func TestDeleteProjectSecurityGroups(t *testing.T) {
	var calls []string
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/firewall/groups": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"group":"gaaa","comment":"st:p1:default"},{"group":"gbbb","comment":"st:p2:default"},{"group":"ops","comment":"admin"}]}`)
		},
		"GET /api2/json/cluster/firewall/groups/gaaa": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"data":[{"pos":0,"type":"in","action":"ACCEPT"}]}`)
		},
		"DELETE /api2/json/cluster/firewall/groups/gaaa/0": func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, "del rule gaaa 0")
			fmt.Fprint(w, `{"data":null}`)
		},
		"DELETE /api2/json/cluster/firewall/groups/gaaa": func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, "del group gaaa")
			fmt.Fprint(w, `{"data":null}`)
		},
	})
	srv := &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}
	if err := srv.DeleteProjectSecurityGroups(context.Background(), "p1"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"del rule gaaa 0", "del group gaaa"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// TestFirewallNotEnforcing: the site check of the services sync (rule A9). It answers "" only for a site whose
// datacenter switch is on and whose online nodes all run nftables; a site it could not ask is an error, never "".
func TestFirewallNotEnforcing(t *testing.T) {
	type site struct {
		dc     string            // body of /cluster/firewall/options; "" = the read fails
		nodes  map[string]string // node -> status
		nft    map[string]string // node -> body of its firewall options; absent = the read fails
		want   []string          // what the reason names
		not    []string          // what it must not name
		failed bool
	}
	on, legacy := `{"data":{"nftables":1}}`, `{"data":{}}`
	empty := func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) }
	for name, tc := range map[string]site{
		"enforcing": {dc: `{"data":{"enable":1}}`, nodes: map[string]string{"n1": "online", "n2": "online"}, nft: map[string]string{"n1": on, "n2": on}},
		"the datacenter switch is off": {dc: `{"data":{"enable":0}}`, nodes: map[string]string{"n1": "online"}, nft: map[string]string{"n1": on},
			want: []string{"datacenter firewall is switched off"}, not: []string{"n1"}},
		"the switch was never set": {dc: `{"data":{}}`, nodes: map[string]string{"n1": "online"}, nft: map[string]string{"n1": on},
			want: []string{"datacenter firewall is switched off"}},
		"a node on the legacy firewall": {dc: `{"data":{"enable":1}}`, nodes: map[string]string{"n1": "online", "n2": "online"}, nft: map[string]string{"n1": on, "n2": legacy},
			want: []string{"node n2 ", "legacy iptables"}, not: []string{"datacenter", "n1"}},
		"both": {dc: `{"data":{"enable":0}}`, nodes: map[string]string{"n1": "online"}, nft: map[string]string{"n1": legacy},
			want: []string{"datacenter firewall is switched off", "node n1 "}},
		"an offline node cannot be asked and is skipped": {dc: `{"data":{"enable":1}}`, nodes: map[string]string{"n1": "online", "n2": "offline"}, nft: map[string]string{"n1": on}},
		"the switch cannot be read":                      {nodes: map[string]string{"n1": "online"}, nft: map[string]string{"n1": on}, failed: true},
		"a node cannot be read":                          {dc: `{"data":{"enable":1}}`, nodes: map[string]string{"n1": "online", "n2": "online"}, nft: map[string]string{"n1": on}, failed: true},
		// The switch alone answers: a node that cannot be asked must not keep a site that is off looking enforcing.
		"the switch is off and a node cannot be read": {dc: `{"data":{"enable":0}}`, nodes: map[string]string{"n1": "online", "n2": "online"}, nft: map[string]string{"n1": on},
			want: []string{"datacenter firewall is switched off"}, not: []string{"n1", "n2"}},
	} {
		routes := map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/nodes": func(w http.ResponseWriter, r *http.Request) {
				rows := []string{}
				for n, st := range tc.nodes {
					rows = append(rows, fmt.Sprintf(`{"node":%q,"status":%q}`, n, st))
				}
				fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(rows, ","))
			},
			// No VM, group or set: the reading of missing references finds nothing here (TestFirewallMissingReferences).
			"GET /api2/json/cluster/resources":       empty,
			"GET /api2/json/cluster/firewall/groups": empty,
			"GET /api2/json/cluster/firewall/ipset":  empty,
		}
		if tc.dc != "" {
			routes["GET /api2/json/cluster/firewall/options"] = func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, tc.dc) }
		}
		for n, body := range tc.nft {
			routes["GET /api2/json/nodes/"+n+"/firewall/options"] = func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }
		}
		_, c := fakePVE(t, routes)
		reason, warning, err := c.FirewallNotEnforcing(context.Background())
		if (err != nil) != tc.failed || tc.failed && reason != "" || warning != "" {
			t.Errorf("%s: reason %q, err %v", name, reason, err)
			continue
		}
		if len(tc.want) == 0 && !tc.failed && reason != "" {
			t.Errorf("%s: an enforcing site answers %q", name, reason)
		}
		for _, w := range tc.want {
			if !strings.Contains(reason, w) {
				t.Errorf("%s: %q does not say %q", name, reason, w)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(reason, w) {
				t.Errorf("%s: %q names %q", name, reason, w)
			}
		}
	}
}

// TestFirewallMissingReferences: the third reading of the site check (v0.14.0 spike V9). A VM whose rule list names a
// security group the cluster does not hold stops every firewall update on its node: the site is not enforcing, with
// the node and the VM named. A rule of the product's groups that names a missing IP set is skipped by Proxmox alone:
// a warning, the site stays enforcing. Somebody else's rule that names a missing set changes nothing.
func TestFirewallMissingReferences(t *testing.T) {
	type site struct {
		vms         string            // rows of /cluster/resources?type=vm
		down        bool              // node n2 is offline in /cluster/resources?type=node
		vmRules     map[string]string // "node/vmid" -> body of its rule list; absent = the read fails
		groups      string            // rows of /cluster/firewall/groups
		groupRules  map[string]string // group -> body of its rules; absent = the read fails
		sets        string            // rows of /cluster/firewall/ipset
		groupsLater string            // rows of every later read of /cluster/firewall/groups ("" = groups)
		setsLater   string            // rows of every later read of /cluster/firewall/ipset ("" = sets)
		want, not   []string          // what the reason names / must not name
		warn, quiet []string          // what the warning names / must not name
		failed      bool
	}
	vm := func(node string, id int, name string) string {
		return fmt.Sprintf(`{"type":"qemu","node":%q,"vmid":%d,"name":%q,"status":"running"}`, node, id, name)
	}
	groupRef := func(g string) string { return `{"data":[{"pos":0,"type":"group","action":"` + g + `","enable":1}]}` }
	none := `{"data":[]}`
	// A VM's own rules: only a rule of type "group" names a group (the action of the others is ACCEPT, DROP, ...).
	direct := `{"data":[{"pos":0,"type":"in","action":"ACCEPT","proto":"tcp","dport":"22","enable":1},{"pos":1,"type":"out","action":"DROP","enable":1}]}`
	ours := `{"group":"g1abc","comment":"st:p1:web"},{"group":"sbx12ab0000","comment":"proxcloud:sandbox"},{"group":"other","comment":"an operator's group"}`
	rulesNaming := func(src, dst string) string {
		return fmt.Sprintf(`{"data":[{"pos":0,"type":"in","action":"ACCEPT","proto":"tcp","dport":"22","enable":1},{"pos":1,"type":"in","action":"ACCEPT","source":%q,"dest":%q,"enable":1}]}`, src, dst)
	}
	twoVMs := "[" + vm("n1", 101, "web") + "," + vm("n1", 102, "db") + "," + vm("n2", 201, "app") + "]"
	// later answers first with the first rows and with the later ones ever after (none given: the first again).
	later := func(first, then string) func(http.ResponseWriter, *http.Request) {
		reads := 0
		return func(w http.ResponseWriter, r *http.Request) {
			if reads++; reads > 1 && then != "" {
				first = then
			}
			fmt.Fprintf(w, `{"data":%s}`, first)
		}
	}
	for name, tc := range map[string]site{
		"every reference held": {vms: twoVMs, groups: `[{"group":"kept","comment":"st:p1:kept"}]`, sets: `[]`,
			vmRules: map[string]string{"n1/101": groupRef("kept"), "n1/102": direct, "n2/201": groupRef("kept")}, groupRules: map[string]string{"kept": none}},
		"a VM names a group that is gone": {vms: twoVMs, groups: `[{"group":"kept","comment":"st:p1:kept"}]`, sets: `[]`,
			vmRules: map[string]string{"n1/101": groupRef("gone1"), "n1/102": groupRef("kept"), "n2/201": groupRef("kept")}, groupRules: map[string]string{"kept": none},
			want: []string{"node n1 applies no firewall change", "VM 101 (web) names the security group gone1"}, not: []string{"n2", "102", "201", "datacenter"}},
		"a VM the product did not make counts too": {vms: "[" + vm("n2", 100, "owner-vm") + "]", groups: `[]`, sets: `[]`,
			vmRules: map[string]string{"n2/100": groupRef("hand-made")},
			want:    []string{"node n2 applies no firewall change", "VM 100 (owner-vm) names the security group hand-made"}},
		"a VM on a node that is down is not read": {vms: "[" + vm("n2", 201, "app") + "]", down: true, groups: `[]`, sets: `[]`},
		"a VM gone since the list is skipped": {vms: "[" + vm("n1", 101, "web") + "]", groups: `[]`, sets: `[]`,
			vmRules: map[string]string{"n1/101": "gone"}},
		"a VM that cannot be read, nothing else found": {vms: twoVMs, groups: `[]`, sets: `[]`,
			vmRules: map[string]string{"n1/101": none, "n2/201": none}, failed: true},
		"a VM that cannot be read after one names a group that is gone": {vms: twoVMs, groups: `[]`, sets: `[]`,
			vmRules: map[string]string{"n1/101": groupRef("gone1")},
			want:    []string{"node n1 applies no firewall change", "VM 101 (web)"}},
		"a product rule names a set that is gone": {vms: `[]`, groups: "[" + ours + "]", sets: `[{"name":"g1abc-m"}]`,
			groupRules: map[string]string{"g1abc": rulesNaming("+dc/g1abc-m", "+gone-set"), "sbx12ab0000": rulesNaming("", "+dc/sbx12ab0000-o")},
			warn:       []string{"rule 1 of the security group g1abc names the IP set gone-set", "rule 1 of the security group sbx12ab0000 names the IP set sbx12ab0000-o", "skips that rule"},
			quiet:      []string{"g1abc-m", "other"}},
		"a foreign rule names a set that is gone": {vms: `[]`, groups: "[" + ours + "]", sets: `[{"name":"sbx12ab0000-o"}]`,
			groupRules: map[string]string{"g1abc": none, "sbx12ab0000": rulesNaming("", "+dc/sbx12ab0000-o"), "other": rulesNaming("+dc/gone", "")}},
		"a product group that cannot be read": {vms: `[]`, groups: "[" + ours + "]", sets: `[]`,
			groupRules: map[string]string{"sbx12ab0000": none}, failed: true},
		// A tenant makes a group and attaches it while the check reads: the VM's read names a group the first list did
		// not hold, and a later list holds it. Not a frozen node.
		"a group made and named while the check reads": {vms: twoVMs, groups: `[]`, groupsLater: `[{"group":"new1","comment":"st:p1:new"}]`, sets: `[]`,
			vmRules: map[string]string{"n1/101": groupRef("new1"), "n1/102": none, "n2/201": none}},
		"a group gone in both lists": {vms: twoVMs, groups: `[]`, groupsLater: `[{"group":"new1","comment":"st:p1:new"}]`, sets: `[]`,
			vmRules: map[string]string{"n1/101": groupRef("new1"), "n1/102": none, "n2/201": groupRef("gone2")}, groupRules: map[string]string{"new1": none},
			want: []string{"node n2 applies no firewall change", "VM 201 (app) names the security group gone2"}, not: []string{"new1", "n1"}},
		// A set made before the rule that names it (the order the product writes): the rule's read names a set the
		// first list did not hold, and a later list holds it. Not skipped.
		"a set made and named while the check reads": {vms: `[]`, groups: `[{"group":"g1abc","comment":"st:p1:web"}]`, sets: `[]`, setsLater: `[{"name":"g1abc-m"}]`,
			groupRules: map[string]string{"g1abc": rulesNaming("+dc/g1abc-m", "")}},
	} {
		routes := map[string]func(http.ResponseWriter, *http.Request){
			"GET /api2/json/cluster/firewall/options": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{"enable":1}}`) },
			"GET /api2/json/nodes": func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"data":[{"node":"n1","status":"online"}]}`)
			},
			"GET /api2/json/nodes/n1/firewall/options": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":{"nftables":1}}`) },
			"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("type") == "node" {
					n2 := "online"
					if tc.down {
						n2 = "offline"
					}
					fmt.Fprintf(w, `{"data":[{"type":"node","node":"n1","status":"online"},{"type":"node","node":"n2","status":%q}]}`, n2)
					return
				}
				fmt.Fprintf(w, `{"data":%s}`, tc.vms)
			},
			"GET /api2/json/cluster/firewall/groups": later(tc.groups, tc.groupsLater),
			"GET /api2/json/cluster/firewall/ipset":  later(tc.sets, tc.setsLater),
		}
		for key, body := range tc.vmRules {
			node, id, _ := strings.Cut(key, "/")
			routes["GET /api2/json/nodes/"+node+"/qemu/"+id+"/firewall/rules"] = func(w http.ResponseWriter, r *http.Request) {
				if body == "gone" {
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprintf(w, `{"errors":{"vmid":"Configuration file 'nodes/%s/qemu-server/%s.conf' does not exist"}}`, node, id)
					return
				}
				fmt.Fprint(w, body)
			}
		}
		for g, body := range tc.groupRules {
			routes["GET /api2/json/cluster/firewall/groups/"+g] = func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }
		}
		_, c := fakePVE(t, routes)
		reason, warning, err := c.FirewallNotEnforcing(context.Background())
		if (err != nil) != tc.failed || tc.failed && (reason != "" || warning != "") {
			t.Errorf("%s: reason %q, warning %q, err %v", name, reason, warning, err)
			continue
		}
		if len(tc.want) == 0 && reason != "" {
			t.Errorf("%s: an enforcing site answers %q", name, reason)
		}
		if len(tc.warn) == 0 && warning != "" {
			t.Errorf("%s: warns %q", name, warning)
		}
		for _, w := range tc.want {
			if !strings.Contains(reason, w) {
				t.Errorf("%s: %q does not say %q", name, reason, w)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(reason, w) {
				t.Errorf("%s: %q names %q", name, reason, w)
			}
		}
		for _, w := range tc.warn {
			if !strings.Contains(warning, w) {
				t.Errorf("%s: warning %q does not say %q", name, warning, w)
			}
		}
		for _, w := range tc.quiet {
			if strings.Contains(warning, w) {
				t.Errorf("%s: warning %q names %q", name, warning, w)
			}
		}
	}
}
