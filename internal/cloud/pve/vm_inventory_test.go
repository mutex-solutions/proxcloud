package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// Explicit successful proof fixture: legacy tests formerly provided only a VM
// page and thereby accidentally modeled a filtered/opaque inventory as a census.
// overrides replace or add routes.
func fakeVMInventoryService(t *testing.T, page []ClusterResource, configs map[int]VMConfig, overrides ...fakeRoutes) (*Service, []ClusterResource) {
	t.Helper()
	members := []PoolMember{}
	for i := range page {
		r := &page[i]
		r.ID = fmt.Sprintf("%s/%d", r.Type, r.VMID)
		if r.Pool != "pc-p1" {
			continue
		}
		if r.MaxCPU == 0 {
			r.MaxCPU = 1
		}
		if r.MaxMem == 0 {
			r.MaxMem = 1 << 30
		}
		if r.Status == "" {
			r.Status = "running"
		}
		members = append(members, PoolMember{ID: r.ID, Type: r.Type, VMID: r.VMID, Node: r.Node})
		cfg := configs[r.VMID]
		if cfg == nil {
			cfg = VMConfig{}
			configs[r.VMID] = cfg
		}
		cfg["name"], cfg["tags"], cfg["template"] = r.Name, r.Tags, r.Template
		cfg["smbios1"] = fmt.Sprintf("uuid=00000000-0000-4000-8000-%012d", r.VMID)
		if cfg["scsi0"] == nil {
			cfg["scsi0"] = "z:vm-" + fmt.Sprint(r.VMID) + "-disk-0,size=8G"
		}
	}
	routes := map[string]func(http.ResponseWriter, *http.Request){
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": page})
		},
		"GET /api2/json/nodes": say(`{"data":[{"node":"n1","status":"online"}]}`),
		"GET /api2/json/pools/pc-p1": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": PoolInfo{PoolID: "pc-p1", Members: members}})
		},
		"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{r.URL.Query().Get("path"): map[string]int{"VM.Audit": 1}}})
		},
	}
	routes["GET /api2/json/cluster/replication"] = say(`{"data":[]}`)
	for id, cfg := range configs {
		path := "GET /api2/json/nodes/n1/qemu/" + fmt.Sprint(id)
		routes[path+"/config"] = func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": cfg})
		}
		routes[path+"/pending"] = say(`{"data":[]}`)
		routes[path+"/snapshot"] = say(`{"data":[]}`)
		routes[path+"/status/current"] = say(`{"data":{"status":"running","qmpstatus":"running"}}`)
	}
	for _, o := range overrides {
		maps.Copy(routes, o)
	}
	_, c := fakePVE(t, routes)
	return &Service{C: c, ServiceID: "svc", PoolPrefix: "pc-"}, page
}

func TestVMInventoryRejectsMalformedPermissions(t *testing.T) {
	for _, flag := range []string{"null", "{}", "\"1\""} {
		t.Run(strings.ReplaceAll(flag, "\"", "q"), func(t *testing.T) {
			_, c := fakePVE(t, fakeRoutes{"GET /api2/json/access/permissions": say(`{"data":{"/vms/1":{"VM.Audit":` + flag + `}}}`)})
			if err := c.vmInventoryPermission(context.Background(), "/vms/1", "VM.Audit", false); err == nil {
				t.Fatal("unknown permission accepted")
			}
		})
	}
}
func TestSampleCarryOnlySameProvedUUID(t *testing.T) {
	cfg := VMConfig{"smbios1": "uuid=00000000-0000-4000-8000-000000000101"}
	old := &cloud.CloudResource{Data: map[string]any{vmUUIDKey: "00000000-0000-4000-8000-000000000101", "server": map[string]any{"status": "PAUSED", "addresses": map[string]any{"private": []any{"keep"}}, "snapshots": map[string]any{"diskGb": 8}}}}
	p := &ServerSyncProvider{cached: map[string]*cloud.CloudResource{"101": old}, inventory: &vmInventory{configs: map[int]VMConfig{101: cfg}}}
	r := ClusterResource{VMID: 101, Status: "running"}
	data := p.sampledData(r)["server"].(map[string]any)
	if data["status"] != "PAUSED" || data["snapshots"] == nil {
		t.Fatal("same UUID lost enrichments")
	}
	old.Data[vmUUIDKey] = "other"
	data = p.sampledData(r)["server"].(map[string]any)
	if data["status"] != "ACTIVE" || data["snapshots"] != nil || len(data["addresses"].(map[string]any)) != 0 {
		t.Fatal("old VM state crossed identity boundary")
	}
}

// One pass of the sampler (WithPassReads) proves its VMs several times and reads each config, pending list and
// permission path once; the public IP release proof in that pass still reads every config before and after.
func TestPassReadsOnceButIPReleaseReadsFresh(t *testing.T) {
	gets := map[string]int{}
	count := func(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, r *http.Request) { gets[r.URL.Path+"?"+r.URL.RawQuery]++; next(w, r) }
	}
	configs := map[int]VMConfig{}
	s, page := fakeVMInventoryService(t, []ClusterResource{{Type: "qemu", VMID: 102, Node: "n1", Pool: "pc-p1", Name: "b"}}, configs, fakeRoutes{
		"GET /api2/json/access/permissions": count(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{r.URL.Query().Get("path"): map[string]int{"Sys.Audit": 1, "VM.Audit": 1}}})
		}),
		"GET /api2/json/nodes/n1/qemu/102/config": count(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": configs[102]})
		}),
		"GET /api2/json/nodes/n1/qemu/102/pending": count(say(`{"data":[]}`)),
		"GET /api2/json/access/acl":                say(`{"data":[]}`),
		"GET /api2/json/cluster/status":            say(`{"data":[{"type":"cluster","quorate":1},{"type":"node","name":"n1","online":1}]}`),
		"GET /api2/json/cluster/nextid":            say(`{"data":"101"}`),
	})
	ctx := WithPassReads(context.Background())
	for range 3 { // the SERVER and IMAGE inventories and the observation of one pass
		inv, err := s.readVMInventory(ctx, "p1", cloud.TypeServer, page, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := inv.verify(ctx, cloud.TypeServer, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	for k, n := range gets {
		if n != 1 {
			t.Errorf("GET %s %d times in one pass, want once", k, n)
		}
	}
	if len(gets) != 4 {
		t.Fatalf("reads %v", gets)
	}
	vmGets := func() (n int) {
		for k, v := range gets {
			if strings.Contains(k, "/qemu/102/") {
				n += v
			}
		}
		return n
	}
	// The release of VM 101's address, gone: in the pass and outside it, the same reads of the guest that stays.
	old := &cloud.CloudResource{ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{vmUUIDKey: "00000000-0000-4000-8000-000000000101"}}
	release := func(ctx context.Context) int {
		clear(gets)
		if err := s.ProveVMAndAddressUnused(ctx, "p1", old, "198.51.100.3"); err != nil {
			t.Fatal(err)
		}
		return vmGets()
	}
	if inPass, outside := release(ctx), release(context.Background()); inPass != outside || inPass < 8 {
		t.Fatalf("IP release proof read VM 102 %d times in a pass, %d outside one", inPass, outside)
	}
}
