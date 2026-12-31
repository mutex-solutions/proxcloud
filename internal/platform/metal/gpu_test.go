package metal

import "testing"

func gpuFixture() (GPUInventory, GPUProfile, ProfileCheck) {
	n := 0
	b := true
	i := GPUInventory{Identity: Identity{Site: "site", Serial: "host", SystemID: "system", DataMAC: "02:00:00:00:00:01", DiskSerials: []string{"disk"}, Switch: "s", SwitchPort: "p", WireVLAN: 20, ProxmoxNode: "n"}, Platform: GPUPlatform{"acme", "rack", "bios1", "bmc1", "cpu1", 2}, BIOSInterface: "redfish", RegistryRef: "registry", NoPendingChanges: &b, EvidenceRef: "inventory", Cards: []GPUCard{{"g1", "test", "abcd:0001", "0000:01:10.0", &n, "fw1"}, {"g2", "test", "abcd:0001", "0000:01:11.0", &n, "fw1"}}, Attributes: map[string]BIOSAttribute{"test_key": {Current: "a", Allowed: []string{"a", "b"}}}}
	p := GPUProfile{Name: "example", Version: 2, Platform: i.Platform, Role: "single_node_inference", CardModel: "test", CardCount: 2, PCIID: "abcd:0001", Firmware: "fw1", LinkGeneration: 4, LinkWidth: 16, FabricRequired: &b, Settings: map[string]string{"test_key": "a"}, BaselineRef: "baseline", RecoveryRef: "recovery"}
	q := ProfileCheck{Name: p.Name, Version: p.Version, InventoryRef: i.EvidenceRef, Role: p.Role, EvidenceRef: "check", Cards: []CardCheck{{"g1", "0000:01:10.0", 4, 16, "passed", "none", "registered", "proof1"}, {"g2", "0000:01:11.0", 4, 16, "passed", "none", "registered", "proof2"}}}
	return i, p, q
}

