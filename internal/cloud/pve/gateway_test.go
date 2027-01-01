package pve

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

const testGatewayVNet = "xfw12345"

var testGatewayRules = []FirewallRule{
	{Type: "in", Action: "ACCEPT", Iface: "net0", Source: "192.0.2.0/24", Enable: 1, Comment: "proxcloud:gateway"},
	{Type: "out", Action: "ACCEPT", Iface: "net0", Dest: "192.0.2.0/24", Enable: 1, Comment: "proxcloud:gateway"},
	{Type: "out", Action: "DROP", Iface: "net0", Enable: 1, Comment: "proxcloud:gateway"},
}

func TestGatewayFirewallRepair(t *testing.T) {
	f, s := newSandboxFake(t)
	vm := egressVM(f, 101, testGatewayVNet)
	vm.tags, vm.cfg["tags"] = TagGateway, TagGateway
	vm.cfg["net1"] = "virtio,bridge=vtenant,firewall=1"
	group := FirewallRule{Type: "group", Action: "gexample", Enable: 1}
	foreign := FirewallRule{Type: "in", Action: "ACCEPT", Iface: "net1", Enable: 1, Comment: "operator rule"}
	wrong := testGatewayRules[1]
	wrong.Dest = "203.0.113.0/24"
	vm.rules = []FirewallRule{group, testGatewayRules[2], foreign, wrong, testGatewayRules[2]}
	vm.sets["ipfilter-net0"] = []IPSet{{CIDR: "192.0.2.1"}}
	vm.sets["ipfilter-net1"] = []IPSet{{CIDR: "198.51.100.10"}}

	if err := s.SecureVM(t.Context(), "pve1", 101); err != nil {
		t.Fatal(err)
	}
	group.Iface = "net1"
	want := append(slices.Clone(testGatewayRules), group, foreign)
	if !slices.Equal(vm.rules, want) {
		t.Fatalf("rules: %+v, want %+v", vm.rules, want)
	}
	if got := cidrsOf(vm.sets["ipfilter-net0"]); !slices.Equal(got, []string{"0.0.0.0/1", "128.0.0.0/1"}) {
		t.Fatalf("private filter: %v", got)
	}
	if got := cidrsOf(vm.sets["ipfilter-net1"]); !slices.Equal(got, []string{"198.51.100.10"}) {
		t.Fatalf("public filter: %v", got)
	}
	f.writes = nil
	if err := s.secureGateway(t.Context(), "pve1", 101, vm.cfg); err != nil || len(f.writes) != 0 {
		t.Fatalf("repair with no drift: %v, writes %v", err, f.writes)
	}
}

func TestGatewayFirewallStopsBeforeOpening(t *testing.T) {
	for _, step := range []string{"POST rules", "PUT rules/3"} {
		t.Run(step, func(t *testing.T) {
			f, s := newSandboxFake(t)
			vm := egressVM(f, 101, testGatewayVNet)
			vm.cfg["tags"] = TagGateway
			vm.rules = []FirewallRule{{Type: "group", Action: "gexample", Enable: 1}}
			f.fail = func(method, path string) bool {
				_, suffix, _ := strings.Cut(path, "/firewall/")
				return method+" "+suffix == step
			}
			if err := s.secureGateway(t.Context(), "pve1", 101, vm.cfg); err == nil || len(vm.sets) != 0 {
				t.Fatalf("err: %v, filters: %+v", err, vm.sets)
			}
		})
	}
}

