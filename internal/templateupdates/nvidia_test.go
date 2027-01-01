package templateupdates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/images"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
)

// nvidiaPVE is the smoke test's fake with what the driver job does beside: files, scripts, power-off, template, stores.
type nvidiaPVE struct {
	*smokePVE
	files    map[string]string // "vmid path" → content
	ran      []string          // the commands that ran through /usr/bin/env, by their last word
	avail    int64             // free bytes of the store
	offline  bool              // apt reaches nothing
	fails    string            // the command (by its last word) that ends with 1
	says     string            // its stderr
	noHold   bool              // the check in the test VM fails
	mgmt     map[string]string
	keepNIC  bool // Proxmox leaves net0 on the VM
	writeErr error
	charge   int64                // what each VM or template that a job made takes of avail
	cfgErr   func(vmid int) error // a config read that fails
	together []string             // starts beside another running VM of pc-templates, which has the one address
	rowsHook func()               // runs once, at the end of the next read of the cluster's VMs
}

func (f *nvidiaPVE) ClusterResources(ctx context.Context, kind string) ([]pve.ClusterResource, error) {
	rows, err := f.smokePVE.ClusterResources(ctx, kind)
	if hook := f.rowsHook; hook != nil {
		f.rowsHook = nil
		hook()
	}
	return rows, err
}

func (f *nvidiaPVE) ManagementBridges(context.Context, ...string) (map[string]string, error) {
	return f.mgmt, nil
}

func (f *nvidiaPVE) DetectStorage(context.Context) (map[string]pve.StorageCapability, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.read()
	free := f.avail
	for id, vm := range f.vms {
		if vm.cfg.Str("pool") == pve.TemplatePool && id < 9300 {
			free -= f.charge
		}
	}
	st := pve.StorageNodeState{Active: true, Total: 200 << 30, Avail: free}
	return map[string]pve.StorageCapability{"local-zfs": {Nodes: map[string]pve.StorageNodeState{"pve1": st, "pve2": st}}}, nil
}

func (f *nvidiaPVE) StartVM(ctx context.Context, node string, vmid int) (pve.UPID, error) {
	f.mu.Lock()
	for id, vm := range f.vms {
		if id != vmid && vm.running && vm.cfg.Str("pool") == pve.TemplatePool {
			f.together = append(f.together, fmt.Sprintf("%d beside %d", vmid, id))
		}
	}
	f.mu.Unlock()
	return f.smokePVE.StartVM(ctx, node, vmid)
}

// GetVMConfig leaves the pool out, which is no config key in Proxmox.
func (f *nvidiaPVE) GetVMConfig(ctx context.Context, node string, vmid int) (pve.VMConfig, error) {
	if f.cfgErr != nil {
		if err := f.cfgErr(vmid); err != nil {
			return nil, err
		}
	}
	cfg, err := f.smokePVE.GetVMConfig(ctx, node, vmid)
	delete(cfg, "pool")
	return cfg, err
}

// SetVMConfig writes a cloud-init drive as Proxmox does: its volume has a fixed name, so a second one is refused while the VM
// has the first.
func (f *nvidiaPVE) SetVMConfig(ctx context.Context, node string, vmid int, params map[string]string, del ...string) (pve.UPID, error) {
	params = maps.Clone(params)
	for k, v := range params {
		if store, ok := strings.CutSuffix(v, ":cloudinit"); ok {
			f.mu.Lock()
			has := hasCloudInitDrive(f.vms[vmid].cfg)
			f.mu.Unlock()
			if has {
				return "UPID:fail", nil
			}
			params[k] = fmt.Sprintf("%s:vm-%d-cloudinit,media=cdrom", store, vmid)
		}
	}
	return f.smokePVE.SetVMConfig(ctx, node, vmid, params, slices.DeleteFunc(slices.Clone(del), func(k string) bool { return k == "net0" && f.keepNIC })...)
}

func (f *nvidiaPVE) ResizeDisk(ctx context.Context, node string, vmid int, disk, size string) (pve.UPID, error) {
	up, err := f.smokePVE.ResizeDisk(ctx, node, vmid, disk, size)
	f.mu.Lock()
	defer f.mu.Unlock()
	cfg := f.vms[vmid].cfg
	had, _ := pve.DiskSizeBytes(cfg.Str(disk))
	vol, _, _ := strings.Cut(cfg.Str(disk), ",")
	cfg[disk] = fmt.Sprintf("%s,size=%dG", vol, had>>30+int64(f.vms[vmid].grownGiB))
	return up, err
}

// AgentFSInfo: the root filesystem of a 10 GiB disk is 8.5 GiB on Ubuntu's images, as measured.
func (f *nvidiaPVE) AgentFSInfo(ctx context.Context, node string, vmid int) ([]pve.AgentFS, error) {
	cfg, err := f.GetVMConfig(ctx, node, vmid)
	size, _ := pve.DiskSizeBytes(cfg.Str("scsi0"))
	size -= 3 << 29
	return []pve.AgentFS{{Mountpoint: "/", Type: "ext4", TotalBytes: &size}}, err
}

func (f *nvidiaPVE) GuestWriteFile(_ context.Context, _ string, vmid int, path, content string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mut(fmt.Sprintf("write %d %s", vmid, path))
	if f.writeErr != nil {
		return f.writeErr
	}
	f.files[fmt.Sprintf("%d %s", vmid, path)] = content
	return nil
}

func (f *nvidiaPVE) ShutdownVM(_ context.Context, _ string, vmid int, _ int) (pve.UPID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mut(fmt.Sprintf("shutdown %d", vmid))
	f.vms[vmid].running = false
	return "UPID:shutdown", nil
}

func (f *nvidiaPVE) ToTemplate(_ context.Context, _ string, vmid int) (pve.UPID, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mut(fmt.Sprintf("template %d", vmid))
	if f.vms[vmid].running {
		return "", errors.New("a running VM cannot become a template")
	}
	f.vms[vmid].template = true
	return "UPID:template", nil
}

func (f *nvidiaPVE) VMIDFree(_ context.Context, vmid int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.vms[vmid] == nil, nil
}

