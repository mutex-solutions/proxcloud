package platformlife

import (
	"encoding/json"
	"github.com/mutex-solutions/proxcloud/internal/functionarchive"
	"strings"
	"testing"
)

func sampleControls() functionarchive.CanarySet {
	return functionarchive.CanarySet{KubernetesAPI: "10.0.0.1:443", Store: "10.0.0.2:9000", Portal: "10.0.0.3:443", Node: "10.0.0.4:10250", ControlPlane: "10.0.0.5:6443", Function: "10.0.0.6:8080", Public: "192.0.2.1:443"}
}
func TestFunctionBuildProbeInventory(t *testing.T) {
	s := sampleControls()
	b, _ := json.Marshal(map[string]any{"pi-01234567": s})
	got, err := ParseFunctionBuildCanaries(string(b))
	if err != nil || got["pi-01234567"] != s {
		t.Fatal(got, err)
	}
	for _, raw := range []string{`{}`, `null`, string(b) + ` true`, strings.Replace(string(b), "pi-01234567", "wrong", 1), strings.Replace(string(b), "\"node\"", "\"arbitrary\"", 1)} {
		if _, err := ParseFunctionBuildCanaries(raw); err == nil {
			t.Fatal("accepted malformed inventory")
		}
	}
	none, err := ParseFunctionBuildCanaries("")
	if none != nil || err != nil {
		t.Fatal(none, err)
	}
}
func TestFunctionBuildProbeConsent(t *testing.T) {
	b, ok := Lookup(previousSHA256["0.19.1"]) // sandbox chart 0.3.0 and no helper
	if !ok {
		t.Fatal("this build does not embed the 0.19.1 BOM")
	}
	in := Installation{ProvisionedBy: "portal"}
	in.Spec.Sandbox = &SandboxSpec{Placement: SandboxShared, Functions: &SandboxFunctions{Enabled: true, Builds: &FunctionBuildSettings{Enabled: true}}}
	in.Spec.Registry = &RegistrySpec{Enabled: true}
	if why := in.functionBuildProblem(b.BOM); !strings.Contains(why, "gVisor") {
		t.Fatal(why)
	}
	in.Spec.Sandbox.Functions.Builds.AcknowledgeSharedNode = true
	if why := in.functionBuildProblem(b.BOM); !strings.Contains(why, "pinned") {
		t.Fatal(why)
	}
	if why := in.functionBuildProblem(embedded(t)); why != "" {
		t.Fatalf("this build's BOM refuses function builds: %s", why)
	}
	pinned := functionsBOM(t)
	pinned.Images.FunctionFetch = "ghcr.io/mutex-solutions/proxcloud-function-fetch:dev-0123456@sha256:" + strings.Repeat("a", 64)
	for version, ready := range map[string]bool{"0.3.0": false, "0.3.1": true, "0.3.2": true} {
		pinned.Feature(FeatureSandbox).Chart.Version = version
		if why := in.functionBuildProblem(pinned.BOM); (why == "") != ready {
			t.Fatalf("sandbox chart %s: %q", version, why)
		}
	}
	var next Spec
	next.Sandbox = &SandboxSpec{Placement: SandboxShared, Functions: &SandboxFunctions{Enabled: true}}
	KeepSandbox(&in.Spec, &next)
	if !next.FunctionBuilds() {
		t.Fatal("older client lost consent")
	}
	p := &FunctionBuildProbe{RunID: "last"}
	in.Status.Sandbox = &SandboxStatus{Functions: &FunctionsStatus{BuildNamespace: true, BuildProbe: p}}
	before := in
	in.resetFunctionProbe()
	if in.Status.Sandbox.Functions.BuildProbe != nil || before.Status.Sandbox.Functions.BuildProbe != p || !in.Status.Sandbox.Functions.BuildNamespace {
		t.Fatal("reset mutated baseline or removed drain infrastructure")
	}
	v := sandboxChartValues(RenderInput{Sandbox: &RenderSandbox{Mode: "shared", Functions: &RenderFunctions{TokenVersion: "current"}, FunctionBuildAddress: "10.0.0.1"}})
	if dig(v, "functions", "builds", "enabled") != true || dig(v, "builds", "enabled") != true || dig(v, "builds", "importWorkerImage") != nil {
		t.Fatal(v)
	}
}
func TestFunctionBuildProbeKeyBindsFixtureInventory(t *testing.T) {
	v := sampleControls()
	p := FunctionBuildProbe{RunID: "run", SandboxGeneration: "sb", FirewallGeneration: "fw"}
	key := functionProbeKey("pi-fake", p, v, "reg.invalid")
	p.PublicReachable = true
	if functionProbeKey("pi-fake", p, v, "reg.invalid") != key {
		t.Fatal("result changed the frozen binding")
	}
	q := v
	q.Node = "10.0.0.7:10250"
	if functionProbeKey("pi-fake", p, q, "reg.invalid") == key {
		t.Fatal("changed inventory retained proof")
	}
	p.FirewallGeneration = "new"
	if functionProbeKey("pi-fake", p, v, "reg.invalid") == key {
		t.Fatal("changed firewall retained proof")
	}
}
func TestFunctionBuildProbePodEvidence(t *testing.T) {
	want := functionProbePod("check", "key", "fixture@pin", "reg.invalid", "10.0.0.1", sampleControls())
	data, _ := json.Marshal(want)
	read := func() map[string]any {
		var p map[string]any
		_ = json.Unmarshal(data, &p)
		p["metadata"].(map[string]any)["uid"] = "owned"
		p["status"] = map[string]any{"phase": "Succeeded", "containerStatuses": []any{map[string]any{"name": "check", "state": map[string]any{"terminated": map[string]any{"exitCode": float64(0), "message": "function-build-probe-v1:key"}}}}}
		return p
	}
	if !functionProbeSucceeded(read(), "owned", "key", want) {
		t.Fatal("valid exact observation rejected")
	}
	for k, f := range map[string]func(map[string]any){"uid": func(p map[string]any) { p["metadata"].(map[string]any)["uid"] = "replaced" }, "failed": func(p map[string]any) { p["status"].(map[string]any)["phase"] = "Failed" }, "untrusted command": func(p map[string]any) {
		dig(p, "spec", "containers").([]any)[0].(map[string]any)["command"] = []any{"fake"}
	}, "other image": func(p map[string]any) { dig(p, "spec", "containers").([]any)[0].(map[string]any)["image"] = "other" }, "old marker": func(p map[string]any) {
		dig(dig(p, "status", "containerStatuses").([]any)[0], "state", "terminated").(map[string]any)["message"] = "pass"
	}, "sidecar": func(p map[string]any) { p["spec"].(map[string]any)["initContainers"] = []any{map[string]any{}} }} {
		p := read()
		f(p)
		if functionProbeSucceeded(p, "owned", "key", want) {
			t.Fatal(k)
		}
	}
}
