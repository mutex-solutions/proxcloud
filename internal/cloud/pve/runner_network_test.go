package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunnerProjectNetworkRead(t *testing.T) {
	for _, name := range []string{"static", "dhcp", "foreign owner", "no owner", "missing", "pending vnet", "pending zone", "node without the zone", "dhcp without a range", "no gateway", "customer gateway", "public range", "pending subnet"} {
		t.Run(name, func(t *testing.T) {
			network := "v1"
			v := SDNVnet{Vnet: network, Alias: OwnershipAlias("p", "app"), Zone: "z"}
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
			case "customer gateway": // the first host is filled in for servers, not for runners
				network, v.Vnet = "xfw12345", "xfw12345"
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
				"GET /api2/json/cluster/sdn/vnets":                         answer([]SDNVnet{v, {Vnet: "v2", Alias: OwnershipAlias("p", "db"), Zone: "z"}, {Vnet: "v3", Alias: OwnershipAlias("other", "x"), Zone: "z"}}),
				"GET /api2/json/cluster/sdn/zones":                         answer([]SDNZone{z}),
				"GET /api2/json/cluster/sdn/vnets/" + network + "/subnets": answer([]map[string]any{sub}),
				"GET /api2/json/cluster/sdn/vnets/v2/subnets":              answer([]map[string]any{{"cidr": "10.2.1.0/24"}}),
			})
			n, err := c.RunnerNetwork(t.Context(), "p", network, "", "n1", "n2")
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

// The guest starts when its job file appears. Proxmox makes an empty file first and fills it with the next command
// (file-write in PVE/API2/Qemu/Agent.pm), so the job is complete only if the file gets its name last.
func TestRunnerJobAppearsComplete(t *testing.T) {
	files, started, exit := map[string]string{}, []string{}, 0
	watch := func() { // the path unit of the image and its launcher
		if job, ok := files["/run/pc-runner/jit"]; ok {
			started = append(started, job)
			delete(files, "/run/pc-runner/jit")
		}
	}
	const agent = "/api2/json/nodes/pve1/qemu/150/agent/"
	_, c := fakePVE(t, fakeRoutes{
		"POST " + agent + "file-write": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			files[r.Form.Get("file")] = ""
			watch()
			files[r.Form.Get("file")] = r.Form.Get("content")
			watch()
			_, _ = w.Write([]byte(`{"data":null}`))
		},
		"POST " + agent + "exec": func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			args := r.Form["command"]
			if len(args) != 4 || args[0] != "/usr/bin/mv" || args[1] != "-T" {
				t.Errorf("command %q", args)
			} else if exit == 0 {
				files[args[3]] = files[args[2]]
				delete(files, args[2])
				watch()
			}
			_, _ = w.Write([]byte(`{"data":{"pid":7}}`))
		},
		"GET " + agent + "exec-status": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"data":{"exited":1,"exitcode":%d}}`, exit)
		},
	})
	if err := HandRunnerJob(t.Context(), c, "pve1", 150, "job"); err != nil || !slices.Equal(started, []string{"job"}) || len(files) != 0 {
		t.Fatalf("%v, started with %q, left %d files", err, started, len(files))
	}
	exit = 1
	if err := HandRunnerJob(t.Context(), c, "pve1", 150, "job"); err == nil || strings.Contains(err.Error(), "job") {
		t.Fatal("a refused rename:", err)
	}
}

// Arm, readback and detach on each of the three networks, against a Proxmox that keeps what it is sent. Any difference
// between the lease and what Proxmox says about the network, the card, the filter or the rules prevents the boot.
func TestRunnerBootPerNetwork(t *testing.T) {
	const version, clone = "202612301200", "runner:base-9010-disk-0/vm-150-disk-1,size=20G"
	ca := strings.Repeat("a", 64)
	base := RunnerAttachment{Slot: "slot", Cluster: ca, UUID: "owned", Lease: "lease", CIDR: "10.30.0.0/24", IP: "10.30.0.5", Gateway: "10.30.0.1", Resolver: "8.8.8.8", Deny: "198.51.100.1/32", MAC: "02:11:22:33:44:55"}
	static := base
	static.Project, static.VNet, static.CIDR, static.IP, static.Gateway, static.Subnets, static.Open = "p", "v1", "10.2.3.0/24", "10.2.3.7", "10.2.3.1", "10.2.3.0/24", "10.2.1.0/24,10.2.3.0/24"
	dhcp := static
	dhcp.DHCP, dhcp.IP, dhcp.Resolver = true, "", dhcp.Gateway
	for name, tc := range map[string]struct {
		a            RunnerAttachment
		bridge, ip   string
		filter, open []string
	}{
		"isolated":     {base, "pcrunnet", "ip=10.30.0.5/24,gw=10.30.0.1", []string{"10.30.0.5"}, nil},
		"static":       {static, "v1", "ip=10.2.3.7/24,gw=10.2.3.1", []string{"10.2.3.7"}, []string{"10.2.1.0/24", "10.2.3.0/24"}},
		"project-dhcp": {dhcp, "v1", "ip=dhcp", []string{"10.2.3.0/24", "0.0.0.0"}, []string{"10.2.1.0/24", "10.2.3.0/24"}},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var cfg VMConfig
			var options map[string]any
			var sets, entries []IPSet
			var rules []FirewallRule
			var zones []SDNZone
			var status, liveNIC string
			var configured, posted, refuseAfter int
			reset := func() {
				mu.Lock()
				defer mu.Unlock()
				cfg = VMConfig{"name": "pc-build-1800000000-0123456789ab", "digest": "d", "tags": "pc-runner-pool", "cores": 2, "sockets": 1, "memory": 4096, "balloon": 0, "boot": "order=scsi0", "scsi0": clone, "scsihw": "virtio-scsi-single", "ide2": "runner:vm-150-cloudinit,media=cdrom", "onboot": 0, "ciupgrade": 0, "smbios1": "uuid=owned"}
				options, sets, entries, rules, status, liveNIC, configured = map[string]any{}, nil, nil, nil, "stopped", "", 0
				posted, refuseAfter = 0, -1
				zones = []SDNZone{{Zone: RunnerZone, Type: "simple", Nodes: "pve1"}, {Zone: "z", Type: "simple"}}
				if tc.a.DHCP {
					zones[1].DHCP = "dnsmasq"
				}
			}
			get := func(read func(*http.Request) any) func(http.ResponseWriter, *http.Request) {
				return func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					_ = r.ParseForm()
					_ = json.NewEncoder(w).Encode(map[string]any{"data": read(r)})
				}
			}
			const vm = "/api2/json/nodes/pve1/qemu/150"
			const image = `"template":1,"tags":"pc-runner-image;pc-img-ubuntu-2404-runner;pc-v-` + version + `"`
			done := say(`{"data":{"status":"stopped","exitstatus":"OK"}}`)
			project := SDNVnet{Vnet: "v1", Alias: OwnershipAlias("p", "app"), Zone: "z"}
			subnet := map[string]any{"cidr": "10.2.3.0/24", "gateway": "10.2.3.1", "dhcp-range": []map[string]string{{"start-address": "10.2.3.10", "end-address": "10.2.3.99"}}}
			_, c := fakePVE(t, fakeRoutes{
				"GET /api2/json/nodes/pve1/certificates/info":           say(fmt.Sprintf(`{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, ca)),
				"GET /api2/json/nodes":                                  say(`{"data":[{"node":"pve1","status":"online"}]}`),
				"GET /api2/json/pools/proxcloud-runners":                say(`{"data":{"poolid":"proxcloud-runners","members":[{"type":"qemu","node":"pve1","vmid":150}]}}`),
				"GET /api2/json/nodes/pve1/qemu/9010/config":            say(`{"data":{` + image + `,"scsihw":"virtio-scsi-single","scsi0":"runner:base-9010-disk-0,size=8G"}}`),
				"GET /api2/json/nodes/pve1/qemu/9010/firewall/rules":    say(`{"data":[]}`),
				"GET /api2/json/storage":                                say(`{"data":[{"storage":"runner","type":"lvmthin","content":"images"}]}`),
				"GET /api2/json/cluster/firewall/options":               say(`{"data":{"enable":1}}`),
				"GET /api2/json/nodes/pve1/firewall/options":            say(`{"data":{"nftables":1}}`),
				"GET /api2/json/cluster/firewall/groups":                say(`{"data":[]}`),
				"GET /api2/json/cluster/firewall/ipset":                 say(`{"data":[]}`),
				"GET /api2/json/nodes/pve1/tasks/UPID:pve1:task/status": done,
				"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
					_, _ = fmt.Fprint(w, map[string]string{
						"vm":      `{"data":[{"type":"qemu","node":"pve1","vmid":150},{"type":"qemu","node":"pve1","vmid":9010,"maxdisk":8589934592,"pool":"pc-templates",` + image + `}]}`,
						"node":    `{"data":[{"type":"node","node":"pve1","status":"online"}]}`,
						"storage": `{"data":[{"type":"storage","node":"pve1","storage":"runner","status":"available"}]}`,
					}[r.URL.Query().Get("type")])
				},
				"GET /api2/json/cluster/sdn/zones": get(func(*http.Request) any { return zones }),
				"GET /api2/json/cluster/sdn/vnets": get(func(*http.Request) any {
					return []SDNVnet{project, {Vnet: "v2", Alias: OwnershipAlias("p", "db"), Zone: "z"}}
				}),
				"GET /api2/json/cluster/sdn/vnets/v1/subnets":       get(func(*http.Request) any { return []any{subnet} }),
				"GET /api2/json/cluster/sdn/vnets/v2/subnets":       say(`{"data":[{"cidr":"10.2.1.0/24"}]}`),
				"GET /api2/json/cluster/sdn/vnets/pcrunnet":         say(`{"data":{"vnet":"pcrunnet","zone":"pcrunzon"}}`),
				"GET /api2/json/cluster/sdn/vnets/pcrunnet/subnets": say(`{"data":[{"cidr":"10.30.0.0/24","gateway":"10.30.0.1","snat":1}]}`),
				"GET " + vm + "/status/current":                     get(func(*http.Request) any { return map[string]any{"status": status} }),
				"GET " + vm + "/config": get(func(r *http.Request) any {
					if r.Form.Get("current") == "1" && liveNIC != "" {
						live := maps.Clone(cfg)
						live["net0"] = liveNIC
						return live
					}
					return cfg
				}),
				"POST " + vm + "/config": get(func(r *http.Request) any {
					configured++
					for k := range r.Form {
						if k != "delete" && k != "digest" {
							cfg[k] = r.Form.Get(k)
						}
					}
					for k := range strings.SplitSeq(r.Form.Get("delete"), ",") {
						delete(cfg, k)
					}
					return "UPID:pve1:task"
				}),
				"GET " + vm + "/firewall/options": get(func(*http.Request) any { return options }),
				"PUT " + vm + "/firewall/options": get(func(r *http.Request) any {
					for k := range r.Form {
						options[k] = r.Form.Get(k)
					}
					return nil
				}),
				"GET " + vm + "/firewall/ipset": get(func(*http.Request) any { return sets }),
				"POST " + vm + "/firewall/ipset": get(func(r *http.Request) any {
					sets = append(sets, IPSet{Name: r.Form.Get("name")})
					return nil
				}),
				"GET " + vm + "/firewall/ipset/ipfilter-net0": get(func(*http.Request) any { return entries }),
				"POST " + vm + "/firewall/ipset/ipfilter-net0": get(func(r *http.Request) any {
					entries = append(entries, IPSet{CIDR: r.Form.Get("cidr")})
					return nil
				}),
				"GET " + vm + "/firewall/rules": get(func(*http.Request) any {
					for i := range rules {
						rules[i].Pos = i
					}
					return rules
				}),
				// Proxmox takes a pos here, does not read it, and puts the rule on top (create_rule in PVE/API2/Firewall/Rules.pm).
				"POST " + vm + "/firewall/rules": func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					if posted == refuseAfter {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					posted++
					_ = r.ParseForm()
					rules = slices.Insert(rules, 0, FirewallRule{Type: r.Form.Get("type"), Action: r.Form.Get("action"), Dest: r.Form.Get("dest"), Proto: r.Form.Get("proto"), DPort: r.Form.Get("dport"), Enable: 1, Comment: r.Form.Get("comment")})
					_, _ = w.Write([]byte(`{"data":null}`))
				},
			})
			p := RunnerBootProfile{Identity: RunnerVMIdentity{Cluster: ca, Node: "pve1", Name: "pc-build-1800000000-0123456789ab", UUID: "owned", Store: "runner", VMID: 150, TemplateID: 9010}, Slot: "slot", Tag: "pc-runner-pool", CPU: 2, Memory: 4096, Disk: 20, Version: version, Attachment: tc.a, Deadline: time.Now().Add(time.Hour)}
			ctx := t.Context()
			arm := func() error { return c.ArmRunnerBoot(ctx, p, func(context.Context) error { return nil }) }

			reset()
			if err := arm(); err != nil {
				t.Fatal(err)
			}
			if _, err := c.CheckRunnerBoot(ctx, p); err != nil {
				t.Fatal("stopped:", err)
			}
			mu.Lock()
			status = "running"
			mu.Unlock()
			if _, err := c.CheckRunnerBoot(ctx, p); err != nil {
				t.Fatal("running:", err)
			}
			mu.Lock()
			var filter, open []string
			for _, e := range entries {
				filter = append(filter, e.CIDR)
			}
			for _, r := range rules[:len(rules)-1] {
				if r.Action == "ACCEPT" {
					open = append(open, r.Dest)
				}
			}
			if cfg.Str("net0") != "virtio=02:11:22:33:44:55,bridge="+tc.bridge+",firewall=1" || cfg.Str("ipconfig0") != tc.ip || cfg.Str("nameserver") != tc.a.Resolver ||
				!slices.Equal(filter, tc.filter) || !slices.Equal(open, tc.open) || (fmt.Sprint(options["dhcp"]) == "1") != tc.a.DHCP {
				t.Fatalf("card %v %v %v, filter %v, open %v, options %v", cfg["net0"], cfg["ipconfig0"], cfg["nameserver"], filter, open, options)
			}
			status = "stopped"
			mu.Unlock()
			if err := c.DetachRunnerBoot(ctx, p, func() error { return nil }); err != nil || cfg.Str("net0")+cfg.Str("ipconfig0")+cfg.Str("nameserver") != "" {
				t.Fatal("detach", err, cfg)
			}

			// A pass that stopped between two rules is finished by the next one, and no rule goes in twice.
			reset()
			mu.Lock()
			refuseAfter = 3
			mu.Unlock()
			if err := arm(); err == nil || configured != 0 || len(rules) != 3 {
				t.Fatal("interrupted", err, configured, len(rules))
			}
			mu.Lock()
			refuseAfter = -1
			mu.Unlock()
			if err := arm(); err != nil || posted != len(tc.a.rules()) {
				t.Fatal("resumed", err, posted)
			}
			if _, err := c.CheckRunnerBoot(ctx, p); err != nil {
				t.Fatal("resumed:", err)
			}

			// What differs before the arming keeps the card off the VM.
			for what, edit := range map[string]func(){
				"mode of the network": func() {
					z := &zones[0]
					if tc.a.VNet != "" {
						z = &zones[1]
					}
					if z.DHCP == "" {
						z.DHCP = "dnsmasq"
					} else {
						z.DHCP = ""
					}
				},
				"another card": func() { cfg["net0"] = "virtio=02:11:22:33:44:55,bridge=vmbr0,firewall=1" },
				"wider filter": func() { sets, entries = []IPSet{{Name: "ipfilter-net0"}}, []IPSet{{CIDR: "10.0.0.0/8"}} },
				"foreign rule": func() { rules = []FirewallRule{{Type: "out", Action: "ACCEPT", Enable: 1}} },
				"first rules":  func() { rules = tc.a.rules()[:2] },
				"one more set": func() { sets = []IPSet{{Name: "ipfilter-net0"}, {Name: "ipfilter-net1"}} },
			} {
				reset()
				mu.Lock()
				edit()
				mu.Unlock()
				if err := arm(); !errors.Is(err, ErrRunnerVMIdentity) || configured != 0 {
					t.Errorf("%s: armed %d times, %v", what, configured, err)
				}
			}
			// What changes after it is seen before the start and before the credential.
			for what, edit := range map[string]func(){
				"bridge":      func() { cfg["net0"] = "virtio=02:11:22:33:44:55,bridge=other,firewall=1" },
				"live bridge": func() { status, liveNIC = "running", "virtio=02:11:22:33:44:55,bridge=other,firewall=1" },
				"address": func() {
					cfg["ipconfig0"] = map[bool]string{true: "ip=10.2.3.7/24,gw=10.2.3.1", false: "ip=dhcp"}[tc.a.DHCP]
				},
				"resolver":     func() { cfg["nameserver"] = "9.9.9.9" },
				"filter":       func() { entries = append(entries, IPSet{CIDR: "10.2.3.8"}) },
				"filter gone":  func() { entries = nil },
				"dhcp option":  func() { options["dhcp"] = map[bool]string{true: "0", false: "1"}[tc.a.DHCP] },
				"rule removed": func() { rules = rules[1:] },
				"network":      func() { zones = nil },
			} {
				reset()
				if err := arm(); err != nil {
					t.Fatal(err)
				}
				mu.Lock()
				edit()
				mu.Unlock()
				if _, err := c.CheckRunnerBoot(ctx, p); !errors.Is(err, ErrRunnerVMIdentity) {
					t.Errorf("%s: boot allowed: %v", what, err)
				}
			}
		})
	}
}
