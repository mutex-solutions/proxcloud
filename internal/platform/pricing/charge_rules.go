package pricing

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// ChargeRules returns the profile's plans for bill-wide adjustments, but only
// the rate rules for this service and the requested units. Preserve DB errors:
// recording a successful receipt after a failed read would undercharge the cycle.
func (r *Repo) ChargeRules(ctx context.Context, ids []string, includePublic bool, service string, units ...string) ([]PricePlan, []PricePlanRule, error) {
	plans := []PricePlan{}
	for _, id := range ids {
		p, err := r.FindPricePlanByID(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		if p != nil && p.Enabled && p.AccessMode == AccessScoped {
			plans = append(plans, *p)
		}
	}
	if len(ids) == 0 || includePublic {
		public, err := r.PublicPricePlans(ctx)
		if err != nil {
			return nil, nil, err
		}
		plans = append(plans, public...)
	}
	rules := []PricePlanRule{}
	for _, p := range plans {
		if !p.IsServiceProviderScoped(service) {
			continue
		}
		var rs []PricePlanRule
		if err := r.rules.Find(ctx, pgdoc.M{"pricePlanId": p.ID, "timeUnit": pgdoc.M{"$in": units}}, &rs); err != nil {
			return nil, nil, err
		}
		rules = append(rules, rs...)
	}
	return plans, rules, nil
}
