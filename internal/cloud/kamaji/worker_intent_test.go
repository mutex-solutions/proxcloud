package kamaji

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"testing"
)

func TestWorkerIntentStopsAppAndReplacement(t *testing.T) {
	api := newFakeAPI()
	s := NewWithAPI(api, testCfg(), "k")
	api.apps[s.cfg.ArgoNamespace+"/c"] = map[string]any{"metadata": map[string]any{"name": "c", "uid": "u", "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelProject: "p", LabelService: "k"}}}
	hold := errors.New("worker pending")
	calls := 0
	s.WorkerChangeGuard = func(ctx context.Context, service, project, id, uid string) error {
		calls++
		if service != "k" || project != "p" || id != "c" || uid != "u" || ctx.Value(heldApp{}) != s.appLockName(id) {
			t.Fatal("unlocked or unrelated guard")
		}
		return hold
	}
	if err := s.PatchClusterApp(t.Context(), "c", func(map[string]any) error { t.Fatal("placement callback ran"); return nil }); err != hold {
		t.Fatal(err)
	}
	if err := s.ReplaceMachine(t.Context(), "c", "vm", true); err != hold {
		t.Fatal(err)
	}
	if calls != 2 || len(api.deleted) != 0 || len(api.listed) != 0 {
		t.Fatal("work ran before guard", calls, api.deleted, api.listed)
	}
}

// Of a bound cluster only the binding's own writer changes the Application, once, and it changes the placement alone.
func TestSetMetalWorkerPolicy(t *testing.T) {
	ctx := t.Context()
	api := newFakeAPI()
	s := NewWithAPI(api, testCfg(), "k")
	key := s.cfg.ArgoNamespace + "/c"
	set := func(chart string) {
		api.apps[key] = map[string]any{
			"metadata": map[string]any{"name": "c", "namespace": s.cfg.ArgoNamespace, "uid": "u", "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelProject: "p", LabelService: "k"}},
			"spec":     map[string]any{"source": map[string]any{"targetRevision": chart, "helm": map[string]any{"valuesObject": map[string]any{"kubernetesVersion": "1.35.10"}}}},
		}
	}
	values := func() map[string]any {
		v, _ := dig(api.apps[key], "spec", "source", "helm", "valuesObject").(map[string]any)
		return v
	}
	held := errors.New("held")
	s.WorkerChangeGuard = func(context.Context, string, string, string, string) error { return held }
	s.WorkerBindingGuard = func(_ context.Context, service, project, id, uid, request string) error {
		if service != "k" || project != "p" || id != "c" || uid != "u" {
			t.Fatal("unrelated guard")
		}
		if request != "r" {
			return held
		}
		return nil
	}
	ip := netip.MustParseAddr("10.100.0.9")
	bind := func(request string) (bool, error) {
		return s.SetMetalWorkerPolicy(ctx, "p", "c", "u", request, "metal-1", ip)
	}
	set("0.3.4")
	if _, err := bind("r"); !errors.Is(err, errWorkerChart) {
		t.Fatal("a chart that ignores the placement took it", err)
	}
	set(MetalWorkerChartVersion)
	if _, err := bind("other"); !errors.Is(err, held) || values()["metalWorker"] != nil {
		t.Fatal("another intent wrote", err)
	}
	if _, err := s.SetMetalWorkerPolicy(ctx, "p", "c", "other", "r", "metal-1", ip); !errors.Is(err, ErrNoCluster) {
		t.Fatal("another Application was written", err)
	}
	if changed, err := bind("r"); err != nil || !changed {
		t.Fatal(changed, err)
	}
	want := map[string]any{"kubernetesVersion": "1.35.10", "metalWorker": map[string]any{"intent": "r", "nodeName": "metal-1", "cidr": "10.100.0.9/32"}}
	if !reflect.DeepEqual(values(), want) || digStr(api.apps[key], "spec", "source", "targetRevision") != MetalWorkerChartVersion {
		t.Fatalf("values %v", values())
	}
	if changed, err := bind("r"); err != nil || changed {
		t.Fatal("repeated bind wrote again", changed, err)
	}
	if err := s.PatchClusterApp(ctx, "c", func(map[string]any) error { return nil }); !errors.Is(err, held) {
		t.Fatal("an ordinary change passed", err)
	}
}

// A planning hold does not stop the move onto the first chart that knows physical workers, and nothing after it.
func TestChartUpgradeUnderPlanningHold(t *testing.T) {
	ctx := t.Context()
	api := newFakeAPI()
	s := NewWithAPI(api, testCfg(), "k")
	s.cfg.ChartVersion = "0.3.6"
	key := s.cfg.ArgoNamespace + "/c"
	held := errors.New("held")
	s.WorkerChangeGuard = func(context.Context, string, string, string, string) error { return held }
	planned := true
	s.WorkerChartUpgradeGuard = func(context.Context, string, string, string, string) error {
		if planned {
			return nil
		}
		return held
	}
	for _, tt := range []struct {
		name, from, to   string
		planned, applied bool
	}{
		{"prerequisite", "0.3.3", "0.3.6", true, true},
		{"bound", "0.3.3", "0.3.6", false, false},
		{"later update", "0.3.5", "0.3.6", true, false},
		{"not the provider's pin", "0.3.3", "0.3.5", true, false},
	} {
		planned = tt.planned
		api.apps[key] = map[string]any{
			"metadata": map[string]any{"name": "c", "namespace": s.cfg.ArgoNamespace, "uid": "u", "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelProject: "p", LabelService: "k"}},
			"spec":     map[string]any{"source": map[string]any{"targetRevision": tt.from, "helm": map[string]any{"valuesObject": map[string]any{}}}},
		}
		err := s.SetChartVersion(ctx, "c", tt.to)
		if got := digStr(api.apps[key], "spec", "source", "targetRevision"); (got == tt.to) != tt.applied || errors.Is(err, held) == tt.applied {
			t.Errorf("%s: chart %s, %v", tt.name, got, err)
		}
	}
}

func TestWorkerAPIAdmitsTheAddress(t *testing.T) {
	ctx := t.Context()
	fake := newFakeAPI()
	s := NewWithAPI(fake, testCfg(), "k")
	key := NamespaceFor("p") + "/" + ControlPlaneName("c")
	source := netip.MustParseAddr("10.100.0.9")
	for _, tt := range []struct {
		ranges any
		ok     bool
	}{{nil, true}, {[]any{"198.51.100.0/24", "10.100.0.9/32"}, true}, {[]any{"10.100.0.0/24"}, true}, {[]any{"198.51.100.0/24"}, false}, {[]any{}, false}} {
		profile := map[string]any{}
		if tt.ranges != nil {
			profile[apiSourceRanges] = tt.ranges
		}
		fake.tcps[key] = map[string]any{"spec": map[string]any{"networkProfile": profile}}
		if err := s.CheckWorkerAdmitted(ctx, "p", "c", source); (err == nil) != tt.ok {
			t.Errorf("%v: %v", tt.ranges, err)
		}
	}
	delete(fake.tcps, key)
	if err := s.CheckWorkerAdmitted(ctx, "p", "c", source); err == nil {
		t.Error("no control plane")
	}
	for endpoint, ok := range map[string]bool{"192.0.2.5:6443": true, "192.0.2.5:443": false, "api.example.com:6443": false, "[2001:db8::1]:6443": false, "": false} {
		fake.tcps[key] = map[string]any{"status": map[string]any{"controlPlaneEndpoint": endpoint, "kubernetesResources": map[string]any{"version": map[string]any{"status": "Ready"}}}}
		if ip, err := s.WorkerEndpoint(ctx, "p", "c"); (err == nil) != ok || ok && ip.String() != "192.0.2.5" {
			t.Errorf("%q: %v %v", endpoint, ip, err)
		}
	}
	for _, tt := range []struct{ version, status, want string }{{"v1.35.10", "Ready", "1.35.10"}, {"1.35.10", "Ready", "1.35.10"}, {"v1.35.10", "Upgrading", ""}, {"v1.35", "Ready", ""}, {"v1.35.10-x; reboot", "Ready", ""}, {"", "Ready", ""}} {
		fake.tcps[key] = map[string]any{"spec": map[string]any{"kubernetes": map[string]any{"version": tt.version}}, "status": map[string]any{"kubernetesResources": map[string]any{"version": map[string]any{"status": tt.status}}}}
		if got, err := s.WorkerVersion(ctx, "p", "c"); got != tt.want || (err == nil) != (tt.want != "") {
			t.Errorf("%+v: %q %v", tt, got, err)
		}
	}
}

// The detach takes the placement out once, and is done only when ArgoCD has applied the cluster without it.
func TestClearMetalWorkerPolicy(t *testing.T) {
	ctx := t.Context()
	api := newFakeAPI()
	s := NewWithAPI(api, testCfg(), "k")
	key := s.cfg.ArgoNamespace + "/c"
	api.apps[key] = map[string]any{
		"metadata": map[string]any{"name": "c", "namespace": s.cfg.ArgoNamespace, "uid": "u", "labels": map[string]any{LabelManagedBy: ManagedByValue, LabelProject: "p", LabelService: "k"}},
		"spec": map[string]any{"source": map[string]any{"targetRevision": MetalWorkerChartVersion, "helm": map[string]any{"valuesObject": map[string]any{
			"kubernetesVersion": "1.35.10", "metalWorker": map[string]any{"intent": "r", "nodeName": "metal-1", "cidr": "10.100.0.9/32"}}}}},
	}
	held := errors.New("held")
	s.WorkerChangeGuard = func(context.Context, string, string, string, string) error { return held }
	leaving := false
	s.WorkerDetachGuard = func(_ context.Context, service, project, id, uid, request string) error {
		if service != "k" || project != "p" || id != "c" || uid != "u" {
			t.Fatal("unrelated guard")
		}
		if !leaving {
			return held
		}
		return nil
	}
	clear := func(request string) (bool, error) { return s.ClearMetalWorkerPolicy(ctx, "p", "c", "u", request) }
	if _, err := clear("r"); !errors.Is(err, held) {
		t.Fatal("a binding that is not leaving was cleared", err)
	}
	leaving = true
	if _, err := clear("other"); err == nil || dig(api.apps[key], "spec", "source", "helm", "valuesObject", "metalWorker") == nil {
		t.Fatal("the placement of another intent was cleared", err)
	}
	if done, err := clear("r"); err != nil || done {
		t.Fatal(done, err)
	}
	if got := dig(api.apps[key], "spec", "source", "helm", "valuesObject"); !reflect.DeepEqual(got, map[string]any{"kubernetesVersion": "1.35.10"}) {
		t.Fatalf("values %v", got)
	}
	if done, err := clear("r"); err != nil || done {
		t.Fatal("done before ArgoCD applied it", err)
	}
	api.apps[key]["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": jsonCopy(api.apps[key]["spec"])}}
	if done, err := clear("r"); err != nil || !done {
		t.Fatal(done, err)
	}
}
