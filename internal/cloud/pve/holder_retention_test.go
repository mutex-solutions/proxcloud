package pve

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestRetireServerMediaPreflight(t *testing.T) {
	const valid = `{"data":{"smbios1":"uuid=owned","scsi0":"z:vm-101-disk-0,size=8G","ide2":"z:vm-101-cloudinit,media=cdrom"}}`
	const protected = `{"data":{"smbios1":"uuid=owned","tags":"pc-protected","scsi0":"z:vm-101-disk-0","scsi1":"z:vm-101-disk-1,media=disk,media=cdrom"}}`
	const network = `{"data":{"smbios1":"uuid=owned","boot":"order=net0","net0":"virtio=AA:BB"}}`
	const ambiguous = `{"data":{"smbios1":"uuid=owned","scsi0":"z:vm-101-disk-0","scsi1":"z:vm-101-disk-1,media=disk,media=cdrom"}}`
	for _, tc := range []struct {
		name, first, later, store, want, maxdisk string
		keep, gone, readError                    bool
	}{
		{name: "protected running", first: protected, want: "ambiguous media", keep: true},
		{name: "backup storage configured", first: protected, store: "nas-backup", want: "ambiguous media", keep: true},
		{name: "unavailable config", readError: true, want: "503", keep: true},
		{name: "null first read", first: `{"data":null}`, later: valid, want: "no config", keep: true},
		{name: "missing first read", first: `{}`, later: valid, want: "no config", keep: true},
		{name: "empty config", first: `{"data":{}}`, later: valid, want: "no config", keep: true},
		{name: "reported disk missing", first: network, later: valid, maxdisk: `,"maxdisk":8589934592`, want: "reported disk", keep: true},
		{name: "null fresh read", first: valid, later: `{"data":null}`, want: "no config", keep: true},
		{name: "disk missing from fresh read", first: valid, later: network, want: "disk configuration changed", keep: true},
		{name: "boot role changes", first: valid, later: `{"data":{"smbios1":"uuid=owned","boot":"order=net0","scsi0":"z:vm-101-disk-0,size=8G"}}`, want: "disk configuration changed", keep: true},
		{name: "volume ID changes with same role", first: valid, later: strings.Replace(valid, "vm-101-disk-0", "vm-101-disk-2", 1), want: "disk configuration changed", keep: true},
		{name: "healthy boot disk", first: valid, keep: true},
		{name: "equivalent reordered configuration", first: valid, later: `{"data":{"ide2":"z:vm-101-cloudinit,media=cdrom","scsi0":"z:vm-101-disk-0,media=disk,size=8G","smbios1":"uuid=owned"}}`, keep: true},
		{name: "network only", first: network, keep: true},
		{name: "CD only", first: `{"data":{"smbios1":"uuid=owned","boot":"order=ide2","ide2":"local:iso/system.iso,media=cdrom"}}`, keep: true},
		{name: "VM already gone", keep: true, gone: true},
		{name: "explicit non-keep skips media validation", first: ambiguous},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const vm = "/api2/json/nodes/pve1/qemu/101"
			const upID = "UPID:pve1:0:0:0:qmdestroy:101:u:"
			var mu sync.Mutex
			var calls []string
			configReads := 0
			gone := tc.gone
			m := newMemHolder()
			handler := func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, r.Method+" "+r.URL.Path)
				switch r.Method + " " + r.URL.Path {
				case "GET /api2/json/cluster/resources":
					if gone {
						fmt.Fprint(w, `{"data":[]}`)
					} else {
						fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","status":"running"}]}`)
					}
				case "GET /api2/json/cluster/nextid":
					nextIDOf(!gone)(w, r)
				case "GET /api2/json/pools/tp-p1":
					members := `[]`
					if !gone {
						members = `[{"id":"qemu/101","type":"qemu","node":"pve1","vmid":101}]`
					}
					fmt.Fprintf(w, `{"data":{"poolid":"tp-p1","members":%s}}`, members)
				case "GET /api2/json/access/permissions":
					fmt.Fprintf(w, `{"data":{%q:{"Pool.Audit":1}}}`, r.URL.Query().Get("path"))
				case "GET " + vm + "/status/current":
					status := "stopped"
					if strings.Contains(tc.first, "pc-protected") && tc.keep {
						status = "running"
					}
					fmt.Fprintf(w, `{"data":{"status":%q%s}}`, status, tc.maxdisk)
				case "GET " + vm + "/config":
					configReads++
					switch {
					case gone:
						w.WriteHeader(http.StatusNotFound)
					case tc.readError:
						w.WriteHeader(http.StatusServiceUnavailable)
					case tc.later != "" && configReads >= 3:
						fmt.Fprint(w, tc.later)
					default:
						fmt.Fprint(w, tc.first)
					}
				case "GET /api2/json/nodes":
					fmt.Fprint(w, `{"data":[{"node":"pve1","status":"online"}]}`)
				case "GET /api2/json/cluster/replication", "GET /api2/json/cluster/ha/resources", "GET " + vm + "/pending", "GET /api2/json/nodes/pve1/storage/nas-backup/content":
					fmt.Fprint(w, `{"data":[]}`)
				case "DELETE " + vm:
					gone = true
					fmt.Fprintf(w, `{"data":%q}`, upID)
				case "GET /api2/json/nodes/pve1/tasks/" + upID + "/status":
					fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
				default:
					w.WriteHeader(http.StatusForbidden)
				}
			}
			// Route writes even on a bad outcome so the test can prove none was attempted.
			routes := fakeRoutes{}
			for _, path := range []string{
				"GET /api2/json/cluster/resources", "GET /api2/json/cluster/nextid", "GET /api2/json/pools/tp-p1", "GET /api2/json/access/permissions",
				"GET /api2/json/nodes", "GET /api2/json/cluster/replication", "GET /api2/json/cluster/ha/resources",
				"GET /api2/json/nodes/pve1/storage/nas-backup/content", "GET /api2/json/nodes/pve1/tasks/" + upID + "/status",
				"GET " + vm + "/config", "GET " + vm + "/pending", "GET " + vm + "/status/current", "DELETE " + vm,
				"POST " + vm + "/config", "POST " + vm + "/status/stop", "POST " + vm + "/move_disk", "POST /api2/json/nodes/pve1/qemu",
				"DELETE /api2/json/cluster/ha/resources/vm:101", "DELETE /api2/json/cluster/ha/rules/pc-vm-101",
				"DELETE /api2/json/cluster/replication/101-0",
			} {
				routes[path] = handler
			}
			_, c := fakePVE(t, routes)
			s := &Service{C: c, PoolPrefix: "tp-", HolderOperations: m, HolderBudgets: smallHolderBudgets()}
			kept, err := s.RetireServer(t.Context(), "p1", "101", tc.store, tc.keep)
			var writes []string
			mu.Lock()
			for _, call := range calls {
				if !strings.HasPrefix(call, "GET ") {
					writes = append(writes, call)
				}
			}
			mu.Unlock()
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || len(writes) != 0 || len(kept) != 0 || m.pending != nil {
					t.Fatalf("want %q without effects; got kept=%v err=%v writes=%v pending=%v", tc.want, kept, err, writes, m.pending)
				}
				return
			}
			var wantWrites []string
			if !tc.gone {
				wantWrites = []string{"DELETE " + vm}
			}
			if err != nil || len(kept) != 0 || !slices.Equal(writes, wantWrites) || m.pending != nil {
				t.Fatalf("kept=%v err=%v writes=%v want=%v pending=%v", kept, err, writes, wantWrites, m.pending)
			}
		})
	}
}