func (f *nvidiaPVE) GuestRun(ctx context.Context, node string, vmid int, d time.Duration, args ...string) (int, string, string, error) {
	if args[0] != "/usr/bin/env" {
		return f.smokePVE.GuestRun(ctx, node, vmid, d, args...)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mut(fmt.Sprintf("exec %d %s", vmid, args[0]))
	if f.execForbidden {
		return 0, "", "", &pve.APIError{Status: 403, Message: "Permission check failed"}
	}
	if !f.agentUp(vmid) {
		return 0, "", "", &pve.APIError{Status: 500, Message: "agent not running"}
	}
	last := args[len(args)-1]
	switch {
	case strings.Contains(last, "apt-get update"):
		last = "update"
	case last == nvidiaPackages:
		last = "packages"
	case last == nvidiaServerChecks || last == nvidiaNodeChecks:
		last = "checks"
	}
	f.ran = append(f.ran, last)
	if strings.HasPrefix(last, "/run/") && f.files[fmt.Sprintf("%d %s", vmid, last)] == "" {
		return 127, "", "sh: cannot open " + last, nil
	}
	switch {
	case last == f.fails:
		return 1, "Setting up things\n", f.says, nil
	case last == "update" && f.offline:
		return 100, "", "W: something\nE: Failed to fetch http://archive.ubuntu.com/ubuntu/dists/resolute/InRelease  Temporary failure resolving 'archive.ubuntu.com'\nE: Some index files failed to download.\n", nil
	case last == "packages":
		return 0, "linux-modules-nvidia-620-server-open-generic=7.0.0-56.56\nnvidia-utils-620-server=620.70.06-0ubuntu0.26.04.1\nnot a package $(x)\n", "", nil
	case last == "checks":
		return 0, "620.70.06\n", "", nil
	}
	return 0, "", "", nil
}

type memNvidia struct {
	mu sync.Mutex
	m  map[string][]byte // JSON, as the database has it
}

func (s *memNvidia) LoadNvidia(_ context.Context, id string) (*NvidiaReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m[id] == nil {
		return nil, nil
	}
	var r NvidiaReceipt
	return &r, json.Unmarshal(s.m[id], &r)
}

func (s *memNvidia) SaveNvidia(_ context.Context, r *NvidiaReceipt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := json.Marshal(r)
	s.m[r.ID] = b
	return err
}

func (s *memNvidia) NvidiaOf(_ context.Context, serviceID string) ([]NvidiaReceipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []NvidiaReceipt
	for _, b := range s.m {
		var r NvidiaReceipt
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		if r.Payload.ServiceID == serviceID {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b NvidiaReceipt) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return out, nil
}

const nvidiaJob = "7c1d2e3f-4455-4677-8899-aabbccddeeff"

func nvidiaPayloadFor(variant string) NvidiaPayload {
	p := NvidiaPayload{Version: 1, ServiceID: "svc-pve", Node: "pve1", OS: "ubuntu-2604", Variant: "os", BaseVMID: 9300, BaseName: "pc-ghcr-ubuntu-2604-os-20261220000000-aaaaaaaaaaaa",
		BaseVersion: "202612200000", BuildVersion: "202612261200"}
	if variant == "kubernetes" {
		p.Variant, p.KubernetesVersion, p.BaseName = "kubernetes", "1.37.4", "ubuntu-2604-kube-v1.37.4"
		p.BaseVersion = ""
	}
	return p
}

func nvidiaSetup(t *testing.T, variant string) (*NvidiaExecutor, *nvidiaPVE, *memNvidia, NvidiaPayload) {
	t.Helper()
	p := nvidiaPayloadFor(variant)
	pv := &nvidiaPVE{smokePVE: newSmokePVE(), files: map[string]string{}, avail: 100 << 30}
	pv.osID, pv.osVersion, pv.baseDiskBytes = "ubuntu", "26.04", 6<<30
	base := &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": p.BaseName, "pool": pve.TemplatePool, "scsi0": "local-zfs:base-9300-disk-0,size=6G",
		"tags": "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612200000;pc-src-aaaaaaaaaaaa;pc-tu-import", "ide2": "local-zfs:base-9300-cloudinit,media=cdrom",
		"cores": 2, "memory": 2048, "serial0": "socket", "smbios1": "uuid=x", "meta": "creation-qemu=9.2"}}
	if variant == "kubernetes" { // as images/k8s-node-template.sh leaves it
		pv.kubelet, pv.baseDiskBytes = "Kubernetes v1.37.4", 8<<30
		base.cfg = pve.VMConfig{"name": p.BaseName, "pool": pve.TemplatePool, "scsi0": "local-zfs:base-9300-disk-0,size=8G", "tags": "proxcloud;pc-k8s;pc-k8s-1-37-4;pc-k8s-os-ubuntu-2604",
			"ide0": "local-zfs:base-9300-cloudinit,media=cdrom", "cores": 2, "sockets": 2, "memory": 4096, "scsihw": "virtio-scsi-pci", "ciupgrade": 0, "description": "built"}
	}
	pv.vms[9300] = base
	pv.vms[101] = &smokeVM{node: "pve1", running: true, cfg: pve.VMConfig{"name": "tenant", "pool": "pc-tenant1", "tags": "proxcloud"}}
	// A template of another job, half made: no other job may touch it.
	pv.vms[9400] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": SmokeVMName(nvidiaBuildID("x")), "pool": pve.TemplatePool, "tags": "proxcloud;pc-tu-nvidia-0123456789abcdef"}}
	rec := &memNvidia{m: map[string][]byte{}}
	_ = rec.SaveNvidia(context.Background(), &NvidiaReceipt{ID: nvidiaJob, Payload: p, Step: NvidiaQueued, RequestedBy: "admin-sub", CreatedAt: time.Now()})
	x := &NvidiaExecutor{PVE: pv, Receipts: rec, Network: SmokeNetwork{Bridge: "vmbr0", VLAN: 29, IP: "192.0.2.50/24", Gateway: "192.0.2.1", Nameserver: "192.0.2.53"}, HeadroomPct: 10,
		Bounds: SmokeExecutor{Poll: time.Millisecond, FreeWait: time.Millisecond, BootTimeout: 50 * time.Millisecond, CloudInitTimeout: 50 * time.Millisecond}}
	return x, pv, rec, p
}

// made lists the VMs of pc-templates beside the plain images and the half made template that were there.
func (f *nvidiaPVE) made() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for id, vm := range f.vms {
		if vm.cfg.Str("pool") == pve.TemplatePool && !slices.Contains([]int{9300, 9310, 9320, 9400}, id) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (f *nvidiaPVE) rows() []pve.ClusterResource {
	rows, _ := f.ClusterResources(context.Background(), "vm")
	return rows
}

// The whole job, both kinds: the tags and the name by which it is found, the config of an import, the scripts that Packer runs, in
// their order, and nothing else left. The plain line goes on without the image, and the line with the driver finds it.
func TestNvidiaMakesAnImage(t *testing.T) {
	for variant, want := range map[string]struct {
		name, tags, slot string
		ran              []string
		size             string
	}{
		"os": {"ubuntu-2604-nvidia-202612261200", "proxcloud;pc-public;pc-img-ubuntu-2604-nvidia;pc-v-202612261200", "ide2",
			[]string{"update", "/run/proxcloud-nvidia.sh", "/run/proxcloud-nvidia-server.sh", "check", "/run/proxcloud-cleanup.sh", "packages", "checks"}, "size=10G"},
		"kubernetes": {"ubuntu-2604-nvidia-kube-v1.37.4-202612261200", "proxcloud;pc-k8s;pc-k8s-1-37-4;pc-k8s-os-ubuntu-2604-nvidia;pc-v-202612261200", "ide0",
			[]string{"update", "/run/proxcloud-nvidia.sh", "--nvidia-set-as-default", "check", "/run/proxcloud-k8s-node-cleanup.sh", "/run/proxcloud-cleanup.sh", "packages", "checks"}, "size=10G"},
	} {
		t.Run(variant, func(t *testing.T) {
			x, pv, rec, p := nvidiaSetup(t, variant)
			before := maps.Clone(pv.vms[9300].cfg)
			if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
				t.Fatal(err)
			}
			r, _ := rec.LoadNvidia(context.Background(), nvidiaJob)
			if made := pv.made(); len(made) != 1 || made[0] != r.VMID {
				t.Fatalf("made %v, the receipt says %d: %v", made, r.VMID, pv.calls)
			}
			vm := pv.vms[r.VMID]
			if !vm.template || vm.cfg.Str("name") != want.name || !pve.SameTags(vm.cfg.Str("tags"), want.tags) {
				t.Fatalf("template %v %q %q", vm.template, vm.cfg.Str("name"), vm.cfg.Str("tags"))
			}
			// The config of the result is the list of an import, no key more and none less.
			q := VMPayload{OS: p.OS, Variant: p.Variant, DiskStorage: "local-zfs"}
			list := templateConfig(q, templateVCPU, templateMemoryMiB)
			list[want.slot] = fmt.Sprintf("local-zfs:vm-%d-cloudinit,media=cdrom", r.VMID)
			for k, v := range vm.cfg {
				if slices.Contains([]string{"name", "tags", "description", "pool", "scsi0", "smbios1", "meta"}, k) {
					continue
				}
				if list[k] != fmt.Sprint(v) {
					t.Errorf("%s = %v, an import has %q", k, v, list[k])
				}
				delete(list, k)
			}
			if len(list) > 0 {
				t.Errorf("an import also has %v", list)
			}
			if !strings.Contains(vm.cfg.Str("scsi0"), want.size) || !maps.Equal(pv.vms[9300].cfg, before) {
				t.Errorf("disk %s; plain template %v", vm.cfg.Str("scsi0"), pv.vms[9300].cfg)
			}
			if !slices.Equal(pv.ran, want.ran) {
				t.Errorf("ran %v, want %v", pv.ran, want.ran)
			}
			files := map[string]string{"nvidia.sh": images.Nvidia, "cleanup.sh": images.Cleanup}
			if variant == "kubernetes" {
				files["k8s-node-cleanup.sh"] = images.NodeCleanup
			} else {
				files["nvidia-server.sh"] = images.NvidiaServer
			}
			for name, text := range files {
				if pv.files[fmt.Sprintf("%d /run/proxcloud-%s", r.VMID, name)] != text {
					t.Errorf("%s is not the file of images/", name)
				}
			}
			if r.Driver != "620.70.06" || len(r.Packages) != 2 || r.Scripts != nvidiaScriptsSum(variant) || r.Build.Result != SmokePass || r.Smoke.Result != SmokePass {
				t.Errorf("receipt %+v", r)
			}
			// Both lines side by side.
			rows, plain, driver := pv.rows(), p.plain(), p.made()
			if id := lineDefault(rows, plain, "pve1"); id != 9300 {
				t.Errorf("the plain line now serves %d", id)
			}
			if id := lineDefault(rows, driver, "pve1"); id != r.VMID {
				t.Errorf("the line with the driver serves %d", id)
			}
			if variant == "kubernetes" {
				if v := KubernetesVersionsValue(rows, "ubuntu-2604", "1.37.4"); v != "pve1=9300" {
					t.Errorf("plain versions line %q", v)
				}
				if v := KubernetesVersionsValue(rows, "ubuntu-2604-nvidia", "1.37.4"); v != fmt.Sprintf("pve1=%d", r.VMID) {
					t.Errorf("driver versions line %q", v)
				}
				if servesAnyK8s(pve.ClusterResource{Type: "qemu", Template: 1, Pool: pve.TemplatePool, Name: want.name, Tags: want.tags}, "ubuntu-2604") {
					t.Error("the driver image counts as a plain node image")
				}
			} else if found := pve.DiscoverTemplates(rows); len(found) != 2 || found[0].Slug != "ubuntu-2604" || found[0].VMID != 9300 || found[1].Slug != "ubuntu-2604-nvidia" || found[1].VMID != r.VMID {
				t.Errorf("catalog %+v", found)
			}
		})
	}
}

