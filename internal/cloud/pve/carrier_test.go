package pve

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/pvetest"
)

// carrierSite is two nodes with the shared storage nas: server 101 on pve1 with the detached disk sharedDisk, server 103
// on pve2. It keeps what each write did, and its VMs and their configs change as on a site.
type carrierSite struct {
	node   map[int]string
	cfg    map[int]VMConfig
	writes []string
	// taskLogGone: Proxmox has removed the logs of the tasks that ran before the first write.
	taskLogGone bool
	running     []map[string]any // the tasks at work on a node
}

func newCarrierSite(t *testing.T) (*carrierSite, *Service, *memHolderStore) {
	t.Helper()
	f := &carrierSite{node: map[int]string{101: "pve1", 103: "pve2"}, cfg: map[int]VMConfig{
		101: {"name": "a", "smbios1": "uuid=11111111-1111-4111-8111-111111111111", "digest": "d", "scsi0": "nas:101/vm-101-disk-0.raw,size=10G", "unused0": sharedDisk},
		103: {"name": "c", "smbios1": "uuid=33333333-3333-4333-8333-333333333333", "digest": "d", "scsi0": "nas:103/vm-103-disk-0.raw,size=10G"},
	}}
	send := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	rows := func(w http.ResponseWriter, _ *http.Request) {
		out := []map[string]any{}
		for id, cfg := range f.cfg {
			out = append(out, map[string]any{"id": fmt.Sprint("qemu/", id), "type": "qemu", "vmid": id, "node": f.node[id], "pool": "tp-p1", "name": cfg["name"], "tags": cfg["tags"], "status": "stopped"})
		}
		send(w, out)
	}
	routes := fakeRoutes{
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("type") != "storage" {
				rows(w, r)
				return
			}
			send(w, []any{map[string]any{"type": "storage", "storage": "nas", "node": "pve1", "status": "available", "maxdisk": 1 << 40},
				map[string]any{"type": "storage", "storage": "nas", "node": "pve2", "status": "available", "maxdisk": 1 << 40}})
		},
		"GET /api2/json/pools/tp-p1": func(w http.ResponseWriter, _ *http.Request) {
			members := []map[string]any{}
			for id, node := range f.node {
				members = append(members, map[string]any{"id": fmt.Sprint("qemu/", id), "type": "qemu", "vmid": id, "node": node})
			}
			send(w, map[string]any{"poolid": "tp-p1", "members": members})
		},
		"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, r *http.Request) {
			id := 900
			for f.cfg[id] != nil {
				id++
			}
			if want := r.URL.Query().Get("vmid"); want != "" {
				id, _ = strconv.Atoi(want)
			}
			send(w, strconv.Itoa(id))
		},
		"GET /api2/json/storage":            say(`{"data":[{"storage":"nas","type":"nfs","content":"images"}]}`),
		"GET /api2/json/access/permissions": say(`{"data":{"/pool/tp-p1":{"Pool.Audit":1}}}`),
	}
	task := func(w http.ResponseWriter, node, typ string, id int, r *http.Request) {
		if typ == "qmdestroy" {
			r.PostForm = nil
		}
		f.writes = append(f.writes, fmt.Sprintf("%s %d %s", typ, id, r.PostForm.Encode()))
		send(w, fmt.Sprintf("UPID:%s:0:0:0:%s:%d:u:", node, typ, id))
	}
	for _, node := range []string{"pve1", "pve2"} {
		base := "/api2/json/nodes/" + node
		routes["GET "+base+"/tasks"] = func(w http.ResponseWriter, _ *http.Request) { send(w, append([]map[string]any{}, f.running...)) }
		routes["POST "+base+"/qemu"] = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			id, _ := strconv.Atoi(r.PostForm.Get("vmid"))
			f.node[id], f.cfg[id] = node, VMConfig{"smbios1": r.PostForm.Get("smbios1"), "digest": "d"}
			r.PostForm = nil // the identity is another one each time
			task(w, node, "qmcreate", id, r)
		}
		for _, id := range []int{101, 103, 900, 901} {
			vm := fmt.Sprintf("%s/qemu/%d", base, id)
			for _, typ := range []string{"qmcreate", "qmconfig", "qmmove", "qmigrate", "qmdestroy"} {
				routes[fmt.Sprintf("GET %s/tasks/UPID:%s:0:0:0:%s:%d:u:/status", base, node, typ, id)] = func(w http.ResponseWriter, _ *http.Request) {
					if f.taskLogGone && len(f.writes) == 0 {
						w.WriteHeader(http.StatusBadRequest)
						fmt.Fprint(w, `{"data":null,"errors":{"upid":"no such task"}}`)
						return
					}
					fmt.Fprint(w, `{"data":{"status":"stopped","exitstatus":"OK"}}`)
				}
			}
			on := func(h func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
				return func(w http.ResponseWriter, r *http.Request) {
					if _ = r.ParseForm(); f.node[id] != node {
						dies(fmt.Sprintf("Configuration file 'nodes/%s/qemu-server/%d.conf' does not exist", node, id))(w, r)
						return
					}
					h(w, r)
				}
			}
			maps.Copy(routes, fakeRoutes{
				"GET " + vm + "/config":   on(func(w http.ResponseWriter, _ *http.Request) { send(w, f.cfg[id]) }),
				"GET " + vm + "/pending":  on(say(`{"data":[]}`)),
				"GET " + vm + "/snapshot": on(say(`{"data":[{"name":"current"}]}`)),
				"GET " + vm + "/status/current": on(func(w http.ResponseWriter, _ *http.Request) {
					send(w, map[string]any{"status": "stopped", "name": f.cfg[id]["name"], "tags": f.cfg[id]["tags"]})
				}),
				"POST " + vm + "/config": on(func(w http.ResponseWriter, r *http.Request) {
					for k := range r.PostForm {
						f.cfg[id][k] = r.PostForm.Get(k)
					}
					task(w, node, "qmconfig", id, r)
				}),
				"POST " + vm + "/move_disk": on(func(w http.ResponseWriter, r *http.Request) {
					to, _ := strconv.Atoi(r.PostForm.Get("target-vmid"))
					if f.node[to] != node {
						dies(fmt.Sprintf("Both VMs need to be on the same node (%s != %s) but target VM is on %s.", node, f.node[to], f.node[to]))(w, r)
						return
					}
					delete(f.cfg[id], r.PostForm.Get("disk"))
					f.cfg[to][r.PostForm.Get("target-disk")] = fmt.Sprintf("nas:%d/vm-%d-disk-7.raw", to, to)
					task(w, node, "qmmove", id, r)
				}),
				"POST " + vm + "/migrate": on(func(w http.ResponseWriter, r *http.Request) {
					f.node[id] = r.PostForm.Get("target")
					task(w, node, "qmigrate", id, r)
				}),
				"DELETE " + vm: on(func(w http.ResponseWriter, r *http.Request) {
					delete(f.node, id)
					delete(f.cfg, id)
					task(w, node, "qmdestroy", id, r)
				}),
			})
		}
	}
	_, c := fakePVE(t, routes)
	m := newMemHolder()
	return f, &Service{C: c, ServiceID: "svc", PoolPrefix: "tp-", HolderOperations: m, HolderBudgets: smallHolderBudgets()}, m
}

