package billingjob

import (
	"context"
	"errors"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/pkg/billingapi"
)

func (s *Service) markVaultPayerMove(ctx context.Context, table, id string) error {
	ok, err := s.d.DB.C(table).SetByID(ctx, id, pgdoc.M{"vaultBillingMoveRevision": pgdoc.NewID()}, nil)
	if err == nil && !ok {
		return errors.New("Vault payer transfer could not be fenced")
	}
	return err
}

// vaultCharges runs off the minute pass so samples recorded after the hourly
// cutoff can still be settled, including the last hour of an open prior month.
// The explicit receipt itself remains an hourly charge, not a minute rate.
func (s *Service) vaultCharges(ctx context.Context, profile *billing.BillingProfile, bc pricing.BillingContext, es *externalservice.ExternalService, start, end, observedBy time.Time) error {
	if !s.d.VaultMetering || es.Type != externalservice.TypeCloud || es.Provider() != "vault" || es.Status != externalservice.StatusPrivate || es.OwningInstallation() == "" || es.Secret != nil || es.AttachToNewProjects() || es.Config[externalservice.DataGoneKey] != nil {
		return nil
	}
	region, _ := es.Config["region"].(string)
	if region == "" {
		return nil
	}
	for _, cycle := range [][2]time.Time{{start, end}, {start.AddDate(0, -1, 0), start}} {
		if err := s.vaultChargeCycle(ctx, profile, bc, es, region, cycle[0], cycle[1], observedBy); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) vaultChargeCycle(ctx context.Context, profile *billing.BillingProfile, bc pricing.BillingContext, es *externalservice.ExternalService, region string, from, until, observedBy time.Time) error {
	db := s.d.Cloud.DB()
	return db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pricing.ProfileLockKey(profile.ID)); err != nil {
			return err
		}
		fresh, err := s.d.Billing.FindByID(tc, profile.ID)
		if err != nil || !passed(fresh) {
			return err
		}
		return s.rateVaultChargeCycle(tc, fresh, bc, es, region, from, until, observedBy)
	})
}

func (s *Service) rateVaultChargeCycle(ctx context.Context, profile *billing.BillingProfile, bc pricing.BillingContext, es *externalservice.ExternalService, region string, from, until, observedBy time.Time) error {
	plans, rules, err := s.chargeRules(ctx, profile, es.ID, from, pricing.TimeUnitHour)
	if err != nil {
		return err
	}
	rule, tariff := profile.VaultPrice(plans, rules, observedBy)
	if rule == nil {
		return nil
	}
	repo := cloud.NewVaultUsageRepo(s.d.Cloud.DB())
	rows, err := repo.Hours(ctx, profile.ID, es.ID, from, until)
	if err != nil {
		return err
	}
	var resources []*billingapi.BillingResource
	for _, row := range rows {
		if b := billingresource.VaultHour(row, profile.ID, es.ID, region, es.OwningInstallation(), tariff, observedBy); b != nil {
			resources = append(resources, b)
		}
	}
	if len(resources) == 0 {
		return nil
	}
	adjust, err := s.billAdjuster(ctx, profile, plans, es.ID, from, until)
	if err != nil {
		return err
	}
	cutoff := observedBy
	if !cutoff.Before(until) {
		cutoff = until // previous bill must already exist and still be open
	}
	rc := pricing.RatingContext{TimeUnit: pricing.TimeUnitHour, CycleTimestamp: cutoff}
	_, err = pricing.ChargeBillingResources(ctx, s.d.Pricing, s.d.Engine, rc, bc, profile.ID, []pricing.PricePlanRule{*rule}, pricing.FromAPIResources(resources), from, until, cutoff, profile.Currency, adjust)
	if errors.Is(err, pricing.ErrChargeReconciliation) && !observedBy.Before(until) {
		return nil // issued or missing prior invoice: never reopen or move a receipt
	}
	return err
}
