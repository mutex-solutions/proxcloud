package project

import (
	"maps"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestMediaInstallPlan(t *testing.T) {
	base := map[string]any{"source": map[string]any{"type": "media", "mediaId": "installer", "driversMediaId": "drivers"}, "hardware": map[string]any{"profile": "bios", "compatible": true}, "rootVolume": map[string]any{"sizeGiB": float64(20)}}
	m, err := parseMediaInstall(base)
	if err != nil || !m.Compatible || len(m.Discs) != 2 || m.Discs[1].ID != "drivers" {
		t.Fatalf("%+v %v", m, err)
	}
	for key, v := range map[string]any{"adminPass": "", "keyName": "mykey", "metadata": map[string]any{}, "userData": "data", "import": nil, "imageId": "image", "rootVolume": map[string]any{"sizeGiB": 1.5}, "hardware": map[string]any{"profile": "uefi"}, "source": map[string]any{"type": "media", "mediaId": "installer", "volume": "untrusted"}} {
		bad := maps.Clone(base)
		bad[key] = v
		if _, err := parseMediaInstall(bad); err == nil {
			t.Errorf("accepted %s", key)
		}
	}
	if m, err := parseMediaInstall(map[string]any{"imageId": "unchanged"}); m != nil || err != nil {
		t.Fatal("intercepted template")
	}
	if (&Handler{}).mediaInstallAvailable(t.Context(), &externalservice.ExternalService{}) {
		t.Fatal("advertised unwired install")
	}
}

func TestMediaInstallPlacement(t *testing.T) {
	profile := externalservice.PVEStorageProfile{Storages: map[string]string{"*": "disk"}}
	caps := map[string]pve.StorageCapability{"disk": {Nodes: map[string]pve.StorageNodeState{"a": {Active: true}, "b": {Active: true}, "c": {Active: false}}}}
	nodes := map[string]bool{"b": true, "c": true}
	pl, err := installPlacement(profile, caps, nodes)
	if err != nil || len(pl.allowed) != 1 || !pl.allowed["b"] {
		t.Fatalf("%+v %v", pl, err)
	}
	profile.NoBootDisk = true
	if _, err := installPlacement(profile, caps, nodes); err == nil {
		t.Fatal("non-boot profile")
	}
}
