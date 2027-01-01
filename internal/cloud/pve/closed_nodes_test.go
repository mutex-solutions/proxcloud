package pve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestClosedNodeDispatch(t *testing.T) {
	ctx := t.Context()
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.Add(1)
		fmt.Fprint(w, `{"data":"UPID:task"}`)
	}))
	defer srv.Close()
	var unavailable error
	cfg := Config{APIURL: srv.URL, TokenID: "t", Secret: "s", ClosedNodes: func(context.Context) ([]string, error) {
		return []string{"new"}, unavailable
	}}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		do   func() error
	}{
		{"create", func() error { _, err := c.CreateVM(ctx, "new", nil); return err }},
		{"restore", func() error {
			_, err := c.CreateVM(ctx, "new", map[string]string{"archive": "store:backup/vm"})
			return err
		}},
		{"clone", func() error { _, err := c.CloneVM(ctx, "old", 101, CloneOpts{Target: "new"}); return err }},
		{"local clone", func() error { _, err := c.CloneVM(ctx, "new", 101, CloneOpts{}); return err }},
		{"migrate", func() error { _, err := c.MigrateVM(ctx, "old", 101, "new", true); return err }},
		{"replicate", func() error { _, err := c.CreateReplicationJob(ctx, 101, "new", "hourly"); return err }},
		{"volume", func() error {
			_, err := c.SetVMConfig(ctx, "new", 101, map[string]string{"scsi1": "fast:5"})
			return err
		}},
		{"import upload", func() error {
			_, err := c.UploadImportFile(ctx, "new", "nfs", "image.qcow2", strings.NewReader("image"), 5, "", "")
			return err
		}},
		{"import", func() error {
			_, err := c.SetVMConfig(ctx, "new", 101, map[string]string{"scsi0": "fast:0,import-from=src:disk"})
			return err
		}},
		{"cloud-init", func() error {
			_, err := c.SetVMConfig(ctx, "new", 101, map[string]string{"ide2": "fast:cloudinit"})
			return err
		}},
		{"storage copy", func() error {
			_, err := c.MoveDisk(ctx, "new", 101, MoveDiskOpts{Disk: "scsi0", Storage: "fast"})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var conflict *ConflictError
			if err := tc.do(); !errors.As(err, &conflict) || err.Error() != "Node new is not open for servers yet" {
				t.Errorf("closed target: %v", err)
			}
			unavailable = errors.New("gate unavailable")
			if err := tc.do(); !errors.Is(err, unavailable) {
				t.Errorf("unknown target: %v", err)
			}
			unavailable = nil
		})
	}
	if sent.Load() != 0 {
		t.Fatal("a refused request reached Proxmox")
	}
	if _, err := c.CloneVM(ctx, "new", 101, CloneOpts{Target: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SetVMConfig(ctx, "new", 101, nil, "scsi1"); err != nil {
		t.Fatal(err)
	}
	cfg.ClosedNodes = nil
	plain, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.CreateVM(ctx, "new", nil); err != nil || sent.Load() != 3 {
		t.Fatalf("open requests: %d sent, %v", sent.Load(), err)
	}
}

func TestClosedNodePlacement(t *testing.T) {
	ctx := t.Context()
	members := []Node{{Node: "old", Status: "online", MaxCPU: 8, MaxMem: 16 << 30}, {Node: "new", Status: "online", MaxCPU: 64, MaxMem: 256 << 30}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any = []any{}
		switch {
		case r.URL.Path == "/api2/json/nodes":
			data = members
		case r.URL.Path == "/api2/json/nodes/old/firewall/options":
			data = map[string]int{"nftables": 1}
		case r.URL.Path == "/api2/json/nodes/new/qemu/101/config":
			data = VMConfig{"name": "holder"}
		case r.URL.Query().Get("type") == "storage":
			data = []ClusterResource{{Type: "storage", Storage: "fast", Node: "old", Status: "available", MaxDisk: 100 << 30},
				{Type: "storage", Storage: "fast", Node: "new", Status: "available", MaxDisk: 1000 << 30}}
		case r.URL.Query().Get("type") == "vm":
			data = []ClusterResource{{Type: "qemu", VMID: 101, Node: "new", Status: "running"}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()
	var names []string
	var unavailable error
	cfg := Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}
	plain, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if nodes, err := plain.Nodes(ctx); err != nil || len(nodes) != 2 {
		t.Fatalf("no callback: %v, %v", nodes, err)
	}
	cfg.ClosedNodes = func(context.Context) ([]string, error) { return names, unavailable }
	s, err := NewService(cfg, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"new", "old", "new"} {
		names = nil
		if want == "old" {
			names = []string{"new"}
		}
		if nodes, err := s.C.Nodes(ctx); err != nil || len(nodes) != 2-len(names) || nodes[0].Node != "old" {
			t.Fatalf("closed %v: nodes %v, %v", names, nodes, err)
		}
		if node, _, err := s.PlaceVolume(ctx, func(string) string { return "fast" }, "", 1<<30, 10); err != nil || node != want {
			t.Errorf("volume: got %q, %v; want %q", node, err, want)
		}
		vm := &ClusterResource{Node: "source", MaxCPU: 1, MaxMem: 2 << 30}
		if node, err := s.PickProtectionTarget(ctx, vm, map[string]bool{"fast": true}, 1<<30, 10, 4); err != nil || node != want {
			t.Errorf("replica: got %q, %v; want %q", node, err, want)
		}
	}
	names = []string{"new"}
	if missing, err := s.C.NodesWithoutNFTables(ctx); err != nil || len(missing) != 0 {
		t.Errorf("closed node affected firewall readiness: %v, %v", missing, err)
	}
	if asked, err := s.C.askNodes(ctx, func(node string) (string, error) { return node, nil }); err != nil || len(asked) != 1 || asked["old"] == nil {
		t.Errorf("apply guard asked %v, %v", asked, err)
	}
	if node, _, err := s.holderElsewhere(ctx, ClusterResource{Node: "old", VMID: 101}, errors.New("missing")); err != nil || node != "new" {
		t.Errorf("holder lookup: %q, %v", node, err)
	}
	unavailable = errors.New("gate unavailable")
	if nodes, err := s.C.Nodes(ctx); !errors.Is(err, unavailable) || nodes != nil {
		t.Fatalf("unknown gate: nodes %v, %v", nodes, err)
	}
	if nodes, err := s.C.AllNodes(ctx); err != nil || len(nodes) != 2 {
		t.Fatalf("full list: %v, %v", nodes, err)
	}
	if vms, err := s.C.ClusterResources(ctx, "vm"); err != nil || len(vms) != 1 || vms[0].Node != "new" || vms[0].Status != "running" {
		t.Fatalf("VM inventory: %v, %v", vms, err)
	}
}