// Killed after every single call to Proxmox, and before the write that would record it: what is there then is not offered
// unless it is complete, the next acquisition ends with one image and nothing else, and so does the clean-up of a job that nobody
// takes again, with no image or a complete one. Every mutation follows a fence check that passed.
func TestNvidiaKilledAfterEveryStep(t *testing.T) {
	for _, variant := range []string{"os", "kubernetes"} {
		x0, pv0, _, p0 := nvidiaSetup(t, variant)
		if err := x0.Run(context.Background(), nvidiaJob, p0, &testFence{epoch: 1, budget: -1}); err != nil {
			t.Fatal(err)
		}
		total, offered := pv0.ops, 0
		for n := 0; n <= total; n++ {
			kill := func() (*NvidiaExecutor, *nvidiaPVE, *memNvidia, NvidiaPayload, bool) {
				x, pv, rec, p := nvidiaSetup(t, variant)
				ops := func() int { pv.mu.Lock(); defer pv.mu.Unlock(); return pv.ops }
				f := &testFence{epoch: 1, budget: -1, ops: ops, lostAfter: n}
				err := x.Run(context.Background(), nvidiaJob, p, f)
				if n < total && err == nil {
					r, _ := rec.LoadNvidia(context.Background(), nvidiaJob)
					if !r.done() {
						t.Fatalf("%s: killed after call %d and no error", variant, n)
					}
				}
				for _, at := range pv.mutAt {
					if !slices.Contains(f.okAt, at-1) || at > n+1 {
						t.Fatalf("%s: killed after call %d: mutation %d has no fence check before it: %v", variant, n, at, pv.calls)
					}
				}
				there := false
				for _, row := range pv.rows() {
					if row.VMID != 9300 && row.Pool == pve.TemplatePool && (servesLine(row, p.plain()) || servesLine(row, p.made())) {
						if there = true; row.Name != p.Name() || !pve.SameTags(row.Tags, p.Tags()) {
							t.Fatalf("%s: killed after call %d: %+v is offered", variant, n, row)
						}
						if last := pv.calls[len(pv.calls)-1]; !strings.HasPrefix(last, "config") {
							t.Fatalf("%s: killed after call %d: an image is offered and the job went on: %v", variant, n, pv.calls)
						}
					}
				}
				return x, pv, rec, p, there
			}
			x, pv, rec, p, there := kill()
			if there {
				offered++
			}
			pv.cloneHook = func(id int) { // what the killed one had made goes before the plain image is cloned again
				if made := pv.made(); strings.HasPrefix(pv.calls[len(pv.calls)-1], "clone 9300->") && !slices.Equal(made, []int{id}) {
					t.Errorf("%s: after a kill at call %d: a second clone beside %v", variant, n, made)
				}
			}
			if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 2, budget: -1}); err != nil {
				t.Fatalf("%s: after a kill at call %d: %v", variant, n, err)
			}
			r, _ := rec.LoadNvidia(context.Background(), nvidiaJob)
			if made := pv.made(); !r.done() || len(made) != 1 || made[0] != r.VMID || !r.offered(pv.rows()) || pv.vms[9400] == nil {
				t.Fatalf("%s: after a kill at call %d: made %v, receipt %s %d", variant, n, made, r.Step, r.VMID)
			}
			x, pv, rec, p, there = kill()
			r, _ = rec.LoadNvidia(context.Background(), nvidiaJob)
			if warns := x.Cleanup(context.Background(), &testFence{epoch: 3, budget: -1}, nvidiaJob, p, r); len(warns) != 0 {
				t.Fatalf("%s: clean-up after a kill at call %d: %v", variant, n, warns)
			}
			if made := pv.made(); len(made) != 0 && !there || there != r.done() || there && len(made) != 1 || pv.vms[9400] == nil {
				t.Fatalf("%s: clean-up after a kill at call %d: left %v, offered %v, receipt %s", variant, n, made, there, r.Step)
			}
		}
		if offered == 0 {
			t.Fatalf("%s: no kill came after the write that publishes", variant)
		}
	}
}

// What stops a job, by its code, with the reason in words. Each leaves nothing and publishes nothing.
func TestNvidiaRefusals(t *testing.T) {
	for name, tt := range map[string]struct {
		set        func(*NvidiaExecutor, *nvidiaPVE)
		code, says string
	}{
		"no smoke network": {func(x *NvidiaExecutor, _ *nvidiaPVE) { x.Network = SmokeNetwork{} }, "smoke_network_unset", "templateSmoke"},
		"the node's own bridge": {func(x *NvidiaExecutor, pv *nvidiaPVE) {
			x.Network.VLAN, pv.mgmt = 0, map[string]string{"vmbr0": "pve1"}
		},
			"smoke_network_management_bridge", "management address"},
		"no internet": {func(_ *NvidiaExecutor, pv *nvidiaPVE) { pv.offline = true }, NvidiaNoArchive,
			"The smoke-test network cannot reach Ubuntu's archive, and the driver comes from there. Give the network of config.templateSmoke"},
		"no room": {func(_ *NvidiaExecutor, pv *nvidiaPVE) { pv.avail = 43 << 30 }, NvidiaNoRoom, "local-zfs on pve1 has no room for it: the image and the copy that tests it take up to 24 GiB"},
		"the plain image is withdrawn": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.vms[9300].cfg["tags"] = withdrawnTags(pv.vms[9300].cfg.Str("tags"))
		}, NvidiaBaseGone, "not offered any more"},
		"the plain image is another one": {func(_ *NvidiaExecutor, pv *nvidiaPVE) { pv.vms[9300].cfg["name"] = "someone" }, NvidiaBaseGone, "not offered any more"},
		"a script fails": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.fails, pv.says = "/run/proxcloud-nvidia.sh", "debconf: x\nnvidia: a kernel other than Ubuntu's generic one is installed: /boot/x\x07\n"
		}, NvidiaInstall, "nvidia.sh ended with 1 in the build VM: nvidia: a kernel other than Ubuntu's generic one is installed: /boot/x"},
		"apt finds no way": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.fails, pv.says = "/run/proxcloud-nvidia.sh", "E: Unable to satisfy dependencies. Reached two conflicting assignments:\n   1. curl is selected as an upgrade\n\nother\n"
		}, NvidiaInstall, "E: Unable to satisfy dependencies. Reached two conflicting assignments: | 1. curl is selected as an upgrade"},
		"the guest is not cleaned": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.fails, pv.says = "/run/proxcloud-cleanup.sh", "template refused: root filesystem has 5 KiB free"
		},
			NvidiaCleanup, "template refused: root filesystem has 5 KiB free"},
		"the config is not cleaned": {func(_ *NvidiaExecutor, pv *nvidiaPVE) { pv.keepNIC = true }, NvidiaConfig, "net0"},
		"the driver does not fit": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.fails, pv.says = "checks", "proxcloud-gpu: kernel 7.0.0-56-generic has NVIDIA module none, the libraries are 620.70.06\n"
		}, NvidiaCheck, "the libraries are 620.70.06"},
		"the guest agent is refused": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.writeErr = &pve.APIError{Status: 403, Message: "Permission check failed"}
		}, SmokeExecForbidden, "VM.GuestAgent.Unrestricted"},
		"another system": {func(_ *NvidiaExecutor, pv *nvidiaPVE) { pv.osVersion = "24.04" }, SmokeOSInfoMismatch, "24.04"},
	} {
		t.Run(name, func(t *testing.T) {
			x, pv, rec, p := nvidiaSetup(t, "os")
			tt.set(x, pv)
			raw, _ := json.Marshal(p)
			jobs := &fakeJobs{job: &durablejobs.Job{ID: nvidiaJob, Kind: durablejobs.TemplateUpdateNvidia, Payload: raw, Attempts: 1, MaxAttempts: 3, Epoch: 1, State: "running"}}
			var told []NvidiaReceipt
			run := &NvidiaRunner{Store: &smokeJobs{fakeJobs: jobs}, Receipts: rec, Lease: 30 * time.Second, Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil },
				OnFinish: func(r NvidiaReceipt) { told = append(told, r) }}
			if did, err := run.RunOnce(context.Background()); !did || err != nil {
				t.Fatal(did, err)
			}
			r, _ := rec.LoadNvidia(context.Background(), nvidiaJob)
			if r.Step != NvidiaFailed || r.Code != tt.code || !strings.Contains(r.Message, tt.says) || strings.Contains(r.Message, "\x07") {
				t.Errorf("%s %s: %s", r.Step, r.Code, r.Message)
			}
			if !jobs.permanent || jobs.failCode != tt.code || !r.Cleaned || len(told) != 1 || len(pv.made()) != 0 {
				t.Errorf("jobs %+v cleaned %v told %d left %v", jobs, r.Cleaned, len(told), pv.made())
			}
		})
	}
}