func TestGatewayGroupAndEgressActions(t *testing.T) {
	f, s := newSandboxFake(t)
	vm := egressVM(f, 101, testGatewayVNet)
	vm.tags, vm.cfg["tags"] = TagGateway, TagGateway
	vm.rules = slices.Clone(testGatewayRules)
	f.groups["gexample"], f.grpNote["gexample"] = []FirewallRule{}, "st:p1:example"
	if _, err := s.EgressTarget(t.Context(), "p1", "101"); err == nil || !strings.Contains(err.Error(), "A gateway server filters by itself") {
		t.Fatalf("egress target: %v", err)
	}
	if err := s.AttachSecurityGroup(t.Context(), "p1", "101", "gexample"); err != nil {
		t.Fatal(err)
	}
	if got := vm.rules[0]; got.Type != "group" || got.Iface != "net1" || got.Enable != 1 {
		t.Fatalf("group: %+v", got)
	}
	if err := s.DetachSecurityGroup(t.Context(), "p1", "101", "gexample"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(vm.rules, testGatewayRules) {
		t.Fatalf("detach touched non-group rules: %+v", vm.rules)
	}
	// The status of the VM does not show the tag yet: the config says that it is a gateway.
	vm.tags = ""
	if err := s.AttachSecurityGroup(t.Context(), "p1", "101", "gexample"); err != nil || vm.rules[0].Type != "group" || vm.rules[0].Iface != "net1" {
		t.Fatalf("role in the config only: %v, rules %+v", err, vm.rules)
	}
	// The number of a deleted gateway belongs to another server now.
	f.writes = nil
	stale := WithGatewayRow(t.Context(), &cloud.CloudResource{ExternalID: "101", Data: map[string]any{vmUUIDKey: "old-uuid", "server": map[string]any{"gateway": true}}})
	for _, tags := range []string{"", TagGateway} {
		vm.tags, vm.cfg["tags"] = tags, tags
		for _, write := range []func(context.Context, string, string, string) error{s.AttachSecurityGroup, s.DetachSecurityGroup} {
			wantConflict(t, write(stale, "p1", "101", "gexample"), "The server identity changed; reload the page")
		}
	}
	if len(f.writes) != 0 {
		t.Fatalf("writes to the next server of the number: %v", f.writes)
	}
	if _, err := s.EgressTarget(t.Context(), "other", "101"); err == nil || !strings.Contains(err.Error(), "not in this project") {
		t.Fatalf("other project's egress target: %v", err)
	}
	if err := s.AttachSecurityGroup(t.Context(), "other", "101", "gexample"); err == nil || len(f.writes) != 0 {
		t.Fatalf("other project's group write: %v, writes %v", err, f.writes)
	}
}

func TestServerFromGatewayImageHasNoGatewayRole(t *testing.T) {
	f, s := newSandboxFake(t)
	image := egressVM(f, 9000, testGatewayVNet)
	image.template, image.tags, image.cfg["tags"] = true, TagGateway, TagGateway
	image.rules = slices.Clone(testGatewayRules)
	srcConfig := image.cfg
	_, params, del, err := new(ImageCreateState).cleanImage(srcConfig)
	if err != nil || !slices.Contains(del, "tags") || HasTag(params["tags"], TagGateway) {
		t.Fatalf("image cleanup: %v, %v, %v", params, del, err)
	}
	// Simulate even a clone carrying the old tag, rules and permissive filter.
	f.onClone = func() { f.vms[210].sets["ipfilter-net0"] = []IPSet{{CIDR: "0.0.0.0/1"}, {CIDR: "128.0.0.0/1"}} }
	req := CreateServerReq{ProjectID: "p1", Name: "client", TemplateVMID: 9000, TemplateNode: "pve1", Bridge: testGatewayVNet,
		Spec: ServerSpec{Slug: "s", VCPUs: 1, RAMMb: 512}, AssignIP: func(context.Context, int) (string, int, string, error) {
			return "192.0.2.10", 24, "192.0.2.1", nil
		}}
	row, err := s.CreateServer(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.Atoi(row.ExternalID)
	vm := f.vms[id]
	if HasTag(vm.cfg.Str("tags"), TagGateway) || row.Data["server"].(map[string]any)["gateway"] != nil || len(vm.rules) != 0 ||
		!slices.Equal(cidrsOf(vm.sets["ipfilter-net0"]), []string{"192.0.2.10"}) || vm.cfg.Str("ipconfig0") != "ip=192.0.2.10/24,gw=192.0.2.1" {
		t.Fatalf("client config: %+v, rules %+v, filters %+v", vm.cfg, vm.rules, vm.sets)
	}
	b, err := json.Marshal(req)
	if err != nil || strings.Contains(string(b), `"Gateway"`) {
		t.Fatalf("ordinary job plan should omit Gateway: %s, %v", b, err)
	}
}
