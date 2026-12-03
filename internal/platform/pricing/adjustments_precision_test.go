package pricing

import (
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

// A savings discount is the contract's rate, to the digit. The fraction was taken at two significant
// digits: 12.5% discounted 13%, 7.25% discounted 7.3%, 0.125% discounted 0.13%.
func TestSavingsDiscountRateIsExact(t *testing.T) {
	e := NewEngine(nil)
	for _, c := range []struct{ committed, rate, usage, want string }{
		{"1000", "12.5", "1000", "-125"},            // was -130
		{"1000", "7.25", "1500", "-72.5"},           // was -73
		{"1234", "10", "2000", "-123.4"},            // unchanged: 0.1 is exact at two digits
		{"200", "0.125", "200", "-0.25"},            // was -0.26
		{"333.33", "33.333", "400", "-111.1088889"}, // 333.33 × 0.33333
	} {
		contract := SavingsContractAdj{ID: "c", MonthlyCommittedAmount: d(c.committed), DiscountRate: d(c.rate),
			Targets: []AdjustmentTarget{{ResourceType: "instance"}}}
		bill := billWith(item("instance", c.usage))
		e.ApplySavingsContractDiscounts(bill, []SavingsContractAdj{contract}, nil)
		if got := adjAmount(t, bill); !got.Equal(d(c.want)) {
			t.Errorf("committed %s at %s%%, usage %s: discount = %s, want %s", c.committed, c.rate, c.usage, got, c.want)
		}
	}
}

// The policy the engine has always had and the unreachable branch hid: usage below the commitment
// is billed at list price. No discount, and no charge for the part of the commitment not used.
func TestSavingsContractBelowCommitmentChargesNoShortfall(t *testing.T) {
	e := NewEngine(nil)
	contract := SavingsContractAdj{ID: "c", MonthlyCommittedAmount: d("1000"), DiscountRate: d("12.5"),
		Targets: []AdjustmentTarget{{ResourceType: "instance"}}}
	for _, usage := range []string{"0", "1", "874.99", "875", "999.99"} {
		bill := billWith(item("instance", usage))
		e.ApplySavingsContractDiscounts(bill, []SavingsContractAdj{contract}, nil)
		if len(bill.Adjustments) != 0 {
			t.Errorf("usage %s below a commitment of 1000: adjustments = %+v, want none", usage, bill.Adjustments)
		}
	}
	// At and above the commitment the adjustment is a discount, never a charge.
	for _, usage := range []string{"1000", "1000.01", "5000"} {
		if got := savingsAdjustmentAmount(&contract, d(usage)); !got.Equal(d("-125")) {
			t.Errorf("usage %s: adjustment = %s, want -125", usage, got)
		}
	}
}

// Adjustments never take a bill below zero: the excess comes off the discounts, last one first.
func TestClampAdjustmentsKeepsTheNetAtZeroOrAbove(t *testing.T) {
	amt := func(s string) *decimal.Decimal { v := d(s); return &v }
	// A flat subtract of 50 on 20 of usage.
	bill := billWith(item("instance", "20"))
	bill.Adjustments = []BillAdjustment{{Amount: amt("-50"), PriceAdjustmentRuleID: "r1"}}
	if took := ClampAdjustments(bill); !took.Equal(d("30")) || !bill.Adjustments[0].Amount.Equal(d("-20")) {
		t.Fatalf("flat subtract: took %s, adjustment %s; want 30 and -20", took, bill.Adjustments[0].Amount)
	}
	if net := GetNetAmountBillProductCurrencyWithAdjustments(bill); !net.IsZero() {
		t.Fatalf("net = %s, want 0", net)
	}
	// Two discounts and a surcharge: 100 + 10 − 80 − 60 = −30; the last discount gives the 30 back.
	bill = billWith(item("instance", "100"))
	bill.Adjustments = []BillAdjustment{{Amount: amt("-80"), ContractID: "c1"}, {Amount: amt("10")}, {Amount: amt("-60"), PriceAdjustmentRuleID: "r1"}}
	ClampAdjustments(bill)
	if !bill.Adjustments[0].Amount.Equal(d("-80")) || !bill.Adjustments[1].Amount.Equal(d("10")) || !bill.Adjustments[2].Amount.Equal(d("-30")) {
		t.Fatalf("adjustments after the clamp: %s %s %s", bill.Adjustments[0].Amount, bill.Adjustments[1].Amount, bill.Adjustments[2].Amount)
	}
	// The last discount is not enough: the one before gives the rest.
	bill = billWith(item("instance", "5"))
	bill.Adjustments = []BillAdjustment{{Amount: amt("-80")}, {Amount: amt("-10")}}
	ClampAdjustments(bill)
	if !bill.Adjustments[0].Amount.Equal(d("-5")) || !bill.Adjustments[1].Amount.IsZero() {
		t.Fatalf("adjustments after the clamp: %s %s", bill.Adjustments[0].Amount, bill.Adjustments[1].Amount)
	}
	// A bill at or above zero is left alone.
	bill = billWith(item("instance", "100"))
	bill.Adjustments = []BillAdjustment{{Amount: amt("-99.99")}}
	if took := ClampAdjustments(bill); !took.IsZero() || !bill.Adjustments[0].Amount.Equal(d("-99.99")) {
		t.Fatalf("a positive net must not be clamped: took %s", took)
	}
	// Rounding at send: two items of 0.004 and a discount of 0.008 are 0.00 + 0.00 − 0.008 = −0.01.
	bill = billWith(item("instance", "0.004"), item("instance", "0.004"))
	bill.Adjustments = []BillAdjustment{{Amount: amt("-0.008")}}
	ScaleUpItems(bill)
	ClampAdjustments(bill)
	if unpaid := GetUnpaidAmountBillProductCurrency(bill); unpaid.IsNegative() {
		t.Fatalf("unpaid after scale-up and clamp = %s, want 0", unpaid)
	}
}

// Settling a negative amount walked the account credits backwards and added to the balance.
func TestSettleBillAmountRefusesANegativeAmount(t *testing.T) {
	balance := d("40")
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	credit := &AccountCredit{ID: "ac1", Amount: &balance, Currency: "USD", InvoiceCurrency: "USD", CreatedAt: &created}
	bill := &Bill{}
	_, _, err := SettleBillAmount(bill, d("-30"), nil, []*AccountCredit{credit}, nil, "USD", "USD", NewExchanger(nil), created)
	if !errors.Is(err, ErrNegativeSettle) {
		t.Fatalf("err = %v, want ErrNegativeSettle", err)
	}
	if !credit.Amount.Equal(d("40")) || len(bill.AppliedAccountCredits) != 0 {
		t.Fatalf("a refused settle must change nothing: credit %s, applied %+v", credit.Amount, bill.AppliedAccountCredits)
	}
}
