package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func mustNetwork(t *testing.T, body string) *Network {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	n, err := NetworkFromData(v)
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return n
}

// The resolvers an allow list with a domain opens answer lookups and nothing else: port 53, UDP and TCP. Without
// the ports an allow list that names one domain also opens 8.8.8.8:443.
func TestAllowListResolversArePort53Only(t *testing.T) {
	want := []any{map[string]any{"ports": []any{
		map[string]any{"port": "53", "protocol": "UDP"}, map[string]any{"port": "53", "protocol": "TCP"},
	}}}
	for name, tc := range map[string]struct {
		n         *Network
		resolvers []string
	}{
		"default resolver": {&Network{DenyOut: []string{"0.0.0.0/0"}, AllowOut: []string{"example.com"}}, []string{"8.8.8.8/32"}},
		"named resolvers":  {&Network{DenyOut: []string{"0.0.0.0/0"}, AllowOut: []string{"*.example.com"}, DNSServers: &[]string{"1.1.1.1", "9.9.9.9"}}, []string{"1.1.1.1/32", "9.9.9.9/32"}},
		"native switch":    {mustNetwork(t, `{"allowInternet":false,"allowOut":["example.com"]}`), []string{"8.8.8.8/32"}},
	} {
		p, err := BuildEgressPolicy("sb-p1", "sbx-00000001", LabelSandboxID, SandboxOwner("uid-1"), tc.n)
		if err != nil {
			t.Fatal(name, err)
		}
		found := map[string]bool{}
		for _, r := range dig(p, "spec", "egress").([]any) {
			rule := r.(map[string]any)
			set, _ := rule["toCIDRSet"].([]any)
			for _, c := range set {
				cidr := str(c.(map[string]any)["cidr"])
				for _, res := range tc.resolvers {
					if cidr != res {
						continue
					}
					found[res] = true
					if !reflect.DeepEqual(rule["toPorts"], want) {
						t.Errorf("%s: the rule that opens resolver %s must carry port 53 UDP and TCP only, got toPorts %v", name, res, rule["toPorts"])
					}
				}
			}
		}
		if len(found) != len(tc.resolvers) {
			t.Errorf("%s: resolvers %v, found %v", name, tc.resolvers, found)
		}
	}
	// No domain, no resolver: an allow list by address opens nothing but its addresses and the cluster DNS.
	b, _ := json.Marshal(mustPolicy(t, &Network{DenyOut: []string{"0.0.0.0/0"}, AllowOut: []string{"1.2.3.4"}}))
	if strings.Contains(string(b), "8.8.8.8") {
		t.Errorf("an allow list without a domain must not open a resolver: %s", b)
	}
}

