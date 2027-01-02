package pve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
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

// wholeClusterRoutes add what a retirement and an address release ask of the whole cluster.
var wholeClusterRoutes = fakeRoutes{
	"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{r.URL.Query().Get("path"): map[string]int{"Sys.Audit": 1, "VM.Audit": 1}}})
	},
	"GET /api2/json/cluster/status": say(`{"data":[{"type":"cluster","name":"c","quorate":1},{"type":"node","name":"n1","online":1}]}`),
	"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"data":%q}`, r.URL.Query().Get("vmid"))
	},
	"GET /api2/json/access/acl": say(`{"data":[]}`),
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

func TestVMInventoryNameLagRequiresAConfiguredName(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		wait       bool
	}{
		{"unnamed", `{"data":{"smbios1":"uuid=00000000-0000-4000-8000-000000000101"}}`, false},
		{"renamed", `{"data":{"name":"ready","smbios1":"uuid=00000000-0000-4000-8000-000000000101"}}`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := fakeVMInventoryService(t, []ClusterResource{{VMID: 101, Node: "n1", Pool: "pc-p1", Type: "qemu", Name: "old"}}, map[int]VMConfig{}, fakeRoutes{
				"GET /api2/json/nodes/n1/qemu/101/config": say(tt.body),
			})
			rows, err := s.VolumeSyncProvider("r", "p1", nil).List(t.Context())
			var untrusted *cloud.InventoryUntrustedError
			if len(rows) != 0 || !errors.As(err, &untrusted) || errors.Is(err, ErrListNameLags) != tt.wait {
				t.Fatalf("rows = %v, err = %v; want untrusted inventory with retry = %v", rows, err, tt.wait)
			}
		})
	}
}

