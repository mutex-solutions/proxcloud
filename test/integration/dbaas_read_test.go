//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
)

// dbRead is the read of one database of the project: the status and the database as the caller gets them.
func dbRead(call func(method, path, body string) (int, string), projectID, id string) (int, map[string]any, string) {
	code, body := call(http.MethodGet, "/project/"+projectID+"/cloud/"+id, "")
	var got struct {
		Data dbResource `json:"data"`
	}
	_ = json.Unmarshal([]byte(body), &got)
	return code, got.Data.Data.Database, body
}

// dbStatuses names the databases of a list with their status, for a failure message.
func dbStatuses(list []dbResource) string {
	out := make([]string, 0, len(list))
	for _, r := range list {
		out = append(out, fmt.Sprintf("%s %v", r.ExternalID, r.Data.Database["status"]))
	}
	return "[" + strings.Join(out, ", ") + "]"
}

// A read of one database follows the database cluster, with no list of the project's databases in between. Project p1
// has one PostgreSQL database, whose row is what the create left: PENDING, no endpoint, no settings. It used to stay
// that until a list of the databases or the services sync ran.
//
// The row is seeded with an old creation date and not created through the route: the refresh keeps a row younger
// than its grace for a new row (VanishGrace), and step 6 needs a row the refresh archives.
func TestDatabaseReadFollowsTheCluster(t *testing.T) {
	call, kubes, rows := dbRig(t, "db")
	kube := kubes["db"]
	const id = "pc-d-00000001"
	spec := dbaas.DatabaseSpec{ID: id, ProjectID: "p1", DisplayName: "orders", Engine: dbaas.EnginePostgreSQL, Version: "18",
		Replicas: 1, CPU: 1, MemoryGiB: 2, StorageGiB: 10}
	cfg := dbaas.Config{ArgoNamespace: "argocd"}
	app := dbaas.BuildApplication(cfg, spec, "db", "0.1.0", dbaas.BuildValues(cfg, spec))
	kube.change(func() { kube.apps[id] = app })
	row := dbSeed(t, rows, "db", "p1", id, longAgo, map[string]any{"name": "orders", "engine": dbaas.EnginePostgreSQL, "status": "PENDING",
		"endpoint": "", "parameters": map[string]any{}})

	// 1. The database becomes ready on the cluster: the Application is Healthy and its load balancer has an address.
	kube.change(func() {
		app["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced"}}
		kube.ip = "192.0.2.10"
	})
	code, got, body := dbRead(call, "p1", row.ID)
	if code != http.StatusOK || got["status"] != "READY" || got["endpoint"] != "192.0.2.10" {
		t.Fatalf("the read of a database that became ready: %d, status %v, endpoint %v, want 200 READY 192.0.2.10 (%s)", code, got["status"], got["endpoint"], body)
	}

	// 2. A change is under way on the cluster: a setting, the memory and the allowed addresses are in the
	// Application's values, and ArgoCD is rolling them out. The read shows the change and that it runs.
	kube.change(func() {
		values := app["spec"].(map[string]any)["source"].(map[string]any)["helm"].(map[string]any)["valuesObject"].(map[string]any)
		values["postgresql"] = map[string]any{"parameters": map[string]any{"max_connections": "200"}}
		values["resources"].(map[string]any)["memoryGi"] = 4
		values["network"].(map[string]any)["allowedCidrs"] = []any{"198.51.100.0/24"}
		app["status"].(map[string]any)["health"] = map[string]any{"status": "Progressing"}
	})
	code, got, body = dbRead(call, "p1", row.ID)
	params, _ := got["parameters"].(map[string]any)
	cidrs, _ := got["allowed_cidrs"].([]any)
	if code != http.StatusOK || got["status"] != "PROGRESSING" || params["max_connections"] != "200" || got["memory_gib"] != float64(4) ||
		len(cidrs) != 1 || cidrs[0] != "198.51.100.0/24" {
		t.Fatalf("the read of a database that is being changed: %d, want 200 PROGRESSING, max_connections 200, 4 GiB, 198.51.100.0/24 (%s)", code, body)
	}

	// 3. The change is done on the cluster, and the list is the first to ask: its own refresh shows it, and the read
	// answers what the list answered.
	kube.change(func() { app["status"].(map[string]any)["health"] = map[string]any{"status": "Healthy"} })
	list := dbList(t, call)
	if len(list) != 1 || list[0].Data.Database["status"] != "READY" {
		t.Fatalf("the list of a database whose change is done: %s, want the one database with the status READY", dbStatuses(list))
	}
	if code, got, body = dbRead(call, "p1", row.ID); code != http.StatusOK || !reflect.DeepEqual(got, list[0].Data.Database) {
		t.Fatalf("the read after the list: %d %s, want 200 and the database as the list answered it", code, body)
	}

	// 4. The cluster cannot be read while the database degrades on it: the read asks the cluster once and answers the
	// row it has, not an error.
	kube.change(func() {
		kube.down = true
		app["status"].(map[string]any)["health"] = map[string]any{"status": "Degraded"}
	})
	code, got, body = dbRead(call, "p1", row.ID)
	if code != http.StatusOK || got["status"] != "READY" || got["endpoint"] != "192.0.2.10" || kube.askedNow() != 1 {
		t.Fatalf("the read while the cluster cannot be read: %d, status %v, the cluster asked %d times, want 200 READY and 1 (%s)",
			code, got["status"], kube.askedNow(), body)
	}
	kube.change(func() { kube.down = false })

	// 5. Read as a resource of p2, which the caller owns too and which has the same database service: 404 before
	// anything is refreshed, so the cluster is not asked.
	if code, _, body = dbRead(call, "p2", row.ID); code != http.StatusNotFound || !strings.Contains(body, "Resource not found") || kube.askedNow() != 0 {
		t.Fatalf("the read of another project's database: %d %s, the cluster asked %d times, want 404 Resource not found and 0", code, body, kube.askedNow())
	}

	// 6. The database is gone from the cluster: the read answers 404, and the list no longer shows it.
	kube.change(func() { delete(kube.apps, id) })
	if code, _, body = dbRead(call, "p1", row.ID); code != http.StatusNotFound || !strings.Contains(body, "Resource not found") {
		t.Fatalf("the read of a database gone from the cluster: %d %s, want 404 Resource not found", code, body)
	}
	if list := dbList(t, call); len(list) != 0 {
		t.Fatalf("the list after the read of a database gone from the cluster: %s, want none", dbIDs(list))
	}
}

