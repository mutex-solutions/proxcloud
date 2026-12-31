package kamaji

import (
	"context"
	"errors"
	"net/netip"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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

// applyKamajiControlPlane writes the source ranges of a KamajiControlPlane to its TenantControlPlane as the Cluster API provider for
// Kamaji v0.22.0 does (controllers/kamajicontrolplane_controller_tcp.go): a list that is not sent leaves the old one in force.
func applyKamajiControlPlane(kcp, tcp map[string]any) {
	if ranges, _ := dig(kcp, "spec", "network", "loadBalancerConfig", apiSourceRanges).([]any); ranges != nil {
		dig(tcp, "spec", "networkProfile").(map[string]any)[apiSourceRanges] = ranges
	}
}

// A customer who clears the list opens the API, through the chart and the provider as they are.
func TestClearedCIDRsReachTheControlPlane(t *testing.T) {
	const portal = "192.0.2.20/32"
	ctx, cfg, spec, api := t.Context(), testCfg(), testSpec(), newFakeAPI()
	s := NewWithAPI(api, cfg, "svc-1")
	s.AppLock = memLock()
	spec.AllowedCIDRs, spec.PlatformCIDRs = []string{"192.0.2.10/32"}, []string{portal}
	app := jsonCopy(BuildApplication(cfg, spec, "svc-1", "0.3.5", BuildValues(cfg, spec)))
	api.apps[cfg.ArgoNamespace+"/"+spec.ID] = app
	app["metadata"].(map[string]any)["uid"], app["metadata"].(map[string]any)["resourceVersion"] = "u", "7"
	values := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
	tcp := map[string]any{"spec": map[string]any{"networkProfile": map[string]any{}}}
	api.tcps[NamespaceFor(spec.ProjectID)+"/"+ControlPlaneName(spec.ID)] = tcp
	worker := netip.MustParseAddr("10.100.0.9")
	check := func(step string, admitted bool, want ...any) {
		t.Helper()
		render := helmTemplateChart(t, "../../../deploy/charts/proxmox-kamaji-cluster", spec.ID, NamespaceFor(spec.ProjectID),
			mustJSON(map[string]any{"kamajiControlPlane": values["kamajiControlPlane"], "metalWorker": values["metalWorker"]}))
		found := false
		for _, doc := range strings.Split(render, "\n---\n") {
			var obj map[string]any
			if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
				t.Fatal(err)
			}
			if obj["kind"] == "KamajiControlPlane" {
				applyKamajiControlPlane(obj, tcp)
				found = true
			}
		}
		if got := dig(tcp, "spec", "networkProfile", apiSourceRanges); !found || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: the control plane has %v, want %v", step, got, want)
		}
		if err := s.CheckWorkerAdmitted(ctx, spec.ProjectID, spec.ID, worker); (err == nil) != admitted {
			t.Errorf("%s: worker admitted %v: %v", step, !admitted, err)
		}
	}
	set := func(cidrs ...any) {
		t.Helper()
		if err := PatchAllowedCIDRs(values, []string{portal}, func([]any) ([]any, error) { return append([]any{}, cidrs...), nil }); err != nil {
			t.Fatal(err)
		}
	}
	check("restricted", false, "192.0.2.10/32", portal)
	set()
	check("cleared", true, openRange)

	// The answer keeps saying "no restriction", and a sync of the platform addresses has nothing to add or take away.
	c := clusterData(app, nil, nil)["cluster"].(map[string]any)
	if !reflect.DeepEqual(c["allowed_cidrs"], []any{}) || !reflect.DeepEqual(dig(c, "platform_access", "cidrs"), []string{}) {
		t.Errorf("answer after clearing: %v, %v", c["allowed_cidrs"], c["platform_access"])
	}
	app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": jsonCopy(app["spec"])}}
	if err := s.SyncPlatformAccess(ctx, []string{portal}); err != nil || api.patch != nil {
		t.Errorf("sync of an open cluster: %v, patch %v", err, api.patch)
	}

	values["metalWorker"] = map[string]any{"intent": "r", "nodeName": "metal-1", "cidr": "10.100.0.9/32"}
	check("cleared, with a physical worker", true, openRange, "10.100.0.9/32")
	delete(values, "metalWorker")
	set("198.51.100.0/24")
	check("restricted again", false, "198.51.100.0/24", portal)

	// A customer who writes the open range gets it back as written.
	set(openRange)
	if got := clientAllowedCIDRs(dig(values, "kamajiControlPlane", "network").(map[string]any)); !reflect.DeepEqual(got, []any{openRange}) {
		t.Errorf("own open range: %v", got)
	}
}
