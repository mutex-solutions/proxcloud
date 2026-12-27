package pve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testSeedName = "pcseed-v1-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb.iso"

// A complete fake models EXACT rights, including empty NoAccess shadows. It
// never treats an empty /cluster/resources alone as proof of absence.
func seedInventoryFake(t *testing.T, mode string) (*Client, *SeedArtifact, func()) {
	t.Helper()
	reply := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(map[string]any{"data": v}) }
	mux := http.NewServeMux()
	mode, standalone := strings.CutPrefix(mode, "standalone-")
	mux.HandleFunc("/api2/json/access/permissions", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query().Get("path")
		priv := "VM.Audit"
		if p == "/" || p == "/nodes" || p == "/access" {
			priv = "Sys.Audit"
		}
		if strings.HasPrefix(p, "/storage") {
			priv = "Datastore.Audit"
		}
		out := map[string]int{priv: 1}
		if (mode == "hidden" && p == "/pool/hidden") || (mode == "hidden-node" && p == "/nodes/n1") {
			out = map[string]int{}
		}
		if mode == "exact" && (p == "/" || p == "/access" || p == "/storage/iso") {
			out[priv] = 0
		}
		if mode == "local-only" && p == "/vms" {
			out[priv] = 0
		}
		if mode == "invalid" && p == "/vms/7" {
			out[priv] = 2
		}
		reply(w, map[string]any{p: out})
	})
	mux.HandleFunc("/api2/json/access/acl", func(w http.ResponseWriter, r *http.Request) {
		acls := []ACLEntry{
			{Path: "/pool/hidden", Type: "token", UGID: "reader@pve!read", RoleID: "NoAccess", Propagate: 1},
			{Path: "/storage/iso", Type: "user", UGID: "reader@pve", RoleID: "PVEAuditor"},
		}
		if mode == "hidden-node" {
			acls[0].Path = "/nodes/n1"
		}
		if mode == "bad-acl" {
			acls[0].UGID = ""
		}
		reply(w, acls)
	})
	mux.HandleFunc("/api2/json/storage/iso", func(w http.ResponseWriter, r *http.Request) {
		reply(w, map[string]any{"type": "nfs", "server": "192.0.2.1", "export": "/seeds", "shared": 1, "content": "iso"})
	})
	mux.HandleFunc("/api2/json/nodes/n1/storage/iso/content", func(w http.ResponseWriter, r *http.Request) {
		file := StorageContent{VolID: "iso:iso/" + testSeedName, Content: "iso", Size: 65536, CTime: 1000}
		switch mode {
		case "changed-size":
			file.Size++
		case "older-replacement":
			file.CTime++
		case "no-time":
			file.CTime = 0
		case "digest":
			file.SHA256 = strings.Repeat("b", 64)
		case "duplicate":
			reply(w, []StorageContent{file, file})
			return
		case "null-files":
			reply(w, nil)
			return
		case "unreadable":
			http.Error(w, "denied", http.StatusForbidden)
			return
		case "missing":
			file.VolID = "iso:iso/other.iso"
		case "new-file":
			file.CTime = looseInt(time.Now().Unix())
		}
		reply(w, []StorageContent{file})
	})
	statusReads := 0
	mux.HandleFunc("/api2/json/cluster/status", func(w http.ResponseWriter, r *http.Request) {
		if standalone {
			statusReads++
			node := map[string]any{"type": "node", "name": "n1", "local": 1, "online": 1, "nodeid": 0, "ip": "192.0.2.10"}
			rows := []map[string]any{node}
			if statusReads > 1 {
				switch mode {
				case "offline":
					node["online"] = 0
				case "remote":
					node["local"] = 0
				case "partial":
					node["nodeid"] = 1
				case "no-quorum":
					rows = append(rows, map[string]any{"type": "cluster", "name": "test", "quorate": 0})
				case "extra":
					rows = append(rows, map[string]any{"type": "node", "name": "n2"})
				case "ip":
					node["ip"] = "192.0.2.11"
				}
			}
			reply(w, rows)
			return
		}
		reply(w, []map[string]any{{"type": "cluster", "name": "test", "quorate": 1}, {"type": "node", "name": "n1", "nodeid": 1, "ip": "192.0.2.10"}})
	})
	mux.HandleFunc("/api2/json/nodes", func(w http.ResponseWriter, r *http.Request) {
		nodes := []Node{{Node: "n1", Status: "online"}}
		if mode == "incomplete" && statusReads > 1 {
			nodes = append(nodes, Node{Node: "n2", Status: "offline"})
		}
		reply(w, nodes)
	})
	mux.HandleFunc("/api2/json/nodes/n1/certificates/info", func(w http.ResponseWriter, r *http.Request) {
		fp := strings.Repeat("a", 64)
		if mode == "replaced" && statusReads > 1 {
			fp = strings.Repeat("b", 64)
		}
		if mode == "no-root" && statusReads > 1 {
			fp = ""
		}
		reply(w, []map[string]string{{"filename": "pve-root-ca.pem", "fingerprint": fp}})
	})
	reads := 0
	mux.HandleFunc("/api2/json/cluster/resources", func(w http.ResponseWriter, r *http.Request) {
		reads++
		node := "n1"
		if mode == "migrate" && reads > 1 {
			node = "n2"
		}
		if mode == "null" {
			reply(w, nil)
			return
		}
		reply(w, []ClusterResource{{VMID: 7, Node: node, Type: "qemu"}})
	})
	mux.HandleFunc("/api2/json/nodes/n1/qemu/7/config", func(w http.ResponseWriter, r *http.Request) {
		if mode == "403" {
			http.Error(w, "denied", 403)
			return
		}
		cfg := map[string]any{"name": "foreign", "digest": "d", "smbios1": "uuid=8c2283ec-00a2-42d0-8f84-336548126b8b"}
		if mode == "owner" { // The same machine under another number, even without the CD.
			cfg["smbios1"] = "uuid=" + strings.ToUpper(seedOwnerUUID)
		}
		if mode == "unknown" {
			delete(cfg, "smbios1")
		}
		if mode == "cfglock" {
			cfg["lock"] = "restore"
			cfg["memory"] = 128
		}
		q := r.URL.Query()
		if (mode == "current" && q.Get("current") == "1") || (mode == "merged" && q.Get("current") == "0") || (mode == "snapshot" && q.Get("snapshot") == "keep") {
			cfg["sata5"] = "alias:iso/" + testSeedName + ",media=cdrom"
		}
		reply(w, cfg)
	})
	mux.HandleFunc("/api2/json/nodes/n1/qemu/7/pending", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]any{}
		if mode == "pending" {
			out = append(out, map[string]any{"key": "ide3", "pending": "other:iso/" + testSeedName})
		}
		reply(w, out)
	})
	mux.HandleFunc("/api2/json/nodes/n1/qemu/7/snapshot", func(w http.ResponseWriter, r *http.Request) {
		reply(w, []map[string]string{{"name": "current"}, {"name": "keep"}})
	})
	mux.HandleFunc("/api2/json/nodes/n1/qemu/7/snapshot/keep/config", func(w http.ResponseWriter, r *http.Request) {
		cfg := map[string]any{"name": "snapshot"}
		if mode == "snapshot" {
			cfg["ide1"] = "alias:iso/" + testSeedName + ",media=cdrom"
		}
		reply(w, cfg)
	})
	srv := httptest.NewServer(mux)
	c, err := New(Config{APIURL: srv.URL, TokenID: "reader@pve!read", Secret: "not-printed"})
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := c.seedClusterIdentity(context.Background(), "n1")
	if err != nil {
		t.Fatal(err)
	}
	backing, err := c.seedBacking(context.Background(), "n1", "iso")
	if err != nil {
		t.Fatal(err)
	}
	return c, &SeedArtifact{Volume: "iso:iso/" + testSeedName, Node: "n1", Cluster: cluster, Backing: backing, ISOSize: 65536, ISOCTime: 1000, VMUUID: seedOwnerUUID}, srv.Close
}
func TestSeedReferencesFailClosed(t *testing.T) {
	for _, mode := range []string{"clear", "exact", "local-only", "invalid", "bad-acl", "hidden-node", "owner", "unknown", "current", "merged", "pending", "snapshot", "hidden", "403", "null", "migrate", "cfglock"} {
		t.Run(mode, func(t *testing.T) {
			c, a, done := seedInventoryFake(t, mode)
			defer done()
			err := c.SeedReferences(context.Background(), c, a)
			if (err == nil) != (mode == "clear" || mode == "exact") {
				t.Fatalf("seed scan: %v", err)
			}
		})
	}
}

