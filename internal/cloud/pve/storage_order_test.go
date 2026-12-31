package pve

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func storageClient(t *testing.T, def string) *Client {
	t.Helper()
	_, c := fakePVE(t, fakeRoutes{"GET /api2/json/storage": say(`{"data":[{"digest":"d","storage":"nas",` + def + `}]}`)})
	return c
}

// A fingerprint that an earlier version recorded was made from the order of one answer of Proxmox.
func recordedBacking(definition string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(definition)))
}

func TestStorageBackingIgnoresTheOrderOfItsLists(t *testing.T) {
	const def = `"type":"nfs","shared":1,"server":"192.0.2.1","export":"/seeds","path":"/mnt/pve/nas","content":"iso,backup,images,vztmpl","content-dirs":"iso=a&b,backup=dump","nodes":"n1,n2,n3"`
	c := storageClient(t, def)
	first, err := c.MediaBacking(t.Context(), "n1", "nas")
	if err != nil {
		t.Fatal(err)
	}
	old := recordedBacking(`{"content":"vztmpl,iso,images,backup","content-dirs":"iso=a\u0026b,backup=dump","export":"/seeds","nodes":"n3,n1,n2","path":"/mnt/pve/nas","server":"192.0.2.1","shared":1,"type":"nfs"}`)
	for range 50 {
		if got, err := c.MediaBacking(t.Context(), "n1", "nas"); err != nil || got != first {
			t.Fatalf("the same store reads as %s and %s: %v", first, got, err)
		}
		if same, err := c.SameMediaBacking(t.Context(), "n1", "nas", old); err != nil || !same {
			t.Fatalf("a fingerprint of another order is refused: %v", err)
		}
	}
	for name, change := range map[string][2]string{
		"path":                 {"/mnt/pve/nas", "/mnt/pve/other"},
		"server":               {"192.0.2.1", "192.0.2.2"},
		"export":               {`"/seeds"`, `"/other"`},
		"type":                 {`"nfs"`, `"cifs"`},
		"content type added":   {"iso,backup", "iso,snippets,backup"},
		"content type removed": {"iso,backup", "iso"},
		"content type swapped": {"images", "import"},
		"content directory":    {"backup=dump", "backup=other"},
		"node added":           {"n1,n2,n3", "n1,n2,n3,n4"},
		"node removed":         {"n1,n2,n3", "n1,n2"},
		"a new property":       {`"shared":1`, `"shared":1,"options":"vers=3"`},
	} {
		changed := storageClient(t, strings.Replace(def, change[0], change[1], 1))
		for _, recorded := range []string{first, old} {
			if same, err := changed.SameMediaBacking(t.Context(), "n1", "nas", recorded); err != nil || same {
				t.Errorf("%s: a changed store passes: %v", name, err)
			}
		}
	}
	local := storageClient(t, `"type":"dir","path":"/iso","content":"iso,backup"`)
	recorded := recordedBacking(`{"content":"iso,backup","path":"/iso","seedNode":"n1","type":"dir"}`)
	for node, want := range map[string]bool{"n1": true, "n2": false} {
		if same, err := local.SameMediaBacking(t.Context(), node, "nas", recorded); err != nil || same != want {
			t.Errorf("local store on %s: %v, %v", node, same, err)
		}
	}
}

