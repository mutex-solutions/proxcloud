package dbaas

import (
	"context"
	"testing"
)

func TestParseQuantities(t *testing.T) {
	cpu := map[string]int{"1500m": 2, "2": 2, "2500m": 3, "0.5": 1, "4000m": 4}
	for in, want := range cpu {
		if got, err := parseCPUQty(in); err != nil || got != want {
			t.Errorf("cpu %q → %d (err %v), want %d", in, got, err, want)
		}
	}
	mem := map[string]int{"1500Mi": 2, "2Gi": 2, "3221225472": 3, "1073741824": 1, "512Mi": 1}
	for in, want := range mem {
		if got, err := parseMemGiQty(in); err != nil || got != want {
			t.Errorf("mem %q → %d (err %v), want %d", in, got, err, want)
		}
	}
	if _, err := parseCPUQty("x"); err == nil {
		t.Error("garbage cpu must error")
	}
	if _, err := parseMemGiQty(""); err == nil {
		t.Error("empty mem must error")
	}
}

func TestAutoscaleTick(t *testing.T) {
	ctx := context.Background()
	mkDB := func(api *fakeAPI, s *Service, id string, autoscale map[string]any) {
		spec := testSpec(EnginePostgreSQL, "17")
		spec.ID = id
		spec.StorageGiB = 20
		if _, err := s.CreateDatabase(ctx, spec); err != nil {
			t.Fatal(err)
		}
		if autoscale != nil {
			values := dig(api.apps[key("argocd", id)], "spec", "source", "helm", "valuesObject").(map[string]any)
			values["autoscale"] = autoscale
		}
		bindVolumes(api, id, "20Gi")
	}
	vpaRec := func(cpu, mem string) map[string]any {
		return map[string]any{"status": map[string]any{"recommendation": map[string]any{
			"containerRecommendations": []any{map[string]any{"target": map[string]any{"cpu": cpu, "memory": mem}}},
		}}}
	}
	resources := func(api *fakeAPI, id string) map[string]any {
		return dig(api.apps[key("argocd", id)], "spec", "source", "helm", "valuesObject", "resources").(map[string]any)
	}

	// VPA recommends above current → bump, clamped to the ceiling.
	api := newFakeAPI()
	s := NewWithAPI(api, testConfig(), "svc-dbaas")
	mkDB(api, s, "pc-d-up", map[string]any{"enabled": true, "maxCpu": 3, "maxMemoryGi": 8, "maxStorageGi": 0})
	api.vpas[key("pc-db-p1", AutoscaleVPAName("pc-d-up"))] = vpaRec("3500m", "6Gi") // cpu ceil 4 → clamp 3
	bumped, err := s.AutoscaleTick(ctx, "p1", nil)
	if err != nil || bumped != 1 {
		t.Fatalf("bumped=%d err=%v", bumped, err)
	}
	if res := resources(api, "pc-d-up"); res["cpu"] != 3 || res["memoryGi"] != 6 {
		t.Fatalf("resources = %v (want cpu 3 clamped, mem 6)", res)
	}

	// Recommendation below current → scale-up-only, untouched.
	api = newFakeAPI()
	s = NewWithAPI(api, testConfig(), "svc-dbaas")
	mkDB(api, s, "pc-d-down", map[string]any{"enabled": true, "maxCpu": 8, "maxMemoryGi": 16, "maxStorageGi": 0})
	api.vpas[key("pc-db-p1", AutoscaleVPAName("pc-d-down"))] = vpaRec("500m", "1Gi")
	if bumped, err = s.AutoscaleTick(ctx, "p1", nil); err != nil || bumped != 0 {
		t.Fatalf("scale-down must be a no-op: bumped=%d err=%v", bumped, err)
	}
	if res := resources(api, "pc-d-down"); res["cpu"] != 2 || res["memoryGi"] != 4 {
		t.Fatalf("resources changed on a downward rec: %v", res)
	}

	// Disk ≥80% full → +20% ceil, clamped to maxStorageGi.
	api = newFakeAPI()
	s = NewWithAPI(api, testConfig(), "svc-dbaas")
	mkDB(api, s, "pc-d-disk", map[string]any{"enabled": true, "maxCpu": 2, "maxMemoryGi": 4, "maxStorageGi": 23})
	bumped, err = s.AutoscaleTick(ctx, "p1", func(_ context.Context, ns string) (map[string]float64, error) {
		if ns != "pc-db-p1" {
			t.Fatalf("ns = %s", ns)
		}
		return map[string]float64{"data-pc-d-disk-1": 0.91, "data-pc-d-other-1": 0.99}, nil
	})
	if err != nil || bumped != 1 {
		t.Fatalf("disk: bumped=%d err=%v", bumped, err)
	}
	storage := dig(api.apps[key("argocd", "pc-d-disk")], "spec", "source", "helm", "valuesObject", "storage").(map[string]any)
	if storage["sizeGi"] != 23 { // 20*1.2=24 → clamp 23
		t.Fatalf("sizeGi = %v, want clamp 23", storage["sizeGi"])
	}

	// A ceiling above the provider's limit (stored before the limit was lowered, or before the default maximums)
	// stops at the limit, for CPU, memory and disk.
	api = newFakeAPI()
	capped := testConfig()
	capped.Limits = Limits{MaxCPU: 3, MaxMemoryGiB: 5, MaxStorageGiB: 22}
	s = NewWithAPI(api, capped, "svc-dbaas")
	mkDB(api, s, "pc-d-cap", map[string]any{"enabled": true, "maxCpu": 8, "maxMemoryGi": 16, "maxStorageGi": 100})
	api.vpas[key("pc-db-p1", AutoscaleVPAName("pc-d-cap"))] = vpaRec("6", "12Gi")
	bumped, err = s.AutoscaleTick(ctx, "p1", func(context.Context, string) (map[string]float64, error) {
		return map[string]float64{"data-pc-d-cap-1": 0.9}, nil
	})
	if err != nil || bumped != 1 {
		t.Fatalf("capped: bumped=%d err=%v", bumped, err)
	}
	storage = dig(api.apps[key("argocd", "pc-d-cap")], "spec", "source", "helm", "valuesObject", "storage").(map[string]any)
	if res := resources(api, "pc-d-cap"); res["cpu"] != 3 || res["memoryGi"] != 5 || storage["sizeGi"] != 22 {
		t.Fatalf("capped: resources = %v, sizeGi = %v (want 3, 5, 22)", res, storage["sizeGi"])
	}

	// A database already above the limit keeps its size on a leg that would only clamp it, while another leg grows.
	api = newFakeAPI()
	capped.Limits = Limits{MaxCPU: 3, MaxMemoryGiB: 8, MaxStorageGiB: 2048}
	s = NewWithAPI(api, capped, "svc-dbaas")
	mkDB(api, s, "pc-d-above", map[string]any{"enabled": true, "maxCpu": 8, "maxMemoryGi": 16, "maxStorageGi": 0})
	resources(api, "pc-d-above")["cpu"] = 6
	api.vpas[key("pc-db-p1", AutoscaleVPAName("pc-d-above"))] = vpaRec("7", "6Gi")
	if bumped, err = s.AutoscaleTick(ctx, "p1", nil); err != nil || bumped != 1 {
		t.Fatalf("above limit: bumped=%d err=%v", bumped, err)
	}
	if res := resources(api, "pc-d-above"); res["cpu"] != 6 || res["memoryGi"] != 6 {
		t.Fatalf("above limit: resources = %v (want cpu 6 kept, mem 6)", res)
	}

	// Disabled database: VPA present but never consulted for a patch.
	api = newFakeAPI()
	s = NewWithAPI(api, testConfig(), "svc-dbaas")
	mkDB(api, s, "pc-d-off", nil)
	api.vpas[key("pc-db-p1", AutoscaleVPAName("pc-d-off"))] = vpaRec("8", "16Gi")
	if bumped, err = s.AutoscaleTick(ctx, "p1", nil); err != nil || bumped != 0 {
		t.Fatalf("disabled: bumped=%d err=%v", bumped, err)
	}

	// No VPA object at all (CRD absent) → clean no-op, no error.
	api = newFakeAPI()
	s = NewWithAPI(api, testConfig(), "svc-dbaas")
	mkDB(api, s, "pc-d-novpa", map[string]any{"enabled": true, "maxCpu": 8, "maxMemoryGi": 16, "maxStorageGi": 0})
	if bumped, err = s.AutoscaleTick(ctx, "p1", nil); err != nil || bumped != 0 {
		t.Fatalf("no vpa: bumped=%d err=%v", bumped, err)
	}
}