// atTheEnd calls do when the test of the made template has its result, the last moment before the publish.
func atTheEnd(pv *nvidiaPVE, rec *memNvidia, do func()) (hooked *bool) {
	hooked = new(bool)
	pv.stopHook = func() {
		if r, _ := rec.LoadNvidia(context.Background(), nvidiaJob); r.Step == NvidiaTesting && !*hooked {
			*hooked = true
			do()
		}
	}
	return hooked
}

// The plain image is withdrawn, deleted, replaced or not readable, or the template changed, while the job runs: nothing is published.
// What only could not be read is read again by the next attempt, which publishes the template that has passed its test.
func TestNvidiaChecksAgainBeforeItPublishes(t *testing.T) {
	unread := errors.New("pve: GET config: i/o timeout")
	for name, tt := range map[string]struct {
		change func(*NvidiaExecutor, *nvidiaPVE)
		code   string // "" = tried again
	}{
		"withdrawn": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.vms[9300].cfg["tags"] = withdrawnTags(pv.vms[9300].cfg.Str("tags"))
		}, NvidiaBaseGone},
		"deleted":                     {func(_ *NvidiaExecutor, pv *nvidiaPVE) { delete(pv.vms, 9300) }, NvidiaBaseGone},
		"another VM under the number": {func(_ *NvidiaExecutor, pv *nvidiaPVE) { pv.vms[9300].cfg["name"] = "pc-ubuntu-2604-202612250000" }, NvidiaBaseGone},
		"another version": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.vms[9300].cfg["tags"] = strings.ReplaceAll(pv.vms[9300].cfg.Str("tags"), "pc-v-202612200000", "pc-v-202612250000")
		}, NvidiaBaseGone},
		"withdrawn, and Proxmox did not take the tags": {func(x *NvidiaExecutor, _ *nvidiaPVE) {
			x.Import = func(_ context.Context, source string) (func(), bool, error) {
				return func() {}, source == "aaaaaaaaaaaa", nil
			}
		}, NvidiaBaseGone},
		"changed": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			for _, vm := range pv.vms {
				if vm.template && strings.Contains(vm.cfg.Str("tags"), "pc-tu-nvidia-") {
					vm.cfg["digest"] = "other"
				}
			}
		}, NvidiaChanged},
		"not readable": {func(_ *NvidiaExecutor, pv *nvidiaPVE) {
			pv.cfgErr = func(vmid int) error {
				if vmid == 9300 {
					return unread
				}
				return nil
			}
		}, ""},
		"its withdraw is not known": {func(x *NvidiaExecutor, _ *nvidiaPVE) {
			x.Import = func(context.Context, string) (func(), bool, error) { return nil, false, unread }
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			x, pv, rec, p := nvidiaSetup(t, "os")
			hooked := atTheEnd(pv, rec, func() { pv.mu.Lock(); defer pv.mu.Unlock(); tt.change(x, pv) })
			err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1})
			var perm *Permanent
			if !*hooked || errors.As(err, &perm) != (tt.code != "") || tt.code != "" && perm.Code != tt.code || tt.code == "" && !errors.Is(err, unread) {
				t.Fatalf("%v (hooked %v)", err, *hooked)
			}
			for _, row := range pv.rows() {
				if servesLine(row, p.made()) {
					t.Fatal("published")
				}
			}
			if tt.code != "" {
				return
			}
			pv.cfgErr, x.Import = nil, nil
			ran := len(pv.ran)
			if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 2, budget: -1}); err != nil {
				t.Fatal(err)
			}
			if r, _ := rec.LoadNvidia(context.Background(), nvidiaJob); !r.offered(pv.rows()) || len(pv.ran) != ran {
				t.Errorf("after the next attempt: step %s, ran %v", r.Step, pv.ran[ran:])
			}
		})
	}
}

// The withdraw of the plain image's import is kept away from the last look at it until the tags are written.
func TestNvidiaPublishesUnderTheWithdrawLock(t *testing.T) {
	x, pv, _, p := nvidiaSetup(t, "os")
	held, wrote := false, 0
	x.Import = func(context.Context, string) (func(), bool, error) {
		held = true
		return func() { held = false }, false, nil
	}
	x.PVE = &onPublish{nvidiaPVE: pv, tags: p.Tags(), do: func() {
		if wrote++; !held {
			t.Error("the tags are written without the lock")
		}
	}}
	if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1}); err != nil || held || wrote != 1 {
		t.Errorf("%v, held %v, wrote %d times", err, held, wrote)
	}
}

type onPublish struct {
	*nvidiaPVE
	tags string
	do   func()
}

func (f *onPublish) SetVMConfig(ctx context.Context, node string, vmid int, params map[string]string, del ...string) (pve.UPID, error) {
	if params["tags"] == f.tags {
		f.do()
	}
	return f.nvidiaPVE.SetVMConfig(ctx, node, vmid, params, del...)
}

// A signal ends cleanup.sh in the guest: the guest agent then has no exit code. The portal's own client reads its answer here.
func TestNvidiaKilledCleanupIsNotPublished(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, _ = io.WriteString(w, `{"data":{"pid":7}}`)
			return
		}
		_, _ = io.WriteString(w, `{"data":{"exited":1,"signal":9}}`)
	}))
	defer srv.Close()
	c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "proxcloud@pve!platform", Secret: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	x, pv, rec, p := nvidiaSetup(t, "os")
	x.PVE = &killedCleanup{nvidiaPVE: pv, c: c}
	err = x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1})
	var perm *Permanent
	if !errors.As(err, &perm) || perm.Code != NvidiaCleanup || !strings.Contains(perm.Message, "cleanup.sh ended with 137 in the build VM: killed by signal 9") {
		t.Fatalf("%v", err)
	}
	if r, _ := rec.LoadNvidia(context.Background(), nvidiaJob); r.done() || len(pv.made()) != 0 {
		t.Errorf("step %s, left %v", r.Step, pv.made())
	}
}

type killedCleanup struct {
	*nvidiaPVE
	c *pve.Client
}