// Seven content types and five nodes are the most a recorded fingerprint is searched for.
func TestStorageOrderSearchIsBounded(t *testing.T) {
	def := map[string]any{"type": "nfs", "content": "backup,images,import,iso,rootdir,snippets,vztmpl", "nodes": "n1,n2,n3,n4,n5"}
	reversed := func(d map[string]any) string {
		d = maps.Clone(d)
		d["content"], d["nodes"] = "vztmpl,snippets,rootdir,iso,import,images,backup", "n5,n4,n3,n2,n1"
		got, err := storageFingerprint(d)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if !madeInAnotherOrder(def, reversed(def)) {
		t.Error("an order within the bound is not found")
	}
	if madeInAnotherOrder(def, strings.Repeat("0", 64)) || madeInAnotherOrder(def, "") {
		t.Error("another fingerprint passes")
	}
	def["content-dirs"] = "iso=a,backup=b"
	if madeInAnotherOrder(def, reversed(def)) {
		t.Error("searched beyond the bound")
	}
}

// The guarded delete reads the store's definition twice, and Proxmox orders its lists anew each time.
func TestGuardedDeletePassesInAnyOrderOfTheStoresLists(t *testing.T) {
	const id = "11111111-1111-4111-8111-000000000101"
	export, reads := "/backups", 0
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/storage": func(w http.ResponseWriter, _ *http.Request) {
			reads++
			fmt.Fprintf(w, `{"data":[{"storage":"nas-backup","type":"nfs","server":"192.0.2.1","export":%q,"content":"backup,iso,vztmpl","nodes":"pve1,pve2,pve3"}]}`, export)
			export = "/backups" // the second read of the last delete below finds another export
		},
		"GET /api2/json/cluster/resources": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("type") == "storage" {
				fmt.Fprint(w, `{"data":[{"type":"storage","storage":"nas-backup","node":"pve1","status":"available","shared":1}]}`)
				return
			}
			fmt.Fprint(w, `{"data":[{"type":"qemu","vmid":101,"node":"pve1","pool":"tp-p1","name":"web","status":"running"}]}`)
		},
		"GET /api2/json/access/permissions": func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `{"data":{%q:{"Datastore.AllocateSpace":1,"VM.Backup":1}}}`, r.URL.Query().Get("path"))
		},
		"GET /api2/json/nodes/pve1/storage":                    say(`{"data":[{"storage":"nas-backup","type":"nfs","content":"backup,iso,vztmpl","active":1,"enabled":1,"shared":1}]}`),
		"GET /api2/json/nodes/pve1/storage/nas-backup/content": say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/tasks":                      say(`{"data":[]}`),
		"GET /api2/json/nodes/pve1/qemu/101/config":            say(`{"data":{"scsi0":"z:vm-101-disk-0,size=8G","smbios1":"uuid=` + id + `"}}`),
		"GET /api2/json/nodes/pve1/qemu/101/status/current":    say(`{"data":{"status":"running","name":"web"}}`),
	})
	s := &Service{C: c, ServiceID: "svc", PoolPrefix: "tp-"}
	server := &cloud.CloudResource{ProjectID: "p1", ExternalID: "101", Data: map[string]any{vmUUIDKey: id}}
	check := func() error {
		ctx := BindVM(context.WithValue(t.Context(), seedLockKey{}, "svc"), "101", func(context.Context, string) error { return nil })
		return s.CheckServerDeleteBackups(ctx, server, "nas-backup")
	}
	for i := range 50 {
		if err := check(); err != nil {
			t.Fatalf("delete %d: %v", i, err)
		}
	}
	if reads != 100 {
		t.Fatalf("%d reads of the definition, want two for each delete", reads)
	}
	export = "/other"
	if err := check(); err == nil || !strings.Contains(err.Error(), "changed during inventory") {
		t.Fatalf("a store that changed between the reads passes: %v", err)
	}
}

func TestRunnerSiteEvidenceIgnoresTheOrderOfTheNodes(t *testing.T) {
	routes := runnerSiteRoutes()
	routes["GET /api2/json/cluster/sdn/zones"] = say(`{"data":[{"zone":"pcrunzon","type":"simple","nodes":"pve1,pve2,pve3,pve4"}]}`)
	_, c := fakePVE(t, routes)
	first := ""
	for range 20 {
		got, err := c.RunnerTopologyEvidence(t.Context(), "pve1", "10.35.2.0/24", "10.35.2.1", "203.0.113.8/32")
		if err != nil || first != "" && got != first {
			t.Fatalf("the same zone gives %s and %s: %v", first, got, err)
		}
		first = got
	}
}

func TestSharedDisksAreObservedInAnyOrderOfTheStoresLists(t *testing.T) {
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/storage":          say(`{"data":[{"storage":"ceph","type":"rbd","shared":1,"content":"images,rootdir,iso","nodes":"n1,n2,n3"}]}`),
		"GET /api2/json/nodes/n1/storage": say(`{"data":[{"storage":"ceph","type":"rbd","active":1,"enabled":1,"shared":1}]}`),
	})
	s := &Service{C: c}
	for range 20 {
		if !s.observationSharedDisks(t.Context(), "n1", VMConfig{"scsi0": "ceph:vm-101-disk-0,size=8G"}, []string{"n1"}) {
			t.Fatal("an unchanged shared store is not accepted")
		}
	}
}
