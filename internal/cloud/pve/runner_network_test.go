package pve

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
)

func TestRunnerProjectNetworkRead(t *testing.T) {
	for _, name := range []string{"static", "dhcp", "foreign owner", "no owner", "missing", "pending vnet", "pending zone", "node without the zone", "dhcp without a range", "no gateway", "public range", "pending subnet"} {
		t.Run(name, func(t *testing.T) {
			v := SDNVnet{Vnet: "v1", Alias: OwnershipAlias("p", "app"), Zone: "z"}
			z := SDNZone{Zone: "z", Type: "simple", Nodes: "n1,n2"}
			sub := map[string]any{"cidr": "10.2.3.0/24", "gateway": "10.2.3.1"}
			rng := []map[string]string{{"start-address": "10.2.3.10", "end-address": "10.2.3.99"}}
			switch name {
			case "dhcp":
				z.DHCP, sub["dhcp-range"] = "dnsmasq", rng
			case "foreign owner":
				v.Alias = OwnershipAlias("other", "app")
			case "no owner":
				v.Alias = ""
			case "missing":
				v.Vnet = "v9"
			case "pending vnet":
				v.State = "changed"
			case "pending zone":
				z.Pending = map[string]string{"dhcp": "dnsmasq"}
			case "node without the zone":
				z.Nodes = "n1"
			case "dhcp without a range":
				z.DHCP = "dnsmasq"
			case "no gateway":
				delete(sub, "gateway")
			case "public range":
				sub["cidr"], sub["gateway"] = "8.8.4.0/24", "8.8.4.1"
			case "pending subnet":
				sub["state"] = "new"
			}
			answer := func(data any) func(http.ResponseWriter, *http.Request) {
				return func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("pending") != "1" {
						t.Error("a change that waits for an apply would be missed")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
				}
			}
			_, c := fakePVE(t, fakeRoutes{
				"GET /api2/json/cluster/sdn/vnets":            answer([]SDNVnet{v, {Vnet: "v2", Alias: OwnershipAlias("p", "db"), Zone: "z"}, {Vnet: "v3", Alias: OwnershipAlias("other", "x"), Zone: "z"}}),
				"GET /api2/json/cluster/sdn/zones":            answer([]SDNZone{z}),
				"GET /api2/json/cluster/sdn/vnets/v1/subnets": answer([]map[string]any{sub}),
				"GET /api2/json/cluster/sdn/vnets/v2/subnets": answer([]map[string]any{{"cidr": "10.2.1.0/24"}}),
			})
			n, err := c.RunnerNetwork(t.Context(), "p", "v1", "", "n1", "n2")
			if name != "static" && name != "dhcp" {
				if err == nil {
					t.Fatalf("accepted %+v", n)
				}
				return
			}
			// Another project's subnet (v3, which this fake cannot even answer) is never read or opened.
			if err != nil || n.CIDR != "10.2.3.0/24" || n.Gateway != "10.2.3.1" || n.DHCP != (name == "dhcp") || (n.First == "") != n.DHCP ||
				!slices.Equal(n.Subnets, []string{"10.2.3.0/24"}) || !slices.Equal(n.Open, []string{"10.2.1.0/24", "10.2.3.0/24"}) {
				t.Fatalf("%+v %v", n, err)
			}
		})
	}
}