func mustPolicy(t *testing.T, n *Network) map[string]any {
	t.Helper()
	p, err := BuildEgressPolicy("sb-p1", "sbx-00000001", LabelSandboxID, SandboxOwner("uid-1"), n)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The native block: what it accepts, what it refuses, and that it is stored and rendered as the SDK form.
func TestNativeNetworkBlock(t *testing.T) {
	if n, err := NetworkFromData(nil); n != nil || err != nil {
		t.Errorf("no block = no policy: %v, %v", n, err)
	}
	// Refused, never ignored: a field that is not known, a block that is not an object.
	for _, bad := range []string{`{"allowInternt":false}`, `{"allow":["1.1.1.1"]}`, `{"rules":{}}`, `"none"`, `[]`, `false`} {
		var v any
		_ = json.Unmarshal([]byte(bad), &v)
		if n, err := NetworkFromData(v); err == nil {
			t.Errorf("%s must be refused, got %+v", bad, n)
		}
	}
	if _, err := SpecFromData("p1", map[string]any{"template": "python", "network": map[string]any{"allowInternt": false}}); err == nil {
		t.Error("a create with a misspelt network field must be refused, not started with the open internet")
	}
	if s, err := SpecFromData("p1", map[string]any{"template": "python", "network": map[string]any{"allowInternet": false}}); err != nil || s.Network.AllowsInternet() {
		t.Errorf("a create with allowInternet false has no internet: %+v, %v", s.Network, err)
	}

	// allowInternet false is the allow-list mode: the same policy and the same stored text as the SDK's form.
	for native, sdk := range map[string]*Network{
		`{"allowInternet":false}`: {DenyOut: []string{"0.0.0.0/0"}},
		`{"allowInternet":false,"allowOut":["1.2.3.4","*.example.com"]}`:       {AllowOut: []string{"1.2.3.4", "*.example.com"}, DenyOut: []string{"0.0.0.0/0"}},
		`{"allowInternet":false,"denyOut":["0.0.0.0/0"]}`:                      {DenyOut: []string{"0.0.0.0/0"}},
		`{"allowInternet":true,"denyOut":["10.9.0.0/16"]}`:                     {DenyOut: []string{"10.9.0.0/16"}},
		`{"allowOut":["1.2.3.4"],"denyOut":["1.0.0.0/8"]}`:                     {AllowOut: []string{"1.2.3.4"}, DenyOut: []string{"1.0.0.0/8"}},
		`{"allowInternet":false,"allowOut":["a.io"],"dnsServers":["1.1.1.1"]}`: {AllowOut: []string{"a.io"}, DenyOut: []string{"0.0.0.0/0"}, DNSServers: &[]string{"1.1.1.1"}},
	} {
		n := mustNetwork(t, native)
		if err := n.Validate(); err != nil {
			t.Errorf("%s: %v", native, err)
			continue
		}
		if !reflect.DeepEqual(mustPolicy(t, n), mustPolicy(t, sdk)) {
			t.Errorf("%s renders another policy than the SDK form %+v", native, sdk)
		}
		if got, want := n.stored(), sdk.stored(); got != want {
			t.Errorf("%s is stored as %s, the SDK form as %s", native, got, want)
		}
		// The read gives back what a create takes: the same policy again.
		back, err := NetworkFromData(n.View())
		if err != nil || !reflect.DeepEqual(mustPolicy(t, back), mustPolicy(t, sdk)) {
			t.Errorf("%s: its read %v does not render the same policy (%v)", native, n.View(), err)
		}
	}
	if v := mustNetwork(t, `{"allowInternet":false,"allowOut":["1.2.3.4"]}`).View(); v["allowInternet"] != false || len(v["denyOut"].([]any)) != 0 || len(v["allowOut"].([]any)) != 1 {
		t.Errorf("read of an allow list: %v", v)
	}

	// What the policy cannot carry is refused on the native path, never stored: a deny beside an allow list (the
	// allowOut that contains it wins, so 8.8.8.8 would be shown as blocked and be reachable), and a domain as the
	// exception to a deny list (a deny has exceptions by address only).
	for _, bad := range []string{
		`{"allowInternet":false,"allowOut":["8.0.0.0/8"],"denyOut":["8.8.8.8"]}`,
		`{"allowOut":["8.0.0.0/8"],"denyOut":["0.0.0.0/0","8.8.8.8"]}`,
		`{"allowInternet":false,"denyOut":["10.9.0.0/16"]}`,
		`{"allowOut":["example.com"],"denyOut":["1.0.0.0/8"]}`,
		`{"allowInternet":true,"allowOut":["1.2.3.4","*.example.com"],"denyOut":["1.0.0.0/8"]}`,
	} {
		var v any
		_ = json.Unmarshal([]byte(bad), &v)
		if n, err := NetworkFromData(v); err == nil {
			t.Errorf("%s names a rule the policy does not carry and must be refused, got %+v", bad, n)
		}
	}
	// A domain on the open internet with no deny list is true as stored (reachable), and stays accepted.
	mustNetwork(t, `{"allowOut":["example.com"]}`)
	// The SDK path and a stored policy are read as before: a resume must not fail on what a sandbox already holds.
	for _, sdk := range []*Network{
		{AllowOut: []string{"8.0.0.0/8"}, DenyOut: []string{"0.0.0.0/0", "8.8.8.8"}},
		{AllowOut: []string{"example.com"}, DenyOut: []string{"1.0.0.0/8"}},
	} {
		if _, err := BuildEgressPolicy("sb-p1", "sbx-00000001", LabelSandboxID, SandboxOwner("uid-1"), sdk); err != nil {
			t.Errorf("the SDK form %+v must render as before: %v", sdk, err)
		}
	}

	// Never guessed towards the open side.
	if err := mustNetwork(t, `{"allowInternet":true,"denyOut":["0.0.0.0/0"]}`).Validate(); err == nil {
		t.Error("allowInternet true with a deny of everything must be refused")
	}

	// The 64-rule cap counts the stored form, so what was accepted is read back whole.
	rules := func(n int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprintf("10.0.%d.1", i)
		}
		return out
	}
	full, _ := NetworkFromData(map[string]any{"allowOut": rules(64)})
	if err := full.Validate(); err != nil {
		t.Errorf("64 rules: %v", err)
	}
	for name, over := range map[string]map[string]any{
		"65 allowOut":                    {"allowOut": rules(65)},
		"64 allowOut and the switch off": {"allowInternet": false, "allowOut": rules(64)},
		"33 and 32":                      {"allowOut": rules(33), "denyOut": rules(32)},
	} {
		n, err := NetworkFromData(over)
		if err != nil {
			t.Fatal(err)
		}
		if err := n.Validate(); err == nil || !strings.Contains(err.Error(), "at most 64") {
			t.Errorf("%s must be refused by the cap: %v", name, err)
		}
	}
	atCap, _ := NetworkFromData(map[string]any{"allowInternet": false, "allowOut": rules(63)})
	var reread Network
	if err := atCap.Validate(); err != nil {
		t.Errorf("63 allowOut and the switch off: %v", err)
	} else if err := json.Unmarshal([]byte(atCap.stored()), &reread); err != nil || reread.Validate() != nil || reread.AllowsInternet() != atCap.AllowsInternet() {
		t.Errorf("the stored form of a policy at the cap must read back: %v", err)
	}
}

