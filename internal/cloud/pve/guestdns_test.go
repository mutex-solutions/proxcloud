package pve

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestCreateServerGuestDNS(t *testing.T) {
	const dns = "192.0.2.53 192.0.2.3"
	const templateDNS = "198.51.100.9 198.51.100.3"
	for _, tc := range []struct {
		name, template, wantConfig, wantSeed string
		useFallback, static, appliance       bool
		wantRules                            []string
	}{
		{"unset", "", "", "1.1.1.1 2606:4700:4700::1111", false, true, false, []string{"1.1.1.1"}},
		{"fallback", "", dns, dns, true, true, false, strings.Fields(dns)},
		{"template wins", templateDNS, templateDNS, templateDNS, true, true, false, strings.Fields(templateDNS)},
		{"DHCP unchanged", "", "", "", true, false, false, []string{"10.121.2.1"}},
		{"DHCP with template unchanged", templateDNS, templateDNS, "", true, false, false, []string{"10.121.2.1"}},
		{"appliance fallback", "", dns, dns, true, true, true, nil},
		{"appliance template wins", templateDNS, templateDNS, templateDNS, true, true, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s := newSandboxFake(t)
			if tc.useFallback {
				s.guestDNS = strings.Fields(dns)
			}
			bridge := "vtenant"
			if !tc.static {
				bridge = "vdhcp"
			}
			tpl := egressVM(f, 9000, bridge)
			tpl.pool = "pc-templates"
			if tc.template != "" {
				tpl.cfg["nameserver"] = tc.template
			}
			req := CreateServerReq{ProjectID: "p1", Name: "web", TemplateVMID: 9000, TemplateNode: "pve1",
				Spec: ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, EgressDeny: !tc.appliance}
			if tc.static {
				req.AssignIP = func(context.Context, int) (string, int, string, error) { return "10.100.0.9", 24, "10.100.0.1", nil }
			}
			if tc.appliance {
				req.LoadBalancerID = "lb1"
			}
			seedChecked := false
			req.Seed = func(ctx context.Context, node string, id int, _ string) error {
				// Even the native drive reads the same VM parameter. Verify it before first boot,
				// and exercise the lookup and renderer used by both NoCloud URL and ISO seeds.
				cfg, err := s.C.GetVMConfig(ctx, node, id)
				if err != nil {
					return err
				}
				if value, present := cfg["nameserver"]; present != (tc.wantConfig != "") || (present && value != tc.wantConfig) {
					t.Errorf("cloud-init nameserver before boot = %v (present: %t), want %q", value, present, tc.wantConfig)
				}
				dns, err := s.C.SeedDNS(ctx, node, cfg)
				if err != nil {
					return err
				}
				raw, err := RenderNetworkConfig(cfg, dns)
				if err != nil {
					return err
				}
				if !tc.static {
					if raw != "" {
						t.Errorf("plain DHCP network config = %q, want absent", raw)
					}
				} else {
					var payload struct {
						Config []struct {
							Type    string
							Address []string
						}
					}
					if err := json.Unmarshal([]byte(raw), &payload); err != nil {
						return err
					}
					last := payload.Config[len(payload.Config)-1]
					if last.Type != "nameserver" || !slices.Equal(last.Address, strings.Fields(tc.wantSeed)) {
						t.Errorf("seed nameserver = %+v, want %q", last, tc.wantSeed)
					}
				}
				seedChecked = true
				return nil
			}
			cr, err := s.CreateServer(t.Context(), req)
			if err != nil || !seedChecked {
				t.Fatalf("create: %v, seed reached: %t", err, seedChecked)
			}
			id, _ := strconv.Atoi(cr.ExternalID)
			vm := f.vms[id]
			var wantRules []string
			for _, ip := range tc.wantRules {
				wantRules = append(wantRules, "tcp "+ip, "udp "+ip)
			}
			slices.Sort(wantRules)
			if got := dnsOpen(vm); !slices.Equal(got, wantRules) {
				t.Errorf("DNS policy = %v, want %v", got, wantRules)
			}
			// A provider edit must not retarget traffic for guests that have already been provisioned.
			if req.EgressDeny {
				s.guestDNS = []string{"203.0.113.25"}
				if state, err := s.ReadEgress(t.Context(), "pve1", id); err != nil || !state.Enforced || !state.RulesMatch {
					t.Errorf("egress after provider edit = %+v, err = %v", state, err)
				}
			}
		})
	}
}
