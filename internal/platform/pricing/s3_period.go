package pricing

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/shopspring/decimal"
)

const S3PeriodType = "s3_verified_period"

// Fingerprint the exact stored rule (including its ID) before the month begins.
// No rate change or rule replacement can silently reprice a closed period.
func S3TariffDigest(rule PricePlanRule) (string, error) {
	if _, _, err := s3Amounts(s3meter.PeriodLine{}, rule); err != nil {
		return "", err
	}
	b, err := json.Marshal(rule)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

// This opt-in rule has no existence or elapsed-time quantity. Unsupported rule
// shapes fail rather than silently rating a different contract than the plan.
func s3Amounts(g s3meter.PeriodLine, rule PricePlanRule) (BillItemAppliedPricePlanRule, decimal.Decimal, error) {
	var result BillItemAppliedPricePlanRule
	if rule.ResourceType != S3PeriodType || rule.ID == "" || rule.TimeUnit != TimeUnitMonth || rule.ApplyMethod != ApplyAddToTotal || len(rule.Filters) != 0 || len(rule.Modifiers) != 0 || len(rule.Prices) != 3 {
		return result, decimal.Zero, errors.New("need one explicit three-attribute monthly S3 rule, without filters or modifiers")
	}
	q := map[string]decimal.Decimal{"requests_a": decimal.NewFromInt(g.RequestsA), "requests_b": decimal.NewFromInt(g.RequestsB), "payload_egress_gb": decimal.New(g.PayloadGETBytes, -9)}
	result.PricePlanRuleID = rule.ID
	result.TimeUnit = TimeUnitMonth
	total := decimal.Zero
	for _, p := range rule.Prices {
		v, ok := q[p.AttributeName]
		if !ok || len(p.Tiers) != 1 {
			return result, decimal.Zero, errors.New("invalid S3 attribute or tier")
		}
		delete(q, p.AttributeName)
		tier := p.Tiers[0]
		if (tier.From != nil && !tier.From.IsZero()) || tier.To != nil || tier.Value == nil || tier.Value.IsNegative() || tier.Value.Exponent() < -7 || tier.Value.GreaterThan(decimal.NewFromInt(1_000_000)) {
			return result, decimal.Zero, errors.New("S3 rate must be one unbounded nonnegative unit price, up to 1,000,000 with at most seven fractional places")
		}
		net := v.Mul(*tier.Value)
		total = total.Add(net)
		result.AppliedAmounts = append(result.AppliedAmounts, BillItemAppliedPricePlanRuleAmount{AttributeName: p.AttributeName, LastAttributeValue: v.String(), NetAmount: net})
	}
	return result, total, nil
}

// AddS3Period never opens a bill. Caller must already hold the period receipt
// transaction and ProfileLockKey, and have verified the plan and profile.
func (r *Repo) AddS3Period(ctx context.Context, p s3meter.Period, payer, currency string, rule PricePlanRule, adjust func(*Bill)) (string, error) {
	if _, err := r.db.Tx(ctx); err != nil {
		return "", err
	}
	start, err := s3meter.ParseMonth(p.Month)
	if err != nil {
		return "", err
	}
	end := start.AddDate(0, 1, 0)
	var bills []Bill
	err = r.bills.Find(ctx, pgdoc.M{"billingProfileId": payer, "billingCycle.startDate": pgdoc.M{"$gte": start, "$lt": end}}, &bills)
	if err != nil {
		return "", err
	}
	if len(bills) != 1 {
		return "", ErrChargeReconciliation
	}
	b := &bills[0]
	if err := appendS3Items(b, p, payer, currency, rule, start, end); err != nil {
		return "", err
	}
	if adjust != nil {
		adjust(b)
	}
	ClampAdjustments(b)
	_, err = r.saveBill(ctx, b)
	return b.ID, err
}

func appendS3Items(b *Bill, p s3meter.Period, payer, currency string, rule PricePlanRule, start, end time.Time) error {
	if b.Status != BillStatusOpen || b.BillingProfileID != payer || currency == "" || b.InvoiceCurrency != currency || b.BillingCycle == nil || b.BillingCycle.StartDate == nil || !b.BillingCycle.StartDate.Equal(start) || b.BillingCycle.EndDate == nil || !b.BillingCycle.EndDate.Equal(end) {
		return ErrChargeReconciliation
	}
	used := map[string]bool{}
	for _, it := range b.Items {
		if it.ResourceType == S3PeriodType {
			used[it.ResourceID] = true
		}
	}
	items := []BillItem{}
	for _, g := range p.Lines {
		if g.Payer != payer || g.Project == "" || g.Generation == "" || g.RequestsA < 0 || g.RequestsB < 0 || g.PayloadGETBytes < 0 {
			return errors.New("invalid payer projection")
		}
		key, _ := json.Marshal([]string{p.Provider, p.Month, g.Generation})
		id := fmt.Sprintf("s3-period:%x", sha256.Sum256(key))
		if used[id] {
			return ErrChargeReconciliation
		}
		used[id] = true
		applied, total, err := s3Amounts(g, rule)
		if err != nil {
			return err
		}
		items = append(items, BillItem{Name: g.Bucket + " S3 requests and payload egress", ResourceID: id, ProjectID: g.Project, ResourceType: S3PeriodType, Currency: currency, NetAmount: total, AppliedPricePlanRules: []BillItemAppliedPricePlanRule{applied}, Metadata: map[string]any{"service_id": p.Provider, "bucket_resource_id": g.Generation, "usage_month": p.Month, "payload_get_bytes": fmt.Sprint(g.PayloadGETBytes), "evidence_sha256": p.EvidenceSHA256, "price_plan_id": rule.PricePlanID}})
	}
	b.Items = append(b.Items, items...)
	return nil
}