func TestMySQLAutoscaleRechecksLiveChartBeforeGrowth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantCPU int
		bumped  int
	}{
		{name: "disk only", wantCPU: 2},
		{name: "CPU can still grow", wantCPU: 3, bumped: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, api, cfg := t.Context(), newFakeAPI(), testConfig()
			cfg.ChartVersion = "0.6.4"
			s := NewWithAPI(api, cfg, "svc-dbaas")
			spec := testSpec(EngineMySQL, "8.4")
			spec.StorageGiB = 20
			if _, err := s.CreateDatabase(ctx, spec); err != nil {
				t.Fatal(err)
			}
			appKey := key(cfg.ArgoNamespace, spec.ID)
			appValues(api.apps[appKey])["autoscale"] = map[string]any{"enabled": true, "maxCpu": 3, "maxStorageGi": 100}
			if tc.bumped > 0 {
				api.vpas[key(NamespaceFor(spec.ProjectID), AutoscaleVPAName(spec.ID))] = map[string]any{"status": map[string]any{"recommendation": map[string]any{
					"containerRecommendations": []any{map[string]any{"target": map[string]any{"cpu": "3"}}},
				}}}
			}
			bindVolumes(api, spec.ID, "20Gi")
			api.ops = nil
			bumped, err := s.AutoscaleTick(ctx, spec.ProjectID, func(context.Context, string) (map[string]float64, error) {
				// The list returned a growth-capable pin, but an operator restored the Application to an older
				// chart before the subsequent live read. Keep the list snapshot separate from the live object.
				live := plainJSON(api.apps[appKey]).(map[string]any)
				dig(live, "spec", "source").(map[string]any)["targetRevision"] = "0.6.3"
				api.apps[appKey] = live
				return map[string]float64{"datadir-" + spec.ID + "-mysql-0": 0.9}, nil
			})
			live := api.apps[appKey]
			storage, _ := appValues(live)["storage"].(map[string]any)
			resources, _ := appValues(live)["resources"].(map[string]any)
			if chart := digStr(live, "spec", "source", "targetRevision"); chart != "0.6.3" {
				t.Fatalf("metrics callback did not change the live chart: %q", chart)
			}
			if size, cpu := intAt(storage, "sizeGi"), intAt(resources, "cpu"); err != nil || bumped != tc.bumped || size != 20 || cpu != tc.wantCPU || tc.bumped == 0 && len(api.ops) != 0 {
				t.Errorf("stored %d GiB and %d CPU, changed=%d, error=%v, writes=%v; want 20 GiB and %d CPU, changed=%d", size, cpu, bumped, err, api.ops, tc.wantCPU, tc.bumped)
			}
		})
	}
}

