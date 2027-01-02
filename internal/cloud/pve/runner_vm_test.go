package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestRunnerSourcePrivateLocalAndDetached(t *testing.T) {
	for _, tc := range []struct {
		name, rowTag, cfgTag, disk, extra, storage string
		ok                                         bool
	}{
		{name: "LVM-thin", storage: "lvmthin", ok: true},
		{name: "ZFS", storage: "zfspool", ok: true},
		{name: "public in inventory", rowTag: ";pc-public"},
		{name: "withdrawn at node", cfgTag: ";pc-tu-withdrawn"},
		{name: "wrong disk store", disk: "other:base-9010-disk-0,size=8G"},
		{name: "unsupported pool", storage: "rbd"},
		{name: "inherited network", extra: `,"net0":"virtio,bridge=tenant"`},
		{name: "inherited seed", extra: `,"cicustom":"vendor=local:snippets/site"`},
		{name: "external CD media", extra: `,"ide2":"other:iso/foreign.iso,media=cdrom"`},
		{name: "wrong generation cloud-init", extra: `,"ide2":"runner:vm-9999-cloudinit,media=cdrom"`},
		{name: "native cloud-init", storage: "lvmthin", extra: `,"ide2":"runner:vm-9010-cloudinit,media=cdrom"`, ok: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const tags = "pc-runner-image;pc-img-ubuntu-2404-runner;pc-v-202612301200"
			if tc.disk == "" {
				tc.disk = "runner:base-9010-disk-0,size=8G"
			}
			if tc.storage == "" {
				tc.storage = "lvmthin"
			}
			_, c := fakePVE(t, fakeRoutes{
				"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Query().Get("type") {
					case "vm":
						fmt.Fprintf(w, `{"data":[{"type":"qemu","node":"pve1","vmid":9010,"template":1,"maxdisk":8589934592,"pool":"pc-templates","tags":%q}]}`, tags+tc.rowTag)
					case "node":
						fmt.Fprint(w, `{"data":[{"type":"node","node":"pve1","status":"online"}]}`)
					case "storage":
						fmt.Fprint(w, `{"data":[{"type":"storage","node":"pve1","storage":"runner","status":"available"}]}`)
					default:
						t.Errorf("unexpected resource query: %s", r.URL)
					}
				},
				"GET /api2/json/nodes/pve1/qemu/9010/config": say(fmt.Sprintf(`{"data":{"template":1,"tags":%q,"scsihw":"virtio-scsi-single","scsi0":%q%s}}`, tags+tc.cfgTag, tc.disk, tc.extra)),
				"GET /api2/json/storage":                     say(fmt.Sprintf(`{"data":[{"storage":"runner","type":%q,"content":"images"}]}`, tc.storage)),
			})
			if err := c.RunnerSource(t.Context(), "pve1", 9010, "202612301200", "runner", 20); (err == nil) != tc.ok {
				t.Fatalf("source: %v, want valid=%v", err, tc.ok)
			}
		})
	}
}

