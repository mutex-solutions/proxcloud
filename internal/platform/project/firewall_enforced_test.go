package project

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Rule A9, the tenant's half: the service a project's console reads says whether the site's firewall enforces, as
// the services sync last read it. The reason names nodes and never rides along; a provider no sync has read, and a
// provider of another kind, carry no flag.
func TestFirewallStateInTheServiceDTO(t *testing.T) {
	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	pve := func(state any) *externalservice.ExternalService {
		cfg := map[string]any{"provider": "proxmox"}
		if state != nil {
			cfg["firewallEnforced"] = state
		}
		return &externalservice.ExternalService{ID: "pve", Type: "CLOUD", Status: externalservice.StatusPublic, Config: cfg}
	}
	off := externalservice.PVEFirewallEnforced{OK: false, Reason: "node pve3 runs the legacy iptables firewall", At: at}
	for name, tc := range map[string]struct {
		es   *externalservice.ExternalService
		want string // "" = no flag
	}{
		"not enforcing":        {pve(off), `{"at":"2026-11-30T10:00:00Z","ok":false}`},
		"enforcing":            {pve(externalservice.PVEFirewallEnforced{OK: true, At: at}), `{"at":"2026-11-30T10:00:00Z","ok":true}`},
		"as stored (a map)":    {pve(map[string]any{"ok": false, "reason": "x", "at": "2026-11-30T10:00:00Z"}), `{"at":"2026-11-30T10:00:00Z","ok":false}`},
		"never read":           {pve(nil), ""},
		"a state with no time": {pve(map[string]any{"ok": true}), ""},
		"another kind of provider": {&externalservice.ExternalService{ID: "s3", Type: "CLOUD", Config: map[string]any{
			"provider": "ceph-s3", "firewallEnforced": off}}, ""},
	} {
		dto := externalServiceDto(tc.es)
		flag, has := dto["firewallEnforced"]
		if tc.want == "" {
			if has {
				t.Errorf("%s: the service carries %v", name, flag)
			}
			continue
		}
		if got, _ := json.Marshal(flag); string(got) != tc.want {
			t.Errorf("%s: firewallEnforced = %s, want %s", name, got, tc.want)
		}
		if all, _ := json.Marshal(dto); strings.Contains(string(all), "pve3") || strings.Contains(string(all), "reason") {
			t.Errorf("%s: the reason reached the tenant: %s", name, all)
		}
	}
}
