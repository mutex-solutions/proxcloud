package platformlife

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestRegistryMirrorOptIn(t *testing.T) {
	keys, err := newRegistryKeys(nil)
	if err != nil {
		t.Fatal(err)
	}
	in := renderInput()
	in.Registry = &RenderRegistry{RegistryStatus: RegistryStatus{Host: registryHost, QuotaGiB: 10}}
	if _, exists := registryChartValues(in.Registry)["mirrors"]; exists || keys.MirrorKey != "" {
		t.Fatal("old registries changed")
	}
	keys.MirrorKey = newMirrorKey()
	in.Registry.Mirrors = MirrorSpec{Enabled: true, GitHub: true, Anonymous: true}
	body := RegistryProviderBody(in, keys, false)
	es := externalservice.ExternalService{Config: body["config"].(map[string]any), Secret: body["secret"]}
	cfg, err := es.RegistryConfig()
	if err != nil || !cfg.Mirrors.Allows("ghcr.io", true) || cfg.Mirrors.Max != 5 || cfg.Mirrors.Allows("docker.io", true) {
		t.Fatal("unexpected provider settings", err)
	}
	values := registryChartValues(in.Registry)
	raw, _ := json.Marshal(values)
	if values["mirrors"] != true || strings.Contains(string(raw), keys.MirrorKey) {
		t.Error("worker absent or key in chart values")
	}
	var store Store
	sealed := store.seal(Secrets{Registry: keys}, func(v string) string { return "sealed:" + v })
	if sealed.Registry.MirrorKey != "sealed:"+keys.MirrorKey {
		t.Fatal("key not sealed")
	}
	in.Registry.Mirrors = MirrorSpec{}
	next, err := AdoptProvider([]map[string]any{body}, RegistryProviderBody(in, keys, false))
	if err != nil || next == nil || dig(next, "config", "registry", "mirrors") != nil {
		t.Fatal("stale mirror settings", err)
	}
}

func TestRegistryMirrorEgressCheck(t *testing.T) {
	keys, err := newRegistryKeys(nil)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mirror/egress" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("expected a portal pass")
		}
		if r.URL.Query().Get("host") == "ghcr.io" {
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(503)
	}))
	defer front.Close()
	check := func(p MirrorSpec) Check {
		return mirrorEgressCheck(t.Context(), front.Client(), strings.TrimPrefix(front.URL, "https://"), keys, p)
	}
	if check(MirrorSpec{GitHub: true}).Status != CheckOK || check(MirrorSpec{GitHub: true, Docker: true}).Status != CheckWarn || check(MirrorSpec{AnyPublic: true}).Status != CheckWarn {
		t.Fatal("egress status")
	}
}

// ArgoCD never prunes the registry, so the run takes the worker away once the Application no longer asks for it.
func TestRegistryMirrorOffRemovesWorker(t *testing.T) {
	p := newPlatform(t, RunApply)
	p.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		in.Spec.Registry = withRegistry()
		st := in.registryWanted()
		st.Mirrors = MirrorSpec{Enabled: true}
		in.Status.Registry = &st
	})
	run, in, sec := p.state.snapshot()
	x := &acq{run: run, in: in, sec: sec, r: p.r, j: p.job, runID: run.ID, bom: embedded(t), lost: func() bool { return false }}
	seed, err := x.seed()
	if err != nil {
		t.Fatal(err)
	}
	wl := tlsTestClient(t, p.wl)
	objects := map[string]string{
		"/apis/apps/v1/namespaces/registry/deployments/registry-mirror":                "apps/Deployment",
		"/api/v1/namespaces/registry/services/registry-mirror":                         "/Service",
		"/apis/cilium.io/v2/namespaces/registry/ciliumnetworkpolicies/registry-mirror": "cilium.io/CiliumNetworkPolicy",
	}
	put := func(app string) {
		for path, kind := range objects {
			p.wl.put(path, map[string]any{"metadata": map[string]any{"resourceVersion": "1",
				"annotations": map[string]any{"argocd.argoproj.io/tracking-id": app + ":" + kind + ":registry/registry-mirror"}}})
		}
	}
	asks := func(mirrors bool) {
		p.seed.put(registryAppObj, map[string]any{"spec": map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{"mirrors": mirrors}}}}})
	}
	for _, tc := range []struct {
		app   string
		asked bool
		gone  bool
	}{{registryApp, true, false}, {"site-app", false, false}, {registryApp, false, true}} {
		put(tc.app)
		asks(tc.asked)
		if err := x.registryMirrorOff(t.Context(), seed, wl); err != nil {
			t.Fatal(err)
		}
		for path := range objects {
			if (p.wl.obj(path) == nil) != tc.gone {
				t.Errorf("tracked by %s, mirrors asked %v: wrong cleanup of %s", tc.app, tc.asked, path)
			}
		}
	}
}