// Proxmox sorts the carrier's tags, so the config that is read back is not the text that was sent.
func TestAttachSharedVolumeAcrossNodesWithJournal(t *testing.T) {
	f, s, m := newCarrierSite(t)
	slot, err := s.AttachVolume(t.Context(), "p1", 101, sharedDisk, "103")
	if err != nil || slot != "scsi1" {
		t.Fatalf("slot=%q err=%v pending=%+v\n%s", slot, err, m.pending, strings.Join(f.writes, "\n"))
	}
	if m.pending != nil || m.settled != "SUCCEEDED" || f.cfg[900] != nil || f.cfg[101]["unused0"] != nil || f.cfg[103].Str("scsi1") == "" {
		t.Fatalf("pending=%+v settled=%q configs=%v", m.pending, m.settled, f.cfg)
	}
}

// lockedCarrierSite is a project that an earlier version locked: the task of the carrier's config has ended, the row is
// open with the tags as they were sent, and the carrier stands there without the disk.
func lockedCarrierSite(t *testing.T) (*carrierSite, *Service, *memHolderStore) {
	t.Helper()
	const row = `{"kind":"config","pool":"tp-p1","source":{"node":"pve1","vmid":900,"uuid":"uuid=99999999-9999-4999-8999-999999999999"},
		"params":{"name":"pc-holder-pve1","memory":"16","cores":"1","onboot":"0","tags":"pc-holder;pc-carrier;proxcloud"}}`
	f, s, m := newCarrierSite(t)
	f.node[900], f.cfg[900] = "pve1", VMConfig{"smbios1": "uuid=99999999-9999-4999-8999-999999999999", "digest": "d", "name": "pc-holder-pve1",
		"memory": "16", "cores": 1, "onboot": 0, "tags": "pc-carrier;pc-holder;proxcloud"}
	m.pending = &HolderOperation{ID: "held", Scope: "pve-holders/svc/tp-p1", State: "OBSERVING", UPID: "UPID:pve1:0:0:0:qmconfig:900:u:", CreatedAt: time.Now().Add(-240 * time.Hour)}
	if err := json.Unmarshal([]byte(row), &m.pending.Proof); err != nil {
		t.Fatal(err)
	}
	return f, s, m
}