// What one VM of a project goes through does not hold back the rows of another one's disks. The list that archives rows
// still fails as a whole.
func TestReadableVolumesDoNotWaitForOtherVMs(t *testing.T) {
	cfg := func(id int, more VMConfig) VMConfig {
		out := VMConfig{"name": fmt.Sprintf("srv%d", id), "tags": "proxcloud", "smbios1": fmt.Sprintf("uuid=00000000-0000-4000-8000-%012d", id), "scsi0": fmt.Sprintf("nas:vm-%d-disk-0,size=10G", id)}
		maps.Copy(out, more)
		return out
	}
	page, configs, status := []ClusterResource{}, map[int]VMConfig{101: cfg(101, VMConfig{"unused0": "gone:vm-101-disk-1"}), 102: cfg(102, nil), 103: cfg(103, VMConfig{"lock": "clone"})}, fakeRoutes{}
	for _, id := range []int{101, 102, 103} {
		page = append(page, ClusterResource{ID: fmt.Sprintf("qemu/%d", id), VMID: id, Node: "n1", Pool: "pc-p1", Type: "qemu", Status: "running", Tags: "proxcloud", Name: fmt.Sprintf("srv%d", id)})
		status[fmt.Sprintf("GET /api2/json/nodes/n1/qemu/%d/status/current", id)] = say(fmt.Sprintf(`{"data":{"status":"running","name":"srv%d","tags":"proxcloud"}}`, id))
	}
	page[1].Name = "before" // renamed: the list does not show it yet
	status["GET /api2/json/nodes/n1/qemu/102/config"] = say(`{"data":{"name":"srv102","tags":"proxcloud","smbios1":"uuid=00000000-0000-4000-8000-000000000102","scsi0":"nas:vm-102-disk-0,size=10G"}}`)
	s, _ := fakeVMInventoryService(t, page, configs, status)
	list := func(vmids ...string) (string, error) {
		rows, err := s.VolumeSyncProvider("r", "p1", nil).ListReadable(t.Context(), vmids...)
		var out []string
		for _, r := range rows {
			out = append(out, fmt.Sprint(r.ExternalID, " ", r.Data["volume"].(map[string]any)["name"]))
		}
		return strings.Join(out, ", "), err
	}
	// The detached disk, whose storage does not answer, is left out and said. The other disk of its VM is there.
	if rows, err := list("101"); rows != "nas:vm-101-disk-0 srv101-scsi0" || err == nil || !strings.Contains(err.Error(), "gone:vm-101-disk-1") {
		t.Errorf("VM 101: %q, %v", rows, err)
	}
	if rows, err := list("102"); rows != "nas:vm-102-disk-0 srv102-scsi0" || err != nil {
		t.Errorf("VM 102: %q, %v", rows, err)
	}
	var busy *ConflictError
	if rows, err := list("103"); rows != "" || !errors.As(err, &busy) {
		t.Errorf("a VM that is being made: %q, %v", rows, err)
	}
	if rows, err := list("104"); rows != "" || err == nil {
		t.Errorf("a VM that is not there: %q, %v", rows, err)
	}
	if rows, err := list(); rows != "nas:vm-101-disk-0 srv101-scsi0, nas:vm-102-disk-0 srv102-scsi0" || err == nil || !strings.Contains(err.Error(), "VM 103") {
		t.Errorf("the project: %q, %v", rows, err)
	}
	if rows, err := s.VolumeSyncProvider("r", "p1", nil).List(t.Context()); len(rows) != 0 || err == nil {
		t.Errorf("the list that archives: %v, %v", rows, err)
	}
	page[0].Tags, configs[101]["tags"] = "", ""
	status["GET /api2/json/nodes/n1/qemu/101/status/current"] = say(`{"data":{"status":"running","name":"srv101"}}`)
	s, _ = fakeVMInventoryService(t, page, configs, status)
	s.KnownServers = func(context.Context, string) (map[string]bool, error) { return nil, nil }
	if rows, err := list("101"); rows != "" || !errors.As(err, &busy) {
		t.Errorf("a VM that is not the portal's: %q, %v", rows, err)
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

// A backup or a snapshot locks a VM that goes on running, and only reads its config: the sampler proves it by the same
// identity as an unlocked one. Every other lock refuses, as do the full sync under any lock, a config that carries
// another lock than the page, and a row that never learned the VM's uuid.
func TestLockedVMProof(t *testing.T) {
	const uuid = "00000000-0000-4000-8000-000000000101"
	row := func(id, status string) map[string]*cloud.CloudResource {
		return map[string]*cloud.CloudResource{"101": {ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{vmUUIDKey: id, "server": map[string]any{"status": status}}}}
	}
	for _, tt := range []struct {
		lock, cfgLock, status string
		cached                map[string]*cloud.CloudResource
		full                  bool
		want                  string // the row's status; "" = refused
	}{
		{lock: "", status: "running", want: "ACTIVE"},
		{lock: "backup", status: "running", want: "ACTIVE"},
		{lock: "backup", status: "prelaunch", cached: row(uuid, "SHUTOFF"), want: "SHUTOFF"},
		{lock: "snapshot", status: "running", want: "ACTIVE"},
		{lock: "snapshot-delete", status: "stopped", want: "SHUTOFF"},
		{lock: "", status: "prelaunch"},
		{lock: "backup", status: "running", cached: row("", "ACTIVE")},
		{lock: "backup", cfgLock: "restore", status: "running"},
		{lock: "backup", status: "running", full: true},
		{lock: "migrate", status: "running"}, {lock: "clone", status: "stopped"}, {lock: "create", status: "stopped"},
		{lock: "rollback", status: "running"}, {lock: "disk", status: "running"}, {lock: "suspended", status: "stopped"},
	} {
		cached := tt.cached
		if cached == nil {
			cached = row(uuid, "ACTIVE")
		}
		cfg := VMConfig{}
		if l := cmp.Or(tt.cfgLock, tt.lock); l != "" {
			cfg["lock"] = l
		}
		s, page := fakeVMInventoryService(t, []ClusterResource{{Type: "qemu", VMID: 101, Node: "n1", Pool: "pc-p1", Name: "a", Status: tt.status, Lock: tt.lock, Tags: CreatedTag(7)}}, map[int]VMConfig{101: cfg})
		p := s.SampledServerProvider("r", "p1", page, cached)
		if tt.full {
			p = s.ServerSyncProvider("r", "p1", nil)
		}
		list, err := p.List(context.Background())
		if err == nil {
			err = p.VerifyInventory(context.Background(), []cloud.CloudResource{*cached["101"]}, list)
		}
		got := ""
		if err == nil {
			got = list[0].Data["server"].(map[string]any)["status"].(string)
		}
		if got != tt.want {
			t.Errorf("%+v: status %q, err %v", tt, got, err)
		}
	}
}

// One project's proof compares its own pool: a VM of another project that locks or dies between the sample and the
// proof is no reason to distrust this one, and one of its own is.
func TestProofComparesItsOwnPool(t *testing.T) {
	s, page := fakeVMInventoryService(t, []ClusterResource{
		{Type: "qemu", VMID: 101, Node: "n1", Pool: "pc-p1", Name: "a"},
		{Type: "qemu", VMID: 102, Node: "n1", Pool: "pc-p2", Name: "b", Status: "running"},
	}, map[int]VMConfig{})
	sample := slices.Clone(page)
	page[1].Lock, page[1].Status = "backup", "stopped"
	if _, err := s.readVMInventory(context.Background(), "p1", cloud.TypeServer, sample, true); err != nil {
		t.Fatal(err)
	}
	page[0].Name = "renamed"
	if _, err := s.readVMInventory(context.Background(), "p1", cloud.TypeServer, sample, true); err == nil {
		t.Fatal("the project's own VM changed since the sample")
	}
}

// What a proof takes from another pool is compared and read again: the VM that holds a retired row's number, and for the
// release of an address every VM of the cluster, on each of the pages read.
func TestProofComparesItsForeignEvidence(t *testing.T) {
	old := &cloud.CloudResource{ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{vmUUIDKey: "00000000-0000-4000-8000-000000000101"}}
	const otherVM = `{"data":{"name":"x","smbios1":"uuid=00000000-0000-4000-8000-0000000000ff"}}`
	own := ClusterResource{Type: "qemu", ID: "qemu/103", VMID: 103, Node: "n1", Pool: "pc-p1", Name: "own", Status: "running", MaxCPU: 1, MaxMem: 1 << 30}
	foreign := func(id int) ClusterResource {
		return ClusterResource{Type: "qemu", ID: fmt.Sprintf("qemu/%d", id), VMID: id, Node: "n1", Pool: "pc-p2", Name: "x", Status: "running"}
	}
	// site answers pages in turn (the last one from then on), and another VM's config for as many reads as configs.
	site := func(t *testing.T, id, configs int, pages ...[]ClusterResource) *Service {
		pageNo, configNo := 0, 0
		routes := maps.Clone(wholeClusterRoutes)
		routes["GET /api2/json/cluster/resources"] = func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": pages[min(pageNo, len(pages)-1)]})
			pageNo++
		}
		at := fmt.Sprintf("GET /api2/json/nodes/n1/qemu/%d", id)
		routes[at+"/config"] = func(w http.ResponseWriter, r *http.Request) {
			if configNo++; configNo > configs {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(otherVM))
		}
		routes[at+"/pending"] = say(`{"data":[]}`)
		s, _ := fakeVMInventoryService(t, []ClusterResource{own}, map[int]VMConfig{}, routes)
		return s
	}
	const always = 1000
	for name, tt := range map[string]struct {
		configs int
		pages   [][]ClusterResource
		proved  bool
	}{
		"holder stays":            {always, [][]ClusterResource{{own, foreign(101)}}, true},
		"holder leaves":           {2, [][]ClusterResource{{own, foreign(101)}, {own}}, false},
		"holder comes":            {always, [][]ClusterResource{{own}, {own, foreign(101)}}, false},
		"holder unreadable":       {2, [][]ClusterResource{{own, foreign(101)}}, false},
		"another foreign VM goes": {always, [][]ClusterResource{{own, foreign(101), foreign(102)}, {own, foreign(101)}}, true},
	} {
		s := site(t, 101, tt.configs, tt.pages...)
		ctx := WithPassReads(context.Background())
		inv, err := s.readVMInventory(ctx, "p1", cloud.TypeServer, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := inv.verify(ctx, cloud.TypeServer, []cloud.CloudResource{*old}, nil); (err == nil) != tt.proved {
			t.Errorf("%s: retirement: %v", name, err)
		}
	}
	for name, tt := range map[string]struct {
		pages  [][]ClusterResource
		unused bool
	}{
		"no other VM":                 {[][]ClusterResource{{own}}, true},
		"one on the second page only": {[][]ClusterResource{{own}, {own, foreign(102)}, {own}}, false},
	} {
		s := site(t, 102, always, tt.pages...)
		if err := s.ProveVMAndAddressUnused(context.Background(), "p1", old, "198.51.100.3"); (err == nil) != tt.unused {
			t.Errorf("%s: address release: %v", name, err)
		}
	}
}

// A project that came back with an older database has no pool any more. Its rows go on the free VM number, never on the
// missing pool alone, and only an answer that names this pool says that it is missing.
func TestProofWithoutThePool(t *testing.T) {
	const missing = `{"errors":{"poolid":"pool 'pc-p1' does not exist"}}`
	old := cloud.CloudResource{ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{vmUUIDKey: "00000000-0000-4000-8000-000000000101"}}
	listed := func(pool string) []ClusterResource {
		return []ClusterResource{{Type: "qemu", VMID: 101, Node: "n1", Pool: pool, Name: "a", Status: "running"}}
	}
	same := map[int]VMConfig{101: {"name": "a", "smbios1": "uuid=00000000-0000-4000-8000-000000000101"}}
	for name, tt := range map[string]struct {
		status       int
		answer       string
		page         []ClusterResource
		held         bool
		read, proved bool
	}{
		"gone with its VMs":              {status: 500, answer: missing, read: true, proved: true},
		"as a parameter error":           {status: 400, answer: missing, read: true, proved: true},
		"a hidden guest has the number":  {status: 500, answer: missing, held: true, read: true},
		"the VM is in another pool":      {status: 500, answer: missing, page: listed("pc-p2"), read: true},
		"a VM still names the pool":      {status: 500, answer: missing, page: listed("pc-p1")},
		"forbidden":                      {status: 403, answer: missing},
		"a bare 404":                     {status: 404, answer: `{"data":null}`},
		"another pool is missing":        {status: 500, answer: `{"errors":{"poolid":"pool 'pc-p11' does not exist"}}`},
		"something else does not exist":  {status: 500, answer: `{"errors":{"poolid":"user 'x@pve' does not exist"}}`},
		"the pool's list cannot be read": {status: 500, answer: `{"data":null}`},
	} {
		t.Run(name, func(t *testing.T) {
			routes := maps.Clone(wholeClusterRoutes)
			routes["GET /api2/json/pools/pc-p1"] = func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.answer))
			}
			if tt.held {
				routes["GET /api2/json/cluster/nextid"] = func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = fmt.Fprintf(w, `{"data":null,"errors":{"vmid":"VM %s already exists"}}`, r.URL.Query().Get("vmid"))
				}
			}
			s, _ := fakeVMInventoryService(t, append([]ClusterResource{}, tt.page...), maps.Clone(same), routes)
			inv, err := s.readVMInventory(t.Context(), "p1", cloud.TypeServer, nil, false)
			if (err == nil) != tt.read {
				t.Fatalf("read: %v", err)
			}
			if err != nil {
				return
			}
			if err := inv.verify(t.Context(), cloud.TypeServer, []cloud.CloudResource{old}, nil); (err == nil) != tt.proved {
				t.Fatalf("retirement: %v", err)
			}
		})
	}
}