func TestRunnerVMProviderPreparationAndGuardedCleanup(t *testing.T) {
	const name = "pc-build-1800000000-0123456789ab"
	ca := strings.Repeat("a", 64)
	identity := RunnerVMIdentity{Cluster: ca, Node: "pve1", Name: name, UUID: "owned", Store: "runner", VMID: 150, TemplateID: 9010}
	var state sync.Mutex
	cfg := VMConfig{"name": name, "smbios1": "uuid=owned", "scsihw": "virtio-scsi-single", "scsi0": "runner:vm-150-disk-0,size=8G", "digest": "config-generation"}
	status, member, left, unknown := "stopped", true, false, false
	var configWrites, resizes, stops, deletes int
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/nodes/pve1/certificates/info": say(fmt.Sprintf(`{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, ca)),
		"GET /api2/json/nodes":                        say(`{"data":[{"node":"pve1","status":"online"}]}`),
		"GET /api2/json/pools/proxcloud-runners": func(w http.ResponseWriter, _ *http.Request) {
			state.Lock()
			defer state.Unlock()
			if member {
				fmt.Fprint(w, `{"data":{"poolid":"proxcloud-runners","members":[{"type":"qemu","node":"pve1","vmid":150}]}}`)
				return
			}
			fmt.Fprint(w, `{"data":{"poolid":"proxcloud-runners","members":[]}}`)
		},
		"GET /api2/json/cluster/nextid": say(`{"data":"150"}`),
		"GET /api2/json/nodes/pve1/storage/runner/content": func(w http.ResponseWriter, r *http.Request) {
			state.Lock()
			defer state.Unlock()
			if r.URL.Query().Get("vmid") != "150" {
				t.Errorf("unscoped disk read: %s", r.URL)
			}
			if left {
				fmt.Fprint(w, `{"data":[{"vmid":150,"volid":"runner:vm-150-disk-0"}]}`)
				return
			}
			if unknown {
				fmt.Fprint(w, `{"data":null}`)
				return
			}
			fmt.Fprint(w, `{"data":[]}`)
		},
		"GET /api2/json/nodes/pve1/qemu/150/config": func(w http.ResponseWriter, _ *http.Request) {
			state.Lock()
			defer state.Unlock()
			if err := json.NewEncoder(w).Encode(map[string]any{"data": cfg}); err != nil {
				t.Error(err)
			}
		},
		"GET /api2/json/nodes/pve1/qemu/150/status/current": func(w http.ResponseWriter, _ *http.Request) {
			state.Lock()
			defer state.Unlock()
			fmt.Fprintf(w, `{"data":{"status":%q,"uptime":9,"diskread":4096}}`, status)
		},
		"POST /api2/json/nodes/pve1/qemu/150/config": func(w http.ResponseWriter, r *http.Request) {
			state.Lock()
			defer state.Unlock()
			configWrites++
			if err := r.ParseForm(); err != nil || r.Form.Get("digest") != "config-generation" || r.Form.Get("onboot") != "0" || len(r.Form) != 8 {
				t.Errorf("unsafe config %v: %v", r.Form, err)
			}
			for _, key := range []string{"cores", "sockets", "memory", "onboot", "ciupgrade", "balloon", "tags"} {
				cfg[key] = r.Form.Get(key)
			}
			fmt.Fprint(w, `{"data":"UPID:pve1:config"}`)
		},
		"PUT /api2/json/nodes/pve1/qemu/150/resize": func(w http.ResponseWriter, r *http.Request) {
			state.Lock()
			defer state.Unlock()
			resizes++
			if err := r.ParseForm(); err != nil || r.Form.Get("disk") != "scsi0" || r.Form.Get("size") != "20G" {
				t.Errorf("unexpected resize %v: %v", r.Form, err)
			}
			cfg["scsi0"] = "runner:vm-150-disk-0,size=20G"
			fmt.Fprint(w, `{"data":"UPID:pve1:resize"}`)
		},
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:config/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
		"GET /api2/json/nodes/pve1/tasks/UPID:pve1:resize/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
		"POST /api2/json/nodes/pve1/qemu/150/status/stop": func(w http.ResponseWriter, _ *http.Request) {
			state.Lock()
			defer state.Unlock()
			stops++
			status = "stopped"
			fmt.Fprint(w, `{"data":"UPID:pve1:stop"}`)
		},
		"DELETE /api2/json/nodes/pve1/qemu/150": func(w http.ResponseWriter, r *http.Request) {
			state.Lock()
			defer state.Unlock()
			deletes++
			if r.URL.RawQuery != "purge=1" {
				t.Errorf("unsafe deletion: %s", r.URL)
			}
			member, left = false, true
			fmt.Fprint(w, `{"data":"UPID:pve1:delete"}`)
		},
	})
	ctx := t.Context()
	qualified := 0
	if err := c.PrepareRunnerVM(ctx, identity, "pc-runner-pool", "runner", 2, 2048, 20, func(context.Context) error {
		qualified++
		return nil
	}); err != nil || qualified != 2 {
		t.Fatalf("prepare: %v, admission checks: %d", err, qualified)
	}
	state.Lock()
	status = "running"
	state.Unlock()
	if _, err := c.DeleteRunnerVM(ctx, identity, "runner"); !errors.Is(err, ErrRunnerVMIdentity) {
		t.Fatalf("should not delete running VM: %v", err)
	}
	if _, err := c.StopRunnerVM(ctx, identity); err != nil {
		t.Fatal(err)
	}
	if ob, err := c.ObserveRunnerVM(ctx, identity); err != nil || ob.Status == nil || ob.Status.Uptime != 9 || ob.Status.DiskRead == nil || *ob.Status.DiskRead != 4096 || ob.Status.DiskWrite != nil {
		t.Fatalf("host counters: %+v %v", ob, err)
	}
	foreign := identity
	foreign.UUID = "reused"
	if _, err := c.DeleteRunnerVM(ctx, foreign, "runner"); !errors.Is(err, ErrRunnerVMIdentity) {
		t.Fatalf("reused ID was not refused: %v", err)
	}
	state.Lock()
	cfg["scsi0"] = "runner:base-9010-disk-0/vm-150-disk-0,size=20G"
	state.Unlock()
	foreign = identity
	foreign.TemplateID++
	if _, err := c.DeleteRunnerVM(ctx, foreign, "runner"); !errors.Is(err, ErrRunnerVMIdentity) {
		t.Fatalf("wrong linked parent was not refused: %v", err)
	}
	if _, err := c.DeleteRunnerVM(ctx, identity, "runner"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ObserveRunnerVM(ctx, identity); !errors.Is(err, ErrRunnerVMIdentity) {
		t.Fatalf("absence incorrectly proven with disks left: %v", err)
	}
	state.Lock()
	left, unknown = false, true
	if configWrites != 1 || resizes != 1 || stops != 1 || deletes != 1 {
		t.Errorf("writes: config=%d resize=%d stop=%d delete=%d", configWrites, resizes, stops, deletes)
	}
	state.Unlock()
	if _, err := c.ObserveRunnerVM(ctx, identity); !errors.Is(err, ErrRunnerVMIdentity) {
		t.Fatalf("unknown volume state counted as empty: %v", err)
	}
	state.Lock()
	unknown = false
	state.Unlock()
	if ob, err := c.ObserveRunnerVM(ctx, identity); err != nil || !ob.Absent {
		t.Fatalf("verified absence not recognized: %+v %v", ob, err)
	}
}

