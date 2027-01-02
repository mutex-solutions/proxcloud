package pve

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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

// TestSecureVM: the anti-spoof sets and the options every NIC change writes. Rule A11: the body never names
// policy_out, so a NIC attach or detach (both end in SecureVM) keeps a filtered server's DROP.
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
			"options dhcp=1&enable=1&ipfilter=1&macfilter=1&policy_in=DROP",
		}},
		{"set already right: options only", `{"data":[{"cidr":"10.100.9.0/24"},{"cidr":"10.100.0.0/24"}]}`, []string{
			"options dhcp=1&enable=1&ipfilter=1&macfilter=1&policy_in=DROP",
		}},
		{"stale set is rebuilt", `{"data":[{"cidr":"10.100.0.0/24"},{"cidr":"10.200.0.5/32"}]}`, []string{
			"drop force=1",
			"create comment=proxcloud+anti-spoof&name=ipfilter-net0",
			"add cidr=10.100.0.0%2F24",
			"add cidr=10.100.9.0%2F24",
			"options dhcp=1&enable=1&ipfilter=1&macfilter=1&policy_in=DROP",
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

// A public network is attached to a running server: the set of its private card is the server's own address and not the
// subnets, and is not touched when it is right.
func TestSecureVMKeepsThePinOfNet0(t *testing.T) {
	const options = "options dhcp=1&enable=1&ipfilter=1&macfilter=1&policy_in=DROP"
	create := []string{"create comment=proxcloud+anti-spoof&name=ipfilter-net0", "add cidr=10.100.0.5%2F32", options}
	for existing, want := range map[string][]string{
		`{"data":[{"cidr":"10.100.0.5"}]}`:    {options},
		"":                                    create,
		`{"data":[{"cidr":"10.100.0.0/24"}]}`: append([]string{"drop force=1"}, create...),
	} {
		s, calls := vmFirewallFake(t, existing)
		if err := s.SecureVM(t.Context(), "pve1", 101, "10.100.0.5/32"); err != nil || !reflect.DeepEqual(*calls, want) {
			t.Errorf("%s: %v, calls:\n%v\nwant:\n%v", existing, err, *calls, want)
		}
	}
}

// A load balancer's appliance takes no DHCP: dhcp=0 and no 0.0.0.0 in its ip filter set, even on a network with DHCP
// (which pveBuildServer refuses it). A server on the same network keeps both.
//
// An appliance also gets ciupgrade=0 before its first boot: Proxmox's cloud-init would otherwise upgrade every package
// from the mirror then, also on an image that carries the load balancer's packages, and an upgrade of HAProxy holds
// the first push. A tenant's server is not given the option and keeps Proxmox's default.
func TestCreateServerApplianceTakesNoDHCP(t *testing.T) {
	ctx := context.Background()
	f, s := newSandboxFake(t)
	tpl := egressVM(f, 9000, "vdhcp")
	tpl.pool, tpl.opts["dhcp"] = "pc-templates", "1" // a clone carries its source's options
	for _, tc := range []struct {
		lb, dhcp string
		discover bool
	}{{"", "1", true}, {"abc123", "0", false}} {
		cr, err := s.CreateServer(ctx, CreateServerReq{ProjectID: "p1", Name: "vm-" + tc.dhcp, TemplateVMID: 9000,
			TemplateNode: "pve1", Spec: ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, LoadBalancerID: tc.lb})
		if err != nil {
			t.Fatal(err)
		}
		id, _ := strconv.Atoi(cr.ExternalID)
		vm := f.vms[id]
		set := cidrsOf(vm.sets["ipfilter-net0"])
		if vm.opts["dhcp"] != tc.dhcp || slices.Contains(set, "0.0.0.0") != tc.discover {
			t.Errorf("load balancer %q: dhcp=%v, ipfilter-net0 %v", tc.lb, vm.opts["dhcp"], set)
		}
		if upgrade, set := vm.cfg["ciupgrade"]; set != (tc.lb != "") || (set && upgrade != "0") {
			t.Errorf("load balancer %q: ciupgrade %v (set: %v); want 0 on an appliance and nothing on a server", tc.lb, upgrade, set)
		}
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
			calls = append(calls, strings.TrimSpace("group "+r.PostFormValue("comment")+" "+strings.Repeat("renamed", len(r.PostForm["rename"]))))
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
	want := []string{"group building:st:p1:default", "rule in ACCEPT src=10.100.0.0/16", "group st:p1:default renamed"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %v; want %v", calls, want)
	}
}

// The lock is lost after the group was made and before its rule: nobody gets the empty group, not a server created
// next, and the next holder makes it anew. Another group of the project, and a default the tenant edited, stay.
func TestDefaultGroupLeaseLostBeforeItsRule(t *testing.T) {
	const pool = "10.100.0.0/16"
	fake, s := newSandboxFake(t)
	fake.groups["gweb"], fake.grpNote["gweb"] = []FirewallRule{{Type: "in", Action: "ACCEPT"}}, "st:p1:web"
	cut := func() {
		s.FirewallLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
			work, lose := context.WithCancel(ctx)
			s.C.http.Transport = afterWrite{s.C.http.Transport, func(string) { lose() }}
			return work, lose, true, nil
		}
		if _, err := s.EnsureDefaultSecurityGroup(t.Context(), "p1", pool); err == nil {
			t.Fatal("a group without its rule was accepted")
		}
		s.FirewallLock, s.C.http.Transport = nil, http.DefaultTransport
	}
	cut()
	if len(fake.groups) != 2 {
		t.Fatalf("groups after the cut: %+v", fake.grpNote)
	}
	ids, err := s.ServerSecurityGroups(t.Context(), "p1", nil, pool)
	if err != nil || len(ids) != 1 || len(fake.groups) != 2 || fake.grpNote[ids[0]] != "st:p1:default" ||
		len(fake.groups[ids[0]]) != 1 || fake.groups[ids[0]][0].Source != pool || len(fake.groups["gweb"]) != 1 {
		t.Fatalf("the next server's groups: %v %v, groups %+v %+v", ids, err, fake.groups, fake.grpNote)
	}
	fake.groups[ids[0]], fake.writes = nil, nil // the tenant deleted the rule
	if again, err := s.EnsureDefaultSecurityGroup(t.Context(), "p1", pool); err != nil || again != ids[0] || len(fake.writes) != 0 {
		t.Fatalf("an edited default: %q %v, wrote %v", again, err, fake.writes)
	}
	// A project that is deleted in between leaves no group behind.
	delete(fake.groups, ids[0])
	cut()
	if err := s.DeleteProjectSecurityGroups(t.Context(), "p1"); err != nil || len(fake.groups) != 0 {
		t.Fatalf("after the teardown: %v, %+v", err, fake.grpNote)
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
		{"group":"gfake","comment":"st:p1:gdb01"},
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
		{"by id, not the group named like it", []string{"gdb01"}, []string{"gdb01"}, ""},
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
		// Teardown looks at the pool for a VM that still names one of the groups, and for member sets: none here.
		"GET /api2/json/cluster/resources":      func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) },
		"GET /api2/json/cluster/firewall/ipset": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[]}`) },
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

// Rule A10: no tenant group on a load balancer's VM, and the refusal is the service's own. The handler refuses the
// row before it gets here; this test calls the service as any other caller would.
func TestAttachSecurityGroupRefusesAnAppliance(t *testing.T) {
	ctx := context.Background()
	fake, s := newSandboxFake(t)
	lb := fake.addVM(301, "lb-web-a", "pc-p1", "virtio=BC:24:11:00:00:01,bridge=vtenant")
	lb.tags = "proxcloud;" + LBTag("lb1")
	web := fake.addVM(302, "web", "pc-p1", "virtio=BC:24:11:00:00:02,bridge=vtenant")
	id, err := s.CreateSecurityGroup(ctx, "p1", "web")
	if err != nil {
		t.Fatal(err)
	}
	fake.writes = nil
	var ce *ConflictError
	if err := s.AttachSecurityGroup(ctx, "p1", "301", id); !errors.As(err, &ce) || !strings.Contains(ce.Msg, "belongs to a load balancer") {
		t.Fatalf("attach to a load balancer's VM: %v, want the refusal", err)
	}
	if len(fake.writes) != 0 || len(lb.rules) != 0 || len(lb.opts) != 0 {
		t.Fatalf("a refused attach writes nothing: %v, rules %+v, options %v", fake.writes, lb.rules, lb.opts)
	}
	// The control: the same group on an ordinary server of the project.
	if err := s.AttachSecurityGroup(ctx, "p1", "302", id); err != nil || len(web.rules) != 1 || web.rules[0].Action != id {
		t.Fatalf("attach to a server: %v, rules %+v", err, web.rules)
	}
}

// A rule the API made is listed by the seven keys it always had, so the cache row of such a group does not change.
// What a rule made in Proxmox says beyond them is listed too.
func TestListedGroupRule(t *testing.T) {
	keys := func(r FirewallRule) []string {
		var out []string
		for k := range listedGroupRule("g", r, nil) {
			out = append(out, k)
		}
		slices.Sort(out)
		return out
	}
	plain := []string{"description", "direction", "id", "port_range", "pos", "protocol", "remote_ip_prefix"}
	for _, r := range []FirewallRule{
		{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Source: "10.0.0.0/24", Enable: 1, Comment: "ssh"},
		{Type: "out", Action: "ACCEPT", Dest: "203.0.113.0/24", Enable: 1},
	} {
		if got := keys(r); !slices.Equal(got, plain) {
			t.Errorf("a rule of the API is listed with %v, want %v", got, plain)
		}
	}
	for name, tt := range map[string]struct {
		rule FirewallRule
		want map[string]any
	}{
		"drop":        {FirewallRule{Type: "in", Action: "DROP", Enable: 1}, map[string]any{"action": "DROP"}},
		"reject":      {FirewallRule{Type: "in", Action: "REJECT", Enable: 1}, map[string]any{"action": "REJECT"}},
		"disabled":    {FirewallRule{Type: "in", Action: "ACCEPT"}, map[string]any{"enabled": false}},
		"macro":       {FirewallRule{Type: "in", Action: "ACCEPT", Macro: "SSH", Enable: 1}, map[string]any{"macro": "SSH"}},
		"source port": {FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", SPort: "1024:65535", Enable: 1}, map[string]any{"source_port": "1024:65535"}},
		"dest on in": {FirewallRule{Type: "in", Action: "ACCEPT", Source: "10.0.0.0/24", Dest: "10.0.1.5", Enable: 1},
			map[string]any{"remote_ip_prefix": "10.0.0.0/24", "local_ip_prefix": "10.0.1.5"}},
		"source on out": {FirewallRule{Type: "out", Action: "ACCEPT", Source: "10.0.1.5", Dest: "203.0.113.0/24", Enable: 1},
			map[string]any{"remote_ip_prefix": "203.0.113.0/24", "local_ip_prefix": "10.0.1.5"}},
		"forward": {FirewallRule{Type: "forward", Action: "ACCEPT", Enable: 1}, map[string]any{"direction": "forward"}},
	} {
		got := listedGroupRule("g", tt.rule, nil)
		for k, v := range tt.want {
			if got[k] != v {
				t.Errorf("%s: %s is listed as %v, want %v", name, k, got[k], v)
			}
		}
		// Nothing else is said of it: the keys are the plain ones and those of this case.
		wantKeys := slices.Clone(plain)
		for k := range tt.want {
			if !slices.Contains(wantKeys, k) {
				wantKeys = append(wantKeys, k)
			}
		}
		slices.Sort(wantKeys)
		if gotKeys := keys(tt.rule); !slices.Equal(gotKeys, wantKeys) {
			t.Errorf("%s: listed with %v, want %v", name, gotKeys, wantKeys)
		}
	}
}

// The rules the platform writes into a project's default group and a Kubernetes cluster's group, read back from
// Proxmox (enabled), are listed by the seven plain keys, with one exception: the cluster group's rule for LoadBalancer
// Services is limited to the MetalLB addresses on the workers' own side, and is listed with them. Without the key it
// reads as "anything from anywhere". This pins what the first sync after an upgrade writes into such a group's row.
func TestListedGroupRuleOfThePlatformGroups(t *testing.T) {
	worker, err := WorkerFirewall{ProjectID: "p1", ClusterID: "pc-c-0a1b2c3d", Workers: []string{"10.100.0.10", "10.100.0.11"},
		LoadBalancers: []string{"10.100.0.200", "10.100.0.201"}, CIDRPool: "10.100.0.0/16"}.rules()
	if err != nil {
		t.Fatal(err)
	}
	plain := []string{"description", "direction", "id", "port_range", "pos", "protocol", "remote_ip_prefix"}
	narrowed := 0
	for _, r := range append(defaultGroupRules("10.100.0.0/16"), worker...) {
		r.Enable = 1
		row := listedGroupRule("g", r, nil)
		want := slices.Clone(plain)
		if r.Dest != "" {
			narrowed++
			want = append(slices.Clone(plain[:3]), "local_ip_prefix", "port_range", "pos", "protocol", "remote_ip_prefix")
			if row["local_ip_prefix"] != "10.100.0.200/31" || r.Comment != "LoadBalancer Services (MetalLB addresses)" {
				t.Errorf("rule %q is listed with local_ip_prefix %v, want the MetalLB addresses on the LoadBalancer rule alone", r.Comment, row["local_ip_prefix"])
			}
		}
		got := slices.Sorted(maps.Keys(row))
		if !slices.Equal(got, want) {
			t.Errorf("rule %q is listed with %v, want %v", r.Comment, got, want)
		}
	}
	if narrowed != 1 {
		t.Errorf("%d platform rules are listed with local_ip_prefix, want the LoadBalancer rule alone", narrowed)
	}
}

// The table of ICMP names is the six the lab wrote and read back as rendered rules. This pins it: a name joins only
// with a lab run behind it, and the refusal text of the API (project.sgICMPHelp) names the same six.
func TestICMPTypeNames(t *testing.T) {
	want := map[string][2]int{"echo-reply": {0, -1}, "destination-unreachable": {3, -1}, "fragmentation-needed": {3, 4},
		"echo-request": {8, -1}, "time-exceeded": {11, -1}, "timestamp-request": {13, -1}}
	got := map[string][2]int{}
	for typ := range 256 {
		for code := -1; code < 256; code++ {
			name, ok := ICMPTypeName(typ, code)
			if !ok {
				continue
			}
			got[name] = [2]int{typ, code}
			if bt, bc, ok := ICMPTypeOf(name); !ok || bt != typ || bc != code {
				t.Errorf("%s reads back as %d/%d %v, want %d/%d", name, bt, bc, ok, typ, code)
			}
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the table names %v, want %v", got, want)
	}
	for _, name := range []string{"", "any", "port-unreachable", "8", "8/0", "Echo-Request"} {
		if _, _, ok := ICMPTypeOf(name); ok {
			t.Errorf("%q is read as a name of the table", name)
		}
	}
}

// Only a rule of a group is written with an ICMP type. The create body of a cluster rule (tenant isolation, API
// access) and of a VM's own rule is the one it was before the API wrote ICMP types, also for a rule that was read
// from Proxmox with a type on it: rebuildIsolation posts such rules back.
func TestOnlyAGroupRuleIsWrittenWithAnICMPType(t *testing.T) {
	bodies := map[string][]string{}
	rec := func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		bodies[r.URL.Path] = append(bodies[r.URL.Path], r.PostForm.Encode())
		fmt.Fprint(w, `{"data":null}`)
	}
	const cluster, vm, group = "/api2/json/cluster/firewall/rules", "/api2/json/nodes/pve1/qemu/100/firewall/rules", "/api2/json/cluster/firewall/groups/gaaa"
	_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){"POST " + cluster: rec, "POST " + vm: rec, "POST " + group: rec})
	ctx := context.Background()
	typed := FirewallRule{Type: "in", Action: "ACCEPT", Proto: "icmp", Source: "10.100.1.0/24", Comment: "proxcloud-isolation:p1",
		Enable: 1, Pos: 3, Digest: "d", ICMPType: "echo-request"}
	plain := typed
	plain.ICMPType = ""
	for _, r := range []FirewallRule{typed, plain} {
		if err := errors.Join(c.AddClusterFirewallRule(ctx, r), c.AddVMFirewallRule(ctx, "pve1", 100, r), c.AddFirewallRule(ctx, "gaaa", r)); err != nil {
			t.Fatal(err)
		}
	}
	// The body before this change, byte for byte.
	const was = "action=ACCEPT&comment=proxcloud-isolation%3Ap1&enable=1&proto=icmp&source=10.100.1.0%2F24&type=in"
	for _, path := range []string{cluster, vm} {
		if got := bodies[path]; !slices.Equal(got, []string{was, was}) {
			t.Errorf("%s was sent %q, want the body without an ICMP type both times", path, got)
		}
	}
	withType := strings.Replace(was, "&proto=", "&icmp-type=echo-request&proto=", 1)
	if got := bodies[group]; !slices.Equal(got, []string{withType, was}) {
		t.Errorf("the group rule was sent %q, want %q and then %q", got, withType, was)
	}
}

// The id of a rule fingerprints its ICMP type: an id read from a list stops matching when the rule at that position
// has another type. The id of a rule without a type is the one it had before (the literal below was computed before this change).
func TestSecurityGroupRuleIDFingerprintsTheICMPType(t *testing.T) {
	echo := FirewallRule{Type: "in", Action: "ACCEPT", Proto: "icmp", ICMPType: "echo-request"}
	reply, all := echo, echo
	reply.ICMPType, all.ICMPType = "echo-reply", ""
	ids := []string{SecurityGroupRuleID("g", echo), SecurityGroupRuleID("g", reply), SecurityGroupRuleID("g", all)}
	if ids[0] == ids[1] || ids[0] == ids[2] || ids[1] == ids[2] {
		t.Fatalf("rules that differ in the ICMP type alone share an id: %v", ids)
	}
	if got := SecurityGroupRuleID("g", FirewallRule{Type: "in", Action: "ACCEPT", Proto: "tcp", DPort: "22", Comment: "ssh"}); got != "g-0-53ce4464" {
		t.Fatalf("the id of a rule without an ICMP type is %s, want the one it had", got)
	}
}

// A rule with an ICMP type of the table is one the API writes: it is listed with the numbers ADD_RULE takes and can
// be edited. Any other type ("any", a name outside the table, a type on another protocol) is listed by Proxmox's
// name alone and is a rule made outside.
func TestListedGroupRuleICMPType(t *testing.T) {
	for name, tt := range map[string]struct {
		rule    FirewallRule
		want    map[string]any
		outside bool
	}{
		"echo request":         {FirewallRule{Proto: "icmp", ICMPType: "echo-request"}, map[string]any{"icmp_type_name": "echo-request", "icmp_type": 8}, false},
		"fragmentation needed": {FirewallRule{Proto: "icmp", ICMPType: "fragmentation-needed"}, map[string]any{"icmp_type_name": "fragmentation-needed", "icmp_type": 3, "icmp_code": 4}, false},
		"every icmp":           {FirewallRule{Proto: "icmp"}, map[string]any{}, false},
		"any":                  {FirewallRule{Proto: "icmp", ICMPType: "any"}, map[string]any{"icmp_type_name": "any"}, true},
		"outside the table":    {FirewallRule{Proto: "icmp", ICMPType: "port-unreachable"}, map[string]any{"icmp_type_name": "port-unreachable"}, true},
		"on icmpv6":            {FirewallRule{Proto: "icmpv6", ICMPType: "echo-request"}, map[string]any{"icmp_type_name": "echo-request"}, true},
	} {
		tt.rule.Type, tt.rule.Action, tt.rule.Enable = "in", "ACCEPT", 1
		row := listedGroupRule("g", tt.rule, nil)
		for _, k := range []string{"icmp_type_name", "icmp_type", "icmp_code"} {
			if got, want := row[k], tt.want[k]; got != want {
				t.Errorf("%s: %s is listed as %v, want %v", name, k, got, want)
			}
		}
		if got := madeOutsideAPI(tt.rule); got != tt.outside {
			t.Errorf("%s: made outside the API = %v, want %v", name, got, tt.outside)
		}
	}
}

// The description of a group lives on its row alone: a fresh read from Proxmox has none, and the sync carries the
// row's over. A read never clears one, and a row of another type is left alone.
func TestCarrySecurityGroupDescription(t *testing.T) {
	fresh := func() map[string]any {
		return map[string]any{"securityGroup": map[string]any{"id": "gaaa", "name": "web", "description": ""}}
	}
	got := fresh()
	(&SecurityGroupSyncProvider{}).MergeCached(map[string]any{"securityGroup": map[string]any{"description": "front door"}}, got)
	if d := got["securityGroup"].(map[string]any)["description"]; d != "front door" {
		t.Fatalf("after the merge the description is %q, want the row's", d)
	}
	got = fresh()
	CarrySecurityGroupDescription(map[string]any{"securityGroup": map[string]any{}}, got)
	CarrySecurityGroupDescription(map[string]any{"volume": map[string]any{"description": "x"}}, got)
	if !reflect.DeepEqual(got, fresh()) {
		t.Fatalf("a row without a description changed the read: %v", got)
	}
	vol := map[string]any{"volume": map[string]any{"id": "v"}}
	CarrySecurityGroupDescription(map[string]any{"securityGroup": map[string]any{"description": "x"}}, vol)
	if !reflect.DeepEqual(vol, map[string]any{"volume": map[string]any{"id": "v"}}) {
		t.Fatalf("a row of another type was changed: %v", vol)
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
