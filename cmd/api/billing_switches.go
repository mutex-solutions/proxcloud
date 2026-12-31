package main

import (
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingprovider"
)

const (
	nativeBilling = "PROXCLOUD_BILLING_PROVIDER=native"
	schedulerOn   = "PROXCLOUD_JOBS_SCHEDULER_ENABLED=true"
)

// vaultMeteringNeeds names the settings without which Vault usage is not recorded; empty: metering can run.
func vaultMeteringNeeds(cfg *config.Config) (needs []string) {
	if cfg.Billing.Provider == billingprovider.External {
		needs = append(needs, nativeBilling)
	}
	if !cfg.Jobs.PlatformEnabled {
		needs = append(needs, "PROXCLOUD_PLATFORM_ENABLED=true")
	}
	if cfg.Jobs.MaintenanceOff {
		needs = append(needs, "PROXCLOUD_JOBS_MAINTENANCE_ENABLED=true")
	}
	return needs
}

// s3PostingNeeds names the settings without which approved S3 periods are not posted.
func s3PostingNeeds(cfg *config.Config) (needs []string) {
	if cfg.Billing.Provider == billingprovider.External {
		needs = append(needs, nativeBilling)
	}
	if !cfg.Jobs.SchedulerEnabled {
		needs = append(needs, schedulerOn)
	}
	return needs
}
