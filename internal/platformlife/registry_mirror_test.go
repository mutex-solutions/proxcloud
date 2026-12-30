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
