package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// A lock counts as left only when the VM's node lists no task that may hold it, everybody's tasks can be seen, and the VM
// still has the lock after that.
func TestLeftLocks(t *testing.T) {
	task := func(typ, id string, end int) string {
		return fmt.Sprintf(`{"upid":"u","node":"n1","type":%q,"id":%q,"endtime":%d}`, typ, id, end)
	}
	for _, tt := range []struct {
		name, lock, tasks, config string
		blind, down               bool
		left, unsure, busy        bool // busy: unsure because of a task, which is no error
	}{
		{name: "nobody at work", lock: "backup", left: true},
		{name: "its task ended", lock: "snapshot", tasks: task("qmsnapshot", "101", 5), left: true},
		{name: "another VM's task", lock: "backup", tasks: task("vzdump", "102", 0), left: true},
		{name: "an open console", lock: "snapshot-delete", tasks: task("vncproxy", "101", 0) + "," + task("qmtermproxy", "101", 0), left: true},
		{name: "its task runs", lock: "backup", tasks: task("vzdump", "101", 0), busy: true},
		{name: "its task runs beside a console", lock: "backup", tasks: task("vncproxy", "101", 0) + "," + task("vzdump", "101", 0), busy: true},
		{name: "a backup job of several VMs", lock: "backup", tasks: task("vzdump", "", 0), busy: true},
		{name: "a clone is logged under its source", lock: "clone", tasks: task("qmclone", "9000", 0), busy: true},
		{name: "a clone that was cut off", lock: "clone", left: true},
		{name: "suspended to disk", lock: "suspended"},
		{name: "unlocked meanwhile", lock: "backup", config: `{"name":"a"}`},
		{name: "no lock"},
		{name: "tasks of others are hidden", lock: "backup", blind: true, unsure: true},
		{name: "tasks unreadable", lock: "backup", tasks: "null,", unsure: true},
		{name: "config unreadable", lock: "backup", config: "no", unsure: true},
		{name: "node down", lock: "backup", down: true, unsure: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			priv := "Sys.Audit"
			if tt.blind {
				priv = "VM.Audit"
			}
			config := tt.config
			if config == "" {
				config = fmt.Sprintf(`{"name":"a","lock":%q}`, tt.lock)
			}
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/access/permissions":       say(`{"data":{"/nodes/n1":{"` + priv + `":1}}}`),
				"GET /api2/json/nodes/n1/tasks":           say(`{"data":[` + tt.tasks + `]}`),
				"GET /api2/json/nodes/n1/qemu/101/config": say(`{"data":` + config + `}`),
			})
			left, unsure, err := c.LeftLocks(t.Context(), []ClusterResource{{Type: "qemu", VMID: 101, Node: "n1", Lock: tt.lock, NodeDown: tt.down}})
			want := ""
			if tt.unsure || tt.busy {
				want = tt.lock
			}
			if (len(left) == 1) != tt.left || unsure[101] != want || (err != nil) != (tt.unsure && !tt.down) {
				t.Fatalf("left %v, unsure %v, err %v", left, unsure, err)
			}
		})
	}
}

// The release of an address reads every guest of the cluster. Another project's VM with a backup's or a snapshot's lock is
// read like any other, since the lock may never go; a lock under which the config may be half written refuses.
func TestAddressReleasePastAnotherProjectsLock(t *testing.T) {
	old := &cloud.CloudResource{ProjectID: "p1", Type: cloud.TypeServer, ExternalID: "101", Data: map[string]any{vmUUIDKey: "00000000-0000-4000-8000-000000000101"}}
	for lock, readable := range map[string]bool{"": true, "backup": true, "snapshot": true, "snapshot-delete": true, "rollback": false, "clone": false} {
		for _, ip := range []string{"198.51.100.9", "198.51.100.3"} { // what the other VM has; the second is the one to release
			cfg := VMConfig{"name": "x", "smbios1": "uuid=00000000-0000-4000-8000-0000000000ff", "ipconfig0": "ip=" + ip + "/24"}
			if lock != "" {
				cfg["lock"] = lock
			}
			page := []ClusterResource{
				{Type: "qemu", VMID: 103, Node: "n1", Pool: "pc-p1", Name: "own"},
				{Type: "qemu", VMID: 102, Node: "n1", Pool: "pc-p2", Name: "x", Status: "running", Lock: lock},
			}
			routes := maps.Clone(wholeClusterRoutes)
			routes["GET /api2/json/nodes/n1/qemu/102/config"] = func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"data": cfg})
			}
			routes["GET /api2/json/nodes/n1/qemu/102/pending"] = say(`{"data":[]}`)
			s, _ := fakeVMInventoryService(t, page, map[int]VMConfig{}, routes)
			err := s.ProveVMAndAddressUnused(t.Context(), "p1", old, "198.51.100.3")
			if free := readable && ip != "198.51.100.3"; (err == nil) != free {
				t.Errorf("lock %q, address %s: %v", lock, ip, err)
			}
		}
	}
}