func (f *killedCleanup) GuestRun(ctx context.Context, node string, vmid int, d time.Duration, args ...string) (int, string, string, error) {
	if args[len(args)-1] == "/run/proxcloud-cleanup.sh" {
		return f.c.GuestRun(ctx, node, vmid, d, args...)
	}
	return f.nvidiaPVE.GuestRun(ctx, node, vmid, d, args...)
}

// The VM of an attempt that was cut off goes before the room is measured: it is the room that the next one needs.
func TestNvidiaRoomAfterACutOff(t *testing.T) {
	x, pv, rec, p := nvidiaSetup(t, "os")
	pv.avail, pv.charge = 45<<30, 10<<30 // 24 GiB beside the 20 that stay free fit, but not beside a clone of 10
	scripts := func() int { pv.mu.Lock(); defer pv.mu.Unlock(); return len(pv.ran) }
	_ = x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1, ops: scripts, lostAfter: 1})
	if made := pv.made(); len(made) != 1 || pv.vms[made[0]].template {
		t.Fatalf("the test needs the VM of an attempt that was cut off between two scripts: %v", pv.calls)
	}
	if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 2, budget: -1}); err != nil {
		t.Fatal(err)
	}
	if r, _ := rec.LoadNvidia(context.Background(), nvidiaJob); !r.offered(pv.rows()) || len(pv.made()) != 1 {
		t.Errorf("step %s, made %v", r.Step, pv.made())
	}
}

// apt must reach the sources that the driver comes from, and no other: a node image also has the Kubernetes one.
func TestNvidiaUpdateLeavesTheKubernetesSourceOut(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o755)); err != nil {
			t.Fatal(err)
		}
	}
	write("sources.list.d/ubuntu.sources", "Types: deb\nURIs: http://archive.ubuntu.com/ubuntu/\n")
	write("sources.list.d/kubernetes.list", "deb [signed-by=/etc/apt/keyrings/kubernetes.gpg] https://pkgs.k8s.io/core:/stable:/v1.37/deb/ /\n")
	write("bin/systemctl", "#!/bin/sh\nexit 1\n")
	write("bin/apt-get", "#!/bin/sh\nfor a; do case $a in Dir::Etc::sourceparts=*) ls \"${a#*=}\";; *) echo \"$a\";; esac; done\nexit 100\n")
	cmd := exec.Command(sh, "-c", strings.ReplaceAll(nvidiaUpdate, "/etc/apt/sources.list.d", dir+"/sources.list.d"))
	cmd.Env = append(os.Environ(), "PATH="+dir+"/bin:"+os.Getenv("PATH"), "TMPDIR="+dir)
	out, err := cmd.Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 100 {
		t.Errorf("the end of apt-get is lost: %v", err)
	}
	if got := strings.Fields(string(out)); !slices.Equal(got, []string{"update", "-qq", "-o", "APT::Update::Error-Mode=any", "-o", "ubuntu.sources"}) {
		t.Errorf("apt-get got %q", got)
	}
}

// A call of an acquisition that lost its lease can end late: the second template of the job goes at its end.
func TestNvidiaRemovesATemplateThatCameLate(t *testing.T) {
	x, pv, _, p := nvidiaSetup(t, "os")
	pv.stopHook = func() {
		pv.mu.Lock()
		defer pv.mu.Unlock()
		pv.vms[9700] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": SmokeVMName(nvidiaBuildID(nvidiaJob)), "pool": pve.TemplatePool, "tags": "proxcloud;" + NvidiaOwnerTag(nvidiaJob)}}
	}
	if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
		t.Fatal(err)
	}
	if made := pv.made(); len(made) != 1 || pv.vms[9700] != nil || pv.vms[9400] == nil {
		t.Fatalf("left %v", made)
	}
}

// Proxmox keeps the disk of a template that the job removes, an older image or a late one of its own: it is freed, and what cannot
// be freed is named on the job's record.
func TestNvidiaSaysWhatATemplateLeft(t *testing.T) {
	for _, denied := range []bool{false, true} {
		x, pv, rec, p := nvidiaSetup(t, "os")
		pv.destroyWarns, pv.freeDenied = true, denied
		template := func(vmid int, name, tags string) {
			pv.vms[vmid] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": name, "pool": pve.TemplatePool, "tags": tags, "scsi0": fmt.Sprintf("local-zfs:base-%d-disk-0,size=10G", vmid)}}
		}
		for i, stamp := range []string{"202612010000", "202612020000"} {
			q := p
			q.BuildVersion = stamp
			template(9501+i, q.Name(), q.Tags())
			_ = rec.SaveNvidia(context.Background(), &NvidiaReceipt{ID: "old-" + stamp, Payload: q, Step: NvidiaSucceeded, VMID: 9501 + i})
		}
		pv.stopHook = func() {
			pv.mu.Lock()
			defer pv.mu.Unlock()
			template(9700, SmokeVMName(nvidiaBuildID(nvidiaJob)), "proxcloud;"+NvidiaOwnerTag(nvidiaJob))
		}
		if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
			t.Fatal(err)
		}
		r, _ := rec.LoadNvidia(context.Background(), nvidiaJob)
		said := strings.Join(r.Warnings, " ")
		for _, vmid := range []int{9501, 9700} {
			vol := fmt.Sprintf("local-zfs:base-%d-disk-0", vmid)
			if pv.vms[vmid] != nil || pv.volumes[vol] != denied || strings.Contains(said, vol) != denied {
				t.Errorf("free refused %v: %s is left %v, the record says %q", denied, vol, pv.volumes[vol], said)
			}
		}
	}
}

func TestNvidiaCleanupStopsWhenTheVMIDIsReused(t *testing.T) {
	x, pv, _, _ := nvidiaSetup(t, "os")
	const vol = "local-zfs:base-9501-disk-0"
	cfg := pve.VMConfig{"pool": pve.TemplatePool, "scsi0": vol + ",size=10G"}
	pv.vms[9501] = &smokeVM{node: "pve1", template: true, cfg: cfg}
	pv.destroyWarns, pv.busy = true, 1
	replacement := &smokeVM{node: "pve1", cfg: pve.VMConfig{"name": "other", "pool": pve.TemplatePool}}
	pv.freeHook = func() { pv.vms[9501] = replacement }
	warn, err := x.destroy(t.Context(), x.engine(nil, nil), &testFence{epoch: 1, budget: -1}, "pve1", 9501, cfg)
	if err != nil || !strings.Contains(warn, vol) || frees(pv.smokePVE) != 1 || !pv.volumes[vol] || pv.vms[9501] != replacement {
		t.Fatalf("cleanup: %q %v, volumes %v, calls %v", warn, err, pv.volumes, pv.calls)
	}
}

// A transport error is tried again with a new VM, and the last attempt ends the job.
func TestNvidiaRetriesAndGivesUp(t *testing.T) {
	x, pv, rec, p := nvidiaSetup(t, "os")
	raw, _ := json.Marshal(p)
	fail := true
	x.PVE = &flakyNvidia{nvidiaPVE: pv, fail: &fail}
	run := func(attempt int) *fakeJobs {
		jobs := &fakeJobs{job: &durablejobs.Job{ID: nvidiaJob, Kind: durablejobs.TemplateUpdateNvidia, Payload: raw, Attempts: attempt, MaxAttempts: 3, Epoch: int64(attempt), State: "running"}}
		r := &NvidiaRunner{Store: &smokeJobs{fakeJobs: jobs}, Receipts: rec, Lease: 30 * time.Second, Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil }}
		if _, err := r.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		return jobs
	}
	if jobs := run(1); jobs.permanent || jobs.failCode != "retryable" || len(pv.made()) != 0 {
		t.Fatalf("first attempt: %+v, left %v", jobs, pv.made())
	}
	if jobs := run(3); !jobs.permanent || jobs.failCode != SmokeAttemptsExhausted || len(pv.made()) != 0 {
		t.Fatalf("last attempt: %+v, left %v", jobs, pv.made())
	}
	x, pv, rec, _ = nvidiaSetup(t, "os")
	x.PVE = &flakyNvidia{nvidiaPVE: pv, fail: &fail}
	run(1)
	fail = false
	if jobs := run(2); !jobs.completed {
		t.Fatalf("second attempt: %+v", jobs)
	}
	if r, _ := rec.LoadNvidia(context.Background(), nvidiaJob); r.Step != NvidiaSucceeded || len(pv.made()) != 1 {
		t.Fatalf("%s, made %v", r.Step, pv.made())
	}
}