func TestRetireServerKeepConfirmsAbsence(t *testing.T) {
	const vm = "/api2/json/nodes/pve1/qemu/101"
	for _, store := range []string{"", "nas-backup"} {
		name := "no backup store"
		if store != "" {
			name = "with backup store"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name, want                                string
				omitAt, retireReads                       int
				stableGone, alreadyBound, noUUID, unbound bool
				held                                      bool // Proxmox still has a guest under the number
			}{
				{name: "known VM temporarily omitted at preflight", want: "disappeared from the VM list", omitAt: 2, retireReads: 2, alreadyBound: true},
				{name: "known VM temporarily omitted at mover", want: "disappeared from the VM list", omitAt: 4, retireReads: 4, alreadyBound: true},
				{name: "known VM temporarily omitted at destroy", want: "disappeared from the VM list", omitAt: 5, retireReads: 5, alreadyBound: true},
				{name: "known VM remains absent during this request", want: "disappeared from the VM list", omitAt: 2, retireReads: 2, stableGone: true, alreadyBound: true},
				{name: "known VM without UUID temporarily omitted", want: "disappeared from the VM list", omitAt: 2, retireReads: 2, alreadyBound: true, noUUID: true},
				{name: "known VM without UUID remains absent", want: "disappeared from the VM list", omitAt: 2, retireReads: 2, alreadyBound: true, noUUID: true, stableGone: true},
				{name: "absent initially but appears on confirmation", want: "replaced by another one", omitAt: 1, retireReads: 2},
				{name: "stable absence on fresh request", omitAt: 1, retireReads: 2, stableGone: true},
				{name: "appears on confirmation without binding", want: "disappeared from the VM list", omitAt: 1, retireReads: 2, unbound: true},
				{name: "known VM hidden from the token", want: "cannot see the VM", omitAt: 2, retireReads: 2, stableGone: true, alreadyBound: true, held: true},
				{name: "VM hidden from the token on a fresh request", want: "cannot see the VM", omitAt: 1, retireReads: 1, stableGone: true, held: true},
				{name: "stable absence without binding", omitAt: 1, retireReads: 2, stableGone: true, unbound: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if tc.omitAt == 5 && store != "" {
						// stopForDelete, DeleteServerBackups and its ListServerBackups each resolve the VM.
						tc.omitAt, tc.retireReads = 8, 8
					}
					var mu sync.Mutex
					listReads, backupReads := 0, 0
					var writes []string
					request := func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						switch r.Method + " " + r.URL.Path {
						case "GET /api2/json/cluster/resources":
							if r.URL.Query().Get("type") == "node" {
								fmt.Fprint(w, `{"data":[{"type":"node","node":"pve1","status":"online"}]}`)
								return
							}
							listReads++
							if listReads == tc.omitAt || tc.stableGone && listReads > tc.omitAt {
								fmt.Fprint(w, `{"data":[]}`)
								return
							}
							fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","status":"stopped"}]}`)
						case "GET /api2/json/nodes/pve1/storage/nas-backup/content":
							backupReads++
							fmt.Fprint(w, `{"data":[]}`)
						default:
							writes = append(writes, r.Method+" "+r.URL.Path)
							w.WriteHeader(http.StatusForbidden)
						}
					}
					cfg := `{"data":{"smbios1":"uuid=owned","scsi0":"z:vm-101-disk-0"}}`
					if tc.noUUID {
						cfg = `{"data":{"memory":128}}`
					}
					_, client := fakePVE(t, fakeRoutes{
						"GET /api2/json/cluster/resources":                     request,
						"GET /api2/json/cluster/nextid":                        nextIDOf(tc.held),
						"GET /api2/json/nodes/pve1/storage/nas-backup/content": request,
						"GET /api2/json/cluster/replication":                   say(`{"data":[]}`),
						"GET /api2/json/cluster/ha/resources":                  say(`{"data":[]}`),
						"GET /api2/json/nodes/pve1/tasks":                      say(`{"data":[]}`),
						"GET " + vm + "/status/current":                        say(`{"data":{"status":"stopped"}}`),
						"GET " + vm + "/config":                                say(cfg),
						"POST " + vm + "/config":                               request,
						"POST " + vm + "/status/stop":                          request,
						"POST " + vm + "/move_disk":                            request,
						"DELETE " + vm:                                         request,
					})
					m := newMemHolder()
					s := &Service{C: client, PoolPrefix: "tp-", HolderOperations: m, HolderBudgets: smallHolderBudgets()}
					ctx := t.Context()
					if !tc.unbound {
						ctx = BindVM(ctx, "101", func(context.Context, string) error { return nil })
					}
					if tc.alreadyBound {
						if known, err := s.ResolveVM(ctx, "p1", "101"); err != nil || known == nil {
							t.Fatalf("initial binding: vm=%v err=%v", known, err)
						}
					}
					kept, err := s.RetireServer(ctx, "p1", "101", store, true)
					if listReads != tc.retireReads {
						t.Fatalf("list reads=%d; want %d", listReads, tc.retireReads)
					}
					if tc.want == "" {
						if err != nil {
							t.Fatalf("confirmed absence: err=%v", err)
						}
					} else {
						wantConflict(t, err, tc.want)
						if !tc.stableGone {
							if live, err := s.ResolveVM(t.Context(), "p1", "101"); err != nil || live == nil {
								t.Fatalf("next independent request should still see the VM: vm=%v err=%v", live, err)
							}
						}
					}
					wantBackup := 0
					if store != "" && tc.omitAt >= 4 {
						wantBackup = 1
						if tc.omitAt == 8 {
							wantBackup = 2
						}
					}
					if backupReads != wantBackup || len(kept) != 0 || len(writes) != 0 || m.pending != nil {
						t.Fatalf("backup reads=%d want=%d kept=%v writes=%v pending=%v", backupReads, wantBackup, kept, writes, m.pending)
					}
				})
			}
		})
	}
}

