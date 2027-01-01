package platformlife

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/functionarchive"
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

func TestFunctionBuildpacksSettings(t *testing.T) {
	in := validInstallation(t)
	in.Spec.Sandbox, in.Spec.Registry = sharedSandbox(), withRegistry()
	builds := &FunctionBuildSettings{Enabled: true, AcknowledgeSharedNode: true}
	fn := &SandboxFunctions{Enabled: true, PortalURL: portalURL, Builds: builds}
	in.Spec.Sandbox.Functions = fn
	bom := functionsBOM(t)
	bom.Images.BuildpacksBuilder, bom.Images.BuildpacksRun = "", ""
	for _, raw := range []string{`{}`, `{"buildpacks":false}`} {
		if err := json.Unmarshal([]byte(raw), builds); err != nil {
			t.Fatal(err)
		}
		if b, err := json.Marshal(builds); err != nil || strings.Contains(string(b), "buildpacks") || in.SandboxProblems() != nil {
			t.Fatalf("legacy site changed: %s, %v", b, err)
		}
	}
	if err := json.Unmarshal([]byte(`{"buildpacks":true}`), builds); err != nil || !builds.Buildpacks {
		t.Fatal("site opt-in not decoded", err)
	}
	if plan, err := PlanFor(in, ""); err != nil || !strings.Contains(strings.Join(plan.Blocking, " "), "Buildpacks") {
		t.Fatalf("plan did not explain missing pins: %v, %v", plan.Blocking, err)
	}
	const repo = ownRepo + "proxcloud-buildpacks-"
	builder := repo + "builder:0.3.745@sha256:" + strings.Repeat("a", 64)
	run := repo + "run:0.1.282@sha256:" + strings.Repeat("b", 64)
	for _, pair := range [][2]string{{builder, ""}, {"", run}, {builder, run}} {
		bom.Images.BuildpacksBuilder, bom.Images.BuildpacksRun = pair[0], pair[1]
		if why := in.functionBuildProblem(bom.BOM); (why == "") != (pair[0] != "" && pair[1] != "") {
			t.Fatalf("unexpected qualification for %v: %q", pair, why)
		}
	}
	if err := in.Validate(); err != nil || in.SandboxProblems() != nil {
		t.Fatalf("ready site: %v, %v", err, in.SandboxProblems())
	}
	for _, enabled := range []*bool{&builds.Enabled, &fn.Enabled} {
		*enabled = false
		if err := in.ValidateForSave(nil); err == nil || !strings.Contains(err.Error(), "builds.buildpacks") {
			t.Fatal("accepted Buildpacks without its parent", err)
		}
		*enabled = true
	}
	for _, enabled := range []*bool{&builds.AcknowledgeSharedNode, &in.Spec.Registry.Enabled} {
		*enabled = false
		if in.SandboxProblems() == nil {
			t.Fatal("accepted Buildpacks without shared-node consent or registry")
		}
		*enabled = true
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