// Proxmox stops answering right after the write that publishes, on the last attempt: the image is offered, and the record says so.
func TestNvidiaPublishedStaysPublished(t *testing.T) {
	x, pv, rec, p := nvidiaSetup(t, "os")
	raw, _ := json.Marshal(p)
	x.PVE = &publishThenSilent{nvidiaPVE: pv, tags: p.Tags()}
	jobs := &fakeJobs{job: &durablejobs.Job{ID: nvidiaJob, Kind: durablejobs.TemplateUpdateNvidia, Payload: raw, Attempts: 3, MaxAttempts: 3, Epoch: 3, State: "running"}}
	var told []NvidiaReceipt
	r := &NvidiaRunner{Store: &smokeJobs{fakeJobs: jobs}, Receipts: rec, Lease: 30 * time.Second, Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil },
		OnFinish: func(r NvidiaReceipt) { told = append(told, r) }}
	if _, err := r.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	pv.poolErr = nil
	got, _ := rec.LoadNvidia(context.Background(), nvidiaJob)
	if got.Step != NvidiaSucceeded || got.Code != "" || !got.offered(pv.rows()) || got.Cleaned || jobs.failCode != "cleanup_pending" || len(told) != 1 || told[0].Step != NvidiaSucceeded {
		t.Fatalf("%s %q cleaned %v jobs %+v told %d", got.Step, got.Code, got.Cleaned, jobs, len(told))
	}
}

type publishThenSilent struct {
	*nvidiaPVE
	tags string
}

func (f *publishThenSilent) SetVMConfig(ctx context.Context, node string, vmid int, params map[string]string, del ...string) (pve.UPID, error) {
	up, err := f.nvidiaPVE.SetVMConfig(ctx, node, vmid, params, del...)
	if params["tags"] == f.tags {
		f.poolErr = errors.New("pve: GET /pools: connection refused")
	}
	return up, err
}

type flakyNvidia struct {
	*nvidiaPVE
	fail *bool
}

func (f *flakyNvidia) ToTemplate(ctx context.Context, node string, vmid int) (pve.UPID, error) {
	if *f.fail {
		return "", errors.New("pve: POST template: connection reset")
	}
	return f.nvidiaPVE.ToTemplate(ctx, node, vmid)
}

// The job waits for the provider's smoke-test network and spends no attempt on that. A dead job is cleaned up, and says so.
func TestNvidiaRunnerLockAndDeadJob(t *testing.T) {
	x, pv, rec, p := nvidiaSetup(t, "os")
	raw, _ := json.Marshal(p)
	jobs := &fakeJobs{job: &durablejobs.Job{ID: nvidiaJob, Kind: durablejobs.TemplateUpdateNvidia, Payload: raw, Attempts: 1, MaxAttempts: 3, Epoch: 1, State: "running"}}
	key := ""
	r := &NvidiaRunner{Store: &smokeJobs{fakeJobs: jobs}, Receipts: rec, Lease: 30 * time.Second, Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil },
		Lock: func(_ context.Context, k string) (func(), bool, error) { key = k; return nil, false, nil }}
	if _, err := r.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !jobs.deferred || key != (SmokePayload{ServiceID: "svc-pve"}).LockKey() || pv.mutations != 0 {
		t.Fatalf("jobs %+v key %q calls %v", jobs, key, pv.calls)
	}
	// It died in the middle of the scripts.
	ctx, stop := context.WithCancel(context.Background())
	ops := func() int { pv.mu.Lock(); defer pv.mu.Unlock(); return pv.ops }
	_ = x.Run(ctx, nvidiaJob, p, &testFence{epoch: 1, budget: -1, ops: ops, lostAfter: 45})
	stop()
	if len(pv.made()) != 1 {
		t.Fatalf("the test needs a VM to clean up: %v", pv.calls)
	}
	jobs.claimed = true
	r.Dead = func(context.Context) ([]string, error) { return []string{nvidiaJob}, nil }
	r.ClaimDead = func(context.Context, string, time.Duration) (*durablejobs.Job, error) {
		j := *jobs.job
		j.Epoch = 9
		return &j, nil
	}
	told := 0
	r.OnFinish = func(NvidiaReceipt) { told++ }
	if did, err := r.RunOnce(context.Background()); !did || err != nil {
		t.Fatal(did, err)
	}
	got, _ := rec.LoadNvidia(context.Background(), nvidiaJob)
	if got.Step != NvidiaFailed || got.Code != SmokeJobDead || !got.Cleaned || len(pv.made()) != 0 || jobs.failCode != "cleaned_up" || told != 1 {
		t.Fatalf("receipt %+v, left %v, jobs %+v, told %d", got, pv.made(), jobs, told)
	}
}

// The provider's lock is free, since its holder's process died, but the VM that this one started still has the one address of the
// smoke-test network: neither job starts one beside it, both wait without spending an attempt, and what a dead job left is
// cleaned up in the same look. A VM that is stopped, or a network with DHCP, is not in the way, and neither is a VM on a node that is
// offline or not in the cluster any more: else no image of the provider could be tested until that node is back. A node that is there and
// does not answer is waited for too, and the log names it and the VM.
func TestNvidiaWaitsForTheAddress(t *testing.T) {
	other := SmokeVM{ID: nvidiaBuildID("another job"), Node: "pve2", VMID: 9250}
	for name, tt := range map[string]struct {
		set   func(*NvidiaExecutor, *smokeVM, *SmokeVM)
		waits bool
		away  string // why pve2 does not answer
	}{
		"running":                {func(*NvidiaExecutor, *smokeVM, *SmokeVM) {}, true, ""},
		"about to be started":    {func(_ *NvidiaExecutor, vm *smokeVM, o *SmokeVM) { vm.running, o.Starting = false, true }, true, ""},
		"stopped":                {func(_ *NvidiaExecutor, vm *smokeVM, _ *SmokeVM) { vm.running = false }, false, ""},
		"a template by now":      {func(_ *NvidiaExecutor, vm *smokeVM, _ *SmokeVM) { vm.running, vm.template = false, true }, false, ""},
		"another VM by now":      {func(_ *NvidiaExecutor, vm *smokeVM, _ *SmokeVM) { vm.cfg["name"] = "someone" }, false, ""},
		"each VM has an address": {func(x *NvidiaExecutor, _ *smokeVM, _ *SmokeVM) { x.Network.IP, x.Network.Gateway = "", "" }, false, ""},
		"its node is offline":    {func(*NvidiaExecutor, *smokeVM, *SmokeVM) {}, false, "offline"},
		"its node was removed":   {func(*NvidiaExecutor, *smokeVM, *SmokeVM) {}, false, "removed"},
		"its node is silent":     {func(*NvidiaExecutor, *smokeVM, *SmokeVM) {}, true, "silent"},
	} {
		t.Run(name, func(t *testing.T) {
			x, pv, rec, p := nvidiaSetup(t, "os")
			pv.away = map[string]string{"pve2": tt.away}
			vm, o := &smokeVM{node: "pve2", running: true, cfg: pve.VMConfig{"name": SmokeVMName(other.ID), "pool": pve.TemplatePool, "tags": "proxcloud;pc-tu-smoke;" + SmokeOwnerTag(other.ID)}}, other
			pv.vms[o.VMID] = vm
			tt.set(x, vm, &o)
			x.Bounds.Others = func(context.Context, string, SmokePayload) ([]SmokeVM, error) { return []SmokeVM{o}, nil }
			raw, _ := json.Marshal(p)
			jobs := &fakeJobs{job: &durablejobs.Job{ID: nvidiaJob, Kind: durablejobs.TemplateUpdateNvidia, Payload: raw, Attempts: 1, MaxAttempts: 3, Epoch: 1, State: "running"}}
			looked := 0
			var log strings.Builder
			said := slog.New(slog.NewTextHandler(&log, nil))
			r := &NvidiaRunner{Store: &smokeJobs{fakeJobs: jobs}, Receipts: rec, Lease: 30 * time.Second, Log: said, Build: func(context.Context, NvidiaPayload) (*NvidiaExecutor, error) { return x, nil },
				Dead: func(context.Context) ([]string, error) { looked++; return nil, nil }, ClaimDead: func(context.Context, string, time.Duration) (*durablejobs.Job, error) { return nil, nil }}
			if did, err := r.RunOnce(context.Background()); !did || err != nil {
				t.Fatal(did, err)
			}
			if jobs.deferred != tt.waits || jobs.completed == tt.waits || tt.waits && (jobs.failCode != "smoke_address_taken" || looked != 1 || strings.Contains(strings.Join(pv.calls, " "), "clone")) {
				t.Errorf("jobs %+v, looked %d times for dead jobs, calls %v", jobs, looked, pv.calls)
			}
			if tt.waits != strings.Contains(log.String(), "VM 9250 on pve2") {
				t.Errorf("the log: %s", log.String())
			}

			sr, sjobs, spv, _ := smokeRunnerFixture(t)
			log.Reset()
			sr.Log, spv.away = said, pv.away
			sx, _ := sr.BuildSmoke(context.Background(), SmokePayload{})
			sx.Others = x.Bounds.Others
			spv.vms[o.VMID] = vm
			if x.Network.IP == "" {
				return // the smoke test's payload has its own network
			}
			if did, err := sr.RunOnce(context.Background()); !did || err != nil {
				t.Fatal(did, err)
			}
			if sjobs.deferred != tt.waits || sjobs.completed == tt.waits || tt.waits && sjobs.failCode != "smoke_address_taken" {
				t.Errorf("the smoke test: jobs %+v, calls %v", sjobs, spv.calls)
			}
			if tt.waits != strings.Contains(log.String(), "VM 9250 on pve2") {
				t.Errorf("the smoke test's log: %s", log.String())
			}
		})
	}
}