func TestRetireServerChecksResidualDisksBeforeDestroy(t *testing.T) {
	const vm = "/api2/json/nodes/pve1/qemu/101"
	const upID = "UPID:pve1:0:0:0:qmdestroy:101:u:"
	const boot = `"smbios1":"uuid=owned","boot":"order=scsi0;ide2","scsi0":"z:vm-101-disk-0","ide2":"local:iso/seed.iso,media=cdrom"`
	for _, tc := range []struct {
		name, final                                     string
		legacy, cascade, lateProof, currentOnly, reject bool
	}{
		{name: "late attached data", final: boot + `,"scsi1":"z:vm-101-disk-1"`, reject: true},
		{name: "late detached data at final ownership proof", final: boot + `,"unused0":"cloudinit.local:vm-101-disk-1"`, lateProof: true, reject: true},
		{name: "ambiguous late disk", final: boot + `,"scsi1":"z:vm-101-disk-1,media=cdrom,media=disk"`, reject: true},
		{name: "late substituted boot", final: strings.Replace(boot, "vm-101-disk-0", "vm-101-disk-1", 1), reject: true},
		{name: "same boot and CD", final: boot},
		{name: "legacy late data", final: boot + `,"unused1":"z:vm-101-disk-1"`, legacy: true, reject: true},
		{name: "legacy data hidden in merged config", final: boot + `,"scsi1":"z:vm-101-disk-1"`, legacy: true, currentOnly: true, reject: true},
		{name: "legacy same boot and CD", final: boot, legacy: true},
		{name: "explicit delete unchanged", final: boot + `,"scsi1":"z:vm-101-disk-1,media=cdrom,media=disk"`, cascade: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			lists, ownedReads := 0, 0
			destroyed, unreferenced := false, ""
			m := newMemHolder()
			_, c := fakePVE(t, fakeRoutes{
				"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					if r.URL.Query().Get("type") == "node" {
						fmt.Fprint(w, `{"data":[{"type":"node","node":"pve1","status":"online"}]}`)
						return
					}
					lists++
					fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","status":"stopped"}]}`)
				},
				"GET /api2/json/pools/tp-p1": func(w http.ResponseWriter, _ *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					ownedReads++
					members := `[]`
					if !destroyed {
						members = `[{"id":"qemu/101","type":"qemu","node":"pve1","vmid":101}]`
					}
					fmt.Fprintf(w, `{"data":{"poolid":"tp-p1","members":%s}}`, members)
				},
				"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"data":{%q:{"Pool.Audit":1}}}`, r.URL.Query().Get("path"))
				},
				"GET /api2/json/cluster/ha/resources": say(`{"data":[]}`),
				"GET /api2/json/cluster/replication":  say(`{"data":[]}`),
				"GET " + vm + "/pending":              say(`{"data":[]}`),
				"GET " + vm + "/status/current":       say(`{"data":{"status":"stopped"}}`),
				"GET " + vm + "/config": func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					cfg := boot
					if (lists >= 4 || tc.cascade) && (!tc.lateProof || ownedReads != 0) &&
						(!tc.currentOnly || r.URL.Query().Get("current") == "1") {
						cfg = tc.final
					}
					fmt.Fprintf(w, `{"data":{%s}}`, cfg)
				},
				"DELETE " + vm: func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					destroyed, unreferenced = true, r.URL.Query().Get("destroy-unreferenced-disks")
					fmt.Fprintf(w, `{"data":%q}`, upID)
				},
				"GET /api2/json/nodes/pve1/tasks/" + upID + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
			})
			s := &Service{C: c, PoolPrefix: "tp-", HolderBudgets: smallHolderBudgets()}
			if !tc.legacy {
				s.HolderOperations = m
			}
			ctx := BindVM(t.Context(), "101", func(context.Context, string) error { return nil })
			kept, err := s.RetireServer(ctx, "p1", "101", "", !tc.cascade)
			mu.Lock()
			defer mu.Unlock()
			if tc.reject {
				wantConflict(t, err, "before deleting")
				if destroyed || m.pending != nil {
					t.Fatalf("destroy dispatched=%t, pending=%v", destroyed, m.pending)
				}
			} else if err != nil || !destroyed || unreferenced != "1" || m.pending != nil {
				t.Fatalf("kept=%v err=%v destroyed=%t unreferenced=%q pending=%v", kept, err, destroyed, unreferenced, m.pending)
			}
		})
	}
}

