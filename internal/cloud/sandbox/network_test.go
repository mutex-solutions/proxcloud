package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func policyJSON(t *testing.T, n *Network) string {
	t.Helper()
	p, err := BuildEgressPolicy("sb-p1", "sbx-00000001", LabelSandboxID, SandboxOwner("uid-1"), n)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	return string(b)
}

func TestEgressPolicy(t *testing.T) {
	open := policyJSON(t, nil)
	if !strings.Contains(open, `"cidr":"0.0.0.0/0"`) || strings.Contains(open, "egressDeny") {
		t.Errorf("default policy must allow the internet and deny nothing extra: %s", open)
	}
	if !strings.Contains(open, `"uid":"uid-1"`) || !strings.Contains(open, `"proxcloud.io/sandbox-id":"sbx-00000001"`) {
		t.Errorf("policy must be owned by the CR and select the sandbox: %s", open)
	}

	// Deny-list: an allowed CIDR inside a denied one is carved out (allow wins, like E2B).
	dl := policyJSON(t, &Network{DenyOut: []string{"1.0.0.0/8"}, AllowOut: []string{"1.2.3.4"}})
	if !strings.Contains(dl, `"egressDeny":[{"toCIDRSet":[{"cidr":"1.0.0.0/8","except":["1.2.3.4/32"]}]}]`) {
		t.Errorf("deny-list policy: %s", dl)
	}

	// Allow-list: denyOut 0.0.0.0/0 drops the open rule; domains go to toFQDNs plus 8.8.8.8.
	al := policyJSON(t, &Network{DenyOut: []string{"0.0.0.0/0"}, AllowOut: []string{"8.8.4.0/24", "*.example.com", "api.x.io"}})
	for _, want := range []string{`"cidr":"8.8.4.0/24"`, `"matchPattern":"*.example.com"`, `"matchName":"api.x.io"`, `"cidr":"8.8.8.8/32"`} {
		if !strings.Contains(al, want) {
			t.Errorf("allow-list policy lacks %s: %s", want, al)
		}
	}
	if strings.Contains(al, `"cidr":"0.0.0.0/0"`) {
		t.Errorf("allow-list must not allow everything: %s", al)
	}
	none := &Network{DenyOut: []string{"0.0.0.0/0"}}
	if none.AllowsInternet() {
		t.Error("deny-all must report no internet")
	}

	for _, bad := range []*Network{
		{DenyOut: []string{"example.com"}},
		{AllowOut: []string{"not a host"}},
		{AllowOut: []string{"::1"}},
		{DNSServers: &[]string{"dns.google"}},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%+v must be rejected", bad)
		}
	}
}