// The other job's VM comes up while this one is being cloned: the second look, right before the start, sees it.
func TestNvidiaLooksAgainBeforeTheStart(t *testing.T) {
	x, pv, _, p := nvidiaSetup(t, "os")
	looks := 0
	x.Bounds.Others = func(context.Context, string, SmokePayload) ([]SmokeVM, error) {
		if looks++; looks == 1 {
			return nil, nil
		}
		id := nvidiaBuildID("another job")
		pv.mu.Lock()
		defer pv.mu.Unlock()
		pv.vms[9250] = &smokeVM{node: "pve1", running: true, cfg: pve.VMConfig{"name": SmokeVMName(id), "pool": pve.TemplatePool, "tags": SmokeOwnerTag(id)}}
		return []SmokeVM{{ID: id, Node: "pve1", VMID: 9250}}, nil
	}
	err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1})
	if !errors.Is(err, errAddressTaken) || len(pv.together) != 0 || !slices.Equal(pv.made(), []int{9250}) {
		t.Errorf("%v, started %v, left %v", err, pv.together, pv.made())
	}
}

// Two server images stay on a node. Older ones go, but not one that the config pins, one an operator took out of the catalog or one
// that the portal did not make. A node image never goes by itself.
func TestNvidiaKeepsTwoServerImages(t *testing.T) {
	x, pv, rec, p := nvidiaSetup(t, "os")
	old := func(vmid int, stamp, tags string) {
		q := p
		q.BuildVersion = stamp
		if tags == "" {
			tags = q.Tags()
		}
		pv.vms[vmid] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": q.Name(), "pool": pve.TemplatePool, "tags": tags, "scsi0": "local-zfs:base-x,size=10G"}}
		_ = rec.SaveNvidia(context.Background(), &NvidiaReceipt{ID: "old-" + stamp, Payload: q, Step: NvidiaSucceeded, VMID: vmid})
	}
	old(9501, "202612010000", "")
	old(9502, "202612020000", "")
	old(9503, "202612030000", "proxcloud;pc-img-ubuntu-2604-nvidia;pc-v-202612030000") // taken out of the catalog
	old(9504, "202612040000", "")
	old(9505, "202612050000", "")
	pv.vms[9506] = &smokeVM{node: "pve1", template: true, cfg: pve.VMConfig{"name": "pc-ubuntu-2604-nvidia-202611010000", "pool": pve.TemplatePool, "tags": "proxcloud;pc-public;pc-img-ubuntu-2604-nvidia;pc-v-202611010000"}}
	x.Pinned = func(_ context.Context, node string, vmid int) (bool, error) {
		return node == "pve1" && vmid == 9502, nil
	}
	if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
		t.Fatal(err)
	}
	for vmid, stays := range map[int]bool{9501: false, 9502: true, 9503: true, 9504: false, 9505: true, 9506: true} {
		if (pv.vms[vmid] != nil) != stays {
			t.Errorf("VM %d: there %v, want %v", vmid, pv.vms[vmid] != nil, stays)
		}
	}
	if r, _ := rec.LoadNvidia(context.Background(), "old-202612010000"); !r.Gone {
		t.Error("the record of a removed image does not say so")
	}

	// What the config pins is not known: nothing is deleted, and the record says so. The lock is busy at first, with the delete of an image
	// by hand whose number another VM takes: that one stays.
	x, pv, rec, p = nvidiaSetup(t, "os")
	old(9501, "202612010000", "")
	old(9502, "202612020000", "")
	old(9503, "202612030000", "")
	x.Pinned = func(_ context.Context, _ string, vmid int) (bool, error) {
		return false, errors.New("the database does not answer")
	}
	asked := 0
	x.Lock = func(_ context.Context, key string) (func(), bool, error) {
		if key != NvidiaImagesLock("svc-pve") {
			t.Errorf("lock %q", key)
		}
		if asked++; asked != 2 { // 1: the publish, 2: the clean-up
			return func() {}, true, nil
		}
		r, _ := rec.LoadNvidia(context.Background(), "old-202612010000")
		r.Gone = true
		_ = rec.SaveNvidia(context.Background(), r)
		pv.vms[9501].cfg["name"] = "someone"
		return nil, false, nil
	}
	if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
		t.Fatal(err)
	}
	if r, _ := rec.LoadNvidia(context.Background(), nvidiaJob); pv.vms[9501] == nil || pv.vms[9502] == nil || pv.vms[9503] == nil || asked != 3 || len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "VM 9502") {
		t.Errorf("after %d tries of the lock: %v, left %v", asked, r.Warnings, pv.made())
	}

	x, pv, rec, p = nvidiaSetup(t, "kubernetes")
	for i, stamp := range []string{"202612010000", "202612020000", "202612030000"} {
		old(9501+i, stamp, "")
	}
	if err := x.Run(context.Background(), nvidiaJob, p, &testFence{epoch: 1, budget: -1}); err != nil {
		t.Fatal(err)
	}
	if made := pv.made(); len(made) != 4 {
		t.Errorf("a node image was removed: %v are left", made)
	}
}