func TestKeepServerDisksClassification(t *testing.T) {
	const root, data = "root:vm-101-disk-0", "cloudinit.fast:vm-101-disk-1"
	for _, tc := range []struct {
		name string
		cfg  VMConfig
		boot string
		data []string
		fail bool
	}{
		{name: "implicit disk and dotted store", cfg: VMConfig{"scsi0": root, "unused0": data}, boot: root, data: []string{data}},
		{name: "network boot", cfg: VMConfig{"boot": "order=net0", "scsi0": root}, data: []string{root}},
		{name: "cloud-init or seed CD ahead of disk", cfg: VMConfig{"boot": "order=ide2;ide3;scsi0", "scsi0": root, "ide2": "z:cloudinit,media=cdrom", "ide3": "local:iso/pcseed-101.iso,media=cdrom"}, boot: root},
		{name: "empty CD drive", cfg: VMConfig{"boot": "order=ide2", "ide2": "none,media=cdrom"}},
		{name: "legacy boot disk", cfg: VMConfig{"boot": "cdn", "bootdisk": "sata0", "sata0": root, "scsi0": data}, boot: root, data: []string{data}},
		{name: "legacy no disk boot", cfg: VMConfig{"boot": "legacy=dn", "scsi0": root}, data: []string{root}},
		{name: "media text as serial option", cfg: VMConfig{"boot": "order=scsi0;scsi1", "scsi0": root + ",serial=media=cdrom", "scsi1": data}, fail: true},
		{name: "duplicate slot references", cfg: VMConfig{"scsi0": root, "unused0": root}, fail: true},
		{name: "non-string with colon", cfg: VMConfig{"scsi0": root, "unused0": map[string]string{"volid": data}}, fail: true},
		{name: "unmaterialized native seed", cfg: VMConfig{"scsi0": root, "ide2": "z:cloudinit"}, fail: true},
		{name: "untyped ISO reference", cfg: VMConfig{"scsi0": root, "ide2": "local:iso/pcseed-101.iso"}, fail: true},
		{name: "names that do not encode media", cfg: VMConfig{"scsi0": root, "unused0": "iso:vm-101-cloudinit.raw,media=disk"}, boot: root, data: []string{"iso:vm-101-cloudinit.raw"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disks, err := keepServerDisks(tc.cfg)
			if tc.fail {
				if err == nil || len(disks) != 0 {
					t.Fatalf("want refusal, got disks=%v err=%v", disks, err)
				}
				return
			}
			var boot string
			var data []string
			for _, d := range disks {
				if d.Boot {
					boot = d.VolID
				} else {
					data = append(data, d.VolID)
				}
			}
			if err != nil || boot != tc.boot || !slices.Equal(data, tc.data) {
				t.Fatalf("boot=%q data=%v err=%v; want boot=%q data=%v", boot, data, err, tc.boot, tc.data)
			}
		})
	}
}

