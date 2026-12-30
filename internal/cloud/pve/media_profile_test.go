package pve

import (
	"maps"
	"math"
	"slices"
	"testing"
)

func TestMediaProfileQualification(t *testing.T) {
	if len(mediaQualifiedHardware) != 0 {
		t.Fatal("no physical profile results have been recorded")
	}
	s, _, req := installFake(t, &buildCluster{}, fakeRoutes{})
	build := MediaBuild{"test", "only", "fake"}
	checks := []MediaNodeCheck{{Node: "pve1", Build: build}}
	s.MediaProfiles = MediaProfiles{BIOS: true, UEFI: true, Windows: true}
	boot := map[string]bool{"pve1": true}
	req.Install.Profile = MediaUEFI
	if err := req.SourceOK(t.Context()); err == nil {
		t.Fatal("S6 alone enabled UEFI")
	}
	mediaQualifiedHardware[build][MediaHardware{MediaUEFI, false}] = true
	if err := req.SourceOK(t.Context()); err != nil {
		t.Fatal(err)
	}
	req.Install.Compatible = true
	if err := req.SourceOK(t.Context()); err == nil {
		t.Fatal("unqualified SATA")
	}
	if got := s.InstallHardware(checks, boot); len(got) != 3 || !slices.Contains(got, MediaHardware{MediaUEFI, false}) {
		t.Fatalf("%v", got)
	}
	checks[0].Build.RepoID = "upgraded"
	if got := s.InstallHardware(checks, boot); len(got) != 0 {
		t.Fatalf("upgraded: %v", got)
	}
	checks[0].Build = build
	checks[0].Problem = "offline"
	if got := s.InstallHardware(checks, boot); len(got) != 0 {
		t.Fatalf("offline: %v", got)
	}
	s.MediaProfiles.UEFI = false
	req.Install.Compatible = false
	if err := req.SourceOK(t.Context()); err == nil {
		t.Fatal("closed profile")
	}
}

func TestMediaProfileStateOwnershipAndRecovery(t *testing.T) {
	for _, profile := range []string{MediaUEFI, MediaWindows} {
		m := &MediaInstall{Profile: profile, Compatible: true, ServerID: testServerID, Discs: []InstallDisc{{Volume: testDisc}, {Volume: "media:iso/drivers.iso"}}}
		if _, err := m.DiskDemand(math.MaxInt64 >> 30); err == nil {
			t.Fatal("state overflows hold")
		}
		params := map[string]string{}
		m.firmware(params, "disk")
		m.configure(params)
		if params["bios"] != "ovmf" || params["boot"] != "order=sata4;sata0" || params["sata5"] != "media:iso/drivers.iso,media=cdrom" || (params["tpmstate0"] != "") != (profile == MediaWindows) {
			t.Fatalf("%v", params)
		}
		cfg := mediaConfigFixture()
		cfg["tags"] = (CreateServerReq{Install: m}).vmTags()
		cfg["bios"] = "ovmf"
		cfg["efidisk0"] = "disk:vm-500-disk-1,efitype=4m,pre-enrolled-keys=0,size=4M"
		if profile == MediaWindows {
			cfg["ostype"] = "win11"
			cfg["efidisk0"] = "disk:vm-500-disk-1,efitype=4m,pre-enrolled-keys=1,size=4M"
			cfg["tpmstate0"] = "disk:vm-500-disk-2,version=v2.0,size=4M"
		}
		if msg := mediaRestoreConflict(cfg, cfg); msg != "" {
			t.Fatal(msg)
		}
		if _, _, gb := RestoreDemandOver(0, 0, 20, cfg); gb != MediaStateGiB(profile) {
			t.Fatalf("delta %d", gb)
		}
		if _, _, gb := RestoreDemand(cfg, cfg); gb != 0 {
			t.Fatalf("double charge %d", gb)
		}
		if len(ParseDisks(cfg)) != 1 || len(diskIdentity(cfg)) != 1+MediaStateGiB(profile) {
			t.Fatalf("firmware is not a movable disk: %v", cfg)
		}
		for _, bad := range []string{"", cfg.Str("efidisk0") + ",pre-enrolled-keys=0", "disk:vm-500-disk-0,efitype=4m,size=4M", "disk:vm-500-disk-1,efitype=4m,size=2G"} {
			copy := maps.Clone(cfg)
			copy["efidisk0"] = bad
			if msg := mediaRestoreConflict(cfg, copy); msg == "" {
				t.Fatalf("accepted %s", bad)
			}
		}
		s := (&buildCluster{}).service(t, fakeRoutes{"GET /api2/json/nodes/pve1/storage/disk/content": say(`{"data":[{"vmid":500,"content":"images","volid":"disk:vm-500-disk-1","size":4194304},{"vmid":500,"content":"images","volid":"disk:vm-500-disk-2","size":4194304}]}`)})
		if err := s.verifyInstalledState(t.Context(), "pve1", 500, cfg); err != nil {
			t.Fatal(err)
		}
		if err := s.verifyInstalledState(t.Context(), "pve1", 501, cfg); err == nil {
			t.Fatal("foreign EFI owner")
		}
		srv := ServerData(ClusterResource{Tags: cfg.Str("tags")}, nil, nil)["server"].(map[string]any)
		if srv["source"].(map[string]any)["profile"] != profile {
			t.Fatal("profile lost")
		}
	}
}
