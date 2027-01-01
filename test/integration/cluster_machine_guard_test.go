//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

var serverDoc = pgdoc.M{"_id": "srv", "serviceId": "pve", "projectId": "p1", "region": "r1", "type": cloud.TypeServer,
	"externalId": "301", "data": pgdoc.M{"server": pgdoc.M{"name": "w", "status": "ACTIVE"}}}

// machineRig is newWFWRig with a server 301 of project p1 whose VM has the tag of cluster. The node does not answer for
// the VM's status and its config has no tags, so its tags are those of the cluster-wide list.
func machineRig(t *testing.T, cluster string) *wfwRig {
	t.Helper()
	g := newWFWRig(t)
	mustInsert(t, g.db, "cloudResource", serverDoc)
	g.vms = `{"id":"qemu/301","type":"qemu","vmid":301,"node":"pve1","name":"w","pool":"pc-p1","status":"running","tags":"pc-k8s;pc-k8s-1-35-10;pc-k8s-` +
		cluster + `;proxcloud"}`
	return g
}

func (g *wfwRig) serverRow() *cloud.CloudResource {
	g.t.Helper()
	row, err := cloud.NewRepo(g.db).FindByID(context.Background(), "srv")
	if err != nil {
		g.t.Fatal(err)
	}
	return row
}

// A machine of one of the project's clusters is not deleted behind Cluster API's back, nor given another disk: 409, with
// the cluster and what to do instead, and Proxmox gets no write. Its power stays the project's.
func TestClusterMachineIsNotDeleted(t *testing.T) {
	g := machineRig(t, "pc-c-a")
	action := func(name string) string {
		return fmt.Sprintf(`{"action":%q,"data":{"imageId":"9000","name":"s1","id":"b1"}}`, name)
	}
	for _, c := range []struct{ method, query, body string }{
		{http.MethodDelete, "", ""},
		{http.MethodDelete, "?type=SERVER&deleteVolumes=true", ""}, // the MCP tool delete_server
		{http.MethodPost, "/action", action("REBUILD")},
		{http.MethodPost, "/action", action("ROLLBACK_SNAPSHOT")},
		{http.MethodPost, "/action", action("RESTORE_BACKUP")},
		{http.MethodPost, "/action", `{"action":"INVOKEACTION","data":{"action":"rebuild","imageId":"9000"}}`},
	} {
		code, body := g.do(c.method, "/project/p1/cloud/srv"+c.query, c.body)
		var got struct {
			Errors struct {
				Message string
				Details map[string]string
			}
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			t.Fatal(err)
		}
		d := got.Errors.Details
		if code != http.StatusConflict || d["reason"] != "cluster_machine" || d["clusterId"] != "row-pc-c-a" || d["clusterName"] != "demo" ||
			!strings.Contains(got.Errors.Message, "cluster demo") || !strings.Contains(got.Errors.Message, "replace the machine or lower the count") ||
			!strings.Contains(got.Errors.Message, "If the group was removed, the machine goes with the next change of the cluster's node groups or its next upgrade") {
			t.Errorf("%s %s %s: %d %s", c.method, c.query, c.body, code, body)
		}
		if w := g.wrote(); len(w) != 0 || g.serverRow() == nil {
			t.Fatalf("%s %s %s was refused and wrote %v, row %v", c.method, c.query, c.body, w, g.serverRow())
		}
	}
	for verb, want := range map[string]string{"STOP": "shutdown", "REBOOT": "reboot", "HARDREBOOT": "reset"} {
		code, body := g.do(http.MethodPost, "/project/p1/cloud/srv/action", action(verb))
		if w := g.wrote(); code != http.StatusOK || !slices.Contains(w, "POST /nodes/pve1/qemu/301/status/"+want) {
			t.Errorf("%s of a cluster's machine: %d %s, wrote %v", verb, code, body, w)
		}
	}
}

// A worker whose cluster the project no longer has, or never had, is a leftover: nothing but this delete ends its bill.
func TestLeftoverClusterMachineIsDeleted(t *testing.T) {
	for _, cluster := range []string{"pc-c-gone", "pc-c-z"} { // pc-c-z is a cluster of another project
		t.Run(cluster, func(t *testing.T) {
			g := machineRig(t, cluster)
			code, body := g.do(http.MethodDelete, "/project/p1/cloud/srv", "")
			if w := g.wrote(); code != http.StatusAccepted || !slices.Contains(w, "DELETE /nodes/pve1/qemu/301") || g.serverRow() != nil {
				t.Errorf("delete: %d %s, wrote %v, row %v", code, body, w, g.serverRow())
			}
		})
	}
}