const seedOwnerUUID = "142a9407-bb39-4159-b3a1-da7c0c01ae38"

func TestStandaloneSeedReferences(t *testing.T) {
	for _, mode := range []string{
		"clear", "offline", "remote", "partial", "no-quorum", "extra", "ip", "incomplete", "replaced", "no-root", "wrong-node",
		"owner", "unknown", "no-uuid", "current", "pending", "snapshot", "hidden", "403", "null", "unreadable", "missing", "new-file",
		"changed-size", "older-replacement", "no-time", "digest", "duplicate", "null-files",
	} {
		t.Run(mode, func(t *testing.T) {
			c, a, done := seedInventoryFake(t, "standalone-"+mode)
			defer done()
			old := time.Now().Add(-25 * time.Hour)
			a.ServerID, a.VMUUID, a.NoRefsAt = "8", seedOwnerUUID, &old
			if mode == "no-uuid" {
				a.VMUUID = ""
			}
			if mode == "wrong-node" {
				a.Node = "n2"
			}
			if err := c.SeedReferences(context.Background(), c, a); (err == nil) != (mode == "clear") {
				t.Fatalf("standalone scan: %v", err)
			}
		})
	}
}

func TestOwnedSeedVolumeStrict(t *testing.T) {
	valid := "iso:iso/" + testSeedName
	if _, _, _, _, ok := ownedSeedVolume(valid); !ok {
		t.Fatal("valid owned name rejected")
	}
	for _, bad := range []string{"iso:iso/pcseed-7-x.iso", "iso:iso/../" + testSeedName, "iso:iso/sub/" + testSeedName, valid + ",media=cdrom", "x:" + valid, "iso:images/" + testSeedName, "iso:iso/evil" + testSeedName} {
		if _, _, _, _, ok := ownedSeedVolume(bad); ok {
			t.Fatalf("accepted %q", bad)
		}
	}
}
func TestSeedReferenceAliasesAndAllSlots(t *testing.T) {
	for _, key := range []string{"ide3", "sata5", "scsi29", "unused7", "arbitrary"} {
		if !seedMentions(map[string]any{key: "different-store:iso/" + testSeedName + ",media=cdrom"}, testSeedName) {
			t.Fatalf("missed %s alias", key)
		}
	}
}