// A create and a replace through the service: the annotation holds the stored form, the cluster holds the policy,
// and the row shows the rules.
func TestNativeNetworkOnCreateAndReplace(t *testing.T) {
	f := newFake()
	s := newTestService(f)
	ctx := context.Background()
	sp := Spec{ProjectID: "p1", Template: "python", Network: mustNetwork(t, `{"allowInternet":false,"allowOut":["1.2.3.4"]}`)}
	if err := sp.Validate(s.Config()); err != nil {
		t.Fatal(err)
	}
	data, err := s.CreateSandbox(ctx, &sp)
	if err != nil {
		t.Fatal(err)
	}
	policy := func() string {
		b, _ := json.Marshal(dig(f.crs["sb-p1/"+sp.ID+"-egress"], "spec"))
		return string(b)
	}
	if ann := digStr(f.crs["sb-p1/"+sp.ID], "metadata", "annotations", AnnotationNetwork); ann != `{"allowOut":["1.2.3.4"],"denyOut":["0.0.0.0/0"]}` {
		t.Errorf("stored rules = %s", ann)
	}
	if p := policy(); strings.Contains(p, `"cidr":"0.0.0.0/0"`) || !strings.Contains(p, `"cidr":"1.2.3.4/32"`) {
		t.Errorf("an allow list must open its address alone: %s", p)
	}
	if v, _ := data["network"].(map[string]any); v == nil || v["allowInternet"] != false || fmt.Sprint(v["allowOut"]) != "[1.2.3.4]" {
		t.Errorf("the row must show the rules: %v", data["network"])
	}

	// Replace: no internet at all.
	if err := s.SetNetwork(ctx, "p1", sp.ID, mustNetwork(t, `{"allowInternet":false}`)); err != nil {
		t.Fatal(err)
	}
	if p := policy(); strings.Contains(p, "toCIDRSet") {
		t.Errorf("no internet must leave the cluster DNS alone: %s", p)
	}
	live, _ := s.GetSandbox(ctx, "p1", sp.ID)
	if v, _ := live["network"].(map[string]any); v == nil || v["allowInternet"] != false || len(v["allowOut"].([]any)) != 0 {
		t.Errorf("the row after the replace: %v", live["network"])
	}
	// A bad replace changes nothing.
	before := policy()
	if err := s.SetNetwork(ctx, "p1", sp.ID, &Network{AllowOut: []string{"not a host"}}); err == nil || policy() != before {
		t.Errorf("a refused replace must leave the policy: %v", err)
	}
	// Another project cannot replace it.
	if err := s.SetNetwork(ctx, "p2", sp.ID, nil); err == nil || policy() != before {
		t.Errorf("a replace from another project: %v", err)
	}
	// Cleared: the open internet again, and the row says nothing of rules.
	if err := s.SetNetwork(ctx, "p1", sp.ID, nil); err != nil {
		t.Fatal(err)
	}
	live, _ = s.GetSandbox(ctx, "p1", sp.ID)
	if p := policy(); !strings.Contains(p, `"cidr":"0.0.0.0/0"`) || live["network"] != nil {
		t.Errorf("cleared rules: %s, row %v", p, live["network"])
	}
}
