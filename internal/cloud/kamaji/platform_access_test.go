package kamaji

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestClusterPlatformAccessSync(t *testing.T) {
	ctx, cfg, spec := t.Context(), testCfg(), testSpec()
	api := newFakeAPI()
	s := NewWithAPI(api, cfg, "svc-1")
	s.AppLock = memLock()
	p := s.SyncProvider("r", spec.ProjectID)
	app := jsonCopy(BuildApplication(cfg, spec, "svc-1", "0.1.10", BuildValues(cfg, spec)))
	api.apps[cfg.ArgoNamespace+"/"+spec.ID] = app
	meta := app["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = "u", "7"
	network := dig(app, "spec", "source", "helm", "valuesObject", "kamajiControlPlane", "network").(map[string]any)
	delete(network, "clientAllowedCidrs") // legacy Application
	client := anySlice(spec.AllowedCIDRs)
	applied := func() {
		app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": jsonCopy(app["spec"])}}
	}
	var configured []string
	read := func(patch bool, platform ...string) {
		t.Helper()
		api.patch = nil
		if configured != nil {
			if err := s.SyncPlatformAccess(ctx, configured); err != nil {
				t.Fatal(err)
			}
		}
		rows, err := p.List(ctx)
		if err != nil || len(rows) != 1 || (api.patch != nil) != patch {
			t.Fatalf("list: %v, %d rows, patch %v", err, len(rows), api.patch)
		}
		c := rows[0].Data["cluster"].(map[string]any)
		if !reflect.DeepEqual(c["allowed_cidrs"], client) || !reflect.DeepEqual(dig(c, "platform_access", "cidrs"), append([]string{}, platform...)) {
			t.Fatalf("client %v, maintenance %v", c["allowed_cidrs"], c["platform_access"])
		}
	}
	const portal = "192.0.2.20/32"
	applied()
	read(false) // project read-through
	configured = []string{portal}
	app["operation"] = map[string]any{"sync": map[string]any{}}
	read(false)
	delete(app, "operation")
	for _, phase := range []string{"Running", "Terminating"} {
		app["status"].(map[string]any)["operationState"] = map[string]any{"phase": phase}
		read(false)
	}
	applied()
	_, release, err := s.HoldApp(ctx, spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	read(false)
	release()
	api.patchErr = errors.New("revision changed")
	read(true) // a conflict leaves even the cached answer unchanged
	api.patchErr = nil
	// An older writer can leave a restriction beside an explicit empty customer list.
	network["clientAllowedCidrs"] = []any{}
	applied()
	read(true, portal)
	want := map[string]any{"metadata": map[string]any{"uid": "u", "resourceVersion": "7"},
		"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{
			"kamajiControlPlane": map[string]any{"network": map[string]any{
				"clientAllowedCidrs": client, "loadBalancerSourceRanges": append(anySlice(spec.AllowedCIDRs), portal),
			}},
		}}}}}
	if !reflect.DeepEqual(api.patch, want) {
		t.Fatalf("patch must change only the two lists: %s", mustJSON(api.patch))
	}
	configured = []string{}
	read(false, portal) // Synced, but still the previous source
	applied()
	read(true)
	applied()
	read(false) // settled
	if !reflect.DeepEqual(network[apiSourceRanges], client) {
		t.Fatalf("removal changed the original list: %v", network)
	}
	delete(network, "clientAllowedCidrs")
	delete(network, apiSourceRanges)
	client, configured = []any{}, []string{portal}
	applied()
	read(false) // an open cluster stays open
}

// A provider without a Proxmox of its own asks for the addresses of each cluster's recorded one.
func TestClusterPlatformAccessSyncByCompute(t *testing.T) {
	ctx, cfg, spec := t.Context(), testCfg(), testSpec()
	api := newFakeAPI()
	s := NewWithAPI(api, cfg, "svc-1")
	s.AppLock = memLock()
	app := jsonCopy(BuildApplication(cfg, spec, "svc-1", "0.1.10", BuildValues(cfg, spec)))
	api.apps[cfg.ArgoNamespace+"/"+spec.ID] = app
	meta := app["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = "u", "7"
	app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": jsonCopy(app["spec"])}}
	if err := api.ApplySecret(ctx, NamespaceFor(spec.ProjectID), CloudSecretName(spec.ID), nil, nil, map[string]string{annotationComputeService: "pve-b"}); err != nil {
		t.Fatal(err)
	}
	var asked []string
	var answer []string
	run := func() {
		t.Helper()
		if err := s.SyncPlatformAccessByCompute(ctx, func(_ context.Context, compute string) ([]string, error) {
			asked = append(asked, compute)
			return answer, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if api.patch != nil || !reflect.DeepEqual(asked, []string{"pve-b"}) {
		t.Fatalf("no answer must leave the cluster: asked %v, patch %v", asked, api.patch)
	}
	answer = []string{"192.0.2.20/32"}
	run()
	want := append(anySlice(spec.AllowedCIDRs), "192.0.2.20/32")
	if got := dig(api.patch, "spec", "source", "helm", "valuesObject", "kamajiControlPlane", "network", apiSourceRanges); !reflect.DeepEqual(got, want) {
		t.Fatalf("ranges %v, want %v", got, want)
	}
}

// Render the whole chart, including the worker template hashes and the API server configuration.
// Test every local package alongside the source chart, without fetching any chart from a registry.
func TestClusterPlatformAccessChart(t *testing.T) {
	const chart = "../../../deploy/charts/proxmox-kamaji-cluster"
	packages, err := filepath.Glob(chart + "-*.tgz")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range append(packages, chart) {
		t.Run(filepath.Base(path), func(t *testing.T) {
			spec := testSpec()
			spec.AllowedCIDRs = []string{"192.0.2.10/32"}
			beforeValues := BuildValues(testCfg(), spec)["kamajiControlPlane"].(map[string]any)
			delete(dig(beforeValues, "network").(map[string]any), "clientAllowedCidrs")
			spec.PlatformCIDRs = []string{"192.0.2.20/32"}
			afterValues := BuildValues(testCfg(), spec)["kamajiControlPlane"]
			render := func(cp any) string {
				return helmTemplateChart(t, path, spec.ID, NamespaceFor(spec.ProjectID), mustJSON(map[string]any{"kamajiControlPlane": cp}))
			}
			before, after := render(beforeValues), render(afterValues)
			if !strings.Contains(before, "kind: MachineDeployment\n") {
				t.Fatal("render must include worker manifests")
			}
			const old = `loadBalancerSourceRanges: ["192.0.2.10/32"]`
			const updated = `loadBalancerSourceRanges: ["192.0.2.10/32","192.0.2.20/32"]`
			if strings.Count(before, old) != 1 || strings.Replace(before, old, updated, 1) != after {
				t.Fatal("expected only the KamajiControlPlane service source ranges to change")
			}
		})
	}
}