// The number of a deleted runner VM is free at once, and the next guest can have it before anybody looks: that guest's own
// name and UUID then prove that the VM is gone. A guest that is not proven to be another one proves nothing.
func TestRunnerVMWhoseNumberIsAnotherGuests(t *testing.T) {
	const name = "pc-build-1800000000-0123456789ab"
	ca := strings.Repeat("a", 64)
	other := VMConfig{"name": "web", "smbios1": "uuid=other"}
	runner := `{"type":"qemu","node":"pve1","vmid":150}`
	for _, tc := range []struct {
		name, members, row string
		cfg                VMConfig
		unknown, absent    bool
		hidden             bool
	}{
		{name: "another runner VM", members: runner, cfg: VMConfig{"name": "pc-build-1800000001-0123456789ab", "smbios1": "uuid=other"}, absent: true},
		{name: "another runner VM on another node", members: `{"type":"qemu","node":"pve2","vmid":150}`, row: `{"type":"qemu","node":"pve2","vmid":150}`, cfg: other, absent: true},
		{name: "a server", row: `{"type":"qemu","node":"pve1","vmid":150}`, cfg: other, absent: true},
		{name: "a server on another node", row: `{"type":"qemu","node":"pve2","vmid":150}`, cfg: other, absent: true},
		{name: "a container", row: `{"type":"lxc","node":"pve2","vmid":150}`, absent: true},
		{name: "a clone that still runs", members: runner, cfg: VMConfig{"name": "web", "smbios1": "uuid=other", "lock": "clone"}},
		{name: "a server's clone that still runs", row: `{"type":"qemu","node":"pve1","vmid":150}`, cfg: VMConfig{"name": "web", "smbios1": "uuid=other", "lock": "clone"}},
		{name: "a guest without a UUID", row: `{"type":"qemu","node":"pve1","vmid":150}`, cfg: VMConfig{"name": "web"}},
		{name: "the same UUID", members: runner, cfg: VMConfig{"name": "web", "smbios1": "uuid=owned"}},
		{name: "the same name", members: runner, cfg: VMConfig{"name": name, "smbios1": "uuid=other"}},
		{name: "the VM itself, moved", row: `{"type":"qemu","node":"pve2","vmid":150}`, cfg: VMConfig{"name": name, "smbios1": "uuid=owned"}},
		{name: "a guest the token cannot see", hidden: true},
		{name: "a config that cannot be read", row: `{"type":"qemu","node":"pve1","vmid":150}`, hidden: true},
		{name: "a slot whose VM was never seen", members: runner, cfg: other, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := func(w http.ResponseWriter, _ *http.Request) {
				if tc.cfg == nil {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"data": tc.cfg}); err != nil {
					t.Error(err)
				}
			}
			_, c := fakePVE(t, fakeRoutes{ // a read of the volumes fails the test: they are the new guest's
				"GET /api2/json/nodes/pve1/certificates/info": say(fmt.Sprintf(`{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, ca)),
				"GET /api2/json/nodes":                        say(`{"data":[{"node":"pve1","status":"online"},{"node":"pve2","status":"online"}]}`),
				"GET /api2/json/pools/proxcloud-runners":      say(`{"data":{"poolid":"proxcloud-runners","members":[` + tc.members + `]}}`),
				"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"data":null,"errors":{"vmid":"VM 150 already exists"}}`)
				},
				"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("type") != "vm" {
						fmt.Fprint(w, `{"data":[]}`)
						return
					}
					fmt.Fprintf(w, `{"data":[%s]}`, tc.row)
				},
				"GET /api2/json/nodes/pve1/qemu/150/config": config,
				"GET /api2/json/nodes/pve2/qemu/150/config": config,
			})
			want := RunnerVMIdentity{Cluster: ca, Node: "pve1", Name: name, UUID: "owned", Store: "runner", VMID: 150, TemplateID: 9010}
			if tc.unknown {
				want.UUID = ""
			}
			ob, err := c.ObserveRunnerVM(t.Context(), want)
			if ob.Absent != tc.absent || (err == nil) != tc.absent {
				t.Fatalf("%+v %v, want absent=%v", ob, err, tc.absent)
			}
			if errors.Is(err, ErrRunnerNumberHidden) != tc.hidden {
				t.Fatalf("%v, want hidden=%v", err, tc.hidden)
			}
			// Nothing is done to the guest that has the number.
			if _, err := c.StopRunnerVM(t.Context(), want); !errors.Is(err, ErrRunnerVMIdentity) {
				t.Errorf("stop: %v", err)
			}
			if _, err := c.DeleteRunnerVM(t.Context(), want, "runner"); !errors.Is(err, ErrRunnerVMIdentity) {
				t.Errorf("delete: %v", err)
			}
		})
	}
}
