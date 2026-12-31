package main

import (
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingprovider"
)

// A billing switch that is on and cannot work names what it still needs, in the words of the settings.
func TestBillingSwitchesNameWhatTheyNeed(t *testing.T) {
	c := &config.Config{}
	c.Billing.Provider, c.Jobs.PlatformEnabled, c.Jobs.SchedulerEnabled = billingprovider.Native, true, true
	if v, s := vaultMeteringNeeds(c), s3PostingNeeds(c); len(v)+len(s) != 0 {
		t.Fatalf("a complete site needs %v and %v", v, s)
	}
	c.Billing.Provider, c.Jobs.PlatformEnabled, c.Jobs.SchedulerEnabled, c.Jobs.MaintenanceOff = billingprovider.External, false, false, true
	if v := vaultMeteringNeeds(c); !slices.Equal(v, []string{nativeBilling, "PROXCLOUD_PLATFORM_ENABLED=true", "PROXCLOUD_JOBS_MAINTENANCE_ENABLED=true"}) {
		t.Fatalf("Vault metering needs %v", v)
	}
	if s := s3PostingNeeds(c); !slices.Equal(s, []string{nativeBilling, schedulerOn}) {
		t.Fatalf("S3 posting needs %v", s)
	}
}
