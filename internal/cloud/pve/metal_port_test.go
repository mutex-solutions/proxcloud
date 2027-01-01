package pve

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
)

type portFake struct {
	*sandboxFake
	id                                         *MetalPortIdentity
	pending, guestFail, saveFail, shortMTU, ha bool
	guestNew                                   bool // the guest started again
	starts, opens, deletes                     int
	files                                      map[string]string
	// saveLost and forgetFail: the journal call answers an error, after the commit and without it.
	readFail, saveLost, forgetFail, cloneFail bool
	volumes                                   []StorageContent // what is left under the VM's number
	onOpen                                    func()           // runs before an accepted link-up, which then waits in queued
	queued                                    func()
	blocked                                   []string // cluster APIs that the guest drops, as its service was installed
	guestExit, installs                       int
}

func (f *portFake) PortIdentity(context.Context, string) (*MetalPortIdentity, error) {
	if f.readFail {
		return nil, errors.New("journal read refused")
	}
	return f.id, nil
}
func (f *portFake) SavePortIdentity(_ context.Context, id MetalPortIdentity) error {
	if f.saveLost {
		f.id = &id
		return errors.New("save answer lost")
	}
	if f.saveFail || f.id != nil {
		return errors.New("save refused")
	}
	f.id = &id
	return nil
}
func (f *portFake) ForgetPortIdentity(_ context.Context, id MetalPortIdentity) error {
	if f.forgetFail || !reflect.DeepEqual(f.id, &id) {
		return errPortIdentity
	}
	f.id = nil
	return nil
}

