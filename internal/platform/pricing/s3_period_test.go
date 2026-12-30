package pricing

import (
	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/shopspring/decimal"
	"testing"
	"time"
)

func TestS3PeriodBillGates(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	p := s3meter.Period{Provider: "s", Month: "2026-12", EvidenceSHA256: "h", Lines: []s3meter.PeriodLine{{Bucket: "sample", Generation: "g", Project: "pr", Payer: "pay", RequestsA: 3, RequestsB: 2, PayloadGETBytes: 1_500_000_123}}}
	for _, kind := range []string{"ok", "issued", "wrong-month", "wrong-payer", "wrong-currency", "generic", "missing-price", "duplicate-price", "negative", "filter", "ambiguous-tier", "wrong-method", "hourly"} {
		t.Run(kind, func(t *testing.T) {
			b := &Bill{ID: "b", Status: BillStatusOpen, BillingProfileID: "pay", InvoiceCurrency: "USD", BillingCycle: &BillBillingCycle{&start, &end}}
			r := PricePlanRule{ID: "r", PricePlanID: "plan", TimeUnit: "month", ResourceType: S3PeriodType, ApplyMethod: ApplyAddToTotal}
			for _, name := range []string{"requests_a", "requests_b", "payload_egress_gb"} {
				rate := decimal.RequireFromString("0.01")
				r.Prices = append(r.Prices, PricePlanRulePrice{AttributeName: name, Tiers: []PriceTier{{Value: &rate}}})
			}
			switch kind {
			case "issued":
				b.Status = BillStatusPaid
			case "wrong-month":
				next := end.AddDate(0, 1, 0)
				b.BillingCycle = &BillBillingCycle{&end, &next}
			case "wrong-payer":
				b.BillingProfileID = "other"
			case "wrong-currency":
				b.InvoiceCurrency = "EUR"
			case "generic":
				r.ResourceType = "bucket"
			case "missing-price":
				r.Prices = r.Prices[:2]
			case "duplicate-price":
				r.Prices[2] = r.Prices[1]
			case "negative":
				bad := decimal.NewFromInt(-1)
				r.Prices[1].Tiers[0].Value = &bad
			case "filter":
				r.Filters = []PricePlanRuleFilter{{}}
			case "ambiguous-tier":
				r.Prices[0].Tiers = append(r.Prices[0].Tiers, PriceTier{})
			case "wrong-method":
				r.ApplyMethod = ApplyOverwriteTotal
			case "hourly":
				r.TimeUnit = "hour"
			}
			err := appendS3Items(b, p, "pay", "USD", r, start, end)
			if kind != "ok" {
				if err == nil || len(b.Items) != 0 {
					t.Fatal("unsafe bill changed", err)
				}
				return
			}
			if err != nil || len(b.Items) != 1 || b.Items[0].NetAmount.String() != "0.06500000123" {
				t.Fatal(b.Items, err)
			}
			if err := appendS3Items(b, p, "pay", "USD", r, start, end); err == nil || len(b.Items) != 1 {
				t.Fatal("duplicate billing")
			}
			before, err := S3TariffDigest(r)
			if err != nil {
				t.Fatal(err)
			}
			changed := decimal.NewFromInt(1)
			r.Prices[0].Tiers[0].Value = &changed
			after, err := S3TariffDigest(r)
			if err != nil || before == after {
				t.Fatalf("modified rate retained tariff fingerprint: %v", err)
			}
		})
	}
}
