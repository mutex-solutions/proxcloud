package project

import (
	"maps"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestMediaInstallPlan(t *testing.T) {
	base := map[string]any{"source": map[string]any{"type": "media", "mediaId": "installer", "driversMediaId": "drivers"}, "hardware": map[string]any{"profile": "bios", "compatible": true}, "rootVolume": map[string]any{"sizeGiB": float64(20)}}
	m, err := parseMediaInstall(base)
	if err != nil || !m.Compatible || len(m.Discs) != 2 || m.Discs[1].ID != "drivers" {
		t.Fatalf("%+v %v", m, err)
	}
	for key, v := range map[string]any{"adminPass": "", "keyName": "mykey", "metadata": map[string]any{}, "userData": "data", "import": nil, "imageId": "image", "rootVolume": map[string]any{"sizeGiB": 1.5}, "hardware": map[string]any{"profile": "custom"}, "source": map[string]any{"type": "media", "mediaId": "installer", "volume": "untrusted"}} {
		bad := maps.Clone(base)
		bad[key] = v
		if _, err := parseMediaInstall(bad); err == nil {
			t.Errorf("accepted %s", key)
		}
	}
	if m, err := parseMediaInstall(map[string]any{"imageId": "unchanged"}); m != nil || err != nil {
		t.Fatal("intercepted template")
	}
	if len((&Handler{}).mediaInstallHardware(t.Context(), &externalservice.ExternalService{})) != 0 {
		t.Fatal("advertised unwired install")
	}
}

func TestMediaInstallFirmwareQuota(t *testing.T) {
	for profile, extra := range map[string]int{"bios": 0, "uefi": 1, "windows11": 2} {
		source := map[string]any{"type": "media", "mediaId": "installer"}
		hw := map[string]any{"profile": profile}
		data := map[string]any{"hardware": hw, "rootVolume": map[string]any{"sizeGiB": 64}, "source": source}
		m, err := parseMediaInstall(data)
		if err != nil || m.Profile != profile || m.Compatible != (profile == "windows11") {
			t.Fatalf("%v: %+v %v", profile, m, err)
		}
		if profile == "windows11" {
			hw["compatible"] = false
			if _, err := parseMediaInstall(data); err == nil {
				t.Fatal("SCSI without drivers")
			}
			source["driversMediaId"] = "drivers"
			if _, err := parseMediaInstall(data); err != nil {
				t.Fatal(err)
			}
		}
		req := pve.CreateServerReq{Install: m, TargetNode: "n", Spec: pve.ServerSpec{VCPUs: 2, RAMMb: 4096, DiskGb: 64}}
		plan := pveServerPlan{Req: req, ReservationID: "hold"}
		now := time.Now()
		hold := PVEReservation{ID: "hold", ServiceID: "svc", ProjectID: "p", Node: "n", DiskGb: 64 + extra, Servers: 1, VCPUs: 2, RAMMb: 4096, ExpiresAt: now.Add(time.Hour)}
		if !installHoldOK(hold, plan, "svc", "p", now) || installHoldOK(hold, plan, "other", "p", now) || installHoldOK(hold, plan, "svc", "p", hold.ExpiresAt) {
			t.Fatal("reservation identity or expiry")
		}
		hold.DiskGb--
		if installHoldOK(hold, plan, "svc", "p", now) {
			t.Fatal("undersized reservation")
		}
		server := cloud.CloudResource{Type: cloud.TypeServer, ServiceID: "svc", ExternalID: "101", Data: map[string]any{"server": map[string]any{"source": map[string]any{"type": "media", "profile": profile}, "flavor": map[string]any{"disk": 64}}}}
		vol := cloud.CloudResource{Type: cloud.TypeVolume, ServiceID: "svc", Data: map[string]any{"volume": map[string]any{"vmid": 101, "size": 64}}}
		for _, rows := range [][]cloud.CloudResource{{server}, {server, vol}} {
			if got := pveUsageOf(rows, "svc").DiskGb; got != 64+extra {
				t.Fatalf("%s usage %d", profile, got)
			}
		}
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

func TestMediaInstallActionContract(t *testing.T) {
	for _, tc := range []struct {
		action string
		data   map[string]any
		valid  bool
	}{
		{"ATTACH_MEDIA", map[string]any{"mediaId": "id", "slot": "sata4"}, true},
		{"ATTACH_MEDIA", map[string]any{"mediaId": "id", "slot": "ide2"}, false},
		{"ATTACH_MEDIA", map[string]any{"volume": "store:iso/other.iso", "slot": "sata4"}, false},
		{"BOOT_FROM_MEDIA", nil, true},
		{"EJECT_MEDIA", map[string]any{}, true},
		{"EJECT_MEDIA", map[string]any{"slot": "ide2"}, false},
		{"SET_GUEST_AGENT", map[string]any{"installed": "false"}, false},
		{"SET_GUEST_AGENT", map[string]any{"installed": false}, true},
	} {
		if change, err := parseMediaChange(tc.action, "server", tc.data); (err == nil) != tc.valid || change.ServerID != "server" {
			t.Fatalf("%+v: %+v %v", tc, change, err)
		}
	}
}
