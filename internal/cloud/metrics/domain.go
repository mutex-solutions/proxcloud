package metrics

import (
	"time"

	"github.com/shopspring/decimal"
)

// BillBillingCycle is the billing-cycle window (also embedded in bills).
type BillBillingCycle struct {
	StartDate *time.Time `json:"startDate,omitempty"`
	EndDate   *time.Time `json:"endDate,omitempty"`
}

// UsageMetricsDetails holds network traffic in MB,
// public/private incoming/outgoing + totals (decimal.Decimal,
// stored as decimal strings in jsonb).
type UsageMetricsDetails struct {
	IncomingPublicTrafficMb  decimal.Decimal `json:"incomingPublicTrafficMb"`
	IncomingPrivateTrafficMb decimal.Decimal `json:"incomingPrivateTrafficMb"`
	OutgoingPublicTrafficMb  decimal.Decimal `json:"outgoingPublicTrafficMb"`
	OutgoingPrivateTrafficMb decimal.Decimal `json:"outgoingPrivateTrafficMb"`
	TotalPublicTrafficMb     decimal.Decimal `json:"totalPublicTrafficMb"`
	TotalPrivateTrafficMb    decimal.Decimal `json:"totalPrivateTrafficMb"`
	TotalTrafficMb           decimal.Decimal `json:"totalTrafficMb"`
}

// UsageMetrics is the usageMetrics collection document — one per (resource, billing
// cycle), holding the month's accumulated usage that the rating cron charges from.
type UsageMetrics struct {
	ID           string               `json:"id,omitempty"`
	ResourceID   string               `json:"resourceId,omitempty"`
	ResourceType string               `json:"resourceType,omitempty"`
	BillingCycle *BillBillingCycle    `json:"billingCycle,omitempty"`
	Details      *UsageMetricsDetails `json:"details,omitempty"`
	// PayerID is the billing profile that paid for the resource when Details was last written, and Payers are those that paid
	// earlier in this cycle, oldest first. The database keeps both (keepPayers). nil: written before it did.
	PayerID   *string      `json:"payerId,omitempty"`
	Payers    []UsagePayer `json:"payers,omitempty"`
	CreatedAt *time.Time   `json:"createdAt,omitempty"`
	UpdatedAt *time.Time   `json:"updatedAt,omitempty"`
}

// UsagePayer is a profile that paid until the cycle's totals stood at Until.
type UsagePayer struct {
	PayerID string              `json:"payerId"`
	Until   UsageMetricsDetails `json:"until"`
}

func (d *UsageMetricsDetails) fields() []*decimal.Decimal {
	return []*decimal.Decimal{&d.IncomingPublicTrafficMb, &d.IncomingPrivateTrafficMb, &d.OutgoingPublicTrafficMb,
		&d.OutgoingPrivateTrafficMb, &d.TotalPublicTrafficMb, &d.TotalPrivateTrafficMb, &d.TotalTrafficMb}
}

// PaidBy is the part of the cycle's totals that was metered while payerID paid. The whole totals for no payer in particular, or
// when the payers are not known. Nothing that was metered under a profile before counts for the one that pays now.
func (m *UsageMetrics) PaidBy(payerID string) *UsageMetricsDetails {
	if payerID == "" || m.PayerID == nil || m.Details == nil {
		return m.Details
	}
	own, last := zeroDetails(), zeroDetails()
	add := func(until UsageMetricsDetails) {
		sum, from, to := own.fields(), last.fields(), until.fields()
		for i := range sum {
			// A total that went down (another metrics source) owes nothing.
			*sum[i] = sum[i].Add(decimal.Max(decimal.Zero, to[i].Sub(*from[i])))
		}
	}
	for _, p := range m.Payers {
		if p.PayerID == payerID {
			add(p.Until)
		}
		last = &p.Until
	}
	if *m.PayerID == payerID {
		add(*m.Details)
	}
	return own
}

// zeroDetails is the zero-initialised details for a freshly-created month doc.
func zeroDetails() *UsageMetricsDetails {
	return &UsageMetricsDetails{
		IncomingPublicTrafficMb:  decimal.Zero,
		IncomingPrivateTrafficMb: decimal.Zero,
		OutgoingPublicTrafficMb:  decimal.Zero,
		OutgoingPrivateTrafficMb: decimal.Zero,
		TotalPublicTrafficMb:     decimal.Zero,
		TotalPrivateTrafficMb:    decimal.Zero,
		TotalTrafficMb:           decimal.Zero,
	}
}
