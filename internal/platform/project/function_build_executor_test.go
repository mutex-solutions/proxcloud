package project

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

const functionBuildSiteJSON = `{"provisionedBy":"portal","lastRunId":"run","spec":{"network":{"prefix":"192.0.2.0/24"},"registry":{"enabled":true,"host":"reg.invalid","address":"192.0.2.1"},"sandbox":{"placement":"shared","functions":{"enabled":true,"builds":{"enabled":true}}}},"status":{"phase":"ready","bom":{"sha256":"bom"},"providers":{"sandbox":"s","registry":"r"},"registry":{"host":"reg.invalid","address":"192.0.2.1","applied":true,"sandboxes":true},"sandbox":{"placement":"shared","functions":{"tokenVersion":"version","buildProbe":{"runId":"run","bomSHA":"bom","sandboxGeneration":"sg","registryGeneration":"rg","firewallGeneration":"fg","platformPrefix":"192.0.2.0/24","registryAddress":"192.0.2.1","fetchImage":"synthetic","kubernetesAPIBlocked":true,"storeBlocked":true,"portalBlocked":true,"nodeBlocked":true,"controlPlaneBlocked":true,"functionBlocked":true,"smtpBlocked":true,"publicReachable":true,"registryUnauthorized":true}}}}}`

func TestManagedFunctionBuildSiteReceipt(t *testing.T) {
	j := FunctionBuildJob{ServiceID: "s", RegistryID: "r", Destination: "reg.invalid/project/functions/fn:proxcloud-b-a"}
	read := func() buildInstallation {
		t.Helper()
		var in buildInstallation
		if err := json.Unmarshal([]byte(functionBuildSiteJSON), &in); err != nil {
			t.Fatal(err)
		}
		return in
	}
	in := read()
	v, err := in.qualify(j, "reg.invalid", "sg", "rg", "fg")
	if err != nil || len(v.Mirrors) != 1 || v.Mirrors[0] != "mirror.gcr.io" {
		t.Fatal(v, err)
	}
	in.Spec.Sandbox.Functions.Builds.RegistryMirrors = []string{}
	v, err = in.qualify(j, "reg.invalid", "sg", "rg", "fg")
	if err != nil || len(v.Mirrors) != 0 {
		t.Fatal(v, err)
	}
	for name, change := range map[string]func(*buildInstallation){"legacy": func(i *buildInstallation) { i.ProvisionedBy = "installer" }, "separate": func(i *buildInstallation) { i.Status.Sandbox.Placement = "separate" }, "disabled": func(i *buildInstallation) { i.Spec.Sandbox.Functions.Builds.Enabled = false }, "new run": func(i *buildInstallation) { i.LastRunID = "next" }, "new bom": func(i *buildInstallation) { i.Status.BOM.SHA256 = "new" }, "applying": func(i *buildInstallation) { i.Status.Phase = "applying" }, "new registry": func(i *buildInstallation) { i.Status.Registry.Address = "192.0.2.9" }, "unbound": func(i *buildInstallation) { i.Status.Providers.Registry = "another" }, "template only": func(i *buildInstallation) { i.Status.Sandbox.Functions.BuildProbe = nil }, "no registry challenge": func(i *buildInstallation) { i.Status.Sandbox.Functions.BuildProbe.RegistryUnauthorized = false }, "no positive control": func(i *buildInstallation) { i.Status.Sandbox.Functions.BuildProbe.PublicReachable = false }, "no negative control": func(i *buildInstallation) { i.Status.Sandbox.Functions.BuildProbe.StoreBlocked = false }, "stale firewall": func(i *buildInstallation) { i.Status.Sandbox.Functions.BuildProbe.FirewallGeneration = "old" }, "stale provider": func(i *buildInstallation) { i.Status.Sandbox.Functions.BuildProbe.SandboxGeneration = "old" }} {
		t.Run(name, func(t *testing.T) {
			copy := read()
			change(&copy)
			if _, err := copy.qualify(j, "reg.invalid", "sg", "rg", "fg"); err == nil {
				t.Fatal("accepted incomplete/stale receipt")
			}
		})
	}
}

