package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
)

// Only fixture reads are possible; no fallback transport.
func haMediaService(t *testing.T) *Service {
	t.Helper()
	s, err := NewService(Config{APIURL: "https://fixture.invalid", TokenID: "t", Secret: "s"}, "svc", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	defs := []StorageDef{
		{Storage: "shared-cloudinit", Type: "rbd", Shared: 1},
		{Storage: "none-local", Type: "zfspool"},
		{Storage: "shared-media", Type: "nfs", Shared: 1},
		{Storage: "one-node", Type: "nfs", Shared: 1},
	}
	s.C.http.Transport = observationRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			return nil, fmt.Errorf("unexpected method %s", r.Method)
		}
		var data any
		switch r.URL.Path {
		case "/api2/json/storage":
			data = defs
		case "/api2/json/cluster/resources":
			data = []ClusterResource{}
		case "/api2/json/nodes/a/storage", "/api2/json/nodes/b/storage":
			var rows []NodeStorage
			for _, d := range defs {
				if d.Storage == "one-node" && r.URL.Path == "/api2/json/nodes/b/storage" {
					continue
				}
				rows = append(rows, NodeStorage{Storage: d.Storage, Type: d.Type, Active: 1, Enabled: 1, Shared: d.Shared})
			}
			data = rows
		default:
			return nil, fmt.Errorf("unexpected read %s", r.URL.Path)
		}
		body, err := json.Marshal(map[string]any{"data": data})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(body))), Header: make(http.Header), Request: r}, nil
	})
	return s
}

func TestProtectableDisksMediaIdentity(t *testing.T) {
	s := haMediaService(t)
	const shared = "shared-cloudinit:vm-7-disk-0,size=1G"
	const local = "none-local:vm-7-disk-1-cloudinit-data,size=1G"
	const generated = "none-local:vm-7-cloudinit,media=cdrom"
	for _, tc := range []struct {
		name   string
		cfg    VMConfig
		store  string // empty means ineligible
		shared bool
	}{
		{"boot disk on cloudinit-named storage", VMConfig{"scsi0": shared}, "shared-cloudinit", true},
		{"ordinary disk with cloudinit in volume name", VMConfig{"scsi0": local}, "none-local", false},
		{"generated CD is not a data disk", VMConfig{"scsi0": shared, "ide2": generated}, "shared-cloudinit", true},
		{"generated CD alone", VMConfig{"ide2": generated}, "", false},
		{"local data beside shared boot", VMConfig{"scsi0": "shared-media:7/root.raw", "scsi1": local}, "", false},
		{"local seed CD after a seed-like disk name", VMConfig{"scsi0": "shared-media:7/root.raw", "scsi1": "shared-media:7/cloudinit-data.raw", "sata0": "none-local:iso/pcseed-7-a.iso,media=cdrom"}, "", false},
		{"shared seed CD beside local disk", VMConfig{"scsi0": local, "ide2": "shared-media:iso/pcseed-7-a.iso,media=cdrom"}, "none-local", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores, shared, err := s.ProtectableDisks(context.Background(), &ClusterResource{VMID: 7}, tc.cfg)
			if tc.store == "" {
				if err == nil {
					t.Fatalf("accepted: stores=%v shared=%v", stores, shared)
				}
			} else if err != nil || shared != tc.shared || !maps.Equal(stores, map[string]bool{tc.store: true}) {
				t.Fatalf("stores=%v shared=%v err=%v", stores, shared, err)
			}
		})
	}
}

func TestObservationSharedDisksMediaIdentity(t *testing.T) {
	s := haMediaService(t)
	for _, tc := range []struct {
		name, slot string
		value      any
		want       bool
	}{
		{"empty CD", "ide2", "none,media=cdrom", true},
		{"shared CD", "ide2", "shared-media:iso/boot.iso,media=cdrom", true},
		{"shared EFI", "efidisk0", "shared-media:7/efi.raw", true},
		{"shared TPM", "tpmstate0", "shared-media:7/tpm.raw", true},
		{"mixed data disk", "scsi1", "none-local:vm-7-cloudinit-data,size=1G", false},
		{"generated CD on local storage", "ide2", "none-local:vm-7-cloudinit,media=cdrom", false},
		{"referenced CD on local storage", "ide2", "none-local:iso/pcseed-7-a.iso,media=cdrom", false},
		{"EFI on local storage", "efidisk0", "none-local:vm-7-disk-1", false},
		{"TPM on local storage", "tpmstate0", "none-local:vm-7-disk-2", false},
		{"TPM absent from second node", "tpmstate0", "one-node:vm-7-disk-2", false},
		{"unresolved CD", "ide2", "/dev/sr0,media=cdrom", false},
		{"malformed EFI", "efidisk0", 7, false},
		{"missing volume", "efidisk0", "shared-media:", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := VMConfig{"scsi0": "shared-cloudinit:vm-7-disk-0", tc.slot: tc.value}
			if got := s.observationSharedDisks(context.Background(), "a", cfg, []string{"a", "b"}); got != tc.want {
				t.Fatalf("shared=%v, want %v", got, tc.want)
			}
		})
	}
}
