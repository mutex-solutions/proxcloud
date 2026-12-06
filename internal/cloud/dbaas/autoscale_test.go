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