// Model two installed releases, neither of them the current binary's BOM.
func installedBuildpacksImages(t *testing.T) platformlife.Images {
	t.Helper()
	cur, err := platformlife.Current()
	if err != nil {
		t.Fatal(err)
	}
	b := *cur.BOM
	const repo = "ghcr.io/mutex-solutions/proxcloud-"
	b.Images.FunctionFetch = repo + "function-fetch:dev-1234567@sha256:" + strings.Repeat("f", 64)
	b.Images.BuildpacksBuilder = repo + "buildpacks-builder:0.3.745@sha256:" + strings.Repeat("a", 64)
	b.Images.BuildpacksRun = repo + "buildpacks-run:0.1.282@sha256:" + strings.Repeat("b", 64)
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	old := b
	old.Images.BuildpacksBuilder, old.Images.BuildpacksRun = "", ""
	previous := platformlife.Previous
	t.Cleanup(func() { platformlife.Previous = previous })
	platformlife.Previous = func() ([]platformlife.Embedded, error) {
		return []platformlife.Embedded{{SHA256: "bom", BOM: &b}, {SHA256: "old", BOM: &old}}, nil
	}
	return b.Images
}

func TestBuildpacksNeedsAppliedPins(t *testing.T) {
	pins := installedBuildpacksImages(t)
	var in buildInstallation
	if err := json.Unmarshal([]byte(functionBuildSiteJSON), &in); err != nil {
		t.Fatal(err)
	}
	j := FunctionBuildJob{ServiceID: "s", RegistryID: "r", Destination: "reg.invalid/", BuildMethod: sandbox.FunctionBuildpacksMethod}
	p := in.Status.Sandbox.Functions.BuildProbe
	p.FetchImage = pins.FunctionFetch
	if in.enables(j) {
		t.Fatal("site without opt-in enabled Buildpacks")
	}
	in.Spec.Sandbox.Functions.Builds.Buildpacks = true
	for _, tc := range []struct {
		sha, fetch string
		ready      bool
	}{
		{"bom", pins.FunctionFetch, true},
		{"bom", "other", false},
		{"old", pins.FunctionFetch, false},
		{"unknown", pins.FunctionFetch, false},
	} {
		in.Status.BOM.SHA256, p.BOMSHA, p.FetchImage = tc.sha, tc.sha, tc.fetch
		v, err := in.qualify(j, "reg.invalid", "sg", "rg", "fg")
		if (err == nil) != tc.ready || tc.ready && (v.BuildpacksBuilder != pins.BuildpacksBuilder || v.BuildpacksRun != pins.BuildpacksRun || v.FetchImage != pins.FunctionFetch) {
			t.Errorf("Buildpacks on %s with fetch %s: %+v, %v", tc.sha, tc.fetch, v, err)
		}
		legacy := j
		legacy.BuildMethod = ""
		if v, err := in.qualify(legacy, "reg.invalid", "sg", "rg", "fg"); err != nil || v.BuildpacksBuilder != "" || v.BuildpacksRun != "" {
			t.Errorf("Dockerfile on %s: %+v, %v", tc.sha, v, err)
		}
	}
}

func TestManagedFunctionBuildExecutorDisabled(t *testing.T) {
	h := &Handler{}
	h.ConfigureManagedFunctionBuildExecutor(false)
	if h.buildExecutor == nil || h.buildLimit != 0 {
		t.Fatal("disabled observer missing")
	}
	e := managedFunctionExecutor{h}
	if on, err := e.Enabled(t.Context(), FunctionBuildJob{}); err != nil || on {
		t.Fatal(on, err)
	}
	if _, err := h.buildExecutor.Start(t.Context(), FunctionBuildJob{}, "", nil); err == nil {
		t.Fatal("started with no site")
	}
}