// F51: the portal token may list its stores (Datastore.Audit) but not read one's definition (GET /storage/<store>
// needs Datastore.Allocate and answers 403). The backing identity comes from the list, and equals the one the single
// read gives a token that may use it.
func TestSeedBackingFromTheStorageList(t *testing.T) {
	def := map[string]any{"type": "cephfs", "shared": 1, "content": "iso", "path": "/mnt/pve/cephfs"}
	serve := func(list, single bool) *Client {
		mux := http.NewServeMux()
		mux.HandleFunc("/api2/json/storage", func(w http.ResponseWriter, r *http.Request) {
			if !list {
				http.Error(w, "denied", 403)
				return
			}
			row := map[string]any{"storage": "cephfs", "digest": "abc"}
			for k, v := range def {
				row[k] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]any{{"storage": "local", "type": "dir"}, row}})
		})
		mux.HandleFunc("/api2/json/storage/cephfs", func(w http.ResponseWriter, r *http.Request) {
			if !single {
				http.Error(w, "Permission check failed (/storage/cephfs, Datastore.Allocate)", 403)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": def})
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		c, err := New(Config{APIURL: srv.URL, TokenID: "portal@pve!t", Secret: "not-printed"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	fromList, err := serve(true, false).seedBacking(context.Background(), "n1", "cephfs")
	if err != nil || fromList == "" {
		t.Fatalf("list only: %q %v", fromList, err)
	}
	fromSingle, err := serve(false, true).seedBacking(context.Background(), "n1", "cephfs")
	if err != nil || fromSingle != fromList {
		t.Fatalf("single %q, list %q, %v", fromSingle, fromList, err)
	}
	if _, err := serve(false, false).seedBacking(context.Background(), "n1", "cephfs"); err == nil {
		t.Fatal("no readable definition must be an error")
	}
}
