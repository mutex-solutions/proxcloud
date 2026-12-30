package pve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestProtectionTargetSeedAccess(t *testing.T) {
	const gib = 1 << 30
	const iso = "nas:iso/pcseed-7-a.iso,media=cdrom"
	for _, tc := range []struct {
		name, cd, nasNodes, otherNodes string
		bad                            string // damage to node B's per-node storage response
		zfsUsed                        int64
		want                           string // empty means no target
	}{
		{"shared NFS source only", iso, "a", "", "", 0, ""},
		{"candidate but not source", iso, "bc", "", "", 0, ""},
		{"source and B; seed NFS full", iso, "ab", "", "", 0, "b"},
		{"only third node fits", iso, "ac", "", "", 0, "c"},
		{"all nodes keep existing ranking", iso, "abc", "", "", 0, "b"},
		{"two seeds intersect at C", iso, "abc", "ac", "", 0, "c"},
		{"two seeds with no common target", iso, "ab", "ac", "", 0, ""},
		{"unreadable candidate does not block C", iso, "abc", "", "unreadable", 0, "c"},
		{"inactive candidate", iso, "ab", "", "inactive", 0, ""},
		{"disabled candidate", iso, "ab", "", "disabled", 0, ""},
		{"no shared flag", iso, "ab", "", "not shared", 0, ""},
		{"mismatched storage type", iso, "ab", "", "type", 0, ""},
		{"contradictory duplicate", iso, "ab", "", "duplicate", 0, ""},
		{"missing status field", iso, "ab", "", "missing", 0, ""},
		{"absent source definition permission", iso, "abc", "", "restrict source", 0, ""},
		{"definition rules out B", iso, "abc", "", "restrict B", 0, "c"},
		{"disabled definition", iso, "abc", "", "disabled definition", 0, ""},
		{"no seed", "", "", "", "", 0, "b"},
		{"ordinary ISO outside platform seed policy", "nas:iso/install.iso,media=cdrom", "a", "", "", 0, "b"},
		{"ZFS exactly fits with headroom", iso, "ab", "", "", 80 * gib, "b"},
		{"ZFS below capacity with seed", iso, "ab", "", "", 80*gib + 1, ""},
		{"same ZFS shortage without seed", "", "", "", "", 80*gib + 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := NewService(Config{APIURL: "https://fixture.invalid", TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			cfg := VMConfig{"scsi0": "zfs:vm-7-cloudinit-data,size=10G"}
			if tc.cd != "" {
				cfg["ide2"] = tc.cd
			}
			if tc.otherNodes != "" {
				cfg["sata0"] = "other:iso/pcseed-7-b.iso,media=cdrom"
			}
			s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatalf("unexpected %s", r.Method)
				}
				var data any
				switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); path {
				case "/storage":
					nas := StorageDef{Storage: "nas", Type: "nfs", Shared: 1, Content: "iso"}
					switch tc.bad {
					case "restrict source":
						nas.Nodes = "b,c"
					case "restrict B":
						nas.Nodes = "a,c"
					case "disabled definition":
						nas.Disable = 1
					}
					data = []StorageDef{nas, {Storage: "other", Type: "nfs", Shared: 1, Content: "iso"}, {Storage: "zfs", Type: "zfspool", Content: "images"}}
				case "/nodes":
					data = []Node{{Node: "a", Status: "online", MaxCPU: 8, MaxMem: 16 * gib}, {Node: "b", Status: "online", MaxCPU: 8, MaxMem: 16 * gib}, {Node: "c", Status: "online", MaxCPU: 8, MaxMem: 12 * gib}}
				case "/cluster/replication":
					data = []ReplicationJob{}
				case "/cluster/resources":
					rows := []ClusterResource{}
					if r.URL.Query().Get("type") == "storage" {
						for _, n := range []string{"a", "b", "c"} {
							rows = append(rows, ClusterResource{Type: "storage", Node: n, Storage: "zfs", Status: "available", MaxDisk: 100 * gib, Disk: tc.zfsUsed})
							for store, ns := range map[string]string{"nas": tc.nasNodes, "other": tc.otherNodes} {
								if strings.Contains(ns, n) {
									rows = append(rows, ClusterResource{Type: "storage", Node: n, Storage: store, Status: "available", Shared: 1, Content: "iso", MaxDisk: gib, Disk: gib})
								}
							}
						}
					}
					data = rows
				case "/nodes/a/storage", "/nodes/b/storage", "/nodes/c/storage":
					if tc.cd != iso {
						t.Fatalf("no platform seed: unexpected read %s", path)
					}
					n := strings.Split(path, "/")[2]
					rows := []map[string]any{}
					for store, ns := range map[string]string{"nas": tc.nasNodes, "other": tc.otherNodes} {
						if !strings.Contains(ns, n) {
							continue
						}
						row := map[string]any{"storage": store, "type": "nfs", "active": 1, "enabled": 1, "shared": 1, "content": "iso", "avail": 0}
						if n == "b" && store == "nas" {
							switch tc.bad {
							case "unreadable":
								return nil, fmt.Errorf("unavailable fixture")
							case "inactive":
								row["active"] = 0
							case "disabled":
								row["enabled"] = 0
							case "not shared":
								row["shared"] = 0
							case "type":
								row["type"] = "dir"
							case "missing":
								delete(row, "active")
							case "duplicate":
								rows = append(rows, map[string]any{"storage": store, "active": 0})
							}
						}
						rows = append(rows, row)
					}
					data = rows
				default:
					t.Fatalf("unexpected read %s", path)
				}
				body, err := json.Marshal(map[string]any{"data": data})
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header), Request: r}, nil
			})
			got, shared, err := s.protectionTarget(context.Background(), &ClusterResource{VMID: 7, Node: "a", MaxCPU: 1, MaxMem: gib}, cfg, 10, 4)
			if got != tc.want || (err != nil) != (tc.want == "") || shared {
				t.Fatalf("target=%q, shared=%v, err=%v; want %q", got, shared, err, tc.want)
			}
		})
	}
}