func TestKeepDiskRolesIgnoreSlotAndOrder(t *testing.T) {
	before := keepDiskRoles([]VMDisk{{Slot: "scsi0", VolID: "z:boot", Boot: true}, {Slot: "scsi1", VolID: "z:data"}})
	after := keepDiskRoles([]VMDisk{{Slot: "unused7", VolID: "z:data"}, {Slot: "sata0", VolID: "z:boot", Boot: true}})
	if !maps.Equal(before, map[string]bool{"z:boot": true, "z:data": false}) || !maps.Equal(before, after) {
		t.Fatalf("disk roles changed when only device order and slots changed: %v -> %v", before, after)
	}
}

func TestKeepServerVolumesAttachedMedia(t *testing.T) {
	const vm = "/api2/json/nodes/pve1/qemu/101"
	const vol = "cloudinit.fast:101/vm-101-cloudinit-data.raw"
	writes := map[string][]url.Values{}
	s := volCluster(t, "", writes, fakeRoutes{
		"GET " + carrierPath + "/config": say(`{"data":{"tags":"pc-holder;proxcloud"}}`),
		"GET " + vm + "/config": func(w http.ResponseWriter, _ *http.Request) {
			slot := "scsi1"
			if len(writes["config"]) != 0 {
				slot = "unused7"
			}
			fmt.Fprintf(w, `{"data":{"boot":"order=ide2;scsi0","scsi0":"nas:vm-101-disk-0","ide2":"iso:iso/pcseed-101.iso,media=cdrom",%q:%q}}`, slot, vol+",media=disk")
		},
	})
	kept, err := s.KeepServerVolumes(t.Context(), "p1", "101")
	if err != nil || !slices.Equal(kept, []KeptVolume{{VolID: vol, Holder: 900, Slot: "unused0"}}) ||
		len(writes) != 2 || len(writes["config"]) != 1 || writes["config"][0].Get("delete") != "scsi1" ||
		len(writes["move"]) != 1 || writes["move"][0].Get("disk") != "unused7" {
		t.Fatalf("kept=%v err=%v writes=%v", kept, err, writes)
	}
}