func TestBuildCREnvd(t *testing.T) {
	cfg := Config{Envd: true, Templates: map[string]Template{"py": {Image: "python:3.12", CPU: 1, MemoryGiB: 2, Command: []string{"python", "-m", "http.server"}}}}
	pub := false
	s := Spec{ID: "sbx-00000001", ProjectID: "p1", Template: "py", CPU: 1, MemoryGiB: 2,
		Env: map[string]string{"A": "1"}, Metadata: map[string]string{"k": "v"}, AllowPublicTraffic: &pub,
		envdToken: "tok", trafficToken: "ttok"}
	b, _ := json.Marshal(BuildCR(cfg, "svc", s, time.Unix(0, 0)))
	got := string(b)
	for _, want := range []string{
		`"command":["/.proxcloud/sandbox-init"]`,
		`"name":"PROXCLOUD_ENVD_ACCESS_TOKEN","value":"tok"`,
		`"name":"PROXCLOUD_START_CMD","value":"'python' '-m' 'http.server'"`,
		`"proxcloud.io/sandbox-traffic-token":"ttok"`,
		`"path":"/opt/proxcloud-sandbox/bin"`,
		`"readOnly":true`,
		`"proxcloud.io/sandbox-id":"sbx-00000001"`,
		`"proxcloud.io/metadata":"{\"k\":\"v\"}"`,
		// readiness follows the ready marker after startup: a restarted envd without its token is not routed to
		`"readinessProbe":{"exec":{"command":["/.proxcloud/sandbox-init","-ready"]},"failureThreshold":1,"periodSeconds":1}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("CR lacks %s:\n%s", want, got)
		}
	}
	// The cached payload never carries the token or PROXCLOUD_* names.
	d, _ := json.Marshal(sandboxData(BuildCR(cfg, "svc", s, time.Unix(0, 0))))
	if strings.Contains(string(d), "tok") || strings.Contains(string(d), "PROXCLOUD_") {
		t.Errorf("payload leaks internals: %s", d)
	}
	for _, k := range []string{"PROXCLOUD_X", "KUBERNETES_SERVICE_HOST"} {
		if bad := (Spec{Template: "py", Env: map[string]string{k: "1"}}); bad.Validate(cfg) == nil {
			t.Errorf("%s: PROXCLOUD_ and KUBERNETES_ env names must be reserved", k)
		}
	}
}

func TestValidIDAndLifecycle(t *testing.T) {
	if !ValidID(newSandboxID()) || !ValidID("sbx-1a2b3c4d") || ValidID("sbx-1a2b3c4d/../x") || ValidID("../sbx-1") {
		t.Error("ValidID")
	}
	// A pinned start keeps the sandbox RUNNING and billed from the first start, even while a
	// restarted container is not Ready.
	obj := map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{AnnotationRunningSince: "2026-11-06T01:00:00Z"}},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "False", "lastTransitionTime": "2026-11-06T01:30:00Z"}}},
	}
	if d := sandboxData(obj); d["status"] != StatusRunning || d["runningSince"] != "2026-11-06T01:00:00Z" {
		t.Errorf("pinned start lost: %v", d)
	}

	now := time.Date(2026, 11, 6, 2, 0, 0, 0, time.UTC)
	p := &SyncProvider{svc: &Service{now: func() time.Time { return now }}}
	expired := &cloud.CloudResource{Data: map[string]any{"status": StatusRunning, "runningSince": "2026-11-06T01:00:00Z", "shutdownTime": "2026-11-06T01:59:00Z"}}
	if keep, _ := p.KeepUnread(expired); keep || expired.Data["status"] != StatusDeleted || expired.Data["endedAt"] != "2026-11-06T01:59:00Z" {
		t.Errorf("a sandbox the controller removed ends at its shutdownTime and is archived: %v", expired.Data)
	}
	// Never seen running: it may have run between two reads, so it bills from the last read that saw it pending.
	unseen := &cloud.CloudResource{Data: map[string]any{"status": StatusPending, "seenPendingAt": "2026-11-06T01:58:30Z", "startedAt": "2026-11-06T01:58:00Z"}}
	p.KeepUnread(unseen)
	if unseen.Data["status"] != StatusDeleted || unseen.Data["runningSince"] != "2026-11-06T01:58:30Z" || unseen.Data["endedAt"] != "2026-11-06T02:00:00Z" {
		t.Errorf("an unseen sandbox must bill from its last pending read: %v", unseen.Data)
	}
	created := now.Add(-40 * time.Second)
	bare := &cloud.CloudResource{CreatedAt: &created, Data: map[string]any{"status": StatusPending}}
	p.KeepUnread(bare)
	if bare.Data["runningSince"] != "2026-11-06T01:59:20Z" {
		t.Errorf("a row never read bills from its create: %v", bare.Data)
	}
	failedBuild := &cloud.CloudResource{CreatedAt: &created, Data: map[string]any{"kind": "build", "status": StatusPending}}
	p.KeepUnread(failedBuild)
	if failedBuild.Data["runningSince"] != nil {
		t.Errorf("a build that never started bills nothing: %v", failedBuild.Data)
	}
	ended := &cloud.CloudResource{Data: map[string]any{"status": StatusDeleted, "endedAt": "2026-11-06T01:10:00Z"}}
	p.KeepUnread(ended)
	if ended.Data["endedAt"] != "2026-11-06T01:10:00Z" {
		t.Errorf("a DELETED row keeps its end: %v", ended.Data)
	}
}

// The whole policy of a sandbox with an allow list that names domains, as rendered. A change to what a sandbox may
// reach shows here as a diff to review (`go test ./internal/cloud/sandbox -run TestEgressPolicyGolden -update`).
func TestEgressPolicyGolden(t *testing.T) {
	p, err := BuildEgressPolicy("sb-p1", "sbx-00000001", LabelSandboxID, SandboxOwner("uid-1"),
		&Network{DenyOut: []string{"0.0.0.0/0"}, AllowOut: []string{"8.8.4.0/24", "*.example.com", "api.x.io"}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.MarshalIndent(p, "", "  ")
	got = append(got, '\n')
	golden := filepath.Join("testdata", "egress-allowlist-domain.golden.json")
	if *updateChart {
		if err := os.WriteFile(golden, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("read golden (run with -update to create): %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("policy differs from %s (review, then -update):\n%s", golden, got)
	}
}

// A sandbox's policy for each shape of its rules, with an owner and without one, as rendered before
// BuildEgressPolicy also served functions: the golden was written by the sandbox-only version, and what a sandbox
// gets must not move with the generalising.
func TestEgressPolicySandboxRenders(t *testing.T) {
	closed, dns := false, []string{"1.1.1.1"}
	var got []any
	for _, c := range []struct {
		uid string
		n   *Network
	}{
		{"uid-1", nil},
		{"", nil},
		{"uid-1", &Network{AllowOut: []string{"203.0.113.8/29", "198.51.100.7"}, DenyOut: []string{"203.0.113.0/24", "192.0.2.0/24"}}},
		{"uid-1", &Network{DenyOut: []string{"0.0.0.0/0"}, AllowOut: []string{"8.8.4.0/24", "*.example.com", "api.x.io"}, DNSServers: &dns}},
		{"uid-1", &Network{AllowInternet: &closed}},
	} {
		p, err := BuildEgressPolicy("sb-p1", "sbx-00000001", LabelSandboxID, SandboxOwner(c.uid), c.n)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, p)
	}
	b, _ := json.MarshalIndent(got, "", "  ")
	b = append(b, '\n')
	golden := filepath.Join("testdata", "egress-sandbox-renders.golden.json")
	if *updateChart {
		if err := os.WriteFile(golden, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want, err := os.ReadFile(golden); err != nil || string(b) != string(want) {
		t.Errorf("a sandbox's policy differs from %s (err %v):\n%s", golden, err, b)
	}
}

// Restrictive is what needs the site-wide allow gone; Within is how a rollback tells that its rules widen. Within
// says false whenever it cannot show the containment from CIDRs and names: a name may resolve anywhere.
func TestNetworkRestrictiveAndWithin(t *testing.T) {
	f := false
	n := func(allowInternet *bool, allow, deny []string) *Network {
		return &Network{AllowInternet: allowInternet, AllowOut: allow, DenyOut: deny}
	}
	open, wideOpen := (*Network)(nil), n(nil, []string{"203.0.113.9"}, nil)
	denyNet, denyHost := n(nil, nil, []string{"198.51.100.0/24"}), n(nil, nil, []string{"198.51.100.7"})
	denyExcept := n(nil, []string{"198.51.100.0/25"}, []string{"198.51.100.0/24"})
	allowNet, allowHost := n(&f, []string{"203.0.113.0/24"}, nil), n(&f, []string{"203.0.113.9"}, nil)
	allowName, allowWild := n(&f, []string{"api.example.com"}, nil), n(&f, []string{"*.example.com"}, nil)
	nothing := n(&f, nil, nil)

	for _, c := range []struct {
		name string
		n    *Network
		want bool
	}{{"nil", open, false}, {"allowOut alone", wideOpen, false}, {"a deny", denyNet, true}, {"an allow list", allowNet, true},
		{"nothing out", nothing, true}, {"0.0.0.0/0 in denyOut", n(nil, nil, []string{"0.0.0.0/0"}), true}, {"unparsable", n(nil, nil, []string{"x"}), true}} {
		if got := c.n.Restrictive(); got != c.want {
			t.Errorf("Restrictive(%s) = %v", c.name, got)
		}
	}
	// The allow-list mode alone: denies keep out by a deny, which holds over any allow.
	for _, c := range []struct {
		name string
		n    *Network
		want bool
	}{{"nil", open, false}, {"a deny", denyNet, false}, {"a deny with an exception", denyExcept, false}, {"an allow list", allowNet, true},
		{"nothing out", nothing, true}, {"0.0.0.0/0 in denyOut", n(nil, nil, []string{"0.0.0.0/0"}), true}, {"unparsable", n(nil, nil, []string{"x"}), true}} {
		if got := c.n.AllowList(); got != c.want {
			t.Errorf("AllowList(%s) = %v", c.name, got)
		}
	}
	// The same rules in another form are the same; other rules are not.
	tr := true
	for _, c := range []struct {
		name string
		n, m *Network
		want bool
	}{
		{"{} and none", &Network{}, open, true},
		{"allowInternet true and none", n(&tr, nil, nil), open, true},
		{"an empty denyOut", n(&f, []string{"203.0.113.0/24"}, []string{}), allowNet, true},
		{"allowInternet false and 0.0.0.0/0", n(nil, []string{"203.0.113.0/24"}, []string{"0.0.0.0/0"}), allowNet, true},
		{"another order", n(&f, []string{"203.0.113.0/24", "198.51.100.0/24"}, nil), n(&f, []string{"198.51.100.0/24", "203.0.113.0/24"}, nil), true},
		{"a repeat", n(&f, []string{"203.0.113.0/24", "203.0.113.0/24"}, nil), allowNet, true},
		{"an address and its /32", n(&f, []string{"203.0.113.9/32"}, nil), allowHost, true},
		{"an unmasked prefix", n(&f, []string{"203.0.113.77/24"}, nil), allowNet, true},
		{"a name in upper case", n(&f, []string{"API.Example.com"}, nil), allowName, true},
		{"denies in another order", n(nil, nil, []string{"198.51.100.7", "198.51.100.0/24"}), n(nil, nil, []string{"198.51.100.0/24", "198.51.100.7/32"}), true},
		{"resolvers on the open internet", &Network{DNSServers: &[]string{"9.9.9.9"}}, open, true},
		{"resolvers beside no name", &Network{AllowInternet: &f, AllowOut: []string{"203.0.113.0/24"}, DNSServers: &[]string{"9.9.9.9"}}, allowNet, true},
		{"the default resolver named", &Network{AllowInternet: &f, AllowOut: []string{"api.example.com"}, DNSServers: &[]string{"8.8.8.8", "8.8.8.8"}}, allowName, true},
		{"a deny and none", denyNet, open, false},
		{"another allow list", allowHost, allowNet, false},
		{"a resolver beside a name", &Network{AllowInternet: &f, AllowOut: []string{"api.example.com"}, DNSServers: &[]string{"9.9.9.9"}}, allowName, false},
		{"no resolver beside a name", &Network{AllowInternet: &f, AllowOut: []string{"api.example.com"}, DNSServers: &[]string{}}, allowName, false},
		{"an allow list and the same CIDRs open", n(nil, []string{"203.0.113.0/24"}, nil), allowNet, false},
		{"another name", allowWild, allowName, false},
		{"one name more", n(&f, []string{"api.example.com", "b.example.com"}, nil), allowName, false},
		{"names in another order, one twice", n(&f, []string{"b.example.com", "api.example.com", "b.example.com"}, nil), n(&f, []string{"api.example.com", "b.example.com"}, nil), true},
		{"resolvers in another order", &Network{AllowInternet: &f, AllowOut: []string{"api.example.com"}, DNSServers: &[]string{"9.9.9.9", "1.1.1.1"}},
			&Network{AllowInternet: &f, AllowOut: []string{"api.example.com"}, DNSServers: &[]string{"1.1.1.1", "9.9.9.9"}}, true},
		{"a deny twice", n(nil, nil, []string{"198.51.100.0/24", "198.51.100.0/24"}), denyNet, true},
		{"resolvers beside a name on the open internet", &Network{AllowOut: []string{"api.example.com"}, DNSServers: &[]string{"9.9.9.9"}}, n(nil, []string{"api.example.com"}, nil), true},
		{"rules that do not parse and none", n(nil, nil, []string{"x"}), open, false},
		{"rules that do not parse, twice", n(nil, nil, []string{"x"}), n(nil, nil, []string{"x"}), true},
		{"rules that do not parse and others", n(nil, nil, []string{"x"}), n(nil, nil, []string{"y"}), false},
		{"a network and its half in another order", n(&f, []string{"203.0.113.0/25", "203.0.113.0/24"}, nil), n(&f, []string{"203.0.113.0/24", "203.0.113.0/25"}, nil), true},
	} {
		if got := c.n.Same(c.m); got != c.want {
			t.Errorf("%s: Same = %v, want %v", c.name, got, c.want)
		}
	}

	for _, c := range []struct {
		name string
		n, m *Network
		want bool
	}{
		{"anything within the open internet", allowName, open, true},
		{"the open internet within a deny", open, denyNet, false},
		{"allowOut alone is the open internet", wideOpen, open, true},
		{"a wider deny within a narrower", denyNet, denyHost, true},
		{"a narrower deny within a wider", denyHost, denyNet, false},
		{"a deny with an exception within the deny", denyExcept, denyNet, false},
		{"a deny within the deny with that exception", denyNet, denyExcept, true},
		{"an allow list outside a deny", allowNet, denyNet, true},
		{"an allow list into a deny", n(&f, []string{"198.51.100.0/26"}, nil), denyNet, false},
		{"an allow list into a deny's exception", n(&f, []string{"198.51.100.0/26"}, nil), denyExcept, true},
		{"a name beside a deny", allowName, denyNet, false},
		{"a host within its network", allowHost, allowNet, true},
		{"a network within one host", allowNet, allowHost, false},
		{"the open internet within an allow list", open, allowNet, false},
		{"a name within its wildcard", allowName, allowWild, true},
		{"a wildcard within one name", allowWild, allowName, false},
		{"two labels under a wildcard", n(&f, []string{"a.b.example.com"}, nil), allowWild, false},
		{"a name within an allow list of CIDRs", allowName, allowNet, false},
		{"nothing within an allow list", nothing, allowHost, true},
		{"a name with another resolver", &Network{AllowInternet: &f, AllowOut: []string{"api.example.com"}, DNSServers: &[]string{"9.9.9.9"}}, allowName, false},
	} {
		if got := c.n.Within(c.m); got != c.want {
			t.Errorf("%s: Within = %v, want %v", c.name, got, c.want)
		}
	}
}
