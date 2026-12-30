package pve

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// Synthetic GET responses exercise the same placement path as positional media.
func TestHASeedFileNormalization(t *testing.T) {
	const legacy = "nas:iso/pcseed-7-a1b2c3.iso"
	const journal = "nas:iso/" + testSeedName
	const installer = "other:iso/install.iso"
	const cd = ",media=cdrom"
	for _, tc := range []struct {
		name, raw, second, missing string
		accepted                   bool
	}{
		{"positional journaled", journal + cd, "", "", true},
		{"positional legacy", legacy + cd, "", "", true},
		{"explicit journaled", "file=" + journal + cd, "", "", true},
		{"explicit legacy", "file=" + legacy + cd, "", "", true},
		{"explicit legacy dotted store", "file=nas.iso:iso/pcseed-7-a1b2c3.iso" + cd, "", "", true},
		{"both positional stores", journal + cd, "other:iso/pcseed-7-a1b2c3.iso" + cd, "", true},
		{"second store unavailable", journal + cd, "other:iso/pcseed-7-a1b2c3.iso" + cd, "b/other", false},
		{"positional unavailable at source", legacy + cd, "", "a/nas", false},
		{"positional unavailable at target", journal + cd, "", "b/nas", false},
		{"explicit unavailable at source", "file=" + journal + cd, "", "a/nas", false},
		{"explicit unavailable at target", "file=" + legacy + cd, "", "b/nas", false},
		{"repeated file prefix", "file=file=" + journal + cd, "", "", false},
		{"conflicting file", "file=" + journal + cd + ",file=other:iso/install.iso", "", "", false},
		{"conflicting media", "file=" + journal + ",media=disk" + cd, "", "", false},
		{"repeated media", "file=" + journal + cd + cd, "", "", false},
		{"unknown seed name", "file=nas:iso/pcseed-not-generated.iso" + cd, "", "", false},
		{"invalid storage name", "file=bad/name:iso/" + testSeedName + cd, "", "", false},
		{"missing media", "file=" + journal, "", "", false},
		{"explicit second store", journal + cd, "file=other:iso/pcseed-7-a1b2c3.iso" + cd, "", true},
		{"explicit second store unavailable", journal + cd, "file=other:iso/pcseed-7-a1b2c3.iso" + cd, "b/other", false},
		{"positional installer then seed file", installer + cd + ",file=" + legacy, "", "", false},
		{"explicit installer then seed file", "file=" + installer + ",file=" + journal + cd, "", "b/nas", false},
		{"positional seed then installer file", journal + cd + ",file=" + installer, "", "", false},
		{"positional seed repeated identically", legacy + cd + ",file=" + legacy, "", "", false},
		{"positional seed duplicate media", journal + cd + cd, "", "", false},
		{"positional seed conflicting media", journal + ",media=disk" + cd, "", "", false},
		{"seed hidden in second drive", journal + cd, installer + cd + ",file=" + legacy, "", false},
		{"ordinary CD with seed-like serial", installer + cd + ",serial=file=" + legacy, "", "b/nas", true},
		{"ordinary CD option mentioning seed", installer + cd + ",other=" + journal, "", "a/nas", true},
		{"ordinary installer", installer + cd, "", "b/other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := haMediaService(t)
			s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatalf("unexpected %s", r.Method)
				}
				var data any
				switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); path {
				case "/nodes/a/qemu/7/config":
					cfg := VMConfig{"scsi0": "z:vm-7-disk-0,size=1G", "ide2": tc.raw}
					if tc.second != "" {
						cfg["sata0"] = tc.second
					}
					data = cfg
				case "/storage":
					data = []StorageDef{{Storage: "z", Type: "zfspool", Content: "images"}, {Storage: "nas", Type: "nfs", Shared: 1, Content: "iso"}, {Storage: "nas.iso", Type: "nfs", Shared: 1, Content: "iso"}, {Storage: "other", Type: "nfs", Shared: 1, Content: "iso"}}
				case "/nodes":
					data = []Node{{Node: "a", Status: "online", MaxCPU: 8, MaxMem: 8 << 30}, {Node: "b", Status: "online", MaxCPU: 8, MaxMem: 8 << 30}}
				case "/cluster/replication":
					data = []ReplicationJob{}
				case "/cluster/resources":
					rows := []ClusterResource{}
					if r.URL.Query().Get("type") == "storage" {
						rows = append(rows, ClusterResource{Type: "storage", Node: "b", Storage: "z", Status: "available", MaxDisk: 10 << 30})
					}
					data = rows
				case "/nodes/a/storage", "/nodes/b/storage":
					rows := []NodeStorage{}
					for _, store := range []string{"nas", "nas.iso", "other", "unrelated"} {
						if strings.Split(path, "/")[2]+"/"+store != tc.missing {
							rows = append(rows, NodeStorage{Storage: store, Type: "nfs", Content: "iso", Active: 1, Enabled: 1, Shared: 1})
						}
					}
					data = rows
				default:
					t.Fatalf("unexpected GET %s", path)
				}
				b, err := json.Marshal(map[string]any{"data": data})
				if err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b)), Request: r}, nil
			})
			cfg, err := s.C.GetVMConfig(t.Context(), "a", 7)
			if err != nil || cfg.Str("ide2") != tc.raw {
				t.Fatalf("GET: %v", err)
			}
			got, shared, err := s.protectionTarget(t.Context(), &ClusterResource{VMID: 7, Node: "a", MaxCPU: 1, MaxMem: 1 << 30}, cfg, 10, 4)
			if tc.accepted {
				if err != nil || got != "b" || shared {
					t.Fatalf("want replica b; got %q, shared=%v, err=%v", got, shared, err)
				}
			} else if err == nil || got != "" {
				t.Fatalf("wanted refusal, got %q, shared=%v, err=%v", got, shared, err)
			}
		})
	}
}
