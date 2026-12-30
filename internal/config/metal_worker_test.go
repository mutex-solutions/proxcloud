package config

import "testing"

func TestMetalWorkerFlag(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_METAL_A_ENABLED", "true")
	t.Setenv("PROXCLOUD_METAL_IRONIC_SITE", "s")
	t.Setenv("PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET", "/gateway")
	for _, tc := range []struct {
		delivery, flag string
		enabled, ok    bool
	}{{"false", "", false, true}, {"true", "false", false, true}, {"false", "true", false, false}, {"true", "yes", false, false}, {"true", "true", true, true}} {
		t.Setenv("PROXCLOUD_METAL_DELIVERY_ENABLED", tc.delivery)
		t.Setenv("PROXCLOUD_METAL_WORKER_CHECK_ENABLED", tc.flag)
		c, err := Load()
		if (err == nil) != tc.ok || err == nil && c.MetalWorkerCheckEnabled != tc.enabled {
			t.Fatal(tc, err)
		}
	}
}

func TestWorkerIntentFlag(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	t.Setenv("PROXCLOUD_METAL_A_ENABLED", "true")
	t.Setenv("PROXCLOUD_METAL_DELIVERY_ENABLED", "true")
	t.Setenv("PROXCLOUD_METAL_IRONIC_SITE", "s")
	t.Setenv("PROXCLOUD_METAL_IRONIC_GATEWAY_SOCKET", "/gateway")
	for _, tc := range []struct {
		check, intent string
		on, valid     bool
	}{{"true", "", false, true}, {"true", "false", false, true}, {"false", "true", false, false}, {"true", "yes", false, false}, {"true", "true", true, true}} {
		t.Setenv("PROXCLOUD_METAL_WORKER_CHECK_ENABLED", tc.check)
		t.Setenv("PROXCLOUD_METAL_WORKER_INTENT_ENABLED", tc.intent)
		c, err := Load()
		if (err == nil) != tc.valid || err == nil && c.MetalWorkerIntentEnabled != tc.on {
			t.Fatal(tc, err)
		}
	}
}