func TestAutoscaleTickRechecksLiveOptIn(t *testing.T) {
	api, s, spec, c, name := fullDatabase(t, EnginePostgreSQL)
	c["status"].(map[string]any)["phase"] = phaseHealthy
	ctx := t.Context()
	values := storedValues(api, spec.ID)
	auto := map[string]any{"enabled": true, "maxCpu": 4, "maxMemoryGi": 8, "maxStorageGi": 100}
	values["autoscale"] = auto
	api.vpas[key(NamespaceFor(spec.ProjectID), AutoscaleVPAName(spec.ID))] = map[string]any{"status": map[string]any{"recommendation": map[string]any{
		"containerRecommendations": []any{map[string]any{"target": map[string]any{"cpu": "4", "memory": "8Gi"}}},
	}}}
	api.ops = nil
	n, err := s.AutoscaleTick(ctx, spec.ProjectID, func(context.Context, string) (map[string]float64, error) {
		// An explicit opt-out may leave its ceilings in the Application.
		auto["enabled"] = false
		return map[string]float64{name + "-1": 0.9}, nil
	})
	values = storedValues(api, spec.ID)
	resources := values["resources"].(map[string]any)
	storage := values["storage"].(map[string]any)
	if cpu, memory, size := intAt(resources, "cpu"), intAt(resources, "memoryGi"), intAt(storage, "sizeGi"); err != nil || n != 0 || cpu != 2 || memory != 4 || size != 20 || len(api.ops) != 0 {
		t.Errorf("after opt-out: changed=%d error=%v, CPU=%d memory=%d disk=%d, writes=%v", n, err, cpu, memory, size, api.ops)
	}
}