// Who a VM belongs to is never guessed: the VM's tags decide, not what its row says, and with no answer from Proxmox or
// about the clusters nothing is deleted. A VM that is gone leaves only its row, which goes.
func TestClusterMachineIsReadAtTheDelete(t *testing.T) {
	g := machineRig(t, "pc-c-a")
	noList := true
	g.answer = func(read string) (string, bool) {
		no := noList && read == vmList
		noList = noList && !no // the next look would find the VM: the first one decides
		return "", no
	}
	code, body := g.do(http.MethodDelete, "/project/p1/cloud/srv", "")
	if w := g.wrote(); code != http.StatusBadGateway || strings.Contains(body, "cluster_machine") || len(w) != 0 || g.serverRow() == nil {
		t.Fatalf("delete while Proxmox does not answer: %d %s, wrote %v, row %v", code, body, w, g.serverRow())
	}
	mustInsert(t, g.db, "cloudResource", pgdoc.M{"_id": "unreadable", "projectId": "p1", "type": cloud.TypeKubernetesCluster, "createdAt": true})
	code, body = g.do(http.MethodDelete, "/project/p1/cloud/srv", "")
	if w := g.wrote(); code != http.StatusServiceUnavailable || len(w) != 0 || g.serverRow() == nil {
		t.Fatalf("delete while the clusters cannot be read: %d %s, wrote %v, row %v", code, body, w, g.serverRow())
	}
	if _, err := g.db.C("cloudResource").DeleteMany(context.Background(), pgdoc.M{"_id": "unreadable"}); err != nil {
		t.Fatal(err)
	}

	// The number went to a server: the row still names the cluster.
	mustInsert(t, g.db, "cloudResource", pgdoc.M{"_id": "srv2", "serviceId": "pve", "projectId": "p1", "region": "r1", "type": cloud.TypeServer,
		"externalId": "302", "data": pgdoc.M{"server": pgdoc.M{"name": "web", "k8sCluster": "pc-c-a"}}})
	g.vms += `,{"type":"qemu","vmid":302,"node":"pve1","name":"web","pool":"pc-p1","status":"stopped","tags":"proxcloud"}`
	code, body = g.do(http.MethodDelete, "/project/p1/cloud/srv2", "")
	if w := g.wrote(); code != http.StatusAccepted || !slices.Contains(w, "DELETE /nodes/pve1/qemu/302") {
		t.Fatalf("delete of a server on a machine's old number: %d %s, wrote %v", code, body, w)
	}

	g.vms = ""
	code, body = g.do(http.MethodDelete, "/project/p1/cloud/srv", "")
	if w := g.wrote(); code != http.StatusAccepted || slices.ContainsFunc(w, func(c string) bool { return strings.Contains(c, "/qemu/") }) || g.serverRow() != nil {
		t.Fatalf("delete of the row of a machine that is gone: %d %s, wrote %v, row %v", code, body, w, g.serverRow())
	}
}

// vmList is the read of the VMs of the whole Proxmox cluster.
const vmList = "/cluster/resources?type=vm"

// An answer with nothing in it says neither that a VM is gone nor that it is no cluster's machine.
func TestClusterMachineIsNotDeletedOnAnEmptyAnswer(t *testing.T) {
	const (
		null = `{"data":null}`
		// What the list has of a VM on a node that does not report: no name, no tags.
		unknown = `{"data":[{"type":"qemu","vmid":301,"node":"pve1","pool":"pc-p1","status":"unknown"}]}`
	)
	for name, c := range map[string]struct {
		answers map[string]string
		want    int
	}{
		"no list":                           {map[string]string{vmList: null}, http.StatusBadGateway},
		"no status: the list has its tags":  {map[string]string{"/nodes/pve1/qemu/301/status/current": null}, http.StatusConflict},
		"no config":                         {map[string]string{"/nodes/pve1/qemu/301/config": null}, http.StatusBadGateway},
		"no tags, no status, no config":     {map[string]string{vmList: unknown, "/nodes/pve1/qemu/301/config": ""}, http.StatusBadGateway},
		"no tags, no status: in the config": {map[string]string{vmList: unknown, "/nodes/pve1/qemu/301/config": `{"data":{"tags":"pc-k8s-pc-c-a;proxcloud"}}`}, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			g := machineRig(t, "pc-c-a")
			g.answer = func(read string) (string, bool) { body, ok := c.answers[read]; return body, ok }
			code, body := g.do(http.MethodDelete, "/project/p1/cloud/srv", "")
			if w := g.wrote(); code != c.want || strings.Contains(body, "cluster_machine") != (c.want == http.StatusConflict) || len(w) != 0 || g.serverRow() == nil {
				t.Errorf("delete: %d %s, wrote %v, row %v", code, body, w, g.serverRow())
			}
		})
	}
}

