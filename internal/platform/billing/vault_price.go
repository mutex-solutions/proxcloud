package billing

import (
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

// VaultPrice is used by both metering and native rating. A missing assignment
// clock does not establish an uninterrupted entitlement to a rate.
func (p *BillingProfile) VaultPrice(plans []pricing.PricePlan, rules []pricing.PricePlanRule, at time.Time) (*pricing.PricePlanRule, string) {
	if p == nil || p.PricePlanConfig == nil {
		return nil, ""
	}
	starts := make(map[string]time.Time, len(p.PricePlanConfig.AssignedSince)+1)
	for id, start := range p.PricePlanConfig.AssignedSince {
		starts[id] = start
	}
	if p.PricePlanConfig.PublicSince != nil {
		starts[""] = *p.PricePlanConfig.PublicSince
	}
	return pricing.VaultTariff(plans, rules, starts, at)
}
