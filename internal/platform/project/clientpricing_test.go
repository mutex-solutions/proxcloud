package project

import "testing"

import "github.com/mutex-solutions/proxcloud/internal/cloud"

func TestTimeUnitSizeInMonth(t *testing.T) {
	// No config → per-unit defaults.
	defaults := map[string]int{"minute": 43200, "hour": 720, "month": 1, "day": 1}
	for tu, want := range defaults {
		if got := timeUnitSizeInMonth(tu, nil); got != want {
			t.Errorf("default %s = %d, want %d", tu, got, want)
		}
	}

	// billingConfiguration.settings.timeUnitLimits OVERRIDES the default (e.g. a 730-hr month).
	limits := map[string]int{"hour": 730, "minute": 43800}
	if got := timeUnitSizeInMonth("hour", limits); got != 730 {
		t.Errorf("override hour = %d, want 730", got)
	}
	if got := timeUnitSizeInMonth("minute", limits); got != 43800 {
		t.Errorf("override minute = %d, want 43800", got)
	}
	// a unit NOT in the override map falls back to its default.
	if got := timeUnitSizeInMonth("month", limits); got != 1 {
		t.Errorf("month (not overridden) = %d, want 1", got)
	}
	// 0 (stored for a null too) keeps the default, as in the charge: not a monthly price of 0.
	if got := timeUnitSizeInMonth("hour", map[string]int{"hour": 0}); got != 720 {
		t.Errorf("hour set to 0 = %d, want the default 720", got)
	}
}

// The preview gives the rules what the bill gives them: a VM is no physical machine, and one of those is rated by its class.
func TestInstanceValuesTellAMachineFromAVM(t *testing.T) {
	for kind, want := range map[string]struct {
		metal bool
		class string
	}{cloud.TypeServer: {false, "Shown name"}, cloud.TypeBaremetalServer: {true, "metal-32c"}} {
		values := instanceValuesFromServer(&cloud.CloudResource{Type: kind, Data: map[string]any{
			"server": map[string]any{"flavor": map[string]any{"name": "Shown name", "slug": "metal-32c", "vcpus": 32}}}})
		if values["is_bareMetal"] != want.metal || values["instance_type"] != want.class {
			t.Errorf("%s: %v", kind, values)
		}
	}
}

func TestInstanceValuesFromVolumeBackedServerDoesNotPriceFlavorDisk(t *testing.T) {
	cr := &cloud.CloudResource{Data: map[string]any{
		"volumeBacked": true,
		"server": map[string]any{
			"flavor": map[string]any{"name": "m1.medium", "disk": 80, "ram": 4096, "vcpus": 2},
		},
	}}
	values := instanceValuesFromServer(cr)
	if values == nil || values["root_disk_gb"] != 0 {
		t.Fatalf("root_disk_gb = %#v, want 0 for volume-backed pricing", values)
	}
}
