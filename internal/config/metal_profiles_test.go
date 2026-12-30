package config

import "testing"

func TestMetalProfilesOptIn(t *testing.T) {
	t.Setenv("PROXCLOUD_CONFIG_FILE", t.TempDir()+"/absent")
	for _, tc := range []struct {
		ledger, profiles string
		ok, on           bool
	}{{"false", "", true, false}, {"true", "", true, false}, {"false", "true", false, false}, {"true", "other", false, false}, {"true", "true", true, true}} {
		t.Setenv("PROXCLOUD_METAL_A_ENABLED", tc.ledger)
		t.Setenv("PROXCLOUD_METAL_PROFILES_ENABLED", tc.profiles)
		c, err := Load()
		if (err == nil) != tc.ok || err == nil && c.MetalProfilesEnabled != tc.on {
			t.Fatal(tc, err)
		}
	}
}