func TestAutoscaleTickOptOutSkipsFullClaims(t *testing.T) {
	api, s, spec, c, name := fullDatabase(t, EnginePostgreSQL)
	ctx := t.Context()
	auto := map[string]any{"enabled": true, "maxStorageGi": 100}
	storedValues(api, spec.ID)["autoscale"] = auto
	// A prior increase is already stored, but not every claim grew. The tick normally repairs this even with no Application write.
	ns := NamespaceFor(spec.ProjectID)
	api.pvcs[key(ns, name+"-1")] = sizedClaim(name+"-1", name, "10Gi", "7")
	var realPatches int
	api.onPatch = func(_ string, dryRun bool) error {
		if dryRun {
			// The same shape as SET_AUTOSCALE off, after the tick has prepared its direct claim update.
			delete(storedValues(api, spec.ID), "autoscale")
		} else {
			realPatches++
		}
		return nil
	}
	usage := func(context.Context, string) (map[string]float64, error) {
		return map[string]float64{name + "-1": 1}, nil
	}
	api.ops = nil
	if n, err := s.AutoscaleTick(ctx, spec.ProjectID, usage); err != nil || n != 0 || realPatches != 0 || claimSizes(api, c) != "10Gi 20Gi 20Gi" || len(api.ops) != 0 {
		t.Fatalf("after opt-out: changed=%d error=%v, real claim patches=%d, claims=%s, writes=%v", n, err, realPatches, claimSizes(api, c), api.ops)
	}
	api.onPatch = nil
	storedValues(api, spec.ID)["autoscale"] = auto
	if n, err := s.AutoscaleTick(ctx, spec.ProjectID, usage); err != nil || n != 0 || claimSizes(api, c) != "20Gi 20Gi 20Gi" {
		t.Errorf("after opting in again: changed=%d error=%v, claims=%s", n, err, claimSizes(api, c))
	}
}

// Every GiB that is stored is billed and storage never shrinks: while a volume of any instance has less than the size
// stored before, or cannot be read, no tick stores a larger one. Once the volumes have it, the disk grows again.
func TestAutoscaleWaitsForTheVolumes(t *testing.T) {
	for _, engine := range []string{EnginePostgreSQL, EngineFerretDB, EngineMySQL, EngineMariaDB, EngineKafka} {
		t.Run(engine, func(t *testing.T) {
			api, cfg := newFakeAPI(), testConfig()
			cfg.ChartVersion = "0.8.0"
			s, spec := NewWithAPI(api, cfg, "svc-dbaas"), testSpec(engine, cfg.Engines[engine].Default)
			if _, err := s.CreateDatabase(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			values := storedValues(api, spec.ID)
			values["instances"], values["autoscale"] = 3, map[string]any{"enabled": true, "maxStorageGi": 100}
			tick := func(what string, want int, fails bool) {
				t.Helper()
				_, err := s.AutoscaleTick(t.Context(), spec.ProjectID, func(context.Context, string) (map[string]float64, error) {
					return map[string]float64{"data-" + spec.ID + "-0": 0.9}, nil
				})
				if got := intAt(storedValues(api, spec.ID)["storage"].(map[string]any), "sizeGi"); got != want || (err != nil) != fails {
					t.Errorf("%s: %d GiB stored, error %v, want %d GiB, error %t", what, got, err, want, fails)
				}
			}
			bindVolumes(api, spec.ID, "20Gi")
			tick("first growth", 24, false)
			tick("the volumes did not grow", 24, false)
			tick("they still did not", 24, false)
			bindVolumes(api, spec.ID, "24Gi")
			for name, claim := range api.pvcs {
				claim["status"].(map[string]any)["capacity"] = map[string]any{"storage": "20Gi"}
				tick("one volume is behind", 24, false)
				delete(api.pvcs, name)
				tick("one volume cannot be read", 24, true)
				break
			}
			bindVolumes(api, spec.ID, "24Gi")
			tick("all volumes grew", 29, false)
		})
	}
}