func TestProjectLockedByCarrierTagsGetsFree(t *testing.T) {
	for by, free := range map[string]func(*testing.T, *Service) error{
		"sync": func(t *testing.T, s *Service) error { return s.SettleHolderOperation(t.Context(), "p1") },
		"poll": func(t *testing.T, s *Service) error { return s.PollHolderOperation(t.Context(), "p1", "held") },
		"action": func(t *testing.T, s *Service) error {
			_, err := s.AttachVolume(t.Context(), "p1", 101, sharedDisk, "103")
			wantConflict(t, err, "settled. Refresh")
			return nil
		},
	} {
		for _, logGone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/task log gone=%v", by, logGone), func(t *testing.T) {
				f, s, m := lockedCarrierSite(t)
				f.taskLogGone = logGone
				if err := free(t, s); err != nil || m.pending != nil || m.settled != "SUCCEEDED" || len(f.writes) != 0 {
					t.Fatalf("err=%v pending=%+v settled=%q writes=%v", err, m.pending, m.settled, f.writes)
				}
				// The same attach goes through, on a carrier of its own. The one that was left stays, empty.
				if slot, err := s.AttachVolume(t.Context(), "p1", 101, sharedDisk, "103"); err != nil || slot != "scsi1" || m.pending != nil {
					t.Fatalf("slot=%q err=%v pending=%+v", slot, err, m.pending)
				}
				if f.cfg[901] != nil || f.cfg[900] == nil || slices.ContainsFunc(f.writes, func(w string) bool { return strings.Contains(w, " 900 ") }) {
					t.Fatalf("carriers: %v\n%s", f.cfg, strings.Join(f.writes, "\n"))
				}
			})
		}
	}
}

// A task log that is gone proves nothing by itself.
func TestTaskLogGoneKeepsWhatIsNotOver(t *testing.T) {
	for name, change := range map[string]func(*carrierSite, *HolderOperation){
		"a task runs on the VM": func(f *carrierSite, _ *HolderOperation) {
			f.running = []map[string]any{{"upid": "UPID:pve1:1:1:1:qmconfig:900:u:", "id": "900", "type": "qmconfig"}}
		},
		"a young row": func(_ *carrierSite, op *HolderOperation) { op.CreatedAt = time.Now() },
		"another VM":  func(f *carrierSite, _ *HolderOperation) { f.cfg[900]["smbios1"] = "uuid=other" },
		"a delete":    func(_ *carrierSite, op *HolderOperation) { op.Proof.Kind = "delete" },
		"a locked VM": func(f *carrierSite, _ *HolderOperation) { f.cfg[900]["lock"] = "migrate" },
		"a disk landed": func(f *carrierSite, op *HolderOperation) {
			f.cfg[900]["unused0"], op.Proof.Params["tags"] = "nas:900/vm-900-disk-7.raw", "x"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, s, m := lockedCarrierSite(t)
			f.taskLogGone = true
			change(f, m.pending)
			if err := s.PollHolderOperation(t.Context(), "p1", "held"); err == nil || m.pending == nil || len(f.writes) != 0 {
				t.Fatalf("err=%v settled=%q writes=%v", err, m.settled, f.writes)
			}
		})
	}
}

func TestSameTags(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		same bool
	}{
		{"pc-holder;pc-carrier;proxcloud", "pc-carrier;pc-holder;proxcloud", true},
		{"b;a;b", "a;b", true}, {"pc-Runner-X", "pc-runner-x", true}, {"", "", true}, {";a", "a", true},
		{"pc-holder;proxcloud", "pc-carrier;pc-holder;proxcloud", false}, {"a", "b", false}, {"", "a", false},
	} {
		if SameTags(tt.a, tt.b) != tt.same || SameTags(tt.b, tt.a) != tt.same || SameTags(tt.a, pvetest.StoredTags(tt.b)) != tt.same {
			t.Errorf("SameTags(%q, %q) != %v", tt.a, tt.b, tt.same)
		}
	}
}

// A storage may have "vm-" in its name: what was asked for is a new disk all the same.
func TestNewDiskOnAStorageNamedLikeADisk(t *testing.T) {
	s, m, _ := refusalCluster(t, fakeRoutes{
		"GET /api2/json/nodes/pve1/qemu/101/config": say(`{"data":{"smbios1":"uuid=source","scsi0":"local-zfs:vm-101-disk-0,size=10G","scsi1":"vm-data:vm-101-disk-1,size=8G"}}`),
	})
	m.pending = &HolderOperation{ID: "held", Scope: "pve-holders/svc/tp-p1", State: "OBSERVING", UPID: volUPID, Proof: holderProof{Kind: "config", Pool: "tp-p1",
		Source: holderVMIdentity{Node: "pve1", VMID: 101, UUID: "uuid=source", Disks: map[string]string{"scsi0": "local-zfs:vm-101-disk-0,size=10G"}}, Params: map[string]string{"scsi1": "vm-data:8"}}}
	if err := s.PollHolderOperation(t.Context(), "p1", "held"); err != nil || m.settled != "SUCCEEDED" {
		t.Fatalf("err=%v pending=%+v settled=%q", err, m.pending, m.settled)
	}
}