func TestGPUExactProfileAndEachCard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*GPUInventory, *GPUProfile, *ProfileCheck)
		want  string
	}{
		{"match", func(*GPUInventory, *GPUProfile, *ProfileCheck) {}, "profile_evidence_matches"},
		{"wrong BIOS", func(i *GPUInventory, _ *GPUProfile, _ *ProfileCheck) { i.Platform.BIOSVersion = "bios2" }, "platform_mismatch"},
		{"role", func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) { q.Role = "gpu_storage" }, "platform_mismatch"},
		{"IPMI", func(i *GPUInventory, _ *GPUProfile, _ *ProfileCheck) { i.BIOSInterface = "ipmi" }, "registry_unavailable"},
		{"pending unknown", func(i *GPUInventory, _ *GPUProfile, _ *ProfileCheck) { i.NoPendingChanges = nil }, "pending_or_unknown"},
		{"unrelated pending", func(i *GPUInventory, _ *GPUProfile, _ *ProfileCheck) {
			i.Attributes["extra"] = BIOSAttribute{Current: "x", Pending: "y", Allowed: []string{"x", "y"}}
		}, "pending_or_unknown"},
		{"missing registry key", func(_ *GPUInventory, p *GPUProfile, _ *ProfileCheck) { p.Settings["other"] = "a" }, "registry_mismatch"},
		{"unsupported value", func(_ *GPUInventory, p *GPUProfile, _ *ProfileCheck) { p.Settings["test_key"] = "other" }, "registry_mismatch"},
		{"diff", func(_ *GPUInventory, p *GPUProfile, _ *ProfileCheck) { p.Settings["test_key"] = "b" }, "settings_differ"},
		{"firmware", func(i *GPUInventory, _ *GPUProfile, _ *ProfileCheck) { i.Cards[1].Firmware = "fw2" }, "card_model_or_firmware_mismatch"},
		{"one wrong bus", func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) { q.Cards[1].Bus = "0000:02:10.0" }, "card_evidence_incomplete"},
		{"one weak link", func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) { q.Cards[1].LoadedWidth = 8 }, "card_evidence_incomplete"},
		{"one unregistered", func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) { q.Cards[0].Fabric = "failed" }, "card_evidence_incomplete"},
		{"skipped", func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) { q.Cards[0].Diagnostics = "skipped" }, "card_evidence_incomplete"},
		{"throttled", func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) { q.Cards[1].Throttling = "present" }, "card_evidence_incomplete"},
		{"missing card", func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) { q.Cards = q.Cards[:1] }, "card_evidence_incomplete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			i, p, q := gpuFixture()
			tc.alter(&i, &p, &q)
			if err := i.canonical(); err != nil || !p.valid() || q.canonical() != nil {
				t.Fatal("invalid fixture", err)
			}
			if got := compareProfile(i, p, q); got.Outcome != tc.want {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

// The cards decide over a delivery, not the BIOS: a value that differs, or a BMC without a registry, is no fault of a card.
func TestGPUHealthOfEachCard(t *testing.T) {
	for name, tc := range map[string]struct {
		alter func(*GPUInventory, *GPUProfile, *ProfileCheck)
		want  string
	}{
		"all pass":       {func(*GPUInventory, *GPUProfile, *ProfileCheck) {}, ""},
		"BIOS differs":   {func(_ *GPUInventory, p *GPUProfile, _ *ProfileCheck) { p.Settings["test_key"] = "b" }, ""},
		"no registry":    {func(i *GPUInventory, _ *GPUProfile, _ *ProfileCheck) { i.RegistryRef = "" }, ""},
		"other firmware": {func(i *GPUInventory, _ *GPUProfile, _ *ProfileCheck) { i.Cards[0].Firmware = "fw2" }, "card_model_or_firmware_mismatch"},
		"weak link without a registry": {func(i *GPUInventory, _ *GPUProfile, q *ProfileCheck) {
			i.RegistryRef, q.Cards[1].LoadedWidth = "", 8
		}, "g2: link_mismatch"},
		"a card that is not recorded": {func(_ *GPUInventory, _ *GPUProfile, q *ProfileCheck) {
			q.Cards = append(q.Cards, CardCheck{"g3", "0000:01:12.0", 4, 16, "passed", "none", "registered", "proof3"})
		}, "g3: missing_or_wrong_card"},
	} {
		i, p, q := gpuFixture()
		tc.alter(&i, &p, &q)
		if got := compareProfile(i, p, q).unhealthy(); got != tc.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestGPUClassificationAndDuplicateEvidence(t *testing.T) {
	i, _, q := gpuFixture()
	i.Cards = nil
	if i.canonical() == nil {
		t.Fatal("unknown is not CPU-only")
	}
	i.Cards = []GPUCard{}
	if err := i.canonical(); err != nil {
		t.Fatal(err)
	}
	for _, alter := range []func(*GPUInventory){func(i *GPUInventory) { i.Cards[1].Serial = i.Cards[0].Serial }, func(i *GPUInventory) { i.Cards[1].Bus = i.Cards[0].Bus }, func(i *GPUInventory) { i.Cards[0].NUMA = nil }} {
		i, _, _ = gpuFixture()
		alter(&i)
		if i.canonical() == nil {
			t.Fatal("accepted incomplete or duplicate inventory")
		}
	}
	q.Cards[1].EvidenceRef = q.Cards[0].EvidenceRef
	if q.canonical() == nil {
		t.Fatal("same report counted twice")
	}
}

func TestGPUProfileWithoutCards(t *testing.T) {
	no := false
	p := GPUProfile{Name: "cpu", Version: 1, Role: "cpu_only", Platform: GPUPlatform{Manufacturer: "acme", Model: "rack", BIOSVersion: "bios1", Sockets: 2}, FabricRequired: &no, Settings: map[string]string{"Power": "Per Watt (OS)"}, BaselineRef: "b", RecoveryRef: "r"}
	if !p.valid() {
		t.Fatal("refused a profile for a machine without cards")
	}
	for name, alter := range map[string]func(*GPUProfile){
		"another role":  func(p *GPUProfile) { p.Role = "gpu_storage" },
		"a card":        func(p *GPUProfile) { p.CardCount = 1 },
		"control chars": func(p *GPUProfile) { p.Settings = map[string]string{"Power": "a\nb"} },
		"empty value":   func(p *GPUProfile) { p.Settings = map[string]string{"Power": ""} },
	} {
		q := p
		if alter(&q); q.valid() {
			t.Errorf("accepted %s", name)
		}
	}
	_, g, _ := gpuFixture()
	if g.Platform.BMCVersion = ""; g.valid() {
		t.Error("accepted cards without a BMC version")
	}
}