// Under a backup's lock the sampler proves which disks went with their VM: the full sync, which retires them otherwise,
// reads no project with a locked VM. A disk of a VM that is there, one whose VM is not known and one that is being moved
// or belongs to a tenant cluster stay, and nothing goes when the VM's number is held by a guest the token cannot see.
func TestGoneDisksUnderALock(t *testing.T) {
	const old = "00000000-0000-4000-8000-0000000000ff"
	disk := func(name string, vmid int, uuid string, extra map[string]any) cloud.CloudResource {
		vol := map[string]any{"vmid": vmid, vmUUIDKey: uuid}
		maps.Copy(vol, extra)
		return cloud.CloudResource{ProjectID: "p1", Type: cloud.TypeVolume, ExternalID: name, Data: map[string]any{"volume": vol}}
	}
	volumes := []cloud.CloudResource{
		disk("own", 101, "00000000-0000-4000-8000-000000000101", nil),
		disk("unknown", 101, "", nil),
		disk("replaced", 101, old, nil),
		disk("vm-gone", 102, old, nil),
		disk("moving", 102, old, map[string]any{"volumeMovingSince": "2026-10-10T10:00:00Z"}),
		disk("csi", 102, old, map[string]any{DataK8sCluster: "k"}),
	}
	for _, held := range []bool{false, true} {
		routes := maps.Clone(wholeClusterRoutes)
		if held {
			routes["GET /api2/json/cluster/nextid"] = func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprintf(w, `{"data":null,"errors":{"vmid":"VM %s already exists"}}`, r.URL.Query().Get("vmid"))
			}
		}
		s, page := fakeVMInventoryService(t, []ClusterResource{{Type: "qemu", VMID: 101, Node: "n1", Pool: "pc-p1", Name: "a", Status: "running", Lock: "backup", Tags: TagManaged}},
			map[int]VMConfig{101: {"lock": "backup"}}, routes)
		p := s.SampledServerProvider("r", "p1", page, map[string]*cloud.CloudResource{})
		if _, err := p.List(context.Background()); err != nil {
			t.Fatal(err)
		}
		gone, err := p.GoneDisks(context.Background(), volumes)
		if held {
			if err == nil {
				t.Fatalf("a hidden guest holds the number: %+v", gone)
			}
			continue
		}
		if err != nil || len(gone) != 2 || gone[0].ExternalID != "replaced" || gone[1].ExternalID != "vm-gone" {
			t.Fatalf("%v %+v", err, gone)
		}
	}
}

