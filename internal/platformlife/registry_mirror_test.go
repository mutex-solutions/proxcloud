package platformlife

import (
	"encoding/json"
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
