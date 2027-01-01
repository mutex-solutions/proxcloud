package billing

import (
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// VaultPrice is used by both metering and native rating with already-selected plans.
func (p *BillingProfile) VaultPrice(plans []pricing.PricePlan, rules []pricing.PricePlanRule, at time.Time) (*pricing.PricePlanRule, string) {
	if p == nil || p.PricePlanConfig == nil {
		return nil, ""
	}
	starts := make(map[string]time.Time, len(p.PricePlanConfig.PricePlanIDs)+1)
	for _, id := range p.PricePlanConfig.PricePlanIDs {
		starts[id] = p.PricePlanConfig.AssignedSince[id] // zero means assigned, but no recorded start
	}
	if p.PricePlanConfig.PublicSince != nil {
		starts[""] = *p.PricePlanConfig.PublicSince
	}
	return pricing.VaultTariff(plans, rules, starts, at)
}