// A snapshot that was cut off is listed as incomplete, is neither billed nor counted, and keeps its name. Nobody can go
// back to it, and its delete is forced only when nothing holds the VM any more.
func TestIncompleteSnapshot(t *testing.T) {
	const upid = "UPID:pve1:0:0:0:x:101:u:"
	const snaps = `{"name":"current","parent":"s1"},{"name":"s1","snaptime":1},{"name":"s2","snaptime":2,"snapstate":"prepare"}`
	setup := func(lock, tasks string) (*Service, *[]string) {
		var writes []url.Values
		var stopped []string
		routes := rebuildRoutes(snaps, &writes, &stopped)
		routes["GET /api2/json/nodes/pve1/qemu/101/config"] = say(`{"data":{"scsi0":"local-zfs:vm-101-disk-0,size=8G","smbios1":"uuid=11111111-1111-4111-8111-111111111111"` + lock + `}}`)
		routes["GET /api2/json/nodes/pve1/tasks"] = say(`{"data":[` + tasks + `]}`)
		deletes := &[]string{}
		for _, name := range []string{"s1", "s2"} {
			routes["DELETE /api2/json/nodes/pve1/qemu/101/snapshot/"+name] = func(w http.ResponseWriter, r *http.Request) {
				*deletes = append(*deletes, name+" force="+r.URL.Query().Get("force"))
				fmt.Fprintf(w, `{"data":%q}`, upid)
			}
		}
		_, c := fakePVE(t, routes)
		return &Service{C: c, PoolPrefix: "tp-"}, deletes
	}
	s, _ := setup("", "")
	list, err := s.ListServerSnapshots(t.Context(), "p1", "101")
	if err != nil || len(list) != 2 || list[0].Name != "s2" || list[0].State != SnapshotIncomplete || list[1].State != "" || !list[1].Latest {
		t.Fatalf("list: %v %+v", err, list)
	}
	if n, err := s.CountSnapshots(t.Context(), "p1", "101"); err != nil || n != 1 {
		t.Fatalf("counted %d: %v", n, err)
	}
	data := map[string]any{"server": map[string]any{}}
	s.StampSnapshots(t.Context(), ClusterResource{VMID: 101, Node: "pve1"}, data)
	stamped, _ := data["server"].(map[string]any)["snapshots"].(map[string]any)
	if items, _ := stamped["items"].([]any); len(items) != 1 || items[0].(map[string]any)["name"] != "s1" {
		t.Fatalf("billed: %+v", stamped)
	}
	caps := map[string]StorageCapability{"local-zfs": {Snapshots: true, Nodes: map[string]StorageNodeState{"pve1": {Active: true, Avail: 1 << 40, Total: 1 << 40}}}}
	wantConflict(t, s.CreateServerSnapshot(t.Context(), "p1", "101", "s2", "", caps, 0, func(int) error { return nil }), "already has a snapshot named s2")
	wantConflict(t, s.RollbackServerSnapshot(t.Context(), "p1", "101", "s2", func(string) bool { return false },
		func(_ context.Context, _, _ VMConfig) error { return nil }), "is not complete")

	// want "" = refused as busy, and nothing is sent: a delete without force would fail halfway.
	const console = `{"type":"vncproxy","id":"101","endtime":0},{"type":"qmtermproxy","id":"101","endtime":0}`
	for _, tt := range []struct{ name, lock, tasks, want string }{
		{"s2", "", "", "s2 force=1"},
		{"s2", "", console, "s2 force=1"},
		{"s2", `,"lock":"snapshot"`, "", ""},
		{"s2", `,"lock":"snapshot"`, console, ""},
		{"s2", "", `{"type":"qmsnapshot","id":"101","endtime":0}`, ""},
		{"s2", "", console + `,{"type":"qmsnapshot","id":"101","endtime":0}`, ""},
		{"s1", "", "", "s1 force="},
		{"s1", "", console, "s1 force="},
	} {
		s, deletes := setup(tt.lock, tt.tasks)
		err := s.DeleteServerSnapshot(t.Context(), "p1", "101", tt.name)
		if tt.want == "" {
			wantConflict(t, err, "busy with another operation")
			if len(*deletes) != 0 {
				t.Errorf("delete of %s (%s %s) was sent: %v", tt.name, tt.lock, tt.tasks, *deletes)
			}
			continue
		}
		if err != nil || !slices.Equal(*deletes, []string{tt.want}) {
			t.Errorf("delete of %s (%s %s): %v %v, want %s", tt.name, tt.lock, tt.tasks, err, *deletes, tt.want)
		}
	}
}
