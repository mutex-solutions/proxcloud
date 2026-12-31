package metal

import (
	"strings"
	"testing"
	"time"
)

func TestQualificationDrift(t *testing.T) {
	booted := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
	setup := func() Setup {
		return Setup{Wiring: Wiring{Site: "s", ServiceID: "pve-1", Bridge: "vmbr9", MTU: 1450, PortTemplate: "debian-13", PortStorage: "local"},
			ProviderRevision: "r1", ClusterCA: "ca1", BridgeConfig: map[string]string{"bridge_ports": "eno2"}, BridgeOptionsMAC: "m1",
			Packages: map[string]string{"pve-manager": "9.3.1"}, BootedAt: booted}
	}
	for name, tc := range map[string]struct {
		change func(*Setup)
		want   string
	}{
		"same":           {func(*Setup) {}, ""},
		"uptime jitter":  {func(s *Setup) { s.BootedAt = s.BootedAt.Add(2 * time.Second) }, ""},
		"provider":       {func(s *Setup) { s.ProviderRevision = "r2" }, "provider"},
		"other cluster":  {func(s *Setup) { s.ClusterCA = "ca2" }, "provider"},
		"site bridge":    {func(s *Setup) { s.Wiring.Bridge = "vmbr8" }, "site file"},
		"site MTU":       {func(s *Setup) { s.MTU = 1400 }, "site file"},
		"bridge port":    {func(s *Setup) { s.BridgeConfig["bridge_ports"] = "eno3" }, "wire bridge"},
		"bridge hook":    {func(s *Setup) { s.BridgeOptionsMAC = "m2" }, "wire bridge"},
		"bridge is gone": {func(s *Setup) { s.BridgeConfig = nil }, "wire bridge"},
		"packages":       {func(s *Setup) { s.Packages["proxmox-firewall"] = "1.2.8" }, "packages"},
		"restart":        {func(s *Setup) { s.BootedAt = booted.Add(time.Minute) }, "restarted"},
		"clock was set":  {func(s *Setup) { s.BootedAt = booted.Add(-time.Minute) }, "restarted"},
	} {
		now := setup()
		tc.change(&now)
		if got := setup().Drift(now); (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}