// Project p1 has two database services. A read of a database on service "db" asks the cluster of "db" once and the
// cluster of "db2", which cannot be read, not at all: the list's refresh walks every database service of the
// project, the read must not.
func TestDatabaseReadAsksItsOwnServiceOnly(t *testing.T) {
	call, kubes, _ := dbRig(t, "db", "db2")
	made := dbCreate(t, call, "db", "orders")
	kubes["db"].change(func() {})
	kubes["db2"].change(func() { kubes["db2"].down = true })

	if code, _, body := dbRead(call, "p1", made.ID); code != http.StatusOK {
		t.Fatalf("the read: %d %s, want 200", code, body)
	}
	if own, other := kubes["db"].askedNow(), kubes["db2"].askedNow(); own != 1 || other != 0 {
		t.Errorf("the read of a database on service db asked the cluster of db %d times and the cluster of db2 %d times, want 1 and 0", own, other)
	}
	// The list still refreshes from every database service of the project.
	if list := dbList(t, call); len(list) != 1 || kubes["db"].askedNow() != 2 || kubes["db2"].askedNow() != 1 {
		t.Errorf("the list after it: %s, the clusters of db and db2 asked %d and %d times in all, want the one database, 2 and 1",
			dbIDs(list), kubes["db"].askedNow(), kubes["db2"].askedNow())
	}
}

// Project p1 has two databases on one service, and the writer Service of one of them cannot be read. That used to fail
// the whole refresh, so the read of the other answered its old row. Now the other follows the cluster, and the row of
// the one that cannot be read stays as it was: not refreshed and not archived, though it is old.
func TestDatabaseReadIsNotHeldByAnotherDatabase(t *testing.T) {
	call, kubes, rows := dbRig(t, "db")
	kube := kubes["db"]
	const readable, unreadable = "pc-d-00000011", "pc-d-00000012"
	cfg := dbaas.Config{ArgoNamespace: "argocd"}
	kube.change(func() {
		for _, id := range []string{readable, unreadable} {
			spec := dbaas.DatabaseSpec{ID: id, ProjectID: "p1", DisplayName: id, Engine: dbaas.EnginePostgreSQL, Version: "18",
				Replicas: 1, CPU: 1, MemoryGiB: 2, StorageGiB: 10}
			app := dbaas.BuildApplication(cfg, spec, "db", "0.1.0", dbaas.BuildValues(cfg, spec))
			app["status"] = map[string]any{"health": map[string]any{"status": "Healthy"}, "sync": map[string]any{"status": "Synced"}}
			kube.apps[id] = app
		}
		kube.ip, kube.lbDown = "192.0.2.10", unreadable
	})
	ok := dbSeed(t, rows, "db", "p1", readable, longAgo, map[string]any{"name": readable, "status": "PENDING", "endpoint": ""})
	stuck := dbSeed(t, rows, "db", "p1", unreadable, longAgo, map[string]any{"name": unreadable, "status": "DEGRADED", "endpoint": "192.0.2.9"})

	if code, got, body := dbRead(call, "p1", ok.ID); code != http.StatusOK || got["status"] != "READY" || got["endpoint"] != "192.0.2.10" {
		t.Fatalf("the read of the database whose Service can be read: %d, status %v, endpoint %v, want 200 READY 192.0.2.10 (%s)",
			code, got["status"], got["endpoint"], body)
	}
	if code, got, body := dbRead(call, "p1", stuck.ID); code != http.StatusOK || got["status"] != "DEGRADED" || got["endpoint"] != "192.0.2.9" {
		t.Fatalf("the read of the database whose Service cannot be read: %d, status %v, endpoint %v, want 200 and its row as it was, DEGRADED 192.0.2.9 (%s)",
			code, got["status"], got["endpoint"], body)
	}
	if list := dbList(t, call); len(list) != 2 {
		t.Fatalf("the list: %s, want both databases", dbStatuses(list))
	}

	// The Service can be read again: the row follows the cluster.
	kube.change(func() { kube.lbDown = "" })
	if code, got, body := dbRead(call, "p1", stuck.ID); code != http.StatusOK || got["status"] != "READY" || got["endpoint"] != "192.0.2.10" {
		t.Fatalf("the read once the Service can be read: %d, status %v, endpoint %v, want 200 READY 192.0.2.10 (%s)", code, got["status"], got["endpoint"], body)
	}
}
