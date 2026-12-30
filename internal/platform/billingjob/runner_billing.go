package billingjob

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func (s *Service) runnerTotals(ctx context.Context, profile, service string, rules []pricing.PricePlanRule, from, until, at time.Time) ([]*billingapi.BillingResource, error) {
	if !hasRunnerRate(rules) {
		return nil, nil
	}
	rows, err := s.d.Cloud.FindRunnerJobArchives(ctx, profile, service, from, until)
	if err != nil {
		return nil, err
	}
	var out []*billingapi.BillingResource
	for _, h := range rows {
		if b := billingresource.RunnerJobTotal(h, profile, from, until, at); b != nil {
			out = append(out, b)
		}
	}
	return out, nil
}

func hasRunnerRate(rules []pricing.PricePlanRule) bool {
	for _, r := range rules {
		if strings.EqualFold(r.ResourceType, billingresource.RunnerType) && strings.EqualFold(r.TimeUnit, pricing.TimeUnitMinute) && r.ApplyMethod == pricing.ApplyOverwriteTotal {
			return true
		}
	}
	return false
}

// correctPreviousRunnerMonth touches runner totals only. A send either holds
// this same profile lock first (and the issued bill is then immutable), or
// observes all the corrections. Passing `until` as the charge clock prevents
// a missing previous bill from being opened here.
func (s *Service) correctPreviousRunnerMonth(ctx context.Context, profile *billing.BillingProfile, bc pricing.BillingContext, services []externalservice.ExternalService, currentStart, observedBy time.Time) error {
	from := currentStart.AddDate(0, -1, 0)
	type candidate struct {
		service string
		plans   []pricing.PricePlan
		rules   []pricing.PricePlanRule
	}
	var candidates []candidate
	for _, es := range services {
		if !es.IsProxmox() {
			continue
		}
		plans, rules, err := s.chargeRules(ctx, profile, es.ID, from, pricing.TimeUnitMinute)
		if err != nil {
			return err
		}
		if hasRunnerRate(rules) {
			candidates = append(candidates, candidate{es.ID, plans, rules})
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	db := s.d.Cloud.DB()
	return db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pricing.ProfileLockKey(profile.ID)); err != nil {
			return err
		}
		open, err := s.d.Pricing.CanCorrectOpenBill(tc, profile.ID, from, currentStart)
		if err != nil || !open {
			return err
		}
		for _, c := range candidates {
			rows, err := s.runnerTotals(tc, profile.ID, c.service, c.rules, from, currentStart, observedBy)
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				continue
			}
			adjust, err := s.billAdjuster(tc, profile, c.plans, c.service, from, currentStart)
			if err != nil {
				return err
			}
			rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitMinute, CycleTimestamp: currentStart}
			_, err = pricing.ChargeBillingResources(tc, s.d.Pricing, s.d.Engine, rc, bc, profile.ID, c.rules, pricing.FromAPIResources(rows), from, currentStart, currentStart, profile.Currency, adjust)
			if errors.Is(err, pricing.ErrChargeReconciliation) {
				return nil // immutable issued cycle, never queue a retry into a different month
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}