func TestNvidiaPayloadValidation(t *testing.T) {
	for name, change := range map[string]func(*NvidiaPayload){
		"a system without a driver image": func(p *NvidiaPayload) { p.OS = "debian-13" },
		"the driver twice":                func(p *NvidiaPayload) { p.OS = "ubuntu-2604-nvidia" },
		"no such variant":                 func(p *NvidiaPayload) { p.Variant = "desktop" },
		"a node image of 24.04":           func(p *NvidiaPayload) { p.OS, p.Variant, p.KubernetesVersion = "ubuntu-2404", "kubernetes", "1.37.4" },
		"a node image without a version":  func(p *NvidiaPayload) { p.Variant = "kubernetes" },
		"a server with a version":         func(p *NvidiaPayload) { p.KubernetesVersion = "1.37.4" },
		"a name for the shell":            func(p *NvidiaPayload) { p.BaseName = "x;y" },
		"no stamp":                        func(p *NvidiaPayload) { p.BuildVersion = "" },
	} {
		p := nvidiaPayloadFor("os")
		change(&p)
		raw, _ := json.Marshal(p)
		if _, err := DecodeNvidiaPayload(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, p := range []NvidiaPayload{nvidiaPayloadFor("os"), nvidiaPayloadFor("kubernetes")} {
		raw, _ := json.Marshal(p)
		if got, err := DecodeNvidiaPayload(raw); err != nil || got != p {
			t.Errorf("%v %v", got, err)
		}
		if _, err := DecodeNvidiaPayload([]byte(strings.Replace(string(raw), "{", `{"x":1,`, 1))); err == nil {
			t.Error("an unknown field is accepted")
		}
	}
}

// Which images are offered for it, and which runs a newer plain image asks for.
func TestNvidiaLinesAndFollow(t *testing.T) {
	row := func(node string, vmid int, name, tags string) pve.ClusterResource {
		return pve.ClusterResource{Type: "qemu", Template: 1, Pool: pve.TemplatePool, Node: node, VMID: vmid, Name: name, Tags: tags}
	}
	k8s := func(node string, vmid int, version, stamp string) pve.ClusterResource {
		v := strings.ReplaceAll(version, ".", "-")
		return row(node, vmid, "pc-ghcr-ubuntu-2604-k8s-"+v+"-"+stamp+"00-aaaaaaaaaaaa", "proxcloud;pc-tu-k8s-public;pc-tu-k8s;pc-k8sver-"+v+";pc-v-"+stamp)
	}
	rows := []pve.ClusterResource{
		row("pve1", 9200, "pc-ubuntu-2604-1", "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612010000"),
		row("pve2", 9201, "pc-ubuntu-2604-1", "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612010000"),
		row("pve1", 9202, "pc-ubuntu-2404-1", "proxcloud;pc-public;pc-img-ubuntu-2404;pc-v-202612010000"),
		row("pve1", 9203, "pc-debian-13-1", "proxcloud;pc-public;pc-img-debian-13;pc-v-202612010000"),
		row("pve1", 9204, "ubuntu-2604-kube-v1.36.8", "proxcloud;pc-k8s;pc-k8s-1-36-8;pc-k8s-os-ubuntu-2604"),
		k8s("pve1", 9205, "1.37.4", "202612010000"),
		k8s("pve1", 9206, "1.9.0", "202612010000"),
		row("pve1", 9207, "pc-ghcr-ubuntu-2604-k8s-1-38-0-x", "proxcloud;pc-tu-k8s;pc-k8sver-1-38-0;pc-tu-staged"),
		row("pve1", 9208, "ubuntu-2404-kube-v1.36.8", "proxcloud;pc-k8s;pc-k8s-1-36-8;pc-k8s-os-ubuntu-2404"),
	}
	var got []string
	for _, l := range NvidiaLines(rows) {
		got = append(got, l.Line+"@"+strings.Join(l.Nodes, ","))
	}
	if want := []string{"ubuntu-2604@pve1,pve2", "ubuntu-2404@pve1", "ubuntu-2604-k8s-1.37.4@pve1", "ubuntu-2604-k8s-1.36.8@pve1", "ubuntu-2604-k8s-1.9.0@pve1"}; !slices.Equal(got, want) {
		t.Fatalf("lines %v, want %v", got, want)
	}

	now := time.Now()
	var recs []NvidiaReceipt
	due := func() []string {
		var out []string
		for _, d := range nvidiaDue(rows, recs, now) {
			out = append(out, d.line.Line+"@"+d.node)
		}
		return out
	}
	made := func(node, line string, base pve.ClusterResource, vmid int) int {
		l := NvidiaLines(rows)[slices.IndexFunc(NvidiaLines(rows), func(l NvidiaLine) bool { return l.Line == line })]
		p := NvidiaPayload{Version: 1, ServiceID: "s", Node: node, OS: l.OS, Variant: l.Variant, KubernetesVersion: l.KubernetesVersion, BaseVMID: base.VMID, BaseName: base.Name, BaseVersion: pve.TagValue(base.Tags, pve.TagTemplateVersion), BuildVersion: "202612020000"}
		recs = append(recs, NvidiaReceipt{Payload: p, Step: NvidiaSucceeded, VMID: vmid, CreatedAt: now.Add(-time.Hour)})
		rows = append(rows, row(node, vmid, p.Name(), p.Tags()))
		return len(recs) - 1
	}
	if got := due(); got != nil {
		t.Fatalf("nothing was asked for, and %v is due", got)
	}
	first := made("pve1", "ubuntu-2604", rows[0], 9301)
	if got := due(); !slices.Equal(got, []string{"ubuntu-2604@pve2"}) {
		t.Fatalf("a node that has only the plain image: %v", got)
	}
	made("pve2", "ubuntu-2604", rows[1], 9302)
	made("pve1", "ubuntu-2604-k8s-1.36.8", rows[4], 9303)
	if got := due(); !slices.Equal(got, []string{"ubuntu-2604-k8s-1.37.4@pve1"}) {
		t.Fatalf("a newer Kubernetes version is made, an older one that was not asked for is not: %v", got)
	}
	made("pve1", "ubuntu-2604-k8s-1.37.4", rows[5], 9304)
	if got := due(); got != nil {
		t.Fatalf("up to date, and %v is due", got)
	}
	newer := row("pve1", 9400, "pc-ubuntu-2604-2", "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612200000")
	rows = append(rows, newer, k8s("pve1", 9401, "1.37.4", "202612200000"))
	if got := due(); !slices.Equal(got, []string{"ubuntu-2604@pve1", "ubuntu-2604-k8s-1.37.4@pve1"}) {
		t.Fatalf("newer plain images: %v", got)
	}
	// It runs, it failed just now, a day ago, and twice.
	p := recs[first].Payload
	p.BaseVMID, p.BaseName = newer.VMID, newer.Name
	recs = append(recs, NvidiaReceipt{Payload: p, Step: NvidiaInstalling, CreatedAt: now})
	last := &recs[len(recs)-1]
	for _, tt := range []struct {
		step NvidiaStep
		age  time.Duration
		due  bool
	}{{NvidiaInstalling, 0, false}, {NvidiaFailed, time.Hour, false}, {NvidiaFailed, 25 * time.Hour, true}} {
		last.Step, last.CreatedAt = tt.step, now.Add(-tt.age)
		if got := slices.Contains(due(), "ubuntu-2604@pve1"); got != tt.due {
			t.Errorf("%s %s ago: due %v", tt.step, tt.age, got)
		}
	}
	// The operator's own run of the image before it has not ended.
	before := recs[first]
	before.Step = NvidiaTesting
	recs = append(recs, before)
	if slices.Contains(due(), "ubuntu-2604@pve1") {
		t.Error("a second run of the line on the node beside the first")
	}
	recs = recs[:len(recs)-1]
	recs = append(recs, recs[len(recs)-1])
	if slices.Contains(due(), "ubuntu-2604@pve1") {
		t.Error("tried by itself a third time")
	}
	// The newer plain image is withdrawn, or is without a version: what is left is not newer than what the driver was added to.
	recs = append(recs[:len(recs)-2], NvidiaReceipt{Payload: p, Step: NvidiaSucceeded, CreatedAt: now, VMID: 9402})
	recs[len(recs)-1].Payload.BaseVersion = "202612200000"
	all := rows
	for _, left := range []pve.ClusterResource{row("pve1", 9190, "pc-ubuntu-2604-0", "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202611200000"), row("pve1", 9190, "mine", "proxcloud;pc-public;pc-img-ubuntu-2604")} {
		rows = append(slices.DeleteFunc(slices.Clone(all), func(r pve.ClusterResource) bool { return r.VMID == 9200 || r.VMID == 9400 }), left)
		if slices.Contains(due(), "ubuntu-2604@pve1") {
			t.Errorf("the older plain image %s is followed", left.Name)
		}
	}
	rows = all
	// A node that is down: its image still counts.
	if !nvidiaFollowed([]pve.ClusterResource{{VMID: 9302, Node: "pve2", NodeDown: true}}, recs)(NvidiaLine{Line: "ubuntu-2604", OS: "ubuntu-2604", Variant: "os"}) {
		t.Error("the follow-up ends when the node of the last image goes down")
	}
	// Every server image is gone: the operator wants none.
	rows = slices.DeleteFunc(rows, func(r pve.ClusterResource) bool { return r.VMID == 9301 || r.VMID == 9302 })
	if got := due(); !slices.Equal(got, []string{"ubuntu-2604-k8s-1.37.4@pve1"}) {
		t.Errorf("after the server images were deleted: %v", got)
	}
}

func TestNvidiaNotReplayedKind(t *testing.T) {
	if !durablejobs.External(durablejobs.TemplateUpdateNvidia) || !slices.Contains(durablejobs.ClaimDeadKinds, durablejobs.TemplateUpdateNvidia) {
		t.Error("the kind has no fenced runner or no dead-job pass")
	}
	if ErrNvidiaLicence.Status != http.StatusConflict {
		t.Error("status")
	}
}