// A pending deletion of a non-disk device (such as hostpci0 taken off a running server by hand) keeps the project's
// inventory readable with the live current configuration, while a pending disk deletion, a pending mutation, a
// malformed delete flag, or an unexplained diff between current and merged still refuses and names the server and way out.
func TestPendingNonDiskDeletionKeepsInventoryReadable(t *testing.T) {
	run := func(t *testing.T, cur, merged VMConfig, pendingJSON string) (*vmInventory, error) {
		t.Helper()
		configs := map[int]VMConfig{110: cur}
		s, page := fakeVMInventoryService(t, []ClusterResource{
			{Type: "qemu", VMID: 110, Node: "n1", Pool: "pc-p1", Name: "train-1", Status: "running"},
		}, configs, fakeRoutes{
			"GET /api2/json/nodes/n1/qemu/110/config": func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("current") == "1" {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": cur})
					return
				}
				m := maps.Clone(cur)
				for k, v := range merged {
					if v == nil {
						delete(m, k)
					} else {
						m[k] = v
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": m})
			},
			"GET /api2/json/nodes/n1/qemu/110/pending": say(pendingJSON),
		})
		inv, err := s.readVMInventory(context.Background(), "p1", cloud.TypeServer, page, true)
		if err != nil {
			return nil, err
		}
		return inv, inv.verify(context.Background(), cloud.TypeServer, nil, nil)
	}

	t.Run("hostpci pending delete", func(t *testing.T) {
		inv, err := run(t,
			VMConfig{"hostpci0": "mapping=gpu1,pcie=1"},
			VMConfig{"hostpci0": nil},
			`{"data":[{"key":"hostpci0","value":"mapping=gpu1,pcie=1","delete":1}]}`,
		)
		if err != nil {
			t.Fatalf("pending deletion of hostpci0 blocked inventory: %v", err)
		}
		if inv.configs[110].Str("hostpci0") != "mapping=gpu1,pcie=1" {
			t.Fatalf("current config lost hostpci0: %v", inv.configs[110])
		}
	})

	t.Run("hostpci pending force-delete", func(t *testing.T) {
		if _, err := run(t,
			VMConfig{"hostpci0": "mapping=gpu1,pcie=1"},
			VMConfig{"hostpci0": nil},
			`{"data":[{"key":"hostpci0","value":"mapping=gpu1,pcie=1","delete":2}]}`,
		); err != nil {
			t.Fatalf("pending force-deletion of hostpci0 blocked inventory: %v", err)
		}
	})

	t.Run("disk pending delete still fails and names server and way out", func(t *testing.T) {
		_, err := run(t,
			VMConfig{"scsi1": "z:vm-110-disk-1,size=10G"},
			VMConfig{"scsi1": nil},
			`{"data":[{"key":"scsi1","value":"z:vm-110-disk-1,size=10G","delete":1}]}`,
		)
		if err == nil {
			t.Fatal("pending deletion of disk scsi1 was accepted")
		}
		msg := err.Error()
		if !strings.Contains(msg, "train-1") || !strings.Contains(msg, "110") || !strings.Contains(msg, "stop the server") {
			t.Fatalf("error should name server and way out, got: %v", err)
		}
	})

	t.Run("pending mutation still fails and names server and way out", func(t *testing.T) {
		_, err := run(t,
			VMConfig{"vga": "serial0"},
			VMConfig{"vga": "std"},
			`{"data":[{"key":"vga","value":"serial0","pending":"std"}]}`,
		)
		if err == nil {
			t.Fatal("pending mutation was accepted")
		}
		msg := err.Error()
		if !strings.Contains(msg, "train-1") || !strings.Contains(msg, "110") || !strings.Contains(msg, "stop the server") {
			t.Fatalf("error should name server and way out, got: %v", err)
		}
	})

	t.Run("malformed delete flag rejected", func(t *testing.T) {
		for _, flag := range []string{"true", `"1"`, "null", "3"} {
			_, err := run(t,
				VMConfig{"hostpci0": "mapping=gpu1,pcie=1"},
				VMConfig{"hostpci0": nil},
				`{"data":[{"key":"hostpci0","value":"mapping=gpu1,pcie=1","delete":`+flag+`}]}`,
			)
			if err == nil {
				t.Fatalf("malformed delete flag %s was accepted", flag)
			}
		}
	})

	t.Run("unexplained extra diff rejected", func(t *testing.T) {
		_, err := run(t,
			VMConfig{"hostpci0": "mapping=gpu1,pcie=1", "scsi1": "z:vm-110-disk-1,size=10G"},
			VMConfig{"hostpci0": nil, "scsi1": nil},
			`{"data":[{"key":"hostpci0","value":"mapping=gpu1,pcie=1","delete":1}]}`,
		)
		if err == nil {
			t.Fatal("unexplained disk omission alongside hostpci0 pending delete was accepted")
		}
	})
}