func TestRunnerProjectNetworkAttachment(t *testing.T) {
	isolated := testRunnerAttachment()
	static := isolated
	static.Project, static.VNet, static.Subnets, static.Open = "p", "v1", "10.30.0.0/24", "10.30.0.0/24,10.31.0.0/24"
	dhcp := static
	dhcp.DHCP, dhcp.IP, dhcp.Resolver, dhcp.Subnets = true, "", dhcp.Gateway, "10.30.0.0/24,10.31.0.0/24"
	valid := func(a RunnerAttachment) bool { return a.Valid("slot", "cluster", "generation") }
	if !valid(static) || !valid(dhcp) {
		t.Fatal(static, dhcp)
	}
	for i, bad := range []func(*RunnerAttachment){
		func(a *RunnerAttachment) { a.Project = "" }, func(a *RunnerAttachment) { a.VNet = "" }, func(a *RunnerAttachment) { a.VNet = RunnerVNet },
		func(a *RunnerAttachment) { a.Open = "" }, func(a *RunnerAttachment) { a.Open = "0.0.0.0/0" }, func(a *RunnerAttachment) { a.Subnets = "10.9.0.0/24" },
		func(a *RunnerAttachment) { a.DHCP = !a.DHCP }, func(a *RunnerAttachment) { a.Resolver = "10.30.0.7" },
	} {
		for _, a := range []RunnerAttachment{static, dhcp} {
			if bad(&a); valid(a) {
				t.Errorf("case %d accepted %+v", i, a)
			}
		}
	}

	accepts := func(a RunnerAttachment, dest string) (open, blocked int) {
		open, blocked = -1, -1
		for i, r := range a.rules() {
			if r.Action == "ACCEPT" && r.Dest == dest {
				open = i
			}
			if r.Action == "DROP" && r.Dest == "10.0.0.0/8" {
				blocked = i
			}
		}
		return
	}
	// The default pool still reaches no project; the choice opens the project's own subnets, above the private ranges.
	if open, _ := accepts(isolated, "10.31.0.0/24"); open != -1 || len(isolated.rules()) != len(static.rules())-2 {
		t.Fatal("the isolated network opens a project")
	}
	for _, a := range []RunnerAttachment{static, dhcp} {
		if open, blocked := accepts(a, "10.31.0.0/24"); open < 1 || open > blocked || a.rules()[0].Dest != "::/0" {
			t.Fatal("rule order", open, blocked)
		}
	}
	if isolated.firewallOptions()["dhcp"] != "0" || static.firewallOptions()["dhcp"] != "0" || dhcp.firewallOptions()["dhcp"] != "1" {
		t.Fatal("dhcp option")
	}

	// What an interrupted start left is completed; an entry that lets more through is not taken over.
	if missing, ok := dhcp.missingFilter([]IPSet{{CIDR: "0.0.0.0/32"}, {CIDR: "10.30.0.0/24"}}); !ok || !slices.Equal(missing, []string{"10.31.0.0/24"}) {
		t.Fatal(missing, ok)
	}
	if missing, ok := static.missingFilter([]IPSet{{CIDR: static.IP}}); !ok || len(missing) != 0 {
		t.Fatal(missing, ok)
	}
	for _, have := range [][]IPSet{{{CIDR: "10.30.0.0/24"}}, {{CIDR: static.IP, NoMatch: 1}}, {{CIDR: static.IP}, {CIDR: static.IP}}} {
		if _, ok := static.missingFilter(have); ok {
			t.Fatal("accepted", have)
		}
	}

	p := RunnerBootProfile{Identity: RunnerVMIdentity{Cluster: "cluster", UUID: "generation", VMID: 110, TemplateID: 9001, Store: "local-zfs"}, Slot: "slot", Tag: "pc-runner-pool", CPU: 2, Memory: 4096, Disk: 20, Version: "202612300000"}
	cfg := VMConfig{"digest": "generation", "tags": p.Tag, "cores": 2.0, "sockets": 1.0, "memory": 4096.0, "balloon": 0.0, "boot": "order=scsi0", "scsi0": "local-zfs:base-9001-disk-0/vm-110-disk-1,size=20G", "scsihw": "virtio-scsi-single", "ide2": "local-zfs:vm-110-cloudinit,media=cdrom", "onboot": "0", "ciupgrade": "0", "smbios1": "uuid=generation"}
	for _, tc := range []struct {
		a       RunnerAttachment
		ip, dns string
	}{{static, "ip=10.30.0.5/24,gw=10.30.0.1", "8.8.8.8"}, {dhcp, "ip=dhcp", "10.30.0.1"}} {
		p.Attachment = tc.a
		x := maps.Clone(cfg)
		x["net0"], x["ipconfig0"], x["nameserver"] = "virtio=02:11:22:33:44:55,bridge=v1,firewall=1", tc.ip, tc.dns
		if !p.config(x, true) {
			t.Fatal("refused", x)
		}
		x["net0"] = "virtio=02:11:22:33:44:55,bridge=v2,firewall=1"
		if p.config(x, true) {
			t.Fatal("another network accepted")
		}
	}
}