// The number of a server can go to a cluster's machine while the delete waits for its locks, and each step of the delete
// looks the VM up by that number. Whichever look finds the machine, nothing is done to it. So it is for the actions.
func TestAServersNumberThatWentToAClusterMachine(t *testing.T) {
	g := machineRig(t, "pc-c-a")
	machine := g.vms
	// from has the look before it find a server, or no VM, and every look from it on the machine.
	from := func(look int, before string) (looks *int) {
		looks = new(int)
		g.answer = func(read string) (string, bool) {
			if read == "/nodes/pve1/qemu/301/status/current" {
				tags := "proxcloud"
				if *looks >= look {
					tags = "pc-k8s-pc-c-a;proxcloud"
				}
				return `{"data":{"status":"stopped","tags":"` + tags + `"}}`, true
			}
			if strings.HasPrefix(read, "/cluster/nextid") && *looks < look {
				return `{"data":"301"}`, true // only asked when there is no VM yet
			}
			if read != vmList {
				return "", false
			}
			if *looks++; *looks < look {
				return `{"data":[` + before + `]}`, true
			}
			if *looks == look {
				g.writes = nil
			}
			return `{"data":[` + machine + `]}`, true
		}
		return looks
	}
	wroteTo301 := func() bool {
		return slices.ContainsFunc(g.wrote(), func(c string) bool { return strings.Contains(c, "/qemu/301") })
	}
	server := strings.Replace(machine, "pc-k8s-pc-c-a;", "", 1)

	if _, err := g.db.C("externalService").DeleteMany(context.Background(), pgdoc.M{"_id": "pve"}); err != nil {
		t.Fatal(err)
	}
	mustInsert(t, g.db, "externalService", pgdoc.M{"_id": "pve", "name": "pve", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "regions": pgdoc.M{"r1": pgdoc.M{}}, "backupStorage": "nas"}})
	for _, action := range []string{"REBUILD", "ROLLBACK_SNAPSHOT", "RESTORE_BACKUP"} {
		from(2, server) // the first look lets the action in
		code, body := g.do(http.MethodPost, "/project/p1/cloud/srv/action", fmt.Sprintf(`{"action":%q,"data":{"imageId":"9000","name":"s1","id":"b1"}}`, action))
		if wroteTo301() || code != http.StatusConflict || !strings.Contains(body, "cluster_machine") {
			t.Errorf("%s on a number that went to a machine: %d %s", action, code, body)
		}
	}

	for name, before := range map[string]string{"after a server": server, "after no VM": ""} {
		t.Run(name, func(t *testing.T) {
			for look := 2; ; look++ {
				looks := from(look, before)
				code, body := g.do(http.MethodDelete, "/project/p1/cloud/srv", "")
				if wroteTo301() {
					t.Fatalf("look %d of the delete found the machine, and it was written to: %d %s", look, code, body)
				}
				if code == http.StatusAccepted && look > 3 { // the delete was done, and only what follows it looked again
					break
				}
				if code != http.StatusConflict || g.serverRow() == nil || *looks < look {
					t.Fatalf("look %d of the delete found the machine: %d %s, row %v", look, code, body, g.serverRow())
				}
			}
			if g.serverRow() != nil {
				t.Fatal("the row of the deleted server is still there")
			}
			mustInsert(t, g.db, "cloudResource", serverDoc)
		})
	}
}

// The end of a whole project takes the machines of its clusters too, whatever the portal still knows of them.
func TestProjectTeardownTakesClusterMachines(t *testing.T) {
	g := machineRig(t, "pc-c-a")
	if err := g.ps.TeardownProjectPool(context.Background(), "pc-p1"); err != nil {
		t.Fatal(err)
	}
	if w := g.wrote(); !slices.Contains(w, "DELETE /nodes/pve1/qemu/301") || !slices.Contains(w, "DELETE /pools/pc-p1") {
		t.Fatalf("teardown wrote %v", w)
	}
}
