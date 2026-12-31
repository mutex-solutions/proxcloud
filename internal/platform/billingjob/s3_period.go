package billingjob

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func s3Service(db *pgdoc.DB) *Service {
	return New(Deps{DB: db, Billing: billing.NewRepo(db), Pricing: pricing.NewRepo(db), Projects: project.NewRepo(db), Orgs: org.NewRepo(db), Engine: pricing.NewEngine(nil)})
}

// AuthorizeS3Tariff records a prospective, payer-specific contract. PostgreSQL
// checks the cutoff at insertion (a long transaction must not backdate a rule).
func AuthorizeS3Tariff(ctx context.Context, db *pgdoc.DB, provider, month, payer, plan string) (string, error) {
	start, err := s3meter.ParseMonth(month)
	if err != nil {
		return "", err
	}
	s := s3Service(db)
	var digest string
	err = db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.LockXact(ctx, pricing.ProfileLockKey(payer)); err != nil {
			return err
		}
		profile, err := s.d.Billing.FindByID(ctx, payer)
		if err != nil {
			return err
		}
		if profile == nil || profile.Status != billing.StatusActive || profile.Currency == "" {
			return errors.New("active payer with currency required")
		}
		plans, rules, err := s.chargeRules(ctx, profile, provider, start, pricing.TimeUnitMonth)
		if err != nil {
			return err
		}
		rule, err := s3Rule(profile.PricePlanConfig, plans, rules, provider, plan, start)
		if err != nil {
			return err
		}
		digest, err = pricing.S3TariffDigest(rule)
		if err != nil {
			return err
		}
		tx, err := db.Tx(ctx)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO s3_period_tariff(service_id,month,payer,plan,rule_digest,currency) SELECT $1,$2,$3,$4,$5,$6 WHERE clock_timestamp() < $7::timestamptz ON CONFLICT DO NOTHING`, provider, month, payer, plan, digest, profile.Currency, start)
		if err != nil || tag.RowsAffected() == 1 {
			return err
		}
		return checkTariff(ctx, db, provider, month, payer, plan, digest, profile.Currency, start)
	})
	return digest, err
}

func checkTariff(ctx context.Context, db *pgdoc.DB, provider, month, payer, plan, digest, currency string, start time.Time) error {
	tx, err := db.Tx(ctx)
	if err != nil {
		return err
	}
	var ok bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM s3_period_tariff WHERE service_id=$1 AND month=$2 AND payer=$3 AND plan=$4 AND rule_digest=$5 AND currency=$6 AND authorized_at<$7)`, provider, month, payer, plan, digest, currency, start).Scan(&ok)
	if err == nil && !ok {
		return errors.New("no matching tariff authorized before the month; rates cannot be backdated")
	}
	return err
}

// PostS3Period posts what an operator named: by hand, or through his stored approval
// (PostApprovedS3Periods). Normal cadences, forecasts, and external billing never see
// the sealed resource as a recurring quantity.
func PostS3Period(ctx context.Context, db *pgdoc.DB, l *s3meter.Ledger, month, digest, payer, planID string) (string, error) {
	s := s3Service(db)
	return l.PostVerified(ctx, month, digest, payer, planID, func(ctx context.Context, p s3meter.Period) (string, error) {
		if err := db.LockXact(ctx, pricing.ProfileLockKey(payer)); err != nil {
			return "", err
		}
		start, err := s3meter.ParseMonth(p.Month)
		if err != nil {
			return "", err
		}
		end := start.AddDate(0, 1, 0)
		cfg, _, on, err := s.d.Billing.Configuration(ctx)
		if err != nil {
			return "", err
		}
		profile, err := s.d.Billing.FindByID(ctx, payer)
		if err != nil {
			return "", err
		}
		if !on || profile == nil || profile.Status != billing.StatusActive || profile.Currency != cfg || profile.Currency == "" || (profile.ActivatedAt != nil && profile.ActivatedAt.After(start)) {
			return "", errors.New("active native payer and matching configured base currency required")
		}
		plans, rules, err := s.chargeRules(ctx, profile, p.Provider, start, pricing.TimeUnitMonth)
		if err != nil {
			return "", err
		}
		rule, err := s3Rule(profile.PricePlanConfig, plans, rules, p.Provider, planID, start)
		if err != nil {
			return "", err
		}
		tariff, err := pricing.S3TariffDigest(rule)
		if err != nil {
			return "", err
		}
		if err := checkTariff(ctx, db, p.Provider, month, payer, planID, tariff, profile.Currency, start); err != nil {
			return "", err
		}
		settlement, err := s3Settlement(ctx, db, p.Provider, month, payer)
		if err != nil {
			return "", err
		}
		if settlement.NoCharge != "" {
			return "", errors.New("the period is recorded as no charge")
		}
		checked := map[string]bool{}
		for _, g := range p.Lines {
			if checked[g.Project] {
				continue
			}
			proj, err := s.d.Projects.FindByID(ctx, g.Project)
			if err != nil {
				return "", err
			}
			if proj == nil || !proj.IsEnabled() || !proj.HasService(p.Provider) || (proj.BillingStoppedAt != nil && !proj.BillingStoppedAt.Before(start)) {
				return "", errors.New("project missing, disabled, detached or billing stopped in or after the period")
			}
			id, err := s.payingProfileID(ctx, proj)
			if err != nil {
				return "", err
			}
			if id != payer {
				return "", errors.New("current project payer differs from independent evidence")
			}
			checked[g.Project] = true
		}
		adjust, err := s.billAdjuster(ctx, profile, plans, p.Provider, start, end)
		if err != nil {
			return "", err
		}
		return s.d.Pricing.AddS3Period(ctx, p, payer, profile.Currency, rule, adjust)
	})
}

func s3Rule(cfg *billing.PricePlanConfiguration, plans []pricing.PricePlan, rules []pricing.PricePlanRule, provider, planID string, start time.Time) (pricing.PricePlanRule, error) {
	var zero pricing.PricePlanRule
	if cfg == nil || !slices.Contains(cfg.PricePlanIDs, planID) || cfg.AssignedSince[planID].IsZero() || cfg.AssignedSince[planID].After(start) {
		return zero, errors.New("explicit payer plan assignment must predate the usage month")
	}
	found := false
	for _, pp := range plans {
		if pp.ID == planID && pp.Enabled && pp.AccessMode == pricing.AccessScoped && !pp.ActiveSince.IsZero() && !pp.ActiveSince.After(start) && len(pp.ServiceProviders) == 1 && pp.ServiceProviders[0].ServiceID == provider && pp.ServiceProviders[0].Region == "" {
			found = true
		}
	}
	var matches []pricing.PricePlanRule
	for _, r := range rules {
		if r.ResourceType == pricing.S3PeriodType {
			matches = append(matches, r)
		}
	}
	if !found || len(matches) != 1 || matches[0].PricePlanID != planID {
		return zero, errors.New("need exactly one applicable S3 period rule on the named active, provider-scoped plan")
	}
	return matches[0], nil
}