func newPortFake(t *testing.T) (*portFake, MetalPort) {
	t.Helper()
	base, s := newSandboxFake(t)
	f := &portFake{sandboxFake: base, files: map[string]string{}, volumes: []StorageContent{}}
	s.ServiceID = "provider"
	p := MetalPort{Service: s, Journal: f, CIDRPool: "10.100.0.0/16", Admit: func(context.Context) error { return nil }, MetalPortSpec: MetalPortSpec{
		LeaseID: "lease", Generation: 3, ProjectID: "p", ServiceID: s.ServiceID, Node: "pve1", ClusterCA: strings.Repeat("a", 64),
		Template: "debian-13", Storage: "disks", WireBridge: "vmbr9", WireVLAN: 451, MAC: "02:00:00:00:00:ab", MTU: 1430,
		VNet: "vtenant", CIDR: "10.100.0.0/24", IP: "10.100.0.9", Gateway: "10.100.0.1"}}
	tpl := f.addVM(901, "template", TemplatePool)
	tpl.template, tpl.tags = true, "pc-public;pc-img-debian-13"
	tpl.cfg = VMConfig{"tags": tpl.tags, "template": 1, "scsihw": "virtio-scsi-single", "scsi0": "disks:base-901-disk-0,size=5G", "boot": "order=scsi0"}
	f.onClone = func() {
		vm := f.vms[210]
		vm.status = "stopped"
		delete(vm.cfg, "template")
		vm.cfg["scsi0"], vm.cfg["ide2"] = "disks:vm-210-disk-0,size=5G", "disks:vm-210-cloudinit,media=cdrom"
		vm.cfg["smbios1"], vm.cfg["name"], vm.cfg["digest"] = "uuid=21259988-4acf-4321-84c3-d364c4ef8054", vm.name, "digest"
	}
	f.groups["g1234567"], f.grpNote["g1234567"] = []FirewallRule{}, OwnershipAlias("p", DefaultSecurityGroupName)
	const path = "/nodes/pve1/qemu/210"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api2/json")
		vm := f.vms[210]
		if strings.HasPrefix(key, "GET /nodes/pve1/tasks/") {
			if f.queued != nil {
				f.queued()
				f.queued = nil
			}
			if f.cloneFail && strings.Contains(key, "qmclone") {
				reply(w, map[string]any{"status": "stopped", "exitstatus": "clone failed: no space left"})
				return
			}
		}
		if vm == nil && strings.HasPrefix(r.URL.Path, "/api2/json"+path+"/") {
			w.WriteHeader(http.StatusInternalServerError) // as Proxmox: the configuration file does not exist
			return
		}
		switch key {
		case "GET /nodes/pve1/certificates/info":
			reply(w, []map[string]string{{"filename": "pve-root-ca.pem", "fingerprint": p.ClusterCA}})
		case "POST /pools", "POST " + path + "/agent/ping":
			reply(w, nil)
		case "GET /pools/" + MetalPortPool:
			pool := PoolInfo{PoolID: MetalPortPool}
			if vm != nil {
				pool.Members = []PoolMember{{Node: "pve1", VMID: 210, Type: "qemu"}}
			}
			reply(w, pool)
		case "GET /nodes/pve1/storage/disks/content":
			if r.URL.Query().Get("vmid") != "210" || r.URL.Query().Get("content") != "images" {
				t.Error("listed other volumes")
			}
			reply(w, f.volumes)
		case "GET /cluster/ha/resources":
			if f.ha {
				reply(w, []HAResource{{SID: "vm:210"}})
			} else {
				reply(w, []HAResource{})
			}
		case "GET /cluster/sdn/vnets":
			reply(w, []SDNVnet{{Vnet: p.VNet, Zone: ZoneIDFor(p.ProjectID), Alias: OwnershipAlias("p", "private")}})
		case "GET /cluster/sdn/zones":
			reply(w, []SDNZone{{Zone: ZoneIDFor(p.ProjectID), Type: "evpn", MTU: map[bool]int{false: 1450, true: 1400}[f.shortMTU]}})
		case "GET " + path + "/status/current":
			reply(w, VMStatus{Status: vm.status, Tags: vm.cfg.Str("tags")})
		case "GET " + path + "/config":
			cfg := maps.Clone(vm.cfg)
			if f.pending && r.URL.Query().Get("current") != "1" {
				cfg["net1"] = strings.Replace(cfg.Str("net1"), "tag=451", "tag=452", 1)
			}
			reply(w, cfg)
		case "POST " + path + "/config":
			if r.FormValue("digest") != "digest" {
				t.Error("missing config fence")
			}
			if !(portVM{live: VMConfig{"net0": r.FormValue("net0"), "net1": r.FormValue("net1")}}).isolated() {
				f.opens++
				if f.onOpen != nil {
					f.onOpen()
					nics := [2]string{r.FormValue("net0"), r.FormValue("net1")}
					f.queued = func() { vm.cfg["net0"], vm.cfg["net1"] = nics[0], nics[1] }
					reply(w, "UPID:pve1:1:1:1:qmconfig:210:x:")
					return
				}
			}
			f.serve(w, r)
		case "POST " + path + "/status/start":
			if f.id == nil || !f.id.links(vm.cfg, true) || vm.pool != MetalPortPool {
				t.Error("started before durable ownership or before both links were down")
			}
			vm.status = "running"
			f.starts++
			f.serve(w, r)
		case "POST " + path + "/status/stop":
			vm.status = "stopped"
			f.serve(w, r)
		case "POST " + path + "/agent/file-write":
			f.files[r.FormValue("file")] = r.FormValue("content")
			reply(w, nil)
		case "POST " + path + "/agent/exec":
			_ = r.ParseForm()
			switch cmd := r.Form["command"]; {
			case slices.Contains(cmd, "-ec"):
				_, args, _ := strings.Cut(f.files["/run/systemd/system/proxcloud-port.service"], " install ")
				f.blocked, f.guestExit = strings.Fields(args)[5:], 0
				f.installs++
				f.guestNew = false
			case f.guestNew:
				f.guestExit = guestRestarted
			case len(cmd) > 9 && cmd[4] == "check" && !slices.Equal(cmd[10:], f.blocked):
				f.guestExit = guestBlocks
			default:
				f.guestExit = 0
			}
			reply(w, map[string]int{"pid": 1})
		case "GET " + path + "/agent/exec-status":
			reply(w, map[string]any{"exited": 1, "exitcode": max(map[bool]int{true: 1}[f.guestFail], f.guestExit), "out-data": "1 1"})
		case "GET " + path + "/snapshot":
			reply(w, []Snapshot{{Name: "current"}})
		case "DELETE " + path:
			if vm.status != "stopped" || r.URL.Query().Has("destroy-unreferenced-disks") {
				t.Error("unsafe destroy")
			}
			delete(f.vms, 210)
			f.deletes++
			reply(w, "UPID:pve1:1:1:1:qmdestroy:210:x:")
		default:
			f.serve(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	var err error
	s.C, err = New(Config{APIURL: srv.URL, TokenID: "test@pve!test", Secret: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return f, p
}

func TestMetalPortLifecycle(t *testing.T) {
	ctx := t.Context()
	f, p := newPortFake(t)
	for range 2 {
		if err := p.EnsurePort(ctx); err != nil {
			t.Fatal(err)
		}
	}
	vm := f.vms[210]
	if f.starts != 1 || f.opens != 0 || len(f.id.Disks) != 2 || len(f.files) != 2 || !strings.Contains(f.files["/run/systemd/system/proxcloud-port.service"], "Type=oneshot") {
		t.Fatal("clone not prepared closed exactly once")
	}
	if err := p.SetStage(ctx, PortCustomer); err != nil {
		t.Fatal(err)
	}
	if f.opens != 1 || !f.id.links(vm.cfg, false) || !slices.Equal(cidrsOf(vm.sets["ipfilter-net0"]), []string{p.IP}) || len(vm.rules) != 1 || vm.rules[0].Action != "g1234567" || vm.opts["dhcp"] != "0" {
		t.Fatalf("wrong customer port: %+v", vm)
	}
	if err := p.DeleteSecurityGroup(ctx, p.ProjectID, "g1234567"); err == nil {
		t.Fatal("deleted in-use group")
	}
	if machine, gateway, err := p.Seen(ctx); err != nil || !machine || !gateway {
		t.Fatal(machine, gateway, err)
	}
	vm.opts["macfilter"] = "0"
	if _, err := p.Observe(ctx); err == nil {
		t.Fatal("accepted disabled MAC filter")
	}
	if err := p.Delete(ctx); err == nil {
		t.Fatal("deleted open port")
	}
	if err := p.SetStage(ctx, PortClosed); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"smbios1", "tags", "scsi0", "unused0"} {
		orig := vm.cfg[key]
		vm.cfg[key] = "disks:vm-210-disk-9,size=5G"
		if key == "smbios1" {
			vm.cfg[key] = "uuid=12345678-9abc-4def-89ab-123456789abc"
		}
		if err := p.Delete(ctx); err == nil || f.deletes != 0 || vm.status != "running" {
			t.Fatalf("changed VM after %s drift", key)
		}
		if orig == nil {
			delete(vm.cfg, key)
		} else {
			vm.cfg[key] = orig
		}
	}
	if err := p.Delete(ctx); err != nil || f.deletes != 1 || f.id != nil {
		t.Fatalf("delete: %v", err)
	}
}

// A maintenance port reaches the install services and no project, whatever a caller or a drift asks for.
func TestMetalPortMaintenance(t *testing.T) {
	ctx := t.Context()
	f, p := newPortFake(t)
	p.ProjectID, p.VNet, p.CIDR, p.IP, p.Gateway = "", "vmbr_svc", "192.0.2.0/24", "192.0.2.20", "192.0.2.1"
	p.Maintenance = &MetalMaintenance{Allow: []netip.AddrPort{netip.MustParseAddrPort("192.0.2.5:6385"), netip.MustParseAddrPort("192.0.2.6:8443")}, Conductor: netip.MustParsePrefix("192.0.2.5/32")}
	if err := p.EnsurePort(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.SetStage(ctx, PortCustomer); err == nil || f.opens != 0 {
		t.Fatalf("opened to a customer: %v", err)
	}
	if err := p.SetStage(ctx, PortService); err != nil {
		t.Fatal(err)
	}
	vm := f.vms[210]
	if !strings.Contains(vm.cfg.Str("net0"), "bridge=vmbr_svc") || vm.opts["policy_in"] != "DROP" || vm.opts["policy_out"] != "DROP" || len(vm.rules) != 3 ||
		slices.ContainsFunc(vm.rules, func(r FirewallRule) bool { return r.Type == "group" }) {
		t.Fatalf("wrong service port: %+v", vm)
	}
	if o, err := p.Observe(ctx); err != nil || o.Stage != PortService || !o.Forwarding {
		t.Fatal(o, err)
	}
	vm.rules = append(vm.rules, FirewallRule{Pos: 3, Type: "out", Action: "ACCEPT", Enable: 1})
	if _, err := p.Observe(ctx); err == nil {
		t.Fatal("accepted an extra rule")
	}
	for name, change := range map[string]func(*MetalPort){
		"project":       func(p *MetalPort) { p.ProjectID = "p" },
		"no services":   func(p *MetalPort) { p.Maintenance = &MetalMaintenance{Conductor: p.Maintenance.Conductor} },
		"any conductor": func(p *MetalPort) { p.Maintenance = &MetalMaintenance{Allow: p.Maintenance.Allow} },
	} {
		bad := p
		change(&bad)
		if err := bad.SetStage(ctx, PortService); err == nil || f.opens != 1 {
			t.Errorf("%s: opened: %v", name, err)
		}
	}

	// The project's own network under the name of the service bridge.
	f, p = newPortFake(t)
	p.Maintenance = &MetalMaintenance{Allow: []netip.AddrPort{netip.MustParseAddrPort("10.100.0.5:6385")}, Conductor: netip.MustParsePrefix("10.100.0.5/32")}
	p.ProjectID = ""
	if err := p.EnsurePort(ctx); err != nil {
		t.Fatal(err)
	}
	if err := p.SetStage(ctx, PortService); err == nil || f.opens != 0 {
		t.Fatalf("opened to a tenant network: %v", err)
	}
}

// A detach whose destroy went through, but whose journal write did not, must finish on a retry.
func TestMetalPortDeleteRetry(t *testing.T) {
	ctx := t.Context()
	f, p := newPortFake(t)
	if err := p.EnsurePort(ctx); err != nil {
		t.Fatal(err)
	}
	f.forgetFail = true
	if err := p.Delete(ctx); err == nil || f.deletes != 1 || f.id == nil {
		t.Fatalf("want a destroyed VM that is still recorded: %v", err)
	}
	f.forgetFail = false
	for name, vols := range map[string][]StorageContent{"left disk": {{VolID: "disks:vm-210-disk-0", VMID: 210}}, "no answer": nil} {
		f.volumes = vols
		if err := p.Delete(ctx); err == nil || f.id == nil {
			t.Fatalf("%s: released the port", name)
		}
	}
	f.volumes = []StorageContent{}
	other := f.addVM(210, "other", "pc-p") // the freed number went to another VM
	other.cfg["smbios1"] = "uuid=12345678-9abc-4def-89ab-123456789abc"
	if err := p.Delete(ctx); err == nil || f.id == nil || f.deletes != 1 {
		t.Fatalf("took another VM for the port: %v", err)
	}
	delete(f.vms, 210)
	if err := p.SetStage(ctx, PortCustomer); err == nil {
		t.Fatal("opened a port without a VM")
	}
	for range 2 { // the second pass has no record any more
		if err := p.SetStage(ctx, PortClosed); err != nil {
			t.Fatal(err)
		}
		if err := p.Delete(ctx); err != nil || f.id != nil || f.deletes != 1 {
			t.Fatalf("retry: %v", err)
		}
	}
}

// One failure after an accepted clone must not block the attach for ever.
func TestMetalPortCloneRetry(t *testing.T) {
	for _, fault := range []string{"clone task", "configure", "save", "save answer lost", "journal down"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			f, p := newPortFake(t)
			switch fault {
			case "clone task":
				f.cloneFail = true
			case "configure":
				f.fail = func(method, path string) bool { return method == "POST" && strings.HasSuffix(path, "/210/config") }
			case "save":
				f.saveFail = true
			case "save answer lost":
				f.saveLost = true
			case "journal down":
				f.saveFail = true
				p.Journal = journalDownAfterSave{f}
			}
			keep := fault == "save answer lost" || fault == "journal down"
			if err := p.EnsurePort(ctx); err == nil || f.starts != 0 {
				t.Fatalf("started: %v", err)
			}
			if keep != (f.vms[210] != nil) || keep == (f.deletes == 1) {
				t.Fatalf("clone kept %v, deletes %d", f.vms[210] != nil, f.deletes)
			}
			f.cloneFail, f.fail, f.saveFail, f.saveLost, f.readFail = false, nil, false, false, false
			err := p.EnsurePort(ctx)
			if fault == "journal down" { // nothing says whose the clone is: name it for the operator
				if err == nil || !strings.Contains(err.Error(), "VM 210 (pc-metal-lease-3-") || f.deletes != 0 {
					t.Fatalf("left clone: %v", err)
				}
				if err := p.Delete(ctx); err == nil {
					t.Fatal("delete did not report the left clone")
				}
				return
			}
			if err != nil || f.starts != 1 || f.id == nil {
				t.Fatalf("retry: %v", err)
			}
		})
	}
}

type journalDownAfterSave struct{ *portFake }

func (j journalDownAfterSave) SavePortIdentity(ctx context.Context, id MetalPortIdentity) error {
	j.readFail = true
	return j.portFake.SavePortIdentity(ctx, id)
}

// Only an answer may be judged: drift is a ConflictError, anything else says nothing about the port. A port that was
// changed by hand can be closed and deleted, and a closed one gets no further write.
func TestMetalPortObserveDriftOrNoAnswer(t *testing.T) {
	ctx := t.Context()
	f, p := newPortFake(t)
	var tasks int
	p.Task = func(UPID) { tasks++ }
	if err := errors.Join(p.EnsurePort(ctx), p.SetStage(ctx, PortCustomer)); err != nil || tasks == 0 {
		t.Fatal(tasks, err)
	}
	var drift *ConflictError
	f.grpNote["g1234567"] = OwnershipAlias("other", DefaultSecurityGroupName)
	if _, err := p.Observe(ctx); !errors.As(err, &drift) {
		t.Fatalf("the group of another project: %v", err)
	}
	f.grpNote["g1234567"] = OwnershipAlias("p", DefaultSecurityGroupName)
	down := p
	down.Service = &Service{C: p.C, ServiceID: p.Service.ServiceID, PoolPrefix: p.PoolPrefix}
	var err error
	if down.C, err = New(Config{APIURL: "http://127.0.0.1:1", TokenID: "test@pve!test", Secret: "test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := down.Observe(ctx); err == nil || errors.As(err, &drift) {
		t.Fatalf("no answer was taken for drift: %v", err)
	}
	f.vms[210].cfg["net0"] = strings.Replace(f.vms[210].cfg.Str("net0"), "bridge=vtenant", "bridge=vother", 1)
	if _, err := p.Observe(ctx); !errors.As(err, &drift) {
		t.Fatalf("another bridge: %v", err)
	}
	if err := p.SetStage(ctx, PortClosed); err != nil {
		t.Fatal(err)
	}
	tasks = 0
	if err := p.SetStage(ctx, PortClosed); err != nil || tasks != 0 {
		t.Fatalf("closed twice with %d tasks: %v", tasks, err)
	}
	if err := p.Delete(ctx); err != nil || f.deletes != 1 {
		t.Fatalf("delete: %v", err)
	}
}

// A stop counts as a restart only when nothing else stands against the port.
func TestMetalPortRestartedOrChanged(t *testing.T) {
	ctx := t.Context()
	f, p := newPortFake(t)
	if err := errors.Join(p.EnsurePort(ctx), p.SetStage(ctx, PortCustomer)); err != nil {
		t.Fatal(err)
	}
	vm := f.vms[210]
	observe := func(when string, restarted bool) {
		t.Helper()
		_, err := p.Observe(ctx)
		var drift *ConflictError
		if !errors.As(err, &drift) || errors.Is(err, ErrPortRestarted) != restarted {
			t.Fatalf("%s: %v, want restarted %t", when, err, restarted)
		}
	}
	f.guestNew = true
	observe("new system in the guest", true)
	f.guestNew, f.guestFail = false, true
	observe("other rules in the guest", false)
	f.guestFail = false
	vm.status = "stopped"
	observe("stopped", true)
	for key, change := range map[string][2]string{"net0": {"bridge=vtenant", "bridge=vother"}, "net1": {"tag=451", "tag=452"}, "tags": {"pc-metal-lease", "pc-metal-other"}} {
		was := vm.cfg.Str(key)
		vm.cfg[key] = strings.Replace(was, change[0], change[1], 1)
		observe("stopped, with another "+key, false)
		vm.cfg[key] = was
	}
	vm.opts["macfilter"] = "0"
	observe("stopped, without its filter", false)
}

// Proxmox can apply an accepted link-up after the caller has gone. The port must still end closed.
func TestMetalPortCancelledOpenIsClosed(t *testing.T) {
	f, p := newPortFake(t)
	if err := p.EnsurePort(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.onOpen = cancel
	err := p.SetStage(ctx, PortCustomer)
	if f.queued != nil {
		f.queued()
	}
	if err == nil || f.opens != 1 || !f.id.links(f.vms[210].cfg, true) {
		t.Fatalf("left open: %v", err)
	}
}

func TestMetalPortClosedOnUncertainty(t *testing.T) {
	for _, fault := range []string{"pool prefix", "journal", "pending", "guest", "firewall", "guard", "generation", "cluster", "mtu", "path mtu", "ha"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			f, p := newPortFake(t)
			if fault == "pool prefix" {
				p.PoolPrefix = "proxcloud-"
			}
			f.saveFail = fault == "journal"
			err := p.EnsurePort(ctx)
			if f.saveFail || fault == "pool prefix" {
				if err == nil || f.starts != 0 {
					t.Fatal("started unowned port")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch fault {
			case "pending":
				f.pending = true
			case "guest":
				f.guestFail = true
			case "firewall":
				f.dcOff = true
			case "guard":
				p.Admit = func(context.Context) error { return errors.New("guard unavailable") }
			case "generation":
				p.Generation++
			case "cluster":
				p.ClusterCA = strings.Repeat("b", 64)
			case "path mtu":
				f.shortMTU = true
			case "ha":
				f.ha = true
			case "mtu":
				p.MTU++
			}
			if err := p.SetStage(ctx, PortCustomer); err == nil || f.opens != 0 {
				t.Fatalf("opened on %s: %v", fault, err)
			}
		})
	}
}

func TestMetalPortGenericWritesRefused(t *testing.T) {
	ctx := t.Context()
	f, s := newSandboxFake(t)
	vm := f.addVM(210, "port", s.PoolFor("p"))
	vm.tags = "pc-metal-lease"
	vm.cfg["tags"] = vm.tags
	for _, err := range []error{s.MigrateServer(ctx, 210, "other"), s.SecureVM(ctx, "pve1", 210), s.SetIPFilter(ctx, "pve1", 210, "net0", nil), s.CreateServerBackup(ctx, "p", "210", "backup", StorageCapability{}, 0), s.DisableProtection(ctx, "p", "210"), s.AllowEgress(ctx, "pve1", 210), s.SetVMInboundPorts(ctx, "pve1", 210, []int{80}), s.SetLBRules(ctx, "pve1", 210, nil)} {
		var conflict *ConflictError
		if !errors.As(err, &conflict) {
			t.Errorf("want HTTP 409 conflict, got %v", err)
		}
	}
	vm.tags = ""
	vm.pool = MetalPortPool
	delete(vm.cfg, "tags")
	if err := s.MigrateServer(ctx, 210, "other"); err == nil {
		t.Error("migrated untagged port")
	}
	if _, err := s.ReconcileProtection(ctx, ClusterResource{VMID: 210, Pool: MetalPortPool}); err == nil || len(f.writes) != 0 {
		t.Fatalf("generic mutation: %v, %v", err, f.writes)
	}
}

// Run the embedded guest readback without any guest privileges or network
// devices. One omitted source check must fail even if both redirects exist.
func TestMetalPortGuestReadback(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	const fixture = `
import json,runpy,sys
from unittest.mock import patch
mac,wire='02:00:00:00:00:01','02:00:00:00:00:02'
sys.argv=['port','check',mac,wire,'192.0.2.2','192.0.2.1','1430']
links=[dict(ifname=n,address=m,flags=['UP','PROMISC'],mtu=1430) for n,m in [('a',mac),('b',wire)]]
def flower(proto,pref,keys,target):
    action='mirred (Egress Redirect to device '+target+') stolen' if target else 'gact action drop'
    return f'filter protocol {proto} pref {pref} flower chain 0 handle 0x1\n  {keys}\n  action order 1: {action}\n'
filters={'a':flower('ip',1,'dst_mac '+mac+'\n  dst_ip 192.0.2.2','b')+flower('arp',2,'arp_tip 192.0.2.2','b'),
         'b':flower('ip',1,'ip_proto udp\n  src_port 67',None)+flower('ip',2,'src_mac '+mac+'\n  src_ip 192.0.2.2','a')+flower('arp',3,'src_mac '+mac+'\n  arp_sha '+mac+'\n  arp_sip 192.0.2.2','a')}
def answer(args, text):
    if args[0]=='ip': return json.dumps(links)
    if args[0]=='sysctl': return '0'
    return filters[args[-2]] if args[-1]=='ingress' else ''
def check(expected, code=1):
    with patch('subprocess.check_output',answer),patch('pathlib.Path.read_text',return_value='1'),patch('pathlib.Path.exists',return_value=code!=4):
        try: runpy.run_path('metal_port.py')
        except SystemExit as e: assert not expected and e.code==code
        else: assert expected
check(True)
for field in ['src_mac','src_ip','arp_sha','arp_sip','src_port','Redirect']:
    saved=filters['b']; filters['b']=saved.replace(field,'missing'); check(False); filters['b']=saved
# A block that is missing or left over is told apart from forwarding that is wrong.
saved=filters['b']
sys.argv.append('198.51.100.7')
check(False, 3)
filters['b']=flower('ip',1,'eth_type ipv4\n  dst_ip 198.51.100.7',None)+saved
check(True)
sys.argv.pop()
check(False, 3)
sys.argv.append('198.51.100.7')
filters['b']=filters['b'].replace('src_ip','missing')
check(False)
filters['b']=flower('ip',4,'eth_type ipv4\n  dst_ip 198.51.100.7',None)+saved # behind the redirect it blocks nothing
check(False)
sys.argv.pop()
filters['b']=saved
check(False, 4) # a system that started again has no file of ours
links[1]['mtu']=1500
check(False)
`
	if out, err := exec.CommandContext(t.Context(), python, "-I", "-c", fixture).CombinedOutput(); err != nil {
		t.Fatalf("guest readback: %v\n%s", err, out)
	}
}

// Newer systemd has several sockets that start networkd again right after a stop, and it puts IPv6 back on the NICs.
func TestMetalGuestKeepsNetworkdAway(t *testing.T) {
	if !strings.Contains(metalGuest, "'mask', '--runtime', '--now', 'systemd-networkd.service'") {
		t.Fatal("the port guest must mask systemd-networkd, a stop alone does not hold")
	}
}
