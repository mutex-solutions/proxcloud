package pve

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestRegisteredWorkerCensus(t *testing.T) {
	for _, tc := range []struct {
		name, vm, tags, lock string
		ok, command          bool
	}{
		{name: "unrelated", vm: "web", ok: true},
		{name: "worker", vm: "pc-c-12345678-group-node", command: true},
		{name: "renamed worker", vm: "renamed", tags: WorkerTagPrefix + "pc-c-12345678", command: true},
		{name: "locked worker", vm: "pc-c-12345678-group-node", lock: "migrate", command: true},
		{name: "unknown name"},                           // may be any server of the customer
		{name: "another VM", vm: "web", lock: "migrate"}, // the same
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := fakeVMInventoryService(t, []ClusterResource{{VMID: 101, Type: "qemu", Node: "n1", Name: tc.vm, Tags: tc.tags, Lock: tc.lock, Pool: "pc-p1"}}, map[int]VMConfig{}, wholeClusterRoutes)
			err := s.VerifyClusterWorkersGone(t.Context(), "p1", "pc-c-12345678", "pc-p1")
			if (err == nil) != tc.ok {
				t.Fatalf("census: %v", err)
			}
			msg := fmt.Sprint(err)
			if strings.Contains(msg, "on node n1: qm stop 101 && qm destroy 101 --purge") != tc.command || strings.Contains(msg, "qm destroy") != tc.command ||
				strings.Contains(msg, "qm unlock 101") != (tc.command && tc.lock != "") {
				t.Errorf("the operator reads %q", msg)
			}
		})
	}
}

// Only the untouched clone of a node image goes, and only with its own disks: everything else of that name may be a worker or a
// customer's server.
func TestRemoveLostClones(t *testing.T) {
	const upid = "UPID:pve1:0:0:0:qmdestroy:201:u:"
	const config = `{"data":{"name":"pc-c-12345678-workers-pve1-x7k2p","tags":"proxcloud;pc-k8s;pc-k8s-1-33;pc-k8s-os-ubuntu","boot":"order=scsi0","scsi0":"local-zfs:vm-201-disk-0,size=20G","ide0":"local-zfs:vm-201-cloudinit,media=cdrom"}}`
	with := func(old, new string) string {
		if !strings.Contains(config, old) {
			t.Fatal(old)
		}
		return strings.Replace(config, old, new, 1)
	}
	for _, tc := range []struct {
		name, row, config, tasks string
		gone                     bool
	}{
		{name: "a clone nobody heard of", gone: true},
		{name: "running", row: `"status":"running"`},
		{name: "another project's pool", row: `"status":"stopped","pool":"pc-p2"`},
		{name: "another cluster's name", row: `"status":"stopped","name":"pc-c-123456789-workers-pve1-x7k2p"`},
		{name: "a template", row: `"status":"stopped","template":1`},
		{name: "renamed since the list", config: with("pc-c-12345678-workers", "web")},
		{name: "a worker CAPMOX configured", config: with("pc-k8s;", "pc-k8s;pc-k8s-pc-c-12345678;")},
		{name: "a server the portal created", config: with("proxcloud;", "proxcloud;pc-c-1700000000;")},
		{name: "a VM that is no clone of a node image", config: with("pc-k8s;pc-k8s-1-33;pc-k8s-os-ubuntu", "pc-k8s")},
		{name: "locked", config: with(`"boot"`, `"lock":"clone","boot"`)},
		{name: "a volume was attached", config: with(`"ide0"`, `"scsi1":"local-zfs:vm-300-disk-1,size=8G","ide0"`)},
		{name: "a detached volume", config: with(`"ide0"`, `"unused0":"local-zfs:vm-201-disk-1","ide0"`)},
		{name: "a task runs", tasks: `{"data":[{"id":"201","type":"qmstart"}]}`},
		{name: "the tasks cannot be read", tasks: `{"data":null}`},
		{name: "no config", config: `{"data":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			or := func(s, other string) string {
				if s != "" {
					return s
				}
				return other
			}
			row := `{"type":"qemu","vmid":201,"node":"pve1"`
			for _, f := range []string{`"status":"stopped"`, `"pool":"pc-p1"`, `"name":"pc-c-12345678-workers-pve1-x7k2p"`} {
				if key, _, _ := strings.Cut(f, ":"); !strings.Contains(tc.row, key) {
					row += "," + f
				}
			}
			if tc.row != "" {
				row += "," + tc.row
			}
			deletes := 0
			_, c := fakePVE(t, fakeRoutes{
				"GET /api2/json/cluster/resources":          say(`{"data":[` + row + `}]}`),
				"GET /api2/json/nodes/pve1/qemu/201/config": say(or(tc.config, config)),
				"GET /api2/json/nodes/pve1/tasks":           say(or(tc.tasks, `{"data":[]}`)),
				"DELETE /api2/json/nodes/pve1/qemu/201": func(w http.ResponseWriter, r *http.Request) {
					deletes++
					if r.URL.Query().Has("destroy-unreferenced-disks") {
						t.Error("the delete takes every volume of the number along")
					}
					fmt.Fprintf(w, `{"data":%q}`, upid)
				},
				"GET /api2/json/nodes/pve1/tasks/" + upid + "/status": say(`{"data":{"status":"stopped","exitstatus":"OK"}}`),
			})
			(&Service{C: c, PoolPrefix: "pc-"}).RemoveLostClones(t.Context(), "p1", "pc-c-12345678")
			if (deletes == 1) != tc.gone || deletes > 1 {
				t.Errorf("%d deletes, want it gone: %v", deletes, tc.gone)
			}
		})
	}
}
