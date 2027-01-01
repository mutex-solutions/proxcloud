package billing

import (
	"testing"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

func TestManualReceiptPrecision(t *testing.T) {
	received := decimal.RequireFromString("12.3456")
	for _, currency := range []string{"CLF", "UYW"} {
		if got := received.Round(pricing.MinorUnitExponent(currency)); !got.Equal(received) {
			t.Errorf("recorded %s %s, want %s", currency, got, received)
		}
	}
}

// Over many bills, taxes and payments, in currencies with 0, 2, 3 and 4 decimals: the amount the bill shows closes it without
// credit, anything above it closes the bill too, and the credit is never more than the money received above what the bill
// owes. With cents the split is the plain proportion of what the bill owes, as it was before the shown amount was used.
func TestSplitReceived(t *testing.T) {
	one := decimal.NewFromInt(1)
	level := func(l, p int) pricing.TaxLevel { return pricing.TaxLevel{Level: l, Percentage: p} }
	taxes := map[string][]pricing.TaxRate{
		"no tax":     nil,
		"9%":         {{RateLevels: []pricing.TaxLevel{level(1, 9)}}},
		"19%":        {{RateLevels: []pricing.TaxLevel{level(1, 19)}}},
		"20%":        {{RateLevels: []pricing.TaxLevel{level(1, 20)}}},
		"5% then 8%": {{RateLevels: []pricing.TaxLevel{level(1, 5), level(2, 8)}}},
		"100%":       {{RateLevels: []pricing.TaxLevel{level(1, 100)}}},
	}
	var nets []decimal.Decimal
	for cents := int64(1); cents <= 1200; cents++ {
		nets = append(nets, decimal.New(cents, -2))
	}
	for _, cents := range []int64{10005, 10049, 10050, 99999, 12345678, 999999999949} {
		nets = append(nets, decimal.New(cents, -2))
	}
	for _, currency := range []string{"JPY", "USD", "KWD", "CLF"} {
		exp := pricing.MinorUnitExponent(currency)
		unit := decimal.New(1, -exp)
		for name, rates := range taxes {
			for _, net := range nets {
				bill := &pricing.Bill{Status: pricing.BillStatusSent, Items: []pricing.BillItem{{NetAmount: net}}}
				due := UnpaidGross(bill, rates, one, currency)
				gross := pricing.CalculateGrossAmount(net, rates)

				payments := []decimal.Decimal{due}
				for _, units := range []int64{1, 2, 4, 5, 6, 9, 10, 15, 999, 1005} {
					payments = append(payments, unit.Mul(decimal.NewFromInt(units)), due.Add(unit.Mul(decimal.NewFromInt(units))), due.Sub(unit.Mul(decimal.NewFromInt(units))))
				}
				payments = append(payments, due.Div(decimal.NewFromInt(3)).Round(exp), due.Mul(decimal.NewFromInt(7)),
					decimal.NewFromInt(1000), decimal.NewFromInt(10000), decimal.New(1, 12))
				for _, received := range payments {
					if !received.IsPositive() {
						continue // refused before the split
					}
					taken, credit := splitReceived(bill, rates, one, currency, received)
					bad := func(what string) {
						t.Fatalf("%s %s, net %s, owed %s, shown %s, received %s: the bill takes %s, credit %s: %s",
							currency, name, net, gross, due, received, taken, credit, what)
					}
					switch {
					case taken.IsNegative() || taken.GreaterThan(net) || credit.IsNegative():
						bad("out of range")
					case received.Equal(due) && !(taken.Equal(net) && credit.IsZero()):
						bad("the shown amount must close the bill without credit")
					case received.LessThan(due) && !credit.IsZero():
						bad("a part payment gives credit")
					case received.GreaterThan(due) && !taken.Equal(net):
						bad("a payment above the shown amount leaves the bill open")
					case credit.IsPositive() && credit.GreaterThan(received.Sub(gross)):
						bad("more credit than was received above what the bill owes")
					case !credit.Equal(credit.Truncate(2)):
						bad("a credit of more than 2 decimals")
					}
					if received.GreaterThan(due) {
						// What came in above the bill, less its tax share, to the cent: none of the money is lost.
						want := received.Truncate(2).Sub(gross).Mul(net).Div(gross)
						if credit.Sub(want).Abs().GreaterThan(decimal.New(5, -3)) {
							bad("want a credit of about " + want.String())
						}
					}
					if currency == "USD" {
						share := net.Mul(received).Div(gross).Round(2)
						if !taken.Add(credit).Equal(share) || !taken.Equal(decimal.Min(share, net)) {
							bad("want the plain share " + share.String())
						}
					}
				}
			}
		}
	}
}

// However a bill is paid in parts, the amounts received add up to the total on its invoice, and the last one closes it.
func TestInstallmentsAddUpToTheInvoice(t *testing.T) {
	one := decimal.NewFromInt(1)
	for _, currency := range []string{"USD", "JPY"} {
		for _, rates := range [][]pricing.TaxRate{nil, gst9, {{RateLevels: []pricing.TaxLevel{{Level: 1, Percentage: 10}}}}} {
			for cents := int64(300); cents < 30000; cents += 997 {
				bill := goldenBill(pricing.BillStatusSent, decimal.New(cents, -2).String())
				total, paid := UnpaidGross(bill, rates, one, currency), decimal.Zero
				for part := 0; bill.Status == pricing.BillStatusSent; part++ {
					unpaid, due := pricing.GetUnpaidAmountBillProductCurrency(bill), UnpaidGross(bill, rates, one, currency)
					if !due.IsPositive() {
						t.Fatalf("%d %s: 0 due on a bill of %s with %s net open", cents, currency, total, unpaid)
					}
					received := due
					if part < 5 { // a third of the rest, then all of it
						if third := pricing.ChargeableAmount(due.Div(decimal.NewFromInt(3)), currency); third.IsPositive() {
							received = third
						}
					}
					net, excess := splitReceived(bill, rates, one, currency, received)
					if !excess.IsZero() {
						t.Fatalf("%d %s: %s of %s due leaves %s over", cents, currency, received, due, excess)
					}
					paid = paid.Add(received)
					pricing.ApplyPaidCollectOnBill(bill, &pricing.CollectTransaction{Amount: &net, GrossAmount: &received, ExchangeRate: &one, Currency: currency}, "USD")
				}
				if !paid.Equal(total) {
					t.Errorf("%d %s: paid %s of %s", cents, currency, paid, total)
				}
			}
		}
	}
}
